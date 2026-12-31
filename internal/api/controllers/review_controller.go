package controllers

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/api/dtos"
	"github.com/scandrix/backend/internal/auth"
	platformgithub "github.com/scandrix/backend/internal/platform/github"
	"github.com/scandrix/backend/internal/provenance/intoto"
	"github.com/scandrix/backend/internal/queue/consumer"
	"github.com/scandrix/backend/internal/review"
	"github.com/scandrix/backend/internal/review/feedback"
	"github.com/scandrix/backend/pkg/models"
)

// ReviewRepository defines the data access contract for review operations (Clean Architecture).
type ReviewRepository interface {
	GetWorkspacePlanDetails(ctx context.Context, wsID uuid.UUID) (*models.WorkspacePlanDetails, error)
	CountActiveReviews(ctx context.Context, wsID uuid.UUID) (int, error)
	ListTrackedRepositories(ctx context.Context, wsID uuid.UUID) ([]models.TrackedRepository, error)
	TrackRepository(ctx context.Context, wsID uuid.UUID, provider models.SCMProvider, externalID, namespacePath, defaultBranch string) (*models.TrackedRepository, error)
	IngestWebhookEventTx(ctx context.Context, rev *models.PullRequestReview, event *models.OutboxRecord) error
	InsertAuditLog(ctx context.Context, wsID uuid.UUID, actorID, actorEmail, ipAddress, action, targetType, targetID string, metadata []byte) error
	GetReview(ctx context.Context, wsID, reviewID uuid.UUID) (*models.PullRequestReview, error)
	GetReviewFindings(ctx context.Context, reviewID uuid.UUID, optionalWsID ...uuid.UUID) ([]models.CodeFinding, error)
	GetFindingByID(ctx context.Context, wsID, findingID uuid.UUID) (*models.CodeFinding, error)
	DismissFinding(ctx context.Context, wsID, findingID uuid.UUID, reason string) error
	GetReviewAttestations(ctx context.Context, wsID, reviewID uuid.UUID) ([]intoto.AttestationRecord, error)
}

// ReviewController manages pull request review operations and findings.
type ReviewController struct {
	repo             ReviewRepository
	orchestrator     *review.Orchestrator
	streamHub        *review.StreamHub
	feedbackService  *feedback.SemanticFeedbackService
	tokenRotator     *platformgithub.AppTokenRotator
	httpClient       *http.Client
	githubAPIBaseURL string
	gitlabAPIBaseURL string
	sem              chan struct{}
}

// NewReviewController initializes the review controller.
func NewReviewController(repo ReviewRepository, orchestrator *review.Orchestrator, streamHub *review.StreamHub) *ReviewController {
	if isNilInterface(repo) {
		repo = nil
	}
	return &ReviewController{
		repo:             repo,
		orchestrator:     orchestrator,
		streamHub:        streamHub,
		httpClient:       &http.Client{Timeout: 15 * time.Second},
		githubAPIBaseURL: "https://api.github.com",
		gitlabAPIBaseURL: "https://gitlab.com/api/v4",
		sem:              make(chan struct{}, 16),
	}
}

// SetSCMEndpoints overrides upstream SCM API base URLs (intended for integration/unit tests).
func (c *ReviewController) SetSCMEndpoints(githubBaseURL, gitlabBaseURL string) {
	if strings.TrimSpace(githubBaseURL) != "" {
		c.githubAPIBaseURL = strings.TrimRight(strings.TrimSpace(githubBaseURL), "/")
	}
	if strings.TrimSpace(gitlabBaseURL) != "" {
		c.gitlabAPIBaseURL = strings.TrimRight(strings.TrimSpace(gitlabBaseURL), "/")
	}
}

// SetHTTPClient sets the outbound HTTP client used for PR enrichment.
func (c *ReviewController) SetHTTPClient(client *http.Client) {
	if client != nil {
		c.httpClient = client
	}
}

// SetTokenRotator configures the GitHub App token rotator for fetching manual/onboarding PR diffs.
func (c *ReviewController) SetTokenRotator(rotator *platformgithub.AppTokenRotator) {
	c.tokenRotator = rotator
}

// SetFeedbackService binds a semantic feedback service for learning from dismissals.
func (c *ReviewController) SetFeedbackService(fb *feedback.SemanticFeedbackService) {
	c.feedbackService = fb
}

// Routes mounts review endpoints.
func (c *ReviewController) Routes() chi.Router {
	r := chi.NewRouter()

	r.Post("/", c.handleTriggerReview)
	r.Get("/{id}", c.handleGetReview)
	r.Get("/{id}/stream", c.handleStreamReview)
	r.Get("/{id}/findings", c.handleListFindings)
	r.Post("/findings/{findingId}/dismiss", c.handleDismissFinding)
	r.Get("/{id}/attestation", c.handleGetAttestation)
	r.Post("/{id}/attestation/verify", c.handleVerifyAttestation)

	return r
}

func (c *ReviewController) handleTriggerReview(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}

	profile, ok := auth.AccountProfileFromContext(r.Context())
	if ok && profile != nil && profile.Role == models.RoleViewer {
		writeJSONError(w, r, http.StatusForbidden, "forbidden: viewers cannot trigger code reviews", nil)
		return
	}

	var req dtos.TriggerReviewRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid request json", nil)
		return
	}

	var planTier string = "COMMUNITY"
	if c.repo != nil {
		planDetails, err := c.repo.GetWorkspacePlanDetails(r.Context(), wsID)
		if err != nil {
			slog.Error("Failed loading workspace plan details for review trigger", "workspace_id", wsID, "error", err)
			writeJSONError(w, r, http.StatusServiceUnavailable, "failed to verify workspace plan limits", nil)
			return
		}
		if planDetails != nil {
			planTier = planDetails.PlanTier
			if planDetails.MaxConcurrentReviews > 0 {
				activeCount, countErr := c.repo.CountActiveReviews(r.Context(), wsID)
				if countErr != nil {
					slog.Error("Failed counting active reviews for workspace quota", "workspace_id", wsID, "error", countErr)
					writeJSONError(w, r, http.StatusServiceUnavailable, "failed to verify concurrent review quota", nil)
					return
				}
				if activeCount >= planDetails.MaxConcurrentReviews {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusTooManyRequests)
					_ = json.NewEncoder(w).Encode(map[string]any{
						"error":                  "concurrent review quota exceeded for workspace tier",
						"tier":                   planDetails.PlanTier,
						"active_reviews":         activeCount,
						"max_concurrent_reviews": planDetails.MaxConcurrentReviews,
						"message":                fmt.Sprintf("Plan limit of %d concurrent reviews reached. Please wait for running reviews to complete or upgrade your plan.", planDetails.MaxConcurrentReviews),
					})
					return
				}
			}
		}
	}

	reviewID := uuid.New()

	// Resolve tracked repository and optional PR metadata/diff for real repo triggers.
	// Always derive repo ID, namespace slug, and external ID from the DB record.
	repoID := req.RepositoryID
	reqExtID := strings.TrimSpace(req.RepositoryExternalID)
	reqNamespace := strings.TrimSpace(req.RepoNamespace)
	hasRepoSelector := repoID != uuid.Nil || reqExtID != "" || reqNamespace != ""
	var matchedRepo *models.TrackedRepository
	if c.repo != nil {
		repos, listErr := c.repo.ListTrackedRepositories(r.Context(), wsID)
		if listErr != nil {
			slog.Error("Failed listing tracked repositories for review trigger", "workspace_id", wsID, "error", listErr)
			writeJSONError(w, r, http.StatusServiceUnavailable, "failed to verify tracked repository", nil)
			return
		}
		for i := range repos {
			tr := &repos[i]
			if repoID != uuid.Nil && tr.ID == repoID {
				matchedRepo = tr
				break
			}
			if repoID == uuid.Nil && reqExtID != "" && tr.ExternalID == reqExtID {
				matchedRepo = tr
				break
			}
			if repoID == uuid.Nil && reqExtID == "" && reqNamespace != "" && strings.EqualFold(tr.NamespacePath, reqNamespace) {
				matchedRepo = tr
				break
			}
		}
		if matchedRepo != nil {
			if reqNamespace != "" && !strings.EqualFold(reqNamespace, strings.TrimSpace(matchedRepo.NamespacePath)) {
				writeJSONError(w, r, http.StatusForbidden, "repository namespace does not match tracked repository", nil)
				return
			}
			if reqExtID != "" && strings.TrimSpace(matchedRepo.ExternalID) != "" && reqExtID != strings.TrimSpace(matchedRepo.ExternalID) {
				writeJSONError(w, r, http.StatusForbidden, "repository external id does not match tracked repository", nil)
				return
			}
			repoID = matchedRepo.ID
		} else if hasRepoSelector {
			writeJSONError(w, r, http.StatusNotFound, "tracked repository not found in workspace", nil)
			return
		} else if len(repos) > 0 {
			matchedRepo = &repos[0]
			repoID = matchedRepo.ID
		}
		if repoID == uuid.Nil {
			if tr, err := c.repo.TrackRepository(r.Context(), wsID, models.ProviderGitHub, "manual-scan", "workspace/manual-review", "main"); err == nil && tr != nil {
				matchedRepo = tr
				repoID = tr.ID
			}
		}
	}

	repoNamespace := "api-triggered"
	if matchedRepo != nil && strings.TrimSpace(matchedRepo.NamespacePath) != "" {
		repoNamespace = strings.TrimSpace(matchedRepo.NamespacePath)
	} else if c.repo == nil && reqNamespace != "" {
		repoNamespace = reqNamespace
	}

	var providerModel models.SCMProvider
	var installationID int64
	if matchedRepo != nil {
		providerModel = matchedRepo.Provider
	}
	targetProvider := providerModel
	if targetProvider == "" {
		targetProvider = models.ProviderGitHub
	}

	if req.RawDiff == "" && req.PullNumber > 0 && c.repo != nil && repoNamespace != "api-triggered" && repoNamespace != "workspace/manual-review" {
		if connReader, ok := c.repo.(interface {
			GetIntegrationConnection(ctx context.Context, wsID uuid.UUID, provider models.SCMProvider) (*models.IntegrationConnection, error)
		}); ok {
			conn, connErr := connReader.GetIntegrationConnection(r.Context(), wsID, targetProvider)
			if connErr != nil || conn == nil || !conn.IsConnected {
				slog.Warn("SCM integration unavailable for manual PR review trigger", "workspace_id", wsID, "provider", targetProvider, "repo", repoNamespace, "pr", req.PullNumber, "error", connErr)
				writeJSONError(w, r, http.StatusUnprocessableEntity, "SCM integration is not connected for this repository", nil)
				return
			}

			resolveDecryptedToken := func(p models.SCMProvider, fallbackEnc string) string {
				if dec, ok := c.repo.(interface {
					GetDecryptedIntegrationToken(ctx context.Context, wsID uuid.UUID, provider models.SCMProvider) (string, error)
				}); ok {
					tok, decErr := dec.GetDecryptedIntegrationToken(r.Context(), wsID, p)
					if decErr == nil && tok != "" {
						return tok
					}
					return ""
				}
				return fallbackEnc
			}

			if targetProvider == models.ProviderGitHub {
				installationID = conn.InstallationID
				token := ""
				if conn.AuthType == "app" && conn.InstallationID > 0 {
					if c.tokenRotator != nil {
						minted, mintErr := c.tokenRotator.GetInstallationToken(r.Context(), conn.InstallationID)
						if mintErr != nil {
							slog.Error("Failed minting GitHub App installation token for PR diff enrichment", "installation_id", conn.InstallationID, "error", mintErr)
							writeJSONError(w, r, http.StatusBadGateway, "failed to authenticate GitHub App installation", nil)
							return
						}
						token = minted
					}
				} else {
					token = resolveDecryptedToken(models.ProviderGitHub, conn.AccessTokenEnc)
				}

				if token != "" {
					if enrichErr := c.enrichGitHubPRDetails(r.Context(), token, repoNamespace, &req); enrichErr != nil {
						slog.Warn("GitHub PR diff enrichment failed", "repo", repoNamespace, "pr", req.PullNumber, "error", enrichErr)
						writeJSONError(w, r, http.StatusBadGateway, "failed to fetch pull request diff from GitHub", nil)
						return
					}
					if strings.TrimSpace(req.RawDiff) == "" {
						writeJSONError(w, r, http.StatusUnprocessableEntity, "pull request diff is empty", nil)
						return
					}
				} else if conn.AuthType != "app" || conn.InstallationID <= 0 {
					writeJSONError(w, r, http.StatusUnprocessableEntity, "GitHub integration token could not be decrypted or is missing", nil)
					return
				}
			} else if targetProvider == models.ProviderGitLab {
				token := resolveDecryptedToken(models.ProviderGitLab, conn.AccessTokenEnc)
				if token == "" {
					writeJSONError(w, r, http.StatusUnprocessableEntity, "GitLab integration token could not be decrypted or is missing", nil)
					return
				}
				extID := ""
				if matchedRepo != nil {
					extID = strings.TrimSpace(matchedRepo.ExternalID)
				}
				if extID == "" {
					writeJSONError(w, r, http.StatusUnprocessableEntity, "GitLab repository external ID is missing", nil)
					return
				}
				if enrichErr := c.enrichGitLabMRDetails(r.Context(), token, extID, &req); enrichErr != nil {
					slog.Warn("GitLab MR diff enrichment failed", "repo", repoNamespace, "mr", req.PullNumber, "error", enrichErr)
					writeJSONError(w, r, http.StatusBadGateway, "failed to fetch merge request diff from GitLab", nil)
					return
				}
			}
		}
	}

	task := review.ExecutionTask{
		ReviewID:       reviewID,
		WorkspaceID:    wsID,
		RepositoryID:   repoID,
		RepoNamespace:  repoNamespace,
		PullNumber:     req.PullNumber,
		Title:          req.Title,
		HeadSHA:        req.HeadSHA,
		BaseSHA:        req.BaseSHA,
		Author:         req.Author,
		RawDiff:        req.RawDiff,
		InstallationID: installationID,
		Manual:         true,
		Provider:       targetProvider,
	}

	// Insert initial review record and durable Outbox Record atomically for worker persistence and audit trail
	if c.repo != nil {
		initialReview := &models.PullRequestReview{
			ID:             reviewID,
			WorkspaceID:    wsID,
			RepositoryID:   repoID,
			PullNumber:     req.PullNumber,
			Title:          req.Title,
			HeadSHA:        req.HeadSHA,
			BaseSHA:        req.BaseSHA,
			AuthorUsername: req.Author,
			State:          models.ReviewStateProcessing,
			FindingsCount:  0,
		}

		outboxTask := consumer.ReviewTaskPayload{
			ID:                reviewID,
			TaskID:            reviewID,
			EventID:           reviewID,
			WorkspaceID:       wsID,
			Provider:          targetProvider,
			RepoNamespace:     repoNamespace,
			RepositoryID:      repoID,
			PullRequestNumber: req.PullNumber,
			InstallationID:    installationID,
			HeadSHA:           req.HeadSHA,
			BaseSHA:           req.BaseSHA,
			Sender:            req.Author,
			Title:             req.Title,
			RawDiff:           req.RawDiff,
			Manual:            true,
			EnqueuedAt:        time.Now().UTC(),
		}
		taskPayload, marshalErr := json.Marshal(outboxTask)
		if marshalErr != nil {
			writeJSONError(w, r, http.StatusInternalServerError, "failed to encode review outbox payload", nil)
			return
		}
		outboxRec := &models.OutboxRecord{
			ID:          reviewID,
			WorkspaceID: wsID,
			EventType:   "review.triggered",
			Payload:     taskPayload,
			Status:      models.OutboxPending,
			CreatedAt:   time.Now().UTC(),
		}

		if err := c.repo.IngestWebhookEventTx(r.Context(), initialReview, outboxRec); err != nil {
			slog.Error("Failed to atomically persist initial review and outbox record", "review_id", reviewID, "error", err)
			writeJSONError(w, r, http.StatusInternalServerError, "failed to initialize review record", nil)
			return
		}

		actorID := ""
		actorEmail := ""
		if profile != nil {
			actorID = profile.ID.String()
			actorEmail = profile.Email
		}
		_ = c.repo.InsertAuditLog(r.Context(), wsID, actorID, actorEmail, r.RemoteAddr, "review.trigger", "review", reviewID.String(), nil)
	}

	// Only trigger in-process review execution if running standalone without repository/worker outbox
	// or if explicitly configured via ENABLE_INPROCESS_REVIEW=true. This prevents duplicate review runs,
	// double token consumption, and conflicting comments when the worker daemon is active.
	inProcessExecution := c.repo == nil || strings.EqualFold(os.Getenv("ENABLE_INPROCESS_REVIEW"), "true")
	if inProcessExecution && c.orchestrator != nil {
		// Calculate tier-differentiated review timeout: Enterprise 45m, Team 20m, Community 10m
		reviewTimeout := 10 * time.Minute
		switch strings.ToUpper(strings.TrimSpace(planTier)) {
		case "ENTERPRISE", "CUSTOM", "ENT":
			reviewTimeout = 45 * time.Minute
		case "TEAM", "PLUS", "PRO", "TEAMS", "STARTER":
			reviewTimeout = 20 * time.Minute
		default:
			reviewTimeout = 10 * time.Minute
		}

		// Trigger asynchronous review processing with bounded worker pool semaphore
		// Using context.WithoutCancel preserves request values/tracing while detaching HTTP request cancelation
		bgCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), reviewTimeout)
		go func() {
			defer cancel()
			defer func() {
				if r := recover(); r != nil {
					slog.Error("API review worker goroutine panicked", "review_id", reviewID, "panic", r)
				}
			}()
			select {
			case c.sem <- struct{}{}:
				defer func() { <-c.sem }()
			case <-bgCtx.Done():
				slog.Warn("API review worker timed out waiting for worker semaphore slot", "review_id", reviewID)
				return
			}

			_ = c.orchestrator.ProcessReview(bgCtx, task)
		}()
	} else if c.repo != nil {
		slog.Info("Review task successfully queued via transactional outbox for background worker execution", "review_id", reviewID, "workspace_id", wsID)
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"review_id": reviewID,
		"status":    models.ReviewStateProcessing,
		"stream":    fmt.Sprintf("/api/v1/reviews/%s/stream", reviewID),
	})
}

// TriggerOnboardingReview enqueues an automated review for the PR chosen during onboarding.
func (c *ReviewController) TriggerOnboardingReview(ctx context.Context, wsID, repoID uuid.UUID, repoName string, pullNumber int, actorEmail string) (uuid.UUID, error) {
	if c == nil || c.repo == nil || wsID == uuid.Nil || repoID == uuid.Nil || pullNumber <= 0 {
		return uuid.Nil, fmt.Errorf("review trigger prerequisites missing")
	}
	reviewID := uuid.New()
	req := dtos.TriggerReviewRequest{
		RepositoryID:  repoID,
		RepoNamespace: strings.TrimSpace(repoName),
		PullNumber:    pullNumber,
		Author:        strings.TrimSpace(actorEmail),
	}
	provider := models.ProviderGitHub
	var installationID int64
	if tracked, err := c.repo.ListTrackedRepositories(ctx, wsID); err == nil {
		for _, tr := range tracked {
			if tr.ID == repoID {
				provider = tr.Provider
				if req.RepoNamespace == "" {
					req.RepoNamespace = tr.NamespacePath
				}
				break
			}
		}
	}
	if connReader, ok := c.repo.(interface {
		GetIntegrationConnection(ctx context.Context, wsID uuid.UUID, provider models.SCMProvider) (*models.IntegrationConnection, error)
	}); ok {
		if conn, err := connReader.GetIntegrationConnection(ctx, wsID, provider); err == nil && conn != nil && conn.IsConnected {
			installationID = conn.InstallationID
			if provider == models.ProviderGitHub && req.RepoNamespace != "" {
				tok := conn.AccessTokenEnc
				if conn.AuthType == "app" && conn.InstallationID > 0 && c.tokenRotator != nil {
					if minted, mErr := c.tokenRotator.GetInstallationToken(ctx, conn.InstallationID); mErr == nil {
						tok = minted
					}
				} else if dec, ok := c.repo.(interface {
					GetDecryptedIntegrationToken(ctx context.Context, wsID uuid.UUID, provider models.SCMProvider) (string, error)
				}); ok {
					if dTok, dErr := dec.GetDecryptedIntegrationToken(ctx, wsID, provider); dErr == nil && dTok != "" {
						tok = dTok
					}
				}
				if tok != "" {
					_ = c.enrichGitHubPRDetails(ctx, tok, req.RepoNamespace, &req)
				}
			}
		}
	}
	initialReview := &models.PullRequestReview{
		ID:             reviewID,
		WorkspaceID:    wsID,
		RepositoryID:   repoID,
		PullNumber:     pullNumber,
		Title:          req.Title,
		HeadSHA:        req.HeadSHA,
		BaseSHA:        req.BaseSHA,
		AuthorUsername: req.Author,
		State:          models.ReviewStateProcessing,
	}
	outboxTask := consumer.ReviewTaskPayload{
		ID:                reviewID,
		TaskID:            reviewID,
		EventID:           reviewID,
		WorkspaceID:       wsID,
		Provider:          provider,
		RepoNamespace:     req.RepoNamespace,
		RepositoryID:      repoID,
		PullRequestNumber: pullNumber,
		InstallationID:    installationID,
		HeadSHA:           req.HeadSHA,
		BaseSHA:           req.BaseSHA,
		Sender:            req.Author,
		Title:             req.Title,
		RawDiff:           req.RawDiff,
		Manual:            true,
		EnqueuedAt:        time.Now().UTC(),
	}
	taskPayload, err := json.Marshal(outboxTask)
	if err != nil {
		return uuid.Nil, err
	}
	outboxRec := &models.OutboxRecord{
		ID:          reviewID,
		WorkspaceID: wsID,
		EventType:   "review.triggered",
		Payload:     taskPayload,
		Status:      models.OutboxPending,
		CreatedAt:   time.Now().UTC(),
	}
	if err := c.repo.IngestWebhookEventTx(ctx, initialReview, outboxRec); err != nil {
		return uuid.Nil, err
	}
	if strings.EqualFold(os.Getenv("ENABLE_INPROCESS_REVIEW"), "true") && c.orchestrator != nil {
		task := review.ExecutionTask{
			ReviewID:       reviewID,
			WorkspaceID:    wsID,
			RepositoryID:   repoID,
			RepoNamespace:  req.RepoNamespace,
			PullNumber:     pullNumber,
			Title:          req.Title,
			HeadSHA:        req.HeadSHA,
			BaseSHA:        req.BaseSHA,
			Author:         req.Author,
			RawDiff:        req.RawDiff,
			InstallationID: installationID,
			Manual:         true,
			Provider:       provider,
		}
		go func() {
			bgCtx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
			defer cancel()
			_ = c.orchestrator.ProcessReview(bgCtx, task)
		}()
	}
	return reviewID, nil
}

func (c *ReviewController) handleGetReview(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	reviewID, err := uuid.Parse(idStr)
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid review id", nil)
		return
	}

	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || wsID == uuid.Nil {
		writeJSONError(w, r, http.StatusUnauthorized, "unauthorized: workspace context required", nil)
		return
	}

	if c.repo != nil {
		rev, err := c.repo.GetReview(r.Context(), wsID, reviewID)
		if err != nil {
			slog.Error("Failed to fetch review", "review_id", reviewID, "workspace_id", wsID, "error", err)
			writeJSONError(w, r, http.StatusInternalServerError, "failed to retrieve review", nil)
			return
		}
		if rev != nil {
			verdict := "PASSED"
			if rev.FindingsCount > 0 {
				verdict = "ACTION_REQUIRED"
			}
			findings, _ := c.repo.GetReviewFindings(r.Context(), rev.ID, wsID)
			criticalCount := 0
			highCount := 0
			mediumCount := 0
			lowCount := 0
			for _, f := range findings {
				switch f.Severity {
				case models.SeverityCritical:
					criticalCount++
				case models.SeverityHigh:
					highCount++
				case models.SeverityMedium:
					mediumCount++
				case models.SeverityLow:
					lowCount++
				}
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(dtos.ReviewSummaryResponse{
				ReviewID:      rev.ID,
				RepositoryID:  rev.RepositoryID,
				PullNumber:    rev.PullNumber,
				Title:         rev.Title,
				Status:        rev.State,
				Verdict:       verdict,
				FindingsCount: rev.FindingsCount,
				CriticalCount: criticalCount,
				HighCount:     highCount,
				MediumCount:   mediumCount,
				LowCount:      lowCount,
				CreatedAt:     rev.CreatedAt,
				CompletedAt:   rev.CompletedAt,
				Findings:      findings,
			})
			return
		}
	}

	writeJSONError(w, r, http.StatusNotFound, "review not found", nil)
}

func (c *ReviewController) handleStreamReview(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	reviewID, err := uuid.Parse(idStr)
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid review id", nil)
		return
	}

	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || wsID == uuid.Nil {
		writeJSONError(w, r, http.StatusUnauthorized, "unauthorized: workspace context required", nil)
		return
	}

	if c.repo != nil {
		rev, err := c.repo.GetReview(r.Context(), wsID, reviewID)
		if err != nil || rev == nil {
			writeJSONError(w, r, http.StatusNotFound, "review not found or unauthorized", nil)
			return
		}
	}

	if c.streamHub == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "streaming service unavailable", nil)
		return
	}

	c.streamHub.HandleSSE(w, r, reviewID)
}

func (c *ReviewController) handleListFindings(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	reviewID, err := uuid.Parse(idStr)
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid review id", nil)
		return
	}

	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || wsID == uuid.Nil {
		writeJSONError(w, r, http.StatusUnauthorized, "unauthorized: workspace context required", nil)
		return
	}

	if c.repo == nil {
		// An empty findings list is indistinguishable from "this review is
		// clean", so an unavailable source must not be rendered as a pass
		// (AUDIT_REMEDIATION.md F-10).
		writeJSONError(w, r, http.StatusServiceUnavailable, "review findings unavailable: no data source", nil)
		return
	}

	findings, err := c.repo.GetReviewFindings(r.Context(), reviewID, wsID)
	if err != nil {
		slog.Error("Failed to fetch review findings", "review_id", reviewID, "workspace_id", wsID, "error", err)
		writeJSONError(w, r, http.StatusInternalServerError, "failed to retrieve review findings", nil)
		return
	}

	pagination := ParsePagination(r, PaginationOptions{DefaultLimit: 100, MaxLimit: 500})
	total := len(findings)
	paged := findings
	if pagination.Offset >= total {
		paged = []models.CodeFinding{}
	} else {
		end := pagination.Offset + pagination.Limit
		if end > total {
			end = total
		}
		paged = findings[pagination.Offset:end]
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Total-Count", strconv.Itoa(total))
	w.Header().Set("X-Page", strconv.Itoa(pagination.Page))
	w.Header().Set("X-Limit", strconv.Itoa(pagination.Limit))
	_ = json.NewEncoder(w).Encode(paged)
}

func (c *ReviewController) handleDismissFinding(w http.ResponseWriter, r *http.Request) {
	findingID := chi.URLParam(r, "findingId")
	findingUUID, err := uuid.Parse(findingID)
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid finding id", nil)
		return
	}

	var req dtos.DismissFindingRequest
	_ = json.NewDecoder(r.Body).Decode(&req)

	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || wsID == uuid.Nil {
		writeJSONError(w, r, http.StatusUnauthorized, "unauthorized: workspace context required", nil)
		return
	}

	profile, ok := auth.AccountProfileFromContext(r.Context())
	if ok && profile != nil && profile.Role == models.RoleViewer {
		writeJSONError(w, r, http.StatusForbidden, "forbidden: viewers cannot dismiss findings", nil)
		return
	}

	if c.repo != nil {
		_ = c.repo.DismissFinding(r.Context(), wsID, findingUUID, req.Reason)
		actorID := ""
		actorEmail := ""
		if profile != nil {
			actorID = profile.ID.String()
			actorEmail = profile.Email
		}
		_ = c.repo.InsertAuditLog(r.Context(), wsID, actorID, actorEmail, r.RemoteAddr, "finding.dismiss", "code_finding", findingUUID.String(), []byte(fmt.Sprintf(`{"reason":%q}`, req.Reason)))

		if c.feedbackService != nil {
			go func() {
				defer func() {
					if r := recover(); r != nil {
						slog.Error("Dismissal feedback recorder panicked", "finding_id", findingUUID, "panic", r)
					}
				}()
				bgCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				finding, err := c.repo.GetFindingByID(bgCtx, wsID, findingUUID)
				if err == nil && finding != nil {
					_ = c.feedbackService.RecordDismissal(bgCtx, wsID, finding, req.Reason, actorEmail)
				}
			}()
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"finding_id": findingUUID,
		"status":     "DISMISSED",
		"reason":     req.Reason,
	})
}

func (c *ReviewController) handleGetAttestation(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	reviewID, err := uuid.Parse(idStr)
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid review id", nil)
		return
	}

	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || wsID == uuid.Nil {
		writeJSONError(w, r, http.StatusUnauthorized, "unauthorized: workspace context required", nil)
		return
	}

	var records []intoto.AttestationRecord
	if c.repo != nil {
		records, err = c.repo.GetReviewAttestations(r.Context(), wsID, reviewID)
		if err != nil {
			slog.Error("Failed to fetch review attestations", "review_id", reviewID, "workspace_id", wsID, "error", err)
			writeJSONError(w, r, http.StatusInternalServerError, "failed to retrieve review attestations", nil)
			return
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"review_id":    reviewID,
		"workspace_id": wsID,
		"attestations": records,
		"count":        len(records),
	})
}

func (c *ReviewController) handleVerifyAttestation(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || wsID == uuid.Nil {
		writeJSONError(w, r, http.StatusUnauthorized, "unauthorized: workspace context required", nil)
		return
	}

	var req struct {
		Envelope intoto.DSSEEnvelope `json:"envelope"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid dsse envelope json", nil)
		return
	}

	masterSecret := os.Getenv("SCANDRIX_ENCRYPTION_KEY")
	if masterSecret == "" {
		masterSecret = os.Getenv("KMS_MASTER_KEY")
	}
	privKey, pubKey, keyID := intoto.DeriveTenantKeypair(wsID, masterSecret)
	attestor := intoto.NewProvenanceAttestor(keyID, privKey, pubKey)

	stmt, err := attestor.VerifyEnvelope(&req.Envelope, pubKey)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnprocessableEntity)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"valid":  false,
			"error":  err.Error(),
			"key_id": keyID,
		})
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"valid":     true,
		"statement": stmt,
		"key_id":    keyID,
	})
}

func (c *ReviewController) enrichGitHubPRDetails(ctx context.Context, token, repoFullName string, req *dtos.TriggerReviewRequest) error {
	if c.httpClient == nil || token == "" || repoFullName == "" || req.PullNumber <= 0 {
		return fmt.Errorf("missing required GitHub PR parameters")
	}
	baseURL := strings.TrimRight(c.githubAPIBaseURL, "/")
	if baseURL == "" {
		baseURL = "https://api.github.com"
	}
	parts := strings.Split(strings.TrimSpace(repoFullName), "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" || parts[0] == "." || parts[0] == ".." || parts[1] == "." || parts[1] == ".." {
		return fmt.Errorf("invalid GitHub repository path")
	}
	metaURL := fmt.Sprintf("%s/repos/%s/%s/pulls/%d", baseURL, url.PathEscape(parts[0]), url.PathEscape(parts[1]), req.PullNumber)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, metaURL, nil)
	if err != nil {
		return fmt.Errorf("failed constructing GitHub metadata request: %w", err)
	}
	httpReq.Header.Set("Authorization", "Bearer "+token)
	httpReq.Header.Set("Accept", "application/vnd.github+json")
	httpReq.Header.Set("User-Agent", "ScanDrix-Platform")

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return fmt.Errorf("GitHub PR metadata request failed: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		return fmt.Errorf("GitHub PR metadata returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var pr struct {
		Title string `json:"title"`
		User  struct {
			Login string `json:"login"`
		} `json:"user"`
		Head struct {
			SHA string `json:"sha"`
		} `json:"head"`
		Base struct {
			SHA string `json:"sha"`
		} `json:"base"`
	}
	if json.NewDecoder(resp.Body).Decode(&pr) == nil {
		if req.Title == "" {
			req.Title = pr.Title
		}
		if req.Author == "" {
			req.Author = pr.User.Login
		}
		if req.HeadSHA == "" || req.HeadSHA == "HEAD" {
			req.HeadSHA = pr.Head.SHA
		}
		if req.BaseSHA == "" || req.BaseSHA == "main" {
			req.BaseSHA = pr.Base.SHA
		}
	}
	resp.Body.Close()

	diffReq, err := http.NewRequestWithContext(ctx, http.MethodGet, metaURL, nil)
	if err != nil {
		return fmt.Errorf("failed constructing GitHub diff request: %w", err)
	}
	diffReq.Header.Set("Authorization", "Bearer "+token)
	diffReq.Header.Set("Accept", "application/vnd.github.v3.diff")
	diffReq.Header.Set("User-Agent", "ScanDrix-Platform")

	diffResp, err := c.httpClient.Do(diffReq)
	if err != nil {
		return fmt.Errorf("GitHub PR diff request failed: %w", err)
	}
	defer diffResp.Body.Close()
	if diffResp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(diffResp.Body, 4096))
		return fmt.Errorf("GitHub PR diff returned HTTP %d: %s", diffResp.StatusCode, strings.TrimSpace(string(body)))
	}
	body, readErr := io.ReadAll(io.LimitReader(diffResp.Body, 2*1024*1024))
	if readErr != nil {
		return fmt.Errorf("failed reading GitHub PR diff response: %w", readErr)
	}
	req.RawDiff = string(body)
	return nil
}

func (c *ReviewController) enrichGitLabMRDetails(ctx context.Context, token, projectID string, req *dtos.TriggerReviewRequest) error {
	if c.httpClient == nil || token == "" || projectID == "" || req.PullNumber <= 0 {
		return fmt.Errorf("missing required GitLab MR parameters")
	}
	baseURL := strings.TrimRight(c.gitlabAPIBaseURL, "/")
	if baseURL == "" {
		baseURL = "https://gitlab.com/api/v4"
	}
	trimmedProjectID := strings.TrimSpace(projectID)
	if trimmedProjectID == "" || trimmedProjectID == "." || trimmedProjectID == ".." {
		return fmt.Errorf("invalid GitLab project identifier")
	}
	escapedProjectID := url.PathEscape(trimmedProjectID)
	metaURL := fmt.Sprintf("%s/projects/%s/merge_requests/%d", baseURL, escapedProjectID, req.PullNumber)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, metaURL, nil)
	if err != nil {
		return fmt.Errorf("failed constructing GitLab metadata request: %w", err)
	}
	httpReq.Header.Set("Authorization", "Bearer "+token)
	httpReq.Header.Set("PRIVATE-TOKEN", token)
	httpReq.Header.Set("User-Agent", "ScanDrix-Platform")

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return fmt.Errorf("GitLab MR metadata request failed: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		return fmt.Errorf("GitLab MR metadata returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var mr struct {
		Title    string `json:"title"`
		DiffRefs struct {
			HeadSHA string `json:"head_sha"`
			BaseSHA string `json:"base_sha"`
		} `json:"diff_refs"`
		Author struct {
			Username string `json:"username"`
		} `json:"author"`
	}
	if json.NewDecoder(resp.Body).Decode(&mr) == nil {
		if req.Title == "" {
			req.Title = mr.Title
		}
		if req.Author == "" {
			req.Author = mr.Author.Username
		}
		if req.HeadSHA == "" || req.HeadSHA == "HEAD" {
			req.HeadSHA = mr.DiffRefs.HeadSHA
		}
		if req.BaseSHA == "" || req.BaseSHA == "main" {
			req.BaseSHA = mr.DiffRefs.BaseSHA
		}
	}
	resp.Body.Close()

	changesURL := fmt.Sprintf("%s/projects/%s/merge_requests/%d/changes", baseURL, escapedProjectID, req.PullNumber)
	changesReq, err := http.NewRequestWithContext(ctx, http.MethodGet, changesURL, nil)
	if err != nil {
		return fmt.Errorf("failed constructing GitLab changes request: %w", err)
	}
	changesReq.Header.Set("Authorization", "Bearer "+token)
	changesReq.Header.Set("PRIVATE-TOKEN", token)
	changesReq.Header.Set("User-Agent", "ScanDrix-Platform")

	changesResp, err := c.httpClient.Do(changesReq)
	if err != nil {
		return fmt.Errorf("GitLab MR changes request failed: %w", err)
	}
	defer changesResp.Body.Close()
	if changesResp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(changesResp.Body, 4096))
		return fmt.Errorf("GitLab MR changes returned HTTP %d: %s", changesResp.StatusCode, strings.TrimSpace(string(body)))
	}

	var changesPayload struct {
		Changes []struct {
			OldPath string `json:"old_path"`
			NewPath string `json:"new_path"`
			Diff    string `json:"diff"`
		} `json:"changes"`
	}
	if err := json.NewDecoder(changesResp.Body).Decode(&changesPayload); err != nil {
		return fmt.Errorf("failed parsing GitLab MR changes: %w", err)
	}

	var diffBuf strings.Builder
	for _, ch := range changesPayload.Changes {
		if ch.Diff == "" {
			continue
		}
		diffBuf.WriteString(fmt.Sprintf("diff --git a/%s b/%s\n--- a/%s\n+++ b/%s\n%s\n", ch.OldPath, ch.NewPath, ch.OldPath, ch.NewPath, ch.Diff))
	}
	req.RawDiff = diffBuf.String()
	return nil
}
