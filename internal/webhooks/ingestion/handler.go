package ingestion

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/scandrix/backend/internal/cache/limiter"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/queue/relay"
	"github.com/scandrix/backend/internal/review/cancellation"
	"github.com/scandrix/backend/internal/sandbox/contracts"
	"github.com/scandrix/backend/internal/telemetry"
	"github.com/scandrix/backend/internal/triage"
	"github.com/scandrix/backend/pkg/models"
)

// ═══════════════════════════════════════════════════════════════
// 1. INGESTION HANDLER SCHEMA & DEPENDENCIES (Webhook verifier & outbox)
// ═══════════════════════════════════════════════════════════════

// IngestionHandler handles inbound webhook HTTP requests from Git providers.
type PushDriftHandler func(ctx context.Context, workspaceID, repoID uuid.UUID, event *NormalizedWebhookEvent)

type IngestionHandler struct {
	verifier        *WebhookVerifier
	parser          *WebhookParser
	resolver        SecretResolver
	outbox          *relay.OutboxStore
	repo            *database.Repository
	replayGuard     *ReplayGuard
	cancelRedis     *redis.Client
	ipLimiter       limiter.RateLimiter
	instLimiter     limiter.RateLimiter
	azureCodeSecret string
	azurePlainToken string
	pushDriftFn     PushDriftHandler
	triageStore     *triage.PostgresStore
	asyncSem        chan struct{}
}

const webhookAsyncMaxInFlight = 64

func (h *IngestionHandler) runAsync(label string, timeout time.Duration, fn func(ctx context.Context)) {
	if h == nil || fn == nil {
		return
	}
	if h.asyncSem != nil {
		select {
		case h.asyncSem <- struct{}{}:
		default:
			slog.Warn("Webhook async side-effect pool full; skipping non-critical task", "task", label)
			return
		}
	}
	go func() {
		if h.asyncSem != nil {
			defer func() { <-h.asyncSem }()
		}
		defer func() {
			if rec := recover(); rec != nil {
				slog.Error("Recovered panic in webhook async side-effect", "task", label, "panic", rec)
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		fn(ctx)
	}()
}

// ═══════════════════════════════════════════════════════════════
// 2. INGESTION HANDLER INITIALIZER (Component assembly & repository binding)
// ═══════════════════════════════════════════════════════════════

// NewIngestionHandler initializes the HTTP receiver.
func NewIngestionHandler(resolver SecretResolver, outbox *relay.OutboxStore, repo ...*database.Repository) *IngestionHandler {
	var r *database.Repository
	var guard *ReplayGuard
	var tStore *triage.PostgresStore
	if len(repo) > 0 {
		r = repo[0]
		if r != nil && r.Client() != nil {
			guard = NewReplayGuard(nil, NewPgReplayStore(r.Client()))
			tStore = triage.NewPostgresStore(r.Client())
		}
	}
	return &IngestionHandler{
		verifier:    NewWebhookVerifier(),
		parser:      NewWebhookParser(),
		resolver:    resolver,
		outbox:      outbox,
		repo:        r,
		replayGuard: guard,
		ipLimiter:   newWebhookMemoryLimiter(120, 30), // generous per-IP front-door cap without background goroutine leaks
		instLimiter: newWebhookMemoryLimiter(60, 15),  // per-installation burst cap
		triageStore: tStore,
		asyncSem:    make(chan struct{}, webhookAsyncMaxInFlight),
	}
}

// WithRateLimiters overrides the per-IP and per-installation front-door rate limiters
// (for example with distributed Redis token-bucket limiters in cmd/webhooks and internal/api).
func (h *IngestionHandler) WithRateLimiters(ipLim, instLim limiter.RateLimiter) *IngestionHandler {
	if h != nil {
		if ipLim != nil {
			h.ipLimiter = ipLim
		}
		if instLim != nil {
			h.instLimiter = instLim
		}
	}
	return h
}

// NewDefaultRedisRateLimiters returns the canonical distributed Redis per-IP and
// per-installation token-bucket rate limiters shared between cmd/webhooks and cmd/api.
func NewDefaultRedisRateLimiters(rdb *redis.Client) (limiter.RateLimiter, limiter.RateLimiter) {
	if rdb == nil {
		return nil, nil
	}
	ipLim := limiter.NewRedisTokenBucketLimiter(rdb, limiter.RateLimitConfig{
		Capacity:          120,
		RefillRatePerSec:  20,
		ExpirationTimeout: 10 * time.Minute,
	})
	instLim := limiter.NewRedisTokenBucketLimiter(rdb, limiter.RateLimitConfig{
		Capacity:          60,
		RefillRatePerSec:  5,
		ExpirationTimeout: 10 * time.Minute,
	})
	return ipLim, instLim
}

// WithReplayGuard configures an explicit Redis + Postgres webhook replay deduplication guard.
// WithPushDriftHandler registers an optional callback invoked after a push webhook event is persisted.
func (h *IngestionHandler) WithPushDriftHandler(fn PushDriftHandler) *IngestionHandler {
	h.pushDriftFn = fn
	return h
}

func (h *IngestionHandler) WithReplayGuard(guard *ReplayGuard) *IngestionHandler {
	if h != nil {
		h.replayGuard = guard
	}
	return h
}

// WithCancellationRedis attaches a Redis client for broadcasting PR abort signals when a commit supersedes an active review.
func (h *IngestionHandler) WithCancellationRedis(rdb *redis.Client) *IngestionHandler {
	if h != nil {
		h.cancelRedis = rdb
	}
	return h
}

// WithAzureTokenConfig configures AES webhook query-token decryption credentials for Azure DevOps webhooks.
func (h *IngestionHandler) WithAzureTokenConfig(codeSecret, plainToken string) *IngestionHandler {
	if h != nil {
		h.azureCodeSecret = codeSecret
		h.azurePlainToken = plainToken
	}
	return h
}

// ServeProvider returns an HTTP handler bound explicitly to the given SCM provider.
func (h *IngestionHandler) ServeProvider(provider models.SCMProvider) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		h.serveHTTP(w, r, provider)
	}
}

// ═══════════════════════════════════════════════════════════════
// 3. WEBHOOK INGESTION PIPELINE (Signature verification & transactional outbox)
// ═══════════════════════════════════════════════════════════════

// ServeHTTP routes and processes inbound webhook payloads.
func (h *IngestionHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.serveHTTP(w, r, "")
}

func (h *IngestionHandler) serveHTTP(w http.ResponseWriter, r *http.Request, forcedProvider models.SCMProvider) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// 0. Per-IP front-door rate limit BEFORE reading up-to-10 MiB payload bodies (P0-07 Vector 5).
	if h.ipLimiter != nil {
		clientIP := webhookClientIP(r)
		limCtx, limCancel := context.WithTimeout(r.Context(), 1500*time.Millisecond)
		res, lErr := h.ipLimiter.Allow(limCtx, "wh_ip:"+clientIP, 1)
		limCancel()
		if lErr != nil {
			slog.Warn("Webhook IP rate limiter error", "provider", forcedProvider, "error", lErr)
			if limiter.DistributedRequired() {
				telemetry.GetMetrics().RecordWebhookRateLimited("ip_unavailable", string(forcedProvider))
				w.Header().Set("Retry-After", "5")
				http.Error(w, "webhook rate limiter unavailable", http.StatusServiceUnavailable)
				return
			}
		} else if res != nil && !res.Allowed {
			telemetry.GetMetrics().RecordWebhookRateLimited("ip", string(forcedProvider))
			w.Header().Set("Retry-After", "5")
			http.Error(w, "webhook rate limit exceeded", http.StatusTooManyRequests)
			return
		}
	}

	// 1. Limit max payload to 10MB
	r.Body = http.MaxBytesReader(w, r.Body, 10*1024*1024)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "request payload too large or unreadable", http.StatusBadRequest)
		return
	}

	// 2. Identify provider from explicit route hint, header, or path
	provider, eventType := detectProviderWithHint(r, forcedProvider)
	if provider == "" {
		http.Error(w, "unknown SCM webhook provider", http.StatusBadRequest)
		return
	}

	// 3. Verify HMAC/signature BEFORE JSON unmarshaling whenever global secrets apply (P0-07 Vector 5).
	var repo string
	verified := false
	if h.resolver != nil {
		globalSecret, _ := h.resolver.ResolveSecret(provider, "")
		if h.verifyRequest(provider, r, body, globalSecret) {
			verified = true
		} else {
			allowRepoLookup := true
			if scopedAware, ok := h.resolver.(RepoScopedSecretAwareResolver); ok {
				allowRepoLookup = scopedAware.HasRepoScopedSecrets()
			}
			if allowRepoLookup {
				repo, _ = ExtractRepoNamespace(body)
				if repo != "" {
					if repoSecret, _ := h.resolver.ResolveSecret(provider, repo); repoSecret != "" && repoSecret != globalSecret {
						verified = h.verifyRequest(provider, r, body, repoSecret)
					}
				}
			}
		}
	} else if provider == models.ProviderAzure {
		verified = h.verifyRequest(provider, r, body, "")
	}
	if !verified {
		telemetry.GetMetrics().RecordWebhookHMACInvalid(string(provider))
		http.Error(w, "invalid webhook signature or unauthorized token", http.StatusUnauthorized)
		return
	}

	// 3.5. Replay Defense: Validate timestamp freshness if timestamp header is provided
	tsHeader := r.Header.Get("X-Webhook-Timestamp")
	if tsHeader == "" {
		tsHeader = r.Header.Get("X-Timestamp")
	}
	if tsHeader != "" {
		var ts time.Time
		if sec, err := strconv.ParseInt(tsHeader, 10, 64); err == nil {
			if sec > 1e11 {
				ts = time.UnixMilli(sec)
			} else {
				ts = time.Unix(sec, 0)
			}
		} else if parsed, err := time.Parse(time.RFC3339, tsHeader); err == nil {
			ts = parsed
		}
		if !ts.IsZero() {
			age := time.Since(ts)
			if age > 10*time.Minute || age < -5*time.Minute {
				http.Error(w, "webhook timestamp expired or invalid", http.StatusBadRequest)
				return
			}
		}
	}

	// 4. Parse into normalized event
	event, err := h.parser.Parse(provider, eventType, body)
	if err != nil {
		http.Error(w, "failed to parse webhook payload: "+err.Error(), http.StatusBadRequest)
		return
	}

	// 4.5. Per-installation / repository rate cap AFTER signature authentication.
	if h.instLimiter != nil {
		instKey := ""
		if event.InstallationID > 0 {
			instKey = fmt.Sprintf("wh_inst:%s:%d", provider, event.InstallationID)
		} else if ns := firstNonEmptyStr(event.RepoNamespace, repo); ns != "" {
			instKey = fmt.Sprintf("wh_repo:%s:%s", provider, strings.ToLower(ns))
		}
		if instKey != "" {
			limCtx, limCancel := context.WithTimeout(r.Context(), 500*time.Millisecond)
			res, lErr := h.instLimiter.Allow(limCtx, instKey, 1)
			limCancel()
			if lErr == nil && res != nil && !res.Allowed {
				telemetry.GetMetrics().RecordWebhookRateLimited("installation", string(provider))
				w.Header().Set("Retry-After", "10")
				http.Error(w, "installation webhook rate limit exceeded", http.StatusTooManyRequests)
				return
			}
		}
	}

	// Replay / Delivery Deduplication: Extract unique delivery IDs from SCM providers
	deliveryID := r.Header.Get("X-GitHub-Delivery")
	if deliveryID == "" {
		deliveryID = r.Header.Get("X-Gitlab-Event-UUID")
	}
	if deliveryID == "" {
		deliveryID = r.Header.Get("X-Hook-UUID")
	}
	if deliveryID == "" {
		deliveryID = r.Header.Get("X-Delivery")
	}
	if deliveryID == "" {
		deliveryID = r.Header.Get("X-Vss-Subscriptionid")
	}
	if deliveryID == "" {
		deliveryID = r.Header.Get("X-Request-Id")
	}
	// Synthesize deterministic payload digest when provider omits delivery IDs so replay
	// deduplication still covers delivery-header-less webhook deliveries.
	if deliveryID == "" {
		sum := sha256.Sum256(append([]byte(string(provider)+":"+eventType+":"), body...))
		deliveryID = "sha256:" + hex.EncodeToString(sum[:])
	}
	if parsedUUID, err := uuid.Parse(deliveryID); err == nil {
		event.ID = parsedUUID
	} else {
		event.ID = uuid.NewSHA1(uuid.NameSpaceOID, []byte(string(provider)+":"+deliveryID))
	}
	if h.replayGuard != nil {
		fastCtx, fastCancel := context.WithTimeout(r.Context(), 500*time.Millisecond)
		isDup := h.replayGuard.CheckRedisFastPath(fastCtx, provider, deliveryID)
		fastCancel()
		if isDup {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(IngestionResult{
				Status:     "duplicate",
				EventID:    event.ID,
				Message:    "duplicate webhook delivery ignored",
				ReceivedAt: time.Now().UTC(),
			})
			return
		}
	}

	// Ignore events that don't affect review or PR lifecycle metrics
	if event.Action == ActionIgnored {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "ignored", "reason": "action does not trigger review"})
		return
	}

	// Read-only workspace and repository lookup BEFORE claiming durable deduplication so ClaimDurable
	// runs prior to any database mutation (TrackRepository / UpsertPlatformPullRequestAndEvent).
	var repoID uuid.UUID = uuid.Nil
	targetRepo := event.RepoNamespace
	if targetRepo == "" {
		targetRepo = repo
	}
	if h.repo != nil {
		if event.WorkspaceID == uuid.Nil && event.InstallationID > 0 && provider == models.ProviderGitHub {
			if conn, err := h.repo.GetIntegrationConnectionByInstallationID(r.Context(), event.InstallationID); err == nil && conn != nil {
				event.WorkspaceID = conn.WorkspaceID
			}
		}
		if targetRepo != "" {
			if event.WorkspaceID != uuid.Nil {
				if tr, err := h.repo.GetTrackedRepositoryByWorkspaceAndNamespace(r.Context(), event.WorkspaceID, models.SCMProvider(provider), targetRepo); err == nil && tr != nil {
					repoID = tr.ID
				}
			} else if tr, err := h.repo.GetTrackedRepositoryByNamespace(r.Context(), models.SCMProvider(provider), targetRepo); err == nil && tr != nil {
				event.WorkspaceID = tr.WorkspaceID
				repoID = tr.ID
			} else if wsID, err := h.repo.GetWorkspaceIDByRepoNamespace(r.Context(), string(provider), targetRepo); err == nil && wsID != uuid.Nil {
				event.WorkspaceID = wsID
			}
		}
	}

	// Claim durable deduplication BEFORE mutating repository tracking or PR state.
	if deliveryID != "" && h.replayGuard != nil {
		claimed, claimErr := h.replayGuard.ClaimDurable(r.Context(), provider, deliveryID, eventType, event.WorkspaceID, body)
		if claimErr != nil {
			h.replayGuard.ReleaseRedisFastPath(r.Context(), provider, deliveryID)
			slog.Error("Webhook deduplication storage failed; returning 503 so provider retries",
				"provider", provider, "delivery_id", deliveryID, "event_type", eventType,
				"workspace_id", event.WorkspaceID, "error", claimErr)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", "30")
			http.Error(w, `{"error":"temporary webhook deduplication storage error"}`, http.StatusServiceUnavailable)
			return
		}
		if !claimed {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(IngestionResult{
				Status:     "duplicate",
				EventID:    event.ID,
				Message:    "duplicate webhook delivery ignored",
				ReceivedAt: time.Now().UTC(),
			})
			return
		}
	}

	// Publish pre-review cancellation signal asynchronously after auth + durable dedup so
	// Redis latency never delays the HTTP 202 response past GitHub's 10s webhook timeout.
	if event.Action == ActionSynchronize && h.cancelRedis != nil && event.PullRequestNumber > 0 && event.HeadSHA != "" {
		cancelRepoNS := event.RepoNamespace
		if cancelRepoNS == "" {
			cancelRepoNS = repo
		}
		numericRepoID := extractNumericRepoID(body)
		prNum := event.PullRequestNumber
		headSHA := event.HeadSHA
		h.runAsync("cancel_superseded", 3*time.Second, func(ctx context.Context) {
			_ = cancellation.PublishSuperseded(ctx, h.cancelRedis, cancelRepoNS, numericRepoID, prNum, headSHA)
		})
	}

	closedRecorded := false
	isReviewTrigger := event.Action == ActionOpened || event.Action == ActionSynchronize || event.Action == ActionReopened || event.Action == ActionCommentCreated
	if h.repo != nil {
		if repoID == uuid.Nil && event.WorkspaceID != uuid.Nil && targetRepo != "" && isReviewTrigger {
			if tracked, err := h.repo.TrackRepository(r.Context(), event.WorkspaceID, models.SCMProvider(provider), targetRepo, targetRepo, "main"); err == nil && tracked != nil {
				repoID = tracked.ID
			}
		}
		if event.PullRequestNumber > 0 && repoID != uuid.Nil && event.WorkspaceID != uuid.Nil &&
			(isReviewTrigger || event.Action == ActionClosed) {
			prStatus := "OPEN"
			reviewStatus := ""
			if event.Action == ActionClosed {
				if event.Merged {
					prStatus = "MERGED"
					reviewStatus = "MERGED"
				} else {
					prStatus = "CLOSED"
					reviewStatus = "CLOSED"
				}
			}
			telemetryIn := database.PlatformPRTelemetryInput{
				WorkspaceID:    event.WorkspaceID,
				RepositoryID:   repoID,
				RepoNamespace:  targetRepo,
				PRNumber:       event.PullRequestNumber,
				Title:          event.Title,
				Provider:       string(provider),
				Status:         prStatus,
				Merged:         event.Merged,
				IsDraft:        event.IsDraft,
				URL:            event.PRURL,
				BaseBranchRef:  event.BaseBranch,
				HeadBranchRef:  event.HeadBranch,
				AuthorUsername: event.Sender,
				Additions:      event.Additions,
				Deletions:      event.Deletions,
				ChangedFiles:   event.ChangedFiles,
				ReviewStatus:   reviewStatus,
				OpenedAt:       event.OpenedAt,
				ClosedAt:       event.ClosedAt,
				MergedAt:       event.MergedAt,
			}
			tState := "open"
			if event.Action == ActionClosed {
				if event.Merged {
					tState = "merged"
				} else {
					tState = "closed"
				}
			}
			triagePR := triage.TriagePR{
				WorkspaceID:   event.WorkspaceID,
				RepositoryID:  repoID,
				Provider:      string(provider),
				ExternalPRID:  fmt.Sprintf("%d", event.PullRequestNumber),
				PRNumber:      event.PullRequestNumber,
				PRURL:         event.PRURL,
				HeadSHA:       event.HeadSHA,
				BaseBranch:    event.BaseBranch,
				State:         tState,
				IsDraft:       event.IsDraft,
				IsTracked:     true,
				AuthorGitID:   event.Sender,
				Title:         event.Title,
				Additions:     event.Additions,
				Deletions:     event.Deletions,
				ModifiedPaths: event.PushedFiles,
			}
			if event.Action == ActionClosed {
				if err := h.repo.UpsertPlatformPullRequestAndEvent(r.Context(), telemetryIn); err == nil {
					closedRecorded = true
				}
				if h.triageStore != nil {
					_, _ = h.triageStore.ProjectPullRequestEvent(r.Context(), triagePR)
				}
			} else {
				// Non-critical telemetry and triage projections run detached after auth/dedup
				// so bursty PR pushes return 202 well inside GitHub's 10s webhook timeout.
				h.runAsync("pr_telemetry_and_triage", 10*time.Second, func(ctx context.Context) {
					if err := h.repo.UpsertPlatformPullRequestAndEvent(ctx, telemetryIn); err != nil {
						slog.Warn("Async PR telemetry upsert failed", "repo", targetRepo, "pr", telemetryIn.PRNumber, "error", err)
					}
					if h.triageStore != nil {
						if _, err := h.triageStore.ProjectPullRequestEvent(ctx, triagePR); err != nil {
							slog.Warn("Async triage PR projection failed", "repo", targetRepo, "pr", telemetryIn.PRNumber, "error", err)
						}
					}
				})
			}
		}
	}

	if event.Action == ActionClosed {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		if closedRecorded {
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "recorded", "reason": "pull request closed state recorded"})
		} else {
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "ignored", "reason": "untracked or out-of-order closed event ignored"})
		}
		return
	}

	if event.Action == ActionCommentCreated {
		event.Manual = true
	}

	// Ensure TaskID and EventID match event.ID for queue consumer contract alignment
	event.TaskID = event.ID
	event.EventID = event.ID

	// 5. Transactional Outbox & Review Write
	eventBytes, _ := json.Marshal(event)
	if h.repo != nil {
		eventTypePrefix := "scm.pull_request."
		if strings.HasPrefix(string(event.Action), "INSTALLATION_") || strings.HasPrefix(string(event.Action), "REPOS_") {
			eventTypePrefix = "scm.lifecycle."
		} else if event.Action == ActionPush {
			eventTypePrefix = "scm.push."
		}
		actionSuffix := strings.ToLower(string(event.Action))
		if event.Action == ActionCommentCreated {
			actionSuffix = "comment_trigger"
		} else if event.Action == ActionPush {
			actionSuffix = "pushed"
		}
		outboxEvent := &models.OutboxRecord{
			ID:          event.ID,
			WorkspaceID: event.WorkspaceID,
			EventType:   eventTypePrefix + actionSuffix,
			Payload:     eventBytes,
			Status:      models.OutboxPending,
			CreatedAt:   time.Now().UTC(),
		}

		isReviewTrigger := event.Action == ActionOpened || event.Action == ActionSynchronize || event.Action == ActionReopened || event.Action == ActionCommentCreated
		var initialReview *models.PullRequestReview
		// Only create initialReview if repository is tracked in tracked_repositories to satisfy foreign key constraint:
		// pull_request_reviews.repository_id REFERENCES tracked_repositories(id) ON DELETE CASCADE
		if event.PullRequestNumber > 0 && repoID != uuid.Nil && event.WorkspaceID != uuid.Nil && isReviewTrigger {
			prTitle := strings.TrimSpace(event.Title)
			if prTitle == "" {
				prTitle = fmt.Sprintf("PR #%d: %s", event.PullRequestNumber, event.RepoNamespace)
			}
			initialReview = &models.PullRequestReview{
				ID:             event.ID,
				WorkspaceID:    event.WorkspaceID,
				RepositoryID:   repoID,
				PullNumber:     event.PullRequestNumber,
				Title:          prTitle,
				HeadSHA:        event.HeadSHA,
				BaseSHA:        event.BaseSHA,
				AuthorUsername: event.Sender,
				State:          models.ReviewStateQueued,
				FindingsCount:  0,
				CreatedAt:      time.Now().UTC(),
			}
		}

		if err := h.repo.IngestWebhookEventTx(r.Context(), initialReview, outboxEvent); err != nil {
			if deliveryID != "" && h.replayGuard != nil {
				h.replayGuard.ReleaseRedisFastPath(r.Context(), provider, deliveryID)
			}
			slog.Error("Failed inserting transactional webhook outbox event to database", "event_id", event.ID, "error", err)
			http.Error(w, `{"error":"failed to record outbox event"}`, http.StatusInternalServerError)
			return
		}

		// Emit sandbox.invalidate event asynchronously after the durable outbox commit.
		if event.PullRequestNumber > 0 && event.WorkspaceID != uuid.Nil &&
			(event.Action == ActionClosed || event.Action == ActionSynchronize) {
			reason := contracts.ReasonPRClosed
			if event.Action == ActionSynchronize {
				reason = contracts.ReasonForcePushed
			}
			repoNS := event.RepoNamespace
			if repoNS == "" {
				repoNS = targetRepo
			}
			wsID := event.WorkspaceID
			prNum := event.PullRequestNumber
			if prKey, keyErr := contracts.BuildPrKey(wsID.String(), repoNS, prNum); keyErr == nil {
				invalPayload, _ := json.Marshal(contracts.SandboxInvalidatePayload{
					PrKey:  prKey,
					Reason: reason,
				})
				h.runAsync("sandbox_invalidate", 5*time.Second, func(ctx context.Context) {
					if err := h.repo.InsertOutboxEvent(ctx, &models.OutboxRecord{
						ID:          uuid.New(),
						WorkspaceID: wsID,
						EventType:   contracts.RoutingKeySandboxInvalidate,
						Payload:     invalPayload,
						Status:      models.OutboxPending,
					}); err != nil {
						slog.Warn("Async sandbox.invalidate outbox insert failed", "pr_key", prKey, "error", err)
					}
				})
			}
		}
	} else if h.outbox != nil {
		_ = h.outbox.Insert(r.Context(), relay.OutboxMessage{
			ID:          event.ID,
			WorkspaceID: event.WorkspaceID,
			Topic:       "scandrix.webhooks.received",
			Payload:     eventBytes,
			CreatedAt:   time.Now().UTC(),
		})
	}

	if event.Action == ActionPush && h.triageStore != nil && repoID != uuid.Nil && event.WorkspaceID != uuid.Nil {
		branch := event.HeadBranch
		if branch == "" {
			branch = event.BaseBranch
		}
		wsID := event.WorkspaceID
		rID := repoID
		headSHA := event.HeadSHA
		h.runAsync("triage_withdraw_push", 10*time.Second, func(ctx context.Context) {
			_, _ = h.triageStore.WithdrawSignalsOnPush(ctx, wsID, rID, branch, headSHA)
		})
	}
	if event.Action == ActionPush && h.pushDriftFn != nil && repoID != uuid.Nil && event.WorkspaceID != uuid.Nil && len(event.PushedFiles) > 0 {
		wsID := event.WorkspaceID
		rID := repoID
		evCopy := event
		h.runAsync("push_drift", 10*time.Second, func(ctx context.Context) {
			h.pushDriftFn(ctx, wsID, rID, evCopy)
		})
	}

	// 6. Return 202 Accepted immediately
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(IngestionResult{
		Status:     "accepted",
		EventID:    event.ID,
		Message:    "webhook successfully queued for code review analysis",
		ReceivedAt: event.ReceivedAt,
	})
}

// ═══════════════════════════════════════════════════════════════
// 4. SCM PROVIDER DETECTION (Header inspection & path fallback)
// ═══════════════════════════════════════════════════════════════

func detectProvider(r *http.Request) (models.SCMProvider, string) {
	return detectProviderWithHint(r, "")
}

func detectProviderWithHint(r *http.Request, forced models.SCMProvider) (models.SCMProvider, string) {
	if forced != "" {
		switch forced {
		case models.ProviderGitHub:
			return models.ProviderGitHub, r.Header.Get("X-GitHub-Event")
		case models.ProviderGitLab:
			return models.ProviderGitLab, r.Header.Get("X-Gitlab-Event")
		case models.ProviderBitbucket:
			return models.ProviderBitbucket, r.Header.Get("X-Event-Key")
		case models.ProviderForgejo:
			evt := firstNonEmptyHeader(r, "X-Forgejo-Event", "X-Gitea-Event", "X-GitHub-Event", "X-Gogs-Event")
			return models.ProviderForgejo, evt
		case models.ProviderAzure:
			return models.ProviderAzure, firstNonEmptyHeader(r, "X-Vss-Event", "X-Azure-Event")
		}
		return forced, ""
	}

	if evt := firstNonEmptyHeader(r, "X-Forgejo-Event", "X-Gogs-Event"); evt != "" {
		return models.ProviderForgejo, evt
	}
	if evt := r.Header.Get("X-Gitea-Event"); evt != "" {
		return models.ProviderForgejo, evt
	}
	if evt := r.Header.Get("X-GitHub-Event"); evt != "" {
		return models.ProviderGitHub, evt
	}
	if evt := r.Header.Get("X-Gitlab-Event"); evt != "" {
		return models.ProviderGitLab, evt
	}
	if evt := r.Header.Get("X-Event-Key"); evt != "" {
		return models.ProviderBitbucket, evt
	}
	if r.Header.Get("X-Vss-Subscriptionid") != "" || r.URL.Query().Get("provider") == "azure" {
		return models.ProviderAzure, firstNonEmptyHeader(r, "X-Vss-Event", "X-Azure-Event")
	}

	path := strings.ToLower(r.URL.Path)
	switch {
	case strings.Contains(path, "/azure-repos") || strings.Contains(path, "/azure"):
		return models.ProviderAzure, firstNonEmptyHeader(r, "X-Vss-Event", "X-Azure-Event")
	case strings.Contains(path, "/forgejo"):
		return models.ProviderForgejo, firstNonEmptyHeader(r, "X-Forgejo-Event", "X-Gitea-Event", "X-GitHub-Event", "X-Gogs-Event")
	case strings.Contains(path, "/gitlab"):
		return models.ProviderGitLab, r.Header.Get("X-Gitlab-Event")
	case strings.Contains(path, "/bitbucket"):
		return models.ProviderBitbucket, r.Header.Get("X-Event-Key")
	case strings.Contains(path, "/github"):
		return models.ProviderGitHub, r.Header.Get("X-GitHub-Event")
	}
	return "", ""
}

func firstNonEmptyHeader(r *http.Request, names ...string) string {
	for _, n := range names {
		if v := r.Header.Get(n); v != "" {
			return v
		}
	}
	return ""
}

func extractNumericRepoID(body []byte) string {
	var partial struct {
		Repository struct {
			ID int64 `json:"id"`
		} `json:"repository"`
	}
	if err := json.Unmarshal(body, &partial); err == nil && partial.Repository.ID > 0 {
		return strconv.FormatInt(partial.Repository.ID, 10)
	}
	return ""
}

// ═══════════════════════════════════════════════════════════════
// 5. CRYPTOGRAPHIC SIGNATURE DISPATCH (HMAC-SHA256 & provider tokens)
// ═══════════════════════════════════════════════════════════════

func (h *IngestionHandler) verifyRequest(provider models.SCMProvider, r *http.Request, body []byte, secret string) bool {
	switch provider {
	case models.ProviderAzure:
		if encTok := r.URL.Query().Get("token"); encTok != "" && h.azureCodeSecret != "" && h.azurePlainToken != "" {
			if h.verifier.VerifyAzureWebhookToken(encTok, h.azureCodeSecret, h.azurePlainToken) {
				return true
			}
		}
		if secret == "" {
			return false
		}
		return h.verifier.VerifyAzureDevOps(r.Header.Get("Authorization"), secret)
	case models.ProviderGitHub:
		if secret == "" {
			return false
		}
		return h.verifier.VerifyGitHub(r.Header.Get("X-Hub-Signature-256"), body, secret)
	case models.ProviderGitLab:
		if secret == "" {
			return false
		}
		return h.verifier.VerifyGitLab(r.Header.Get("X-Gitlab-Token"), secret)
	case models.ProviderBitbucket:
		if secret == "" {
			return false
		}
		return h.verifier.VerifyBitbucket(r.Header.Get("X-Hub-Signature"), body, secret)
	case models.ProviderForgejo:
		if secret == "" {
			return false
		}
		sig := firstNonEmptyHeader(r, "X-Gitea-Signature", "X-Hub-Signature-256")
		return h.verifier.VerifyForgejo(sig, body, secret)
	default:
		return false
	}
}

func firstNonEmptyStr(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return strings.TrimSpace(a)
	}
	return strings.TrimSpace(b)
}

func webhookClientIP(r *http.Request) string {
	if cf := strings.TrimSpace(r.Header.Get("CF-Connecting-IP")); cf != "" {
		return cf
	}
	if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
		if idx := strings.IndexByte(xff, ','); idx >= 0 {
			return strings.TrimSpace(xff[:idx])
		}
		return xff
	}
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err == nil && host != "" {
		return host
	}
	if ra := strings.TrimSpace(r.RemoteAddr); ra != "" {
		return ra
	}
	return "unknown"
}

type webhookMemoryBucket struct {
	tokens     float64
	lastRefill time.Time
}

type webhookMemoryLimiter struct {
	mu      sync.Mutex
	buckets map[string]*webhookMemoryBucket
	cap     float64
	rate    float64
}

func newWebhookMemoryLimiter(capacity, ratePerSec float64) *webhookMemoryLimiter {
	return &webhookMemoryLimiter{
		buckets: make(map[string]*webhookMemoryBucket),
		cap:     capacity,
		rate:    ratePerSec,
	}
}

func (l *webhookMemoryLimiter) Allow(_ context.Context, key string, tokens float64) (*limiter.RateLimitResult, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if len(l.buckets) > 8192 {
		cutoff := now.Add(-10 * time.Minute)
		for k, b := range l.buckets {
			if b.lastRefill.Before(cutoff) {
				delete(l.buckets, k)
			}
		}
	}
	b, ok := l.buckets[key]
	if !ok {
		b = &webhookMemoryBucket{tokens: l.cap, lastRefill: now}
		l.buckets[key] = b
	} else {
		b.tokens = min(l.cap, b.tokens+now.Sub(b.lastRefill).Seconds()*l.rate)
		b.lastRefill = now
	}
	allowed := b.tokens >= tokens
	if allowed {
		b.tokens -= tokens
	}
	return &limiter.RateLimitResult{
		Allowed:   allowed,
		Remaining: int(max(0, b.tokens)),
	}, nil
}
