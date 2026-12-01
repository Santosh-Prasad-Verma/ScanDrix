package controllers

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	scandrixMiddleware "github.com/scandrix/backend/internal/api/middleware"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/clireview"
	"github.com/scandrix/backend/internal/try"
)

// CliReviewController orchestrates CLI and public review endpoints matching NestJS CliReviewController.
type CliReviewController struct {
	engine           *clireview.Engine
	keyValidator     *clireview.KeyValidator
	trialLimiter     *clireview.TrialRateLimiter
	ingester         *clireview.SessionIngester
	sessionStore     *clireview.SessionStore
	dashboardStore   *clireview.DashboardStore
	publicService    *clireview.PublicPrService
	featuredRegistry *try.FeaturedRegistry
}

// WithDashboardStore attaches a persistent DashboardStore for recording completed CLI reviews.
func (c *CliReviewController) WithDashboardStore(ds *clireview.DashboardStore) *CliReviewController {
	c.dashboardStore = ds
	return c
}

// NewCliReviewController creates an initialized CLI review controller.
func NewCliReviewController(
	engine *clireview.Engine,
	keyValidator *clireview.KeyValidator,
	trialLimiter *clireview.TrialRateLimiter,
	ingester *clireview.SessionIngester,
	sessionStore *clireview.SessionStore,
) *CliReviewController {
	if trialLimiter == nil {
		trialLimiter = clireview.NewTrialRateLimiter(2, 1*time.Hour)
	}
	if sessionStore == nil {
		sessionStore = clireview.NewSessionStore()
	}
	if ingester == nil {
		classifier := clireview.NewSessionClassifier()
		ingester = clireview.NewSessionIngester(sessionStore, classifier)
	}
	publicSvc := clireview.NewPublicPrService(trialLimiter, engine)

	return &CliReviewController{
		engine:           engine,
		keyValidator:     keyValidator,
		trialLimiter:     trialLimiter,
		ingester:         ingester,
		sessionStore:     sessionStore,
		publicService:    publicSvc,
		featuredRegistry: try.NewFeaturedRegistry(),
	}
}

// Routes mounts all /cli endpoints.
func (c *CliReviewController) Routes() chi.Router {
	r := chi.NewRouter()

	// Review execution endpoints
	r.Post("/review", c.handleReview)
	r.Get("/review/jobs/{jobId}", c.handleGetJobStatus)

	// Anonymous trial review endpoints
	r.Get("/trial/status", c.handleTrialStatus)
	r.Post("/trial/review", c.handleTrialReview)

	// Public GitHub PR review endpoints
	r.Post("/public/review-pr", c.handlePublicReviewPr)
	r.Get("/public/review/jobs/{jobId}", c.handleGetPublicJobStatus)
	r.Get("/public/featured-reviews", c.handleListFeaturedReviews)
	r.Get("/public/featured-reviews/{slug}", c.handleGetFeaturedReviewBySlug)

	// Telemetry & session capture endpoints
	r.Post("/sessions/events", c.handleSessionEvent)
	r.Post("/memory/captures", c.handleMemoryCapture)

	return r
}

// ReviewRoutes mounts endpoints for /cli/review.
func (c *CliReviewController) ReviewRoutes() chi.Router {
	r := chi.NewRouter()
	r.Post("/", c.handleReview)
	r.Get("/jobs/{jobId}", c.handleGetJobStatus)
	return r
}

// TrialRoutes mounts endpoints for /cli/trial.
func (c *CliReviewController) TrialRoutes() chi.Router {
	r := chi.NewRouter()
	r.Get("/status", c.handleTrialStatus)
	r.Post("/review", c.handleTrialReview)
	return r
}

// PublicRoutes mounts endpoints for /cli/public.
func (c *CliReviewController) PublicRoutes() chi.Router {
	r := chi.NewRouter()
	r.Post("/review-pr", c.handlePublicReviewPr)
	r.Get("/review/jobs/{jobId}", c.handleGetPublicJobStatus)
	r.Get("/featured-reviews", c.handleListFeaturedReviews)
	r.Get("/featured-reviews/{slug}", c.handleGetFeaturedReviewBySlug)
	return r
}

// SessionsRoutes mounts endpoints for /cli/sessions.
func (c *CliReviewController) SessionsRoutes() chi.Router {
	r := chi.NewRouter()
	r.Post("/events", c.handleSessionEvent)
	return r
}

// MemoryRoutes mounts endpoints for /cli/memory.
func (c *CliReviewController) MemoryRoutes() chi.Router {
	r := chi.NewRouter()
	r.Post("/captures", c.handleMemoryCapture)
	return r
}

func (c *CliReviewController) authenticate(r *http.Request) *clireview.ValidateCliKeyResult {
	if c.keyValidator == nil {
		return nil
	}

	teamKey := r.Header.Get("X-Team-Key")
	if teamKey == "" {
		teamKey = r.Header.Get("x-team-key")
	}
	authHeader := r.Header.Get("Authorization")
	deviceID := r.Header.Get("X-Device-Id")
	deviceToken := r.Header.Get("X-Device-Token")

	res := c.keyValidator.ValidateCliKey(clireview.ValidateCliKeyInput{
		TeamKey:     teamKey,
		AuthHeader:  authHeader,
		DeviceID:    deviceID,
		DeviceToken: deviceToken,
		UserAgent:   r.UserAgent(),
	})

	if res.Valid {
		return &res
	}
	return nil
}

type cliCallerIdentity struct {
	orgID  string
	teamID string
	email  string
}

func (c *CliReviewController) resolveCaller(r *http.Request) *cliCallerIdentity {
	if wsID, err := auth.WorkspaceFromContext(r.Context()); err == nil && wsID != uuid.Nil {
		orgID := wsID.String()
		email := ""
		if acct, ok := auth.AccountProfileFromContext(r.Context()); ok && acct != nil {
			email = acct.Email
		}
		return &cliCallerIdentity{
			orgID:  orgID,
			teamID: "org:" + orgID,
			email:  email,
		}
	}

	authRes := c.authenticate(r)
	if authRes == nil || authRes.OrganizationID == nil {
		return nil
	}
	orgID := strings.TrimSpace(*authRes.OrganizationID)
	if orgID == "" {
		return nil
	}
	teamID := "org:" + orgID
	if authRes.TeamID != nil && strings.TrimSpace(*authRes.TeamID) != "" {
		teamID = strings.TrimSpace(*authRes.TeamID)
	}
	email := strings.TrimSpace(authRes.Email)
	if email == "" {
		email = strings.TrimSpace(authRes.UserEmail)
	}
	return &cliCallerIdentity{
		orgID:  orgID,
		teamID: teamID,
		email:  email,
	}
}

func (c *CliReviewController) handleReview(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	// 1. Authenticate caller (middleware context, team key, or CLI JWT)
	caller := c.resolveCaller(r)
	if caller == nil {
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"statusCode": http.StatusUnauthorized,
			"error":      "Unauthorized",
			"message":    "Invalid team key or authorization token",
		})
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, 5<<20)
	var req clireview.CliReviewInput
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "Invalid request body"})
		return
	}

	if c.engine == nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "Review engine not initialized"})
		return
	}

	// Check fast mode: enforce org scoping and team concurrency limiter identical to async mode.
	isFast := req.Config != nil && req.Config.Fast
	if isFast {
		res, err := c.engine.ExecuteScopedFastReview(r.Context(), caller.orgID, caller.teamID, req)
		if err != nil {
			if errors.Is(err, clireview.ErrRateLimited) {
				w.WriteHeader(http.StatusTooManyRequests)
				_ = json.NewEncoder(w).Encode(map[string]string{
					"error":   "rate_limited",
					"message": "Team maximum concurrent reviews reached",
				})
				return
			}
			slog.Error("CLI fast review failed", "organization_id", caller.orgID, "error", err)
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "Fast review execution failed"})
			return
		}
		if c.dashboardStore != nil {
			_ = c.dashboardStore.RecordReviewContext(r.Context(), clireview.CliReviewSummary{
				ID:             uuid.NewString(),
				OrganizationID: caller.orgID,
				CorrelationID:  uuid.NewString(),
				Summary:        res.Summary,
				IssuesCount:    len(res.Issues),
				FilesAnalyzed:  res.FilesAnalyzed,
				Duration:       res.Duration,
				Status:         "COMPLETED",
				CreatedAt:      time.Now().UTC(),
				UserEmail:      caller.email,
			})
		}
		_ = json.NewEncoder(w).Encode(res)
		return
	}

	// Otherwise enqueue asynchronously
	enqueueRes, err := c.engine.EnqueueReview(r.Context(), clireview.EnqueueCliReviewInput{
		OrganizationID: caller.orgID,
		TeamID:         caller.teamID,
		Input:          req,
		IsTrialMode:    false,
		UserEmail:      caller.email,
	})
	if err != nil {
		if strings.Contains(err.Error(), "rate_limited") {
			w.WriteHeader(http.StatusTooManyRequests)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"error":   "rate_limited",
				"message": "Team maximum concurrent reviews reached",
			})
			return
		}
		slog.Error("CLI review enqueue failed", "organization_id", caller.orgID, "error", err)
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "Failed to enqueue review"})
		return
	}

	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"jobId":         enqueueRes.JobID.String(),
		"correlationId": enqueueRes.CorrelationID,
		"status":        "PENDING",
		"statusUrl":     "/cli/review/jobs/" + enqueueRes.JobID.String(),
	})
}

// handleGetJobStatus serves the authenticated /cli/review/jobs/{jobId} mount.
//
// The job is scoped to the caller's own organization. JobRecord.Input carries
// OrganizationID, so the owner is known at lookup time rather than being
// unverifiable: before this, any authenticated tenant could read another
// tenant's job -- file paths, line numbers and security findings -- if they
// learned the job id (AUDIT_REMEDIATION.md F-15d).
func (c *CliReviewController) handleGetJobStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	caller := c.resolveCaller(r)
	if caller == nil {
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "Authentication required"})
		return
	}

	jobIDStr := chi.URLParam(r, "jobId")
	jobID, err := uuid.Parse(jobIDStr)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "Invalid job UUID"})
		return
	}

	if c.engine == nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "Review engine not initialized"})
		return
	}

	rec, found := c.engine.GetJobRecord(jobID)
	if !found {
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "Job not found"})
		return
	}

	// Tenant boundary. A trial job has no owning organization, so it is not
	// readable here either -- it is served by the public handler below, which
	// has its own trial-only gate.
	jobOrg := strings.TrimSpace(rec.Input.OrganizationID)
	callerOrg := caller.orgID
	if jobOrg == "" || callerOrg == "" || !strings.EqualFold(jobOrg, callerOrg) {
		// 404, not 403: confirming that a job exists in another tenant is itself
		// a disclosure.
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "Job not found"})
		return
	}

	status, ok := c.engine.GetJobStatus(jobID)
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "Job not found"})
		return
	}
	_ = json.NewEncoder(w).Encode(status)
}

// handleGetPublicJobStatus serves /cli/public/review/jobs/{jobId} for the public
// pull-request trial flow, which is unauthenticated by design.
//
// It returns a job only when that job was created in trial mode. Without this
// gate, making the public mount readable again would re-open exactly the
// cross-tenant disclosure F-15d describes: the route shares the job table with
// authenticated tenant reviews, so an unauthenticated caller who learned any job
// uuid could read it.
func (c *CliReviewController) handleGetPublicJobStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	jobIDStr := chi.URLParam(r, "jobId")
	jobID, err := uuid.Parse(jobIDStr)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "Invalid job UUID"})
		return
	}

	if c.engine == nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "Review engine not initialized"})
		return
	}

	rec, found := c.engine.GetJobRecord(jobID)
	if !found || !rec.Input.IsTrialMode {
		// 404 for both "no such job" and "not a trial job", so this cannot be
		// used to probe for tenant job ids.
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "Job not found"})
		return
	}

	status, ok := c.engine.GetJobStatus(jobID)
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "Job not found"})
		return
	}

	_ = json.NewEncoder(w).Encode(status)
}

func (c *CliReviewController) handleTrialStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	clientIP := scandrixMiddleware.ExtractClientIP(r)
	if clientIP == "" {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "client address could not be determined for rate limiting"})
		return
	}

	limitRes := c.trialLimiter.InspectRateLimit(clientIP)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"allowed":   limitRes.Allowed,
		"remaining": limitRes.Remaining,
		"limit":     limitRes.Limit,
		"resetAt":   limitRes.ResetAt,
	})
}

func (c *CliReviewController) handleTrialReview(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	r.Body = http.MaxBytesReader(w, r.Body, 2<<20)
	var body struct {
		clireview.CliReviewInput
		Fingerprint string `json:"fingerprint"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "Invalid request body"})
		return
	}

	clientIP := scandrixMiddleware.ExtractClientIP(r)
	if clientIP == "" {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "client address could not be determined for rate limiting"})
		return
	}

	limitRes := c.trialLimiter.CheckRateLimit(clientIP)
	rateLimitMeta := &clireview.RateLimitMetadata{
		Remaining: limitRes.Remaining,
		Limit:     limitRes.Limit,
		ResetAt:   &limitRes.ResetAt,
	}

	if !limitRes.Allowed {
		w.WriteHeader(http.StatusTooManyRequests)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"statusCode": http.StatusTooManyRequests,
			"error":      "Rate limit exceeded",
			"message":    "Trial limit reached. Sign up at https://scandrix.dev for unlimited reviews.",
			"rateLimit":  rateLimitMeta,
		})
		return
	}

	if c.engine == nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "Review engine not initialized"})
		return
	}

	res, err := c.engine.ExecuteReview(r.Context(), body.CliReviewInput)
	if err != nil {
		slog.Error("CLI trial review failed", "error", err)
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "Trial review execution failed"})
		return
	}

	_ = json.NewEncoder(w).Encode(clireview.TrialCliReviewResponse{
		CliReviewResponse: *res,
		RateLimit:         rateLimitMeta,
	})
}

func (c *CliReviewController) handlePublicReviewPr(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	var body struct {
		PRURL       string `json:"prUrl"`
		Fingerprint string `json:"fingerprint"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "Invalid request body"})
		return
	}

	if body.PRURL == "" {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "prUrl is required"})
		return
	}
	// Rate-limit identity (AUDIT_REMEDIATION.md F-48).
	//
	// This used to fall back to "anon-" + a fresh uuid when no fingerprint was
	// supplied, so the 2-per-hour trial quota was bypassed by simply omitting the
	// field: every request landed in its own bucket. A client-supplied
	// fingerprint is no better as a limit key, since an attacker can send any
	// value they like.
	//
	// The limiter is therefore keyed on the trusted client address as resolved by
	// the proxy-aware extractor, which a client cannot forge by choosing a header.
	// The client fingerprint is retained for analytics only.
	//
	// If no client address can be determined, the request is refused rather than
	// given a synthetic identity: granting an unkeyed bucket is the bug being
	// fixed. Users behind one NAT share a bucket, which is a deliberate and
	// conservative trade-off for a trial quota.
	clientIP := scandrixMiddleware.ExtractClientIP(r)
	if clientIP == "" {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"error": "client address could not be determined for rate limiting",
		})
		return
	}
	if body.Fingerprint == "" {
		body.Fingerprint = r.Header.Get("X-Fingerprint")
	}

	result := c.publicService.Execute(r.Context(), body.PRURL, clientIP)
	if !result.OK {
		w.WriteHeader(result.StatusCode)
		_ = json.NewEncoder(w).Encode(result)
		return
	}

	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(result.Response)
}

func (c *CliReviewController) handleListFeaturedReviews(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	reviews := c.featuredRegistry.ListSummaries()
	_ = json.NewEncoder(w).Encode(reviews)
}

func (c *CliReviewController) handleGetFeaturedReviewBySlug(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	slug := chi.URLParam(r, "slug")

	detail, found := c.featuredRegistry.GetDetail(slug)
	if !found {
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "Featured review not found"})
		return
	}

	_ = json.NewEncoder(w).Encode(detail)
}

func (c *CliReviewController) handleSessionEvent(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	caller := c.resolveCaller(r)
	if caller == nil {
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "Authentication required"})
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, 2<<20)
	var event clireview.SessionEvent
	if err := json.NewDecoder(r.Body).Decode(&event); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "Invalid session event body"})
		return
	}

	if event.SessionID == "" {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "sessionId is required"})
		return
	}

	if c.sessionStore != nil {
		if existing, exists := c.sessionStore.GetCapture(event.SessionID); exists && existing != nil &&
			existing.OrganizationID != "" && !strings.EqualFold(existing.OrganizationID, caller.orgID) {
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "forbidden: session belongs to another organization"})
			return
		}
	}

	// Override any client-supplied tenant metadata with the authenticated caller's scope.
	event.OrganizationID = caller.orgID
	event.TeamID = caller.teamID

	if c.ingester == nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "Session ingester unavailable"})
		return
	}

	capture, err := c.ingester.IngestEvent(r.Context(), event)
	if err != nil {
		slog.Error("Failed ingesting CLI session event", "organization_id", caller.orgID, "error", err)
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "Failed to ingest session event"})
		return
	}

	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"success": true,
		"capture": capture,
	})
}

func (c *CliReviewController) handleMemoryCapture(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	caller := c.resolveCaller(r)
	if caller == nil {
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "Authentication required"})
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, 2<<20)
	var capture clireview.CliSessionCapture
	if err := json.NewDecoder(r.Body).Decode(&capture); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "Invalid memory capture payload"})
		return
	}

	if c.sessionStore == nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "Session store unavailable"})
		return
	}

	if capture.CaptureID == "" {
		capture.CaptureID = uuid.New().String()
	} else if existing, exists := c.sessionStore.GetCapture(capture.CaptureID); exists && existing != nil &&
		existing.OrganizationID != "" && !strings.EqualFold(existing.OrganizationID, caller.orgID) {
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "forbidden: capture belongs to another organization"})
		return
	}

	// Override any client-supplied tenant metadata with the authenticated caller's scope.
	capture.OrganizationID = caller.orgID
	capture.TeamID = caller.teamID

	if err := c.sessionStore.SaveCaptureContext(r.Context(), &capture); err != nil {
		slog.Error("Failed saving CLI memory capture", "organization_id", caller.orgID, "error", err)
		status := http.StatusInternalServerError
		if errors.Is(err, clireview.ErrPostgresStoreUnavailable) {
			status = http.StatusServiceUnavailable
		}
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "Failed to persist memory capture"})
		return
	}

	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"success":   true,
		"captureId": capture.CaptureID,
	})
}
