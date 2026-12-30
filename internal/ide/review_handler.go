package ide

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/cache"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/queue/consumer"
	"github.com/scandrix/backend/pkg/models"
)

// ReviewHandler serves IDE review submission, SSE streaming, cancellation, and finding feedback.
type ReviewHandler struct {
	repo        *database.Repository
	cacheClient *cache.Client
	cfg         Config
}

// NewReviewHandler constructs the IDE review HTTP handler.
func NewReviewHandler(repo *database.Repository, cacheClient *cache.Client, cfg Config) *ReviewHandler {
	return &ReviewHandler{
		repo:        repo,
		cacheClient: cacheClient,
		cfg:         cfg,
	}
}

// MountRoutes attaches all IDE review and feedback endpoints under an authenticated router.
func (h *ReviewHandler) MountRoutes(r chi.Router) {
	r.Post("/reviews", h.HandleCreateReview)
	r.Get("/reviews/{reviewID}/stream", h.HandleStreamReview)
	r.Post("/reviews/{reviewID}/cancel", h.HandleCancelReview)
	r.Post("/findings/{findingID}/feedback", h.HandleFindingFeedback)
}

// HandleCreateReview enforces hourly IDE rate limits, persists ide_reviews + outbox_events atomically, and initializes Redis streaming.
func (h *ReviewHandler) HandleCreateReview(w http.ResponseWriter, r *http.Request) {
	if h.repo == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "database_unavailable", "Database repository unavailable")
		return
	}
	rdb := h.redisClient()
	if rdb == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "stream_unavailable", "Redis stream & rate limiter unavailable")
		return
	}

	wsID, userID, userEmail, role, ok := mustCallerIdentity(w, r)
	if !ok {
		return
	}
	if role == models.RoleViewer {
		writeJSONError(w, http.StatusForbidden, "forbidden", "Viewers cannot trigger IDE code reviews")
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, h.cfg.MaxBodyBytes)
	var req CreateReviewRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "Review payload exceeds maximum allowed size")
			return
		}
		writeJSONError(w, http.StatusBadRequest, "invalid_payload", "Invalid JSON review payload")
		return
	}

	if errMsg := validateReviewRequest(&req); errMsg != "" {
		writeJSONError(w, http.StatusBadRequest, "invalid_payload", errMsg)
		return
	}

	// Enforce dedicated per-user hourly IDE limit in Redis (isolated from PR quotas).
	rateKey := hourlyRateLimitKey(wsID.String(), userID.String(), time.Now().UTC())
	count, err := rdb.Incr(r.Context(), rateKey).Result()
	if err != nil {
		writeJSONError(w, http.StatusServiceUnavailable, "rate_limiter_unavailable", "Rate limiter unavailable")
		return
	}
	if count == 1 {
		_ = rdb.Expire(r.Context(), rateKey, 65*time.Minute).Err()
	}
	if count > h.cfg.HourlyReviewLimit {
		_ = rdb.Decr(r.Context(), rateKey).Err()
		w.Header().Set("Retry-After", "600")
		writeJSONError(w, http.StatusTooManyRequests, "rate_limit_exceeded", "Hourly IDE review limit reached. Please retry later.")
		return
	}

	reviewID := uuid.New()
	now := time.Now().UTC()
	ideBytes, err := json.Marshal(OutboxJobPayload{
		ReviewID:    reviewID.String(),
		WorkspaceID: wsID.String(),
		UserID:      userID.String(),
		UserEmail:   userEmail,
		Request:     req,
	})
	if err != nil {
		_ = rdb.Decr(r.Context(), rateKey).Err()
		writeJSONError(w, http.StatusInternalServerError, "encode_failed", "Failed encoding review job")
		return
	}
	jobPayloadBytes, err := json.Marshal(consumer.ReviewTaskPayload{
		ID:            reviewID,
		TaskID:        reviewID,
		EventID:       reviewID,
		WorkspaceID:   wsID,
		RepoNamespace: strings.TrimSpace(req.RepoRemote),
		HeadSHA:       strings.TrimSpace(req.HeadSHA),
		BaseSHA:       strings.TrimSpace(req.BaseSHA),
		Sender:        userEmail,
		Manual:        true,
		EnqueuedAt:    now,
		EventType:     OutboxEventIDEReviewRequested,
		IDEPayload:    ideBytes,
	})
	if err != nil {
		_ = rdb.Decr(r.Context(), rateKey).Err()
		writeJSONError(w, http.StatusInternalServerError, "encode_failed", "Failed encoding outbox review job")
		return
	}

	revRecord := database.IDEReviewRecord{
		ID:          reviewID,
		WorkspaceID: wsID,
		UserID:      userID,
		UserEmail:   userEmail,
		RepoRemote:  strings.TrimSpace(req.RepoRemote),
		Branch:      strings.TrimSpace(req.Branch),
		BaseRef:     strings.TrimSpace(req.BaseRef),
		BaseSHA:     strings.TrimSpace(req.BaseSHA),
		HeadSHA:     strings.TrimSpace(req.HeadSHA),
		Scope:       req.Scope,
		State:       "QUEUED",
		FilesCount:  len(req.Files),
		CreatedAt:   now,
	}
	outbox := &models.OutboxRecord{
		ID:          reviewID,
		WorkspaceID: wsID,
		EventType:   OutboxEventIDEReviewRequested,
		Payload:     jobPayloadBytes,
		Status:      models.OutboxPending,
		CreatedAt:   now,
	}

	if err := h.repo.CreateIDEReviewWithOutboxTx(r.Context(), revRecord, outbox); err != nil {
		_ = rdb.Decr(r.Context(), rateKey).Err()
		slog.Error("Failed persisting IDE review transaction", "review_id", reviewID, "workspace_id", wsID, "error", err)
		writeJSONError(w, http.StatusInternalServerError, "persist_failed", "Failed queuing IDE review")
		return
	}

	if _, pubErr := PublishStreamEvent(r.Context(), rdb, reviewID.String(), "progress", map[string]any{
		"stage":           "queued",
		"message":         fmt.Sprintf("Queued review for %d changed file(s)", len(req.Files)),
		"completed_files": 0,
		"total_files":     len(req.Files),
	}, h.cfg.StreamTTL); pubErr != nil {
		slog.Warn("Failed writing initial IDE SSE queued event", "review_id", reviewID, "error", pubErr)
	}

	writeJSON(w, http.StatusAccepted, map[string]any{
		"review_id":       reviewID.String(),
		"status":          "QUEUED",
		"hourly_used":     count,
		"hourly_limit":    h.cfg.HourlyReviewLimit,
		"stream_endpoint": fmt.Sprintf("/v1/ide/reviews/%s/stream", reviewID.String()),
	})
}

// HandleStreamReview streams live IDE review events over SSE with Last-Event-ID replay.
func (h *ReviewHandler) HandleStreamReview(w http.ResponseWriter, r *http.Request) {
	if h.repo == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "database_unavailable", "Database repository unavailable")
		return
	}
	reviewUUID, err := uuid.Parse(chi.URLParam(r, "reviewID"))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_review_id", "Invalid review ID")
		return
	}
	wsID, userID, _, _, ok := mustCallerIdentity(w, r)
	if !ok {
		return
	}

	rev, err := h.repo.GetIDEReview(r.Context(), wsID, reviewUUID)
	if err != nil {
		if errors.Is(err, database.ErrIDEReviewNotFound) {
			writeJSONError(w, http.StatusNotFound, "review_not_found", "Review not found")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "ownership_check_failed", "Failed verifying review ownership")
		return
	}
	if rev == nil || rev.UserID != userID {
		writeJSONError(w, http.StatusNotFound, "review_not_found", "Review not found")
		return
	}

	ServeRedisStreamSSEWithStateLookup(w, r, h.redisClient(), reviewUUID.String(), func() *TerminalStreamState {
		current, gErr := h.repo.GetIDEReview(r.Context(), wsID, reviewUUID)
		if gErr != nil || current == nil {
			return nil
		}
		switch current.State {
		case "COMPLETED", "PARTIAL", "FAILED", "CANCELLED":
			return &TerminalStreamState{
				ReviewID:      current.ID.String(),
				Status:        current.State,
				FindingsCount: current.FindingsCount,
				NitpicksCount: current.NitpicksCount,
				ErrorMessage:  current.ErrorMessage,
			}
		default:
			return nil
		}
	})
}

// HandleCancelReview marks an active review cancelled and notifies both the worker and SSE stream.
func (h *ReviewHandler) HandleCancelReview(w http.ResponseWriter, r *http.Request) {
	if h.repo == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "database_unavailable", "Database repository unavailable")
		return
	}
	reviewUUID, err := uuid.Parse(chi.URLParam(r, "reviewID"))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_review_id", "Invalid review ID")
		return
	}
	wsID, userID, _, _, ok := mustCallerIdentity(w, r)
	if !ok {
		return
	}

	owns, err := h.repo.VerifyIDEReviewOwnership(r.Context(), wsID, userID, reviewUUID)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "ownership_check_failed", "Failed verifying review ownership")
		return
	}
	if !owns {
		writeJSONError(w, http.StatusNotFound, "review_not_found", "Review not found")
		return
	}

	_, _ = h.repo.MarkIDEReviewCancelled(r.Context(), wsID, userID, reviewUUID)
	if rdb := h.redisClient(); rdb != nil {
		_ = MarkStreamCancelled(r.Context(), rdb, reviewUUID.String())
		_, _ = PublishStreamEvent(r.Context(), rdb, reviewUUID.String(), "error", map[string]any{
			"review_id": reviewUUID.String(),
			"status":    "CANCELLED",
			"message":   "Review cancelled by developer.",
		}, h.cfg.StreamTTL)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"review_id": reviewUUID.String(),
		"status":    "CANCELLED",
	})
}

type feedbackRequest struct {
	Reason  string `json:"reason"`
	Comment string `json:"comment"`
}

// HandleFindingFeedback records categorized false-positive / accuracy feedback for an IDE finding.
func (h *ReviewHandler) HandleFindingFeedback(w http.ResponseWriter, r *http.Request) {
	if h.repo == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "database_unavailable", "Database repository unavailable")
		return
	}
	findingUUID, err := uuid.Parse(chi.URLParam(r, "findingID"))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_finding_id", "Invalid finding ID")
		return
	}
	wsID, userID, userEmail, role, ok := mustCallerIdentity(w, r)
	if !ok {
		return
	}
	if role == models.RoleViewer {
		writeJSONError(w, http.StatusForbidden, "forbidden", "Viewers cannot submit finding feedback")
		return
	}

	var req feedbackRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_payload", "Invalid feedback payload")
		return
	}
	req.Reason = strings.TrimSpace(req.Reason)
	req.Comment = strings.TrimSpace(req.Comment)
	switch req.Reason {
	case "incorrect", "wrong_lines", "not_helpful", "other":
	default:
		writeJSONError(w, http.StatusBadRequest, "invalid_reason", "reason must be one of: incorrect, wrong_lines, not_helpful, other")
		return
	}
	req.Comment = truncateString(req.Comment, 2000)

	feedbackID, err := h.repo.RecordIDEFindingFeedback(r.Context(), wsID, userID, findingUUID, req.Reason, req.Comment)
	if err != nil {
		if errors.Is(err, database.ErrIDEFindingNotFound) {
			writeJSONError(w, http.StatusNotFound, "finding_not_found", "Finding not found")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "feedback_failed", "Failed recording finding feedback")
		return
	}

	_ = h.repo.InsertAuditLog(r.Context(), wsID, userID.String(), userEmail, r.RemoteAddr, "ide.finding.feedback", "ide_finding", findingUUID.String(), []byte(fmt.Sprintf(`{"reason":%q}`, req.Reason)))

	writeJSON(w, http.StatusCreated, map[string]any{
		"feedback_id": feedbackID.String(),
		"finding_id":  findingUUID.String(),
		"status":      "RECORDED",
	})
}

func (h *ReviewHandler) redisClient() *redis.Client {
	if h.cacheClient == nil {
		return nil
	}
	return h.cacheClient.Raw()
}

func validateReviewRequest(req *CreateReviewRequest) string {
	req.Scope = strings.TrimSpace(req.Scope)
	switch req.Scope {
	case "all", "committed", "uncommitted":
	default:
		return "scope must be one of: all, committed, uncommitted"
	}
	req.RepoRemote = truncateString(strings.TrimSpace(req.RepoRemote), 512)
	req.Branch = truncateString(strings.TrimSpace(req.Branch), 256)
	req.BaseRef = truncateString(strings.TrimSpace(req.BaseRef), 256)
	req.BaseSHA = truncateString(strings.TrimSpace(req.BaseSHA), 128)
	req.HeadSHA = truncateString(strings.TrimSpace(req.HeadSHA), 128)

	if len(req.CommitContext.RecentMessages) > 20 {
		req.CommitContext.RecentMessages = req.CommitContext.RecentMessages[:20]
	}
	for i := range req.CommitContext.RecentMessages {
		req.CommitContext.RecentMessages[i] = truncateString(req.CommitContext.RecentMessages[i], 512)
	}
	if len(req.CommitContext.TicketRefs) > 20 {
		req.CommitContext.TicketRefs = req.CommitContext.TicketRefs[:20]
	}
	for i := range req.CommitContext.TicketRefs {
		req.CommitContext.TicketRefs[i] = truncateString(req.CommitContext.TicketRefs[i], 64)
	}

	if len(req.Files) == 0 {
		return "at least one changed file is required"
	}
	if len(req.Files) > maxFilesPerIDEReview {
		return fmt.Sprintf("too many files in single IDE review (max %d)", maxFilesPerIDEReview)
	}
	if len(req.RuleFiles) > maxRuleFilesPerIDEReview {
		return fmt.Sprintf("too many rule files (max %d)", maxRuleFilesPerIDEReview)
	}
	for i := range req.RuleFiles {
		if !isSafeRelativeRepoPath(req.RuleFiles[i].Path) || !isAllowedRuleFilePath(req.RuleFiles[i].Path) {
			return "invalid rule file path in review payload"
		}
		if len(req.RuleFiles[i].Content) > 64*1024 {
			return "rule file content exceeds 64 KB limit"
		}
	}
	for _, f := range req.Files {
		if !isSafeRelativeRepoPath(f.Path) {
			return "invalid file path in review payload"
		}
	}
	return ""
}

var allowedRuleFilePaths = map[string]bool{
	".scandrix/rules.yaml":           true,
	".scandrix/rules.yml":            true,
	".scandrix/rules.json":           true,
	".drixy/rules.yaml":              true,
	".drixy/rules.yml":               true,
	".drixy/rules.json":              true,
	"agents.md":                      true,
	"claude.md":                      true,
	".cursorrules":                   true,
	".windsurfrules":                 true,
	".github/copilot-instructions.md": true,
}

func isAllowedRuleFilePath(p string) bool {
	norm := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(p), `\`, "/"))
	return allowedRuleFilePaths[norm]
}

func isSafeRelativeRepoPath(p string) bool {
	clean := strings.TrimSpace(p)
	if clean == "" || strings.HasPrefix(clean, "/") || strings.HasPrefix(clean, `\`) || strings.ContainsRune(clean, '\x00') {
		return false
	}
	// Block Windows drive-letter prefixes such as C:\... or C:file.ts.
	if len(clean) >= 2 && ((clean[0] >= 'A' && clean[0] <= 'Z') || (clean[0] >= 'a' && clean[0] <= 'z')) && clean[1] == ':' {
		return false
	}
	for _, seg := range strings.Split(strings.ReplaceAll(clean, `\`, "/"), "/") {
		if seg == ".." {
			return false
		}
	}
	return true
}

func truncateString(s string, maxLen int) string {
	if utf8.RuneCountInString(s) <= maxLen {
		return s
	}
	runes := []rune(s)
	return string(runes[:maxLen])
}

func mustCallerIdentity(w http.ResponseWriter, r *http.Request) (uuid.UUID, uuid.UUID, string, models.UserRole, bool) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || wsID == uuid.Nil {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized", "Workspace context required")
		return uuid.Nil, uuid.Nil, "", "", false
	}
	profile, ok := auth.AccountProfileFromContext(r.Context())
	if !ok || profile == nil || profile.ID == uuid.Nil {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized", "User context required")
		return uuid.Nil, uuid.Nil, "", "", false
	}
	return wsID, profile.ID, profile.Email, profile.Role, true
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeJSONError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]string{
			"code":    code,
			"message": message,
		},
	})
}
