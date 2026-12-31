package controllers

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/enterprise/license"
	"github.com/scandrix/backend/pkg/models"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// HandleWebhook exposes public billing webhook processing directly for routing.
func (c *BillingController) HandleWebhook(w http.ResponseWriter, r *http.Request) {
	c.handleWebhook(w, r)
}

type webhookOrderResolver interface {
	LookupBillingTransactionByOrderID(ctx context.Context, orderID string) (*models.BillingTransaction, error)
}

func (c *BillingController) handleWebhook(w http.ResponseWriter, r *http.Request) {
	signature := r.Header.Get("X-Razorpay-Signature")

	// Bound incoming payload size to 1MB to prevent memory exhaustion DoS (Master Rule 5.3)
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "payload too large or failed reading body", nil)
		return
	}

	// 1. Verify cryptographic signature first (fail-closed)
	verified := false
	if c.billingSvc != nil {
		verified = c.billingSvc.VerifyWebhookSignature(body, signature)
	} else {
		verified = c.verifyBillingSignature(r, body)
	}
	if !verified {
		slog.Warn("Razorpay webhook verification rejected: invalid signature")
		writeJSONError(w, r, http.StatusUnauthorized, "unauthorized webhook delivery", nil)
		return
	}

	// 1b. Resolve deterministic event ID (falling back to SHA-256 of verified body if header omitted).
	eventID := strings.TrimSpace(r.Header.Get("X-Razorpay-Event-Id"))
	if eventID == "" {
		sum := sha256.Sum256(body)
		eventID = "sha256:" + hex.EncodeToString(sum[:])
	}

	// 2. Prepare verified webhook: resolve true workspace from stored order and sanitize PII
	var wsID uuid.UUID
	sanitizedBody := body
	if c.billingSvc != nil {
		var prepErr error
		wsID, sanitizedBody, prepErr = c.billingSvc.PrepareVerifiedWebhook(r.Context(), body)
		if prepErr != nil {
			if resolver, ok := c.repo.(webhookOrderResolver); ok && !c.billingSvc.HasRepository() {
				var hdr struct {
					Payload struct {
						Payment struct {
							Entity struct {
								OrderID string `json:"order_id"`
							} `json:"entity"`
						} `json:"payment"`
						Order struct {
							Entity struct {
								ID string `json:"id"`
							} `json:"entity"`
						} `json:"order"`
					} `json:"payload"`
				}
				_ = json.Unmarshal(body, &hdr)
				orderID := strings.TrimSpace(hdr.Payload.Payment.Entity.OrderID)
				if orderID == "" {
					orderID = strings.TrimSpace(hdr.Payload.Order.Entity.ID)
				}
				if orderID != "" {
					if tx, lkErr := resolver.LookupBillingTransactionByOrderID(r.Context(), orderID); lkErr == nil && tx != nil && tx.WorkspaceID != uuid.Nil {
						wsID = tx.WorkspaceID
						prepErr = nil
					}
				}
			}
		}
		if prepErr != nil {
			slog.Warn("Failed to resolve webhook order from database", "event_id", eventID, "error", prepErr)
			if c.repo != nil {
				writeJSONError(w, r, http.StatusUnprocessableEntity, "unrecognized billing order", nil)
				return
			}
		}
	}
	if c.repo != nil && wsID == uuid.Nil {
		slog.Warn("Rejected webhook without database-verified workspace identity", "event_id", eventID)
		writeJSONError(w, r, http.StatusUnprocessableEntity, "unrecognized billing order", nil)
		return
	}

	// 3. Atomically deduplicate webhook event_id and persist billing event into outbox.
	if c.repo != nil {
		var outboxRecord *models.OutboxRecord
		if wsID != uuid.Nil {
			outboxID := uuid.NewSHA1(uuid.NameSpaceOID, sanitizedBody)
			outboxRecord = &models.OutboxRecord{
				ID:          outboxID,
				WorkspaceID: wsID,
				EventType:   "billing.razorpay.webhook",
				Payload:     sanitizedBody,
			}
		}
		if exactRepo, isDirectRepo := c.repo.(*database.Repository); isDirectRepo {
			inserted, err := exactRepo.EnqueueVerifiedWebhookTx(r.Context(), eventID, "", "razorpay_webhook", outboxRecord)
			if err != nil {
				slog.Error("Failed to atomically deduplicate and enqueue billing webhook", "workspace_id", wsID, "event_id", eventID, "error", err)
				writeJSONError(w, r, http.StatusServiceUnavailable, "storage service unavailable", nil)
				return
			}
			if !inserted {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"status":"already_processed"}`))
				return
			}
		} else {
			inserted, err := c.repo.RecordWebhookEvent(r.Context(), eventID, "", "razorpay_webhook")
			if err != nil {
				slog.Error("Failed to record billing webhook deduplication event", "workspace_id", wsID, "event_id", eventID, "error", err)
				writeJSONError(w, r, http.StatusServiceUnavailable, "storage service unavailable", nil)
				return
			}
			if !inserted {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"status":"already_processed"}`))
				return
			}
			if outboxRecord != nil {
				if err := c.repo.InsertOutboxEvent(r.Context(), outboxRecord); err != nil {
					if compensable, ok := c.repo.(interface {
						DeleteWebhookEvent(context.Context, string) error
					}); ok {
						_ = compensable.DeleteWebhookEvent(r.Context(), eventID)
					}
					slog.Error("Failed to record billing webhook in outbox", "workspace_id", wsID, "error", err)
					writeJSONError(w, r, http.StatusServiceUnavailable, "storage service unavailable", nil)
					return
				}
			}
		}
	}

	// 4. Immediately acknowledge webhook with HTTP 200 to prevent Razorpay delivery timeouts
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"status":"accepted"}`))

	// 5. Asynchronously process the verified payment upgrade off the HTTP thread with bounded concurrency
	select {
	case c.sem <- struct{}{}:
		go func(payload []byte) {
			defer func() { <-c.sem }()
			defer func() {
				if r := recover(); r != nil {
					slog.Error("Asynchronous Razorpay webhook processing panicked", "panic", r)
				}
			}()
			if c.billingSvc != nil {
				asyncCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				if err := c.billingSvc.ProcessVerifiedWebhook(asyncCtx, payload); err != nil {
					slog.Error("Asynchronous Razorpay webhook processing failed", "error", err)
				} else if wsID != uuid.Nil {
					c.invalidateWorkspaceBillingCache(asyncCtx, wsID)
				}
			}
		}(sanitizedBody)
	default:
		slog.Warn("Billing webhook worker pool saturated; relying on transactional outbox relay for asynchronous processing", "workspace_id", wsID)
	}
}

func (c *BillingController) verifyBillingSignature(r *http.Request, body []byte) bool {
	secret := c.billingWebhookSecret
	if secret == "" {
		slog.Error("Billing webhook secret is not configured — rejecting webhook")
		return false
	}

	// Internal billing webhooks must never accept Razorpay webhook headers.
	tsRaw := strings.TrimSpace(r.Header.Get("X-ScanDrix-Timestamp"))
	if tsRaw == "" {
		tsRaw = strings.TrimSpace(r.Header.Get("X-Billing-Timestamp"))
	}
	if tsRaw != "" {
		ts, err := strconv.ParseInt(tsRaw, 10, 64)
		if err != nil {
			return false
		}
		diff := time.Since(time.Unix(ts, 0))
		if diff < 0 {
			diff = -diff
		}
		if diff > 5*time.Minute {
			return false
		}
	}

	sigHeader := r.Header.Get("X-ScanDrix-Signature")
	if sigHeader == "" {
		sigHeader = r.Header.Get("X-Billing-Signature")
	}
	if sigHeader == "" {
		sigHeader = r.Header.Get("X-Signature")
	}
	if sigHeader == "" {
		return false
	}

	sig := strings.TrimPrefix(sigHeader, "sha256=")
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	expectedMAC := hex.EncodeToString(mac.Sum(nil))

	return subtle.ConstantTimeCompare([]byte(sig), []byte(expectedMAC)) == 1
}

func (c *BillingController) handlePaymentFailed(w http.ResponseWriter, r *http.Request) {
	c.handleSimpleBillingWebhookEvent(w, r, "billing.payment_failed", func(body []byte) (string, error) {
		var p PaymentFailedWebhookPayload
		if err := json.Unmarshal(body, &p); err != nil {
			return "", err
		}
		if p.WorkspaceID != "" {
			return p.WorkspaceID, nil
		}
		return p.OrganizationID, nil
	})
}

func (c *BillingController) handleTrialExpiring(w http.ResponseWriter, r *http.Request) {
	c.handleSimpleBillingWebhookEvent(w, r, "billing.trial_expiring", func(body []byte) (string, error) {
		var p TrialExpiringWebhookPayload
		if err := json.Unmarshal(body, &p); err != nil {
			return "", err
		}
		if p.WorkspaceID != "" {
			return p.WorkspaceID, nil
		}
		return p.OrganizationID, nil
	})
}

func (c *BillingController) handleSimpleBillingWebhookEvent(
	w http.ResponseWriter,
	r *http.Request,
	eventType string,
	extractTargetID func([]byte) (string, error),
) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "payload too large or failed reading body", nil)
		return
	}

	if !c.verifyBillingSignature(r, body) {
		writeJSONError(w, r, http.StatusUnauthorized, "invalid billing signature", nil)
		return
	}

	targetID, err := extractTargetID(body)
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid json payload", nil)
		return
	}
	if targetID == "" {
		writeJSONError(w, r, http.StatusBadRequest, "missing organizationId or workspaceId", nil)
		return
	}

	wsID, parseErr := uuid.Parse(strings.TrimSpace(targetID))
	if parseErr != nil || wsID == uuid.Nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid organizationId or workspaceId", nil)
		return
	}

	if c.repo != nil && wsID != uuid.Nil {
		if !c.deduplicateBillingWebhook(r.Context(), w, r, eventType, body) {
			return
		}
		if err := c.repo.InsertOutboxEvent(r.Context(), &models.OutboxRecord{
			ID:          uuid.New(),
			WorkspaceID: wsID,
			EventType:   eventType,
			Payload:     body,
		}); err != nil {
			// Fail closed: acknowledging now would drop the event permanently.
			// 5xx makes the provider redeliver the webhook.
			slog.Error("Failed to enqueue billing outbox event",
				"event_type", eventType, "workspace_id", wsID, "error", err)
			writeJSONError(w, r, http.StatusInternalServerError, "failed to record billing event", nil)
			return
		}
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"status":"ok"}`))
}

func (c *BillingController) handlePlanChanged(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "payload too large or failed reading body", nil)
		return
	}

	if r.Header.Get("X-Razorpay-Signature") != "" {
		writeJSONError(w, r, http.StatusUnauthorized, "razorpay webhook signatures are not accepted on plan-changed", nil)
		return
	}
	if !c.verifyBillingSignature(r, body) {
		writeJSONError(w, r, http.StatusUnauthorized, "invalid billing signature", nil)
		return
	}

	var payload PlanChangedWebhookPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid json payload", nil)
		return
	}

	targetID := payload.WorkspaceID
	if targetID == "" {
		targetID = payload.OrganizationID
	}
	if targetID == "" {
		writeJSONError(w, r, http.StatusBadRequest, "missing organizationId or workspaceId", nil)
		return
	}

	wsID, parseErr := uuid.Parse(strings.TrimSpace(targetID))
	if parseErr != nil || wsID == uuid.Nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid organizationId or workspaceId", nil)
		return
	}

	if !license.IsRecognizedTier(payload.PlanType) {
		writeJSONError(w, r, http.StatusBadRequest, "invalid planType", nil)
		return
	}

	// Normalize plan tier and determine rule limits
	tier := license.NormalizeTier(license.LicenseTier(payload.PlanType))
	maxRules := license.MaxCustomRulesForPlan(tier, false)

	disabledCount := 0
	if c.repo != nil && wsID != uuid.Nil {
		if !c.deduplicateBillingWebhook(r.Context(), w, r, "billing.plan_changed", body) {
			return
		}

		// Sync custom rules quota
		var err error
		disabledCount, err = c.repo.SyncRulesWithPlanLimit(r.Context(), wsID, maxRules)
		if err != nil {
			slog.Error("Failed syncing rules with plan limit in billing webhook", "workspace_id", wsID, "error", err)
		}

		// Update workspace license tier in database
		maxSeats := license.GetPlanQuota(tier).MaxSeats
		expiresAt := time.Now().UTC().AddDate(1, 0, 0)
		features := []string{"automated_reviews", "custom_rules_10", "plugins_3", "unlimited_repos", "unlimited_users", "byok_encryption"}
		if tier == license.TierTeam {
			features = []string{"automated_reviews", "custom_rules", "global_rule_sources", "plugins_unlimited", "unlimited_repos", "unlimited_users", "byok_encryption", "scandrix_credits", "custom_agents", "business_logic_validation", "heavy_mode", "ultra_review", "dora_metrics"}
		} else if tier == license.TierEnterprise {
			features = []string{"automated_reviews", "custom_rules", "global_rule_sources", "plugins_unlimited", "unlimited_repos", "unlimited_users", "byok_encryption", "scandrix_credits", "custom_agents", "business_logic_validation", "heavy_mode", "ultra_review", "dora_metrics", "saml_sso", "scim_provisioning", "audit_log_cef", "air_gapped"}
		}
		planName := strings.ToUpper(strings.TrimSpace(payload.PlanType))
		if planName == "" {
			planName = string(tier)
		}
		if err := c.repo.UpgradeWorkspacePlan(r.Context(), wsID, planName, maxSeats, expiresAt, features); err != nil {
			slog.Error("Failed upgrading workspace plan in plan-changed webhook", "workspace_id", wsID, "plan", planName, "error", err)
			writeJSONError(w, r, http.StatusInternalServerError, "failed applying plan change", nil)
			return
		}
		c.invalidateWorkspaceBillingCache(r.Context(), wsID)
		if tier != license.TierCommunity {
			if c.db != nil {
				_ = c.db.MarkWorkspaceTrialConverted(r.Context(), wsID)
			}
			if c.mailer != nil {
				ownerEmail, ownerName, orgName := resolveWorkspaceOwnerAndName(r.Context(), c.repo, wsID)
				if ownerEmail != "" {
					if ownerName == "" {
						ownerName = emailLocalPart(ownerEmail)
					}
					quota := license.GetPlanQuota(tier)
					allocatedModels := license.GetAllocatedModelsList(tier)
					if mailErr := c.mailer.SendSubscriptionWelcomeEmail(
						r.Context(), ownerEmail, ownerName, orgName, string(tier),
						quota.MonthlyTokens, allocatedModels, normalizeMailBaseURL(c.appBaseURL),
					); mailErr != nil {
						slog.Warn("billing.email.plan_changed_welcome_failed", "workspace_id", wsID, "error", mailErr)
					}
				}
			}
		}

		// Record deterministic outbox event
		if err := c.repo.InsertOutboxEvent(r.Context(), &models.OutboxRecord{
			ID:          uuid.NewSHA1(uuid.NameSpaceOID, body),
			WorkspaceID: wsID,
			EventType:   "billing.plan_changed",
			Payload:     body,
		}); err != nil {
			// Fail closed: acknowledging now would drop the event permanently.
			// 5xx makes the provider redeliver the webhook.
			slog.Error("Failed to enqueue billing outbox event",
				"event_type", "billing.plan_changed", "workspace_id", wsID, "error", err)
			writeJSONError(w, r, http.StatusInternalServerError, "failed to record billing event", nil)
			return
		}
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status":         "ok",
		"rules_synced":   true,
		"disabled_rules": disabledCount,
	})
}
