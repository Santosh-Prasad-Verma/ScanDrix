package ingestion

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/config"
	"github.com/scandrix/backend/internal/netguard"
	"github.com/scandrix/backend/internal/queue/failover"
	"github.com/scandrix/backend/internal/workflows"
	"github.com/scandrix/backend/pkg/models"
)

// WorkflowOutboxInserter persists durable workflow callback events into the transactional outbox.
type WorkflowOutboxInserter interface {
	InsertOutboxEvent(ctx context.Context, evt *models.OutboxRecord) error
}

// NewCloudflareWorkflowCallbackHandler handles signed callbacks from Cloudflare Workflows for
// durable symbol re-indexing, trial nurturing milestones, and watchdog sweeps (ARCH-001).
func NewCloudflareWorkflowCallbackHandler(
	cfg *config.Config,
	repo WorkflowOutboxInserter,
	router *failover.Router,
	logger *slog.Logger,
) http.HandlerFunc {
	if logger == nil {
		logger = slog.Default()
	}
	var secret string
	if cfg != nil {
		secret = strings.TrimSpace(cfg.CloudflareWorkflowCallbackSecret)
	}

	return func(w http.ResponseWriter, r *http.Request) {
		if secret == "" {
			http.Error(w, `{"error":"cloudflare workflow callback secret not configured"}`, http.StatusServiceUnavailable)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		rawBody, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, `{"error":"failed reading request body"}`, http.StatusBadRequest)
			return
		}

		tsHeader := r.Header.Get("X-ScanDrix-Workflow-Timestamp")
		sigHeader := r.Header.Get("X-ScanDrix-Workflow-Signature")
		if err := workflows.VerifyCallback(secret, tsHeader, sigHeader, rawBody, time.Now().UTC()); err != nil {
			logger.Warn("Rejected Cloudflare Workflow callback with invalid signature", "error", err)
			http.Error(w, `{"error":"invalid workflow callback signature"}`, http.StatusUnauthorized)
			return
		}

		var payload struct {
			Event       string `json:"event"`
			WorkspaceID string `json:"workspace_id"`
		}
		if err := json.Unmarshal(rawBody, &payload); err != nil {
			http.Error(w, `{"error":"invalid json payload"}`, http.StatusBadRequest)
			return
		}
		evtType := strings.TrimSpace(payload.Event)
		switch evtType {
		case "workflow.repo_reindex", "workflow.trial_nurturing", "workflow.watchdog_sweep", "billing.trial_expiring":
		default:
			http.Error(w, `{"error":"unsupported workflow callback event"}`, http.StatusBadRequest)
			return
		}

		var wsID uuid.UUID
		if rawWS := strings.TrimSpace(payload.WorkspaceID); rawWS != "" {
			parsed, pErr := uuid.Parse(rawWS)
			if pErr != nil {
				http.Error(w, `{"error":"invalid workspace_id"}`, http.StatusBadRequest)
				return
			}
			wsID = parsed
		}
		if router != nil && router.HasAnyRemoteTier() {
			if _, pubErr := router.PublishWithPriority(r.Context(), evtType, rawBody, 5, payload.WorkspaceID); pubErr == nil {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"status":"queued"}`))
				return
			}
		}

		if repo != nil {
			dedupID := uuid.NewSHA1(uuid.NameSpaceOID, append([]byte(evtType+":"+tsHeader+":"), rawBody...))
			err := repo.InsertOutboxEvent(r.Context(), &models.OutboxRecord{
				ID:          dedupID,
				WorkspaceID: wsID,
				EventType:   evtType,
				Payload:     rawBody,
				Status:      models.OutboxPending,
			})
			if err != nil {
				logger.Error("Failed persisting Cloudflare Workflow callback into outbox", "event", evtType, "error", err)
				http.Error(w, `{"error":"failed persisting callback"}`, http.StatusInternalServerError)
				return
			}
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"accepted"}`))
	}
}

// NewQStashCallbackHandler verifies Upstash-Signature callbacks and routes signed webhook/worker envelopes (ARCH-001).
func NewQStashCallbackHandler(
	cfg *config.Config,
	enqueuer EventEnqueuer,
	router *failover.Router,
	logger *slog.Logger,
) http.HandlerFunc {
	if logger == nil {
		logger = slog.Default()
	}
	var currentKey, nextKey, callbackURL, forwardURL string
	if cfg != nil {
		currentKey = cfg.QStashCurrentSigningKey
		nextKey = cfg.QStashNextSigningKey
		callbackURL = cfg.QStashCallbackURL
		forwardURL = strings.TrimSpace(cfg.WorkerQStashDispatchURL)
	}
	verifier := failover.NewQStashVerifier(currentKey, nextKey, callbackURL)
	forwardOpts := netguard.Options{
		AllowHTTPInternal: true,
		DisableRedirects:  true,
		MaxResponseBytes:  64 * 1024,
	}
	forwardClient := netguard.NewClient(20, forwardOpts)

	return func(w http.ResponseWriter, r *http.Request) {
		if !verifier.Configured() {
			http.Error(w, `{"error":"qstash receiver signing keys not configured"}`, http.StatusServiceUnavailable)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 10*1024*1024)
		rawBody, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, `{"error":"failed reading qstash body"}`, http.StatusBadRequest)
			return
		}
		sig := r.Header.Get("Upstash-Signature")
		if err := verifier.Verify(sig, rawBody); err != nil {
			logger.Warn("Rejected QStash webhook due to invalid signature", "error", err)
			http.Error(w, `{"error":"invalid signature"}`, http.StatusUnauthorized)
			return
		}

		env, ok := failover.UnwrapEnvelope(rawBody, "")
		if !ok || (env.Topic == "" && env.Exchange == "") {
			http.Error(w, `{"error":"invalid qstash envelope"}`, http.StatusBadRequest)
			return
		}

		if env.Topic == "webhook.ingest" && enqueuer != nil {
			var ingestPayload struct {
				Provider   string          `json:"provider"`
				EventType  string          `json:"event_type"`
				DeliveryID string          `json:"delivery_id"`
				RawBody    json.RawMessage `json:"raw_body"`
			}
			if uErr := json.Unmarshal(env.Payload, &ingestPayload); uErr != nil {
				http.Error(w, `{"error":"malformed webhook.ingest payload"}`, http.StatusBadRequest)
				return
			}
			provider := models.SCMProvider(strings.ToLower(strings.TrimSpace(ingestPayload.Provider)))
			if provider == "" {
				provider = models.ProviderGitHub
			}
			eventType := strings.TrimSpace(ingestPayload.EventType)
			if eventType == "" {
				eventType = "pull_request"
			}
			if eErr := enqueuer.EnqueueRawEvent(r.Context(), provider, eventType, ingestPayload.RawBody, ingestPayload.DeliveryID); eErr != nil {
				logger.Error("Failed enqueuing webhook.ingest QStash payload", "error", eErr)
				http.Error(w, `{"error":"enqueue failed"}`, http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"enqueued"}`))
			return
		}

		if router != nil {
			if tier, pubErr := router.Publish(r.Context(), env, "upstash_qstash"); pubErr == nil {
				logger.Info("Relayed QStash callback envelope onto recovered queue tier", "tier", tier, "topic", env.Topic)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"status":"relayed"}`))
				return
			}
		}

		if forwardURL != "" {
			if _, valErr := netguard.Validate(forwardURL, forwardOpts); valErr != nil {
				logger.Warn("Blocked unsafe WORKER_QSTASH_DISPATCH_URL", "error", valErr)
			} else if fwdReq, reqErr := http.NewRequestWithContext(r.Context(), http.MethodPost, forwardURL, bytes.NewReader(rawBody)); reqErr == nil {
				fwdReq.Header.Set("Content-Type", "application/json")
				fwdReq.Header.Set("Upstash-Signature", sig)
				resp, respErr := forwardClient.Do(fwdReq)
				if respErr == nil {
					_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
					_ = resp.Body.Close()
					if resp.StatusCode >= 200 && resp.StatusCode < 300 {
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusOK)
						_, _ = w.Write([]byte(`{"status":"dispatched"}`))
						return
					}
					logger.Warn("Worker QStash forward returned non-2xx", "status", resp.StatusCode)
				} else {
					logger.Warn("Worker QStash forward failed", "error", respErr)
				}
			}
		}

		http.Error(w, `{"error":"no downstream queue or worker dispatch endpoint available"}`, http.StatusServiceUnavailable)
	}
}
