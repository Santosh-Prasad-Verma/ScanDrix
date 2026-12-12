package ingestion

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/queue/relay"
	"github.com/scandrix/backend/pkg/models"
)

// ═══════════════════════════════════════════════════════════════
// 1. INGESTION HANDLER SCHEMA & DEPENDENCIES (Webhook verifier & outbox)
// ═══════════════════════════════════════════════════════════════

// IngestionHandler handles inbound webhook HTTP requests from Git providers.
type IngestionHandler struct {
	verifier    *WebhookVerifier
	parser      *WebhookParser
	resolver    SecretResolver
	outbox      *relay.OutboxStore
	repo        *database.Repository
	replayGuard *ReplayGuard
}

// ═══════════════════════════════════════════════════════════════
// 2. INGESTION HANDLER INITIALIZER (Component assembly & repository binding)
// ═══════════════════════════════════════════════════════════════

// NewIngestionHandler initializes the HTTP receiver.
func NewIngestionHandler(resolver SecretResolver, outbox *relay.OutboxStore, repo ...*database.Repository) *IngestionHandler {
	var r *database.Repository
	var guard *ReplayGuard
	if len(repo) > 0 {
		r = repo[0]
		if r != nil && r.Client() != nil {
			guard = NewReplayGuard(nil, NewPgReplayStore(r.Client()))
		}
	}
	return &IngestionHandler{
		verifier:    NewWebhookVerifier(),
		parser:      NewWebhookParser(),
		resolver:    resolver,
		outbox:      outbox,
		repo:        r,
		replayGuard: guard,
	}
}

// WithReplayGuard configures an explicit Redis + Postgres webhook replay deduplication guard.
func (h *IngestionHandler) WithReplayGuard(guard *ReplayGuard) *IngestionHandler {
	if h != nil {
		h.replayGuard = guard
	}
	return h
}

// ═══════════════════════════════════════════════════════════════
// 3. WEBHOOK INGESTION PIPELINE (Signature verification & transactional outbox)
// ═══════════════════════════════════════════════════════════════

// ServeHTTP routes and processes inbound webhook payloads.
func (h *IngestionHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// 1. Limit max payload to 10MB
	r.Body = http.MaxBytesReader(w, r.Body, 10*1024*1024)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "request payload too large or unreadable", http.StatusBadRequest)
		return
	}

	// 2. Identify provider from header or path
	provider, eventType := detectProvider(r)
	if provider == "" {
		http.Error(w, "unknown SCM webhook provider", http.StatusBadRequest)
		return
	}

	// 3. Resolve secret and verify signature
	repo, _ := ExtractRepoNamespace(body)
	secret, _ := h.resolver.ResolveSecret(provider, repo)

	if !h.verifyRequest(provider, r, body, secret) {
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
	if h.replayGuard != nil && h.replayGuard.CheckRedisFastPath(r.Context(), provider, deliveryID) {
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
			if err := h.repo.UpsertPlatformPullRequestAndEvent(r.Context(), database.PlatformPRTelemetryInput{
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
			}); err == nil && event.Action == ActionClosed {
				closedRecorded = true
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
		}
		actionSuffix := strings.ToLower(string(event.Action))
		if event.Action == ActionCommentCreated {
			actionSuffix = "comment_trigger"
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
	} else if h.outbox != nil {
		_ = h.outbox.Insert(r.Context(), relay.OutboxMessage{
			ID:          event.ID,
			WorkspaceID: event.WorkspaceID,
			Topic:       "scandrix.webhooks.received",
			Payload:     eventBytes,
			CreatedAt:   time.Now().UTC(),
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
	if r.Header.Get("X-GitHub-Event") != "" {
		return models.ProviderGitHub, r.Header.Get("X-GitHub-Event")
	}
	if r.Header.Get("X-Gitlab-Event") != "" {
		return models.ProviderGitLab, r.Header.Get("X-Gitlab-Event")
	}
	if r.Header.Get("X-Event-Key") != "" {
		return models.ProviderBitbucket, r.Header.Get("X-Event-Key")
	}
	if r.Header.Get("X-Gitea-Event") != "" {
		return models.ProviderForgejo, r.Header.Get("X-Gitea-Event")
	}
	if r.Header.Get("X-Vss-Subscriptionid") != "" || r.URL.Query().Get("provider") == "azure" {
		return models.ProviderAzure, "git.pullrequest.created"
	}

	// Path fallback
	path := r.URL.Path
	if len(path) > 0 {
		return models.ProviderGitHub, "pull_request"
	}
	return "", ""
}

// ═══════════════════════════════════════════════════════════════
// 5. CRYPTOGRAPHIC SIGNATURE DISPATCH (HMAC-SHA256 & provider tokens)
// ═══════════════════════════════════════════════════════════════

func (h *IngestionHandler) verifyRequest(provider models.SCMProvider, r *http.Request, body []byte, secret string) bool {
	if secret == "" {
		return false
	}

	switch provider {
	case models.ProviderGitHub:
		sig := r.Header.Get("X-Hub-Signature-256")
		return h.verifier.VerifyGitHub(sig, body, secret)
	case models.ProviderGitLab:
		tok := r.Header.Get("X-Gitlab-Token")
		return h.verifier.VerifyGitLab(tok, secret)
	case models.ProviderBitbucket:
		sig := r.Header.Get("X-Hub-Signature")
		return h.verifier.VerifyBitbucket(sig, body, secret)
	case models.ProviderForgejo:
		sig := r.Header.Get("X-Gitea-Signature")
		return h.verifier.VerifyForgejo(sig, body, secret)
	case models.ProviderAzure:
		auth := r.Header.Get("Authorization")
		return h.verifier.VerifyAzureDevOps(auth, secret)
	default:
		return false
	}
}
