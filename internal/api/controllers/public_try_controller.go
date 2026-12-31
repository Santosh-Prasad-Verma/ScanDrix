// Copyright (c) ScanDrix Authors. All rights reserved.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package controllers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/mail"
	"os"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	scandrixMiddleware "github.com/scandrix/backend/internal/api/middleware"
	"github.com/scandrix/backend/internal/cache"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/rules"
	"github.com/scandrix/backend/internal/try"
)

// PublicConsentRecorder persists public Privacy Policy / Terms consent proofs.
type PublicConsentRecorder interface {
	RecordPublicConsent(ctx context.Context, rec database.PublicConsentRecord) (uuid.UUID, error)
}

// PublicTryController serves unauthenticated landing-page Try-PR demo and consent endpoints (/public/*).
type PublicTryController struct {
	publicService      *try.PublicReviewService
	featuredRegistry   *try.FeaturedRegistry
	consentStore       PublicConsentRecorder
	consentLimiter     *try.RateLimiter
	turnstileSecretKey string
}

// WithConsentStore attaches persistent DB consent storage to the public controller.
func (c *PublicTryController) WithConsentStore(store PublicConsentRecorder) *PublicTryController {
	if c != nil {
		c.consentStore = store
	}
	return c
}

// WithTurnstileSecretKey configures Cloudflare Turnstile enforcement for direct public callers.
func (c *PublicTryController) WithTurnstileSecretKey(secret string) *PublicTryController {
	if c != nil {
		c.turnstileSecretKey = strings.TrimSpace(secret)
	}
	return c
}

// SetCacheClient attaches a shared Redis client for distributed Try-PR and consent rate limiting.
func (c *PublicTryController) SetCacheClient(client *cache.Client) {
	if c == nil || client == nil {
		return
	}
	rdb := client.Raw()
	if c.publicService != nil {
		c.publicService.SetCacheClient(rdb)
	}
	if c.consentLimiter != nil {
		c.consentLimiter.SetCacheClient(rdb)
	}
}

func defaultTryTurnstileSecret() string {
	for _, k := range []string{"CLOUDFLARE_TURNSTILE_SECRET_KEY", "TURNSTILE_SECRET_KEY"} {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" && v != "[SENSITIVE]" {
			return v
		}
	}
	return ""
}

// NewPublicTryControllerWithService wraps an externally managed PublicReviewService so callers
// such as HTTP servers can call Stop() cleanly on shutdown.
func NewPublicTryControllerWithService(publicSvc *try.PublicReviewService, featured *try.FeaturedRegistry) *PublicTryController {
	if publicSvc == nil {
		return NewPublicTryController(nil)
	}
	if featured == nil {
		featured = try.NewFeaturedRegistry()
	}
	return &PublicTryController{
		publicService:      publicSvc,
		featuredRegistry:   featured,
		consentLimiter:     try.NewRateLimiter(20, 1*time.Minute),
		turnstileSecretKey: defaultTryTurnstileSecret(),
	}
}

// NewPublicTryController initializes the public PR demo controller.
func NewPublicTryController(evaluator *rules.Evaluator) *PublicTryController {
	if evaluator == nil {
		evaluator, _ = rules.NewEvaluator(rules.DefaultCatalog())
	}
	rateLimiter := try.NewRateLimiter(2, 1*time.Hour)
	featured := try.NewFeaturedRegistry()
	publicSvc := try.NewPublicReviewService(rateLimiter, featured, evaluator)
	return &PublicTryController{
		publicService:      publicSvc,
		featuredRegistry:   featured,
		consentLimiter:     try.NewRateLimiter(20, 1*time.Minute),
		turnstileSecretKey: defaultTryTurnstileSecret(),
	}
}

// Stop releases background reaper goroutines held by the public review service.
func (c *PublicTryController) Stop() {
	if c != nil && c.publicService != nil {
		c.publicService.Stop()
	}
}

// Routes mounts the public web Try-PR and consent endpoints under /public.
func (c *PublicTryController) Routes() chi.Router {
	r := chi.NewRouter()
	r.Post("/review-pr", c.handlePublicReviewPR)
	r.Get("/review/jobs/{jobId}", c.handleGetPublicJobStatus)
	r.Get("/featured-reviews", c.handleListFeaturedReviews)
	r.Get("/featured-reviews/{slug}", c.handleGetFeaturedReviewBySlug)
	r.Post("/consent", c.handleRecordPublicConsent)
	return r
}

func (c *PublicTryController) handlePublicReviewPR(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if c.publicService == nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "Public review service not initialized"})
		return
	}

	var body struct {
		PRURL          string `json:"prUrl"`
		Fingerprint    string `json:"fingerprint"`
		TurnstileToken string `json:"turnstileToken"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "Invalid request body"})
		return
	}
	if strings.TrimSpace(body.PRURL) == "" {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "prUrl is required"})
		return
	}

	clientIP := scandrixMiddleware.ExtractClientIP(r)
	if clientIP == "" {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "client address could not be determined for rate limiting"})
		return
	}

	// Enforce Turnstile verification for direct callers. Fail closed (503) in production
	// when unconfigured. Calls originating from the Next.js website BFF (/api/try-pr)
	// verify Turnstile at the edge and authenticate via signed X-ScanDrix-Client-IP* HMAC headers.
	if !scandrixMiddleware.HasValidBFFSignature(r) {
		if c.turnstileSecretKey == "" {
			if isProductionEnv() {
				w.WriteHeader(http.StatusServiceUnavailable)
				_ = json.NewEncoder(w).Encode(map[string]string{
					"code":    "bot_verification_unavailable",
					"message": "Bot verification service is unavailable.",
				})
				return
			}
		} else {
			if strings.TrimSpace(body.TurnstileToken) == "" {
				w.WriteHeader(http.StatusForbidden)
				_ = json.NewEncoder(w).Encode(map[string]string{
					"code":    "bot_verification_required",
					"message": "Bot verification challenge is required.",
				})
				return
			}
			if err := verifyTurnstileToken(r.Context(), c.turnstileSecretKey, body.TurnstileToken, clientIP); err != nil {
				w.WriteHeader(http.StatusForbidden)
				_ = json.NewEncoder(w).Encode(map[string]string{
					"code":    "bot_verification_failed",
					"message": "Bot verification challenge failed.",
				})
				return
			}
		}
	}

	res, err := c.publicService.EnqueueReview(r.Context(), try.EnqueueRequest{
		PRURL:       strings.TrimSpace(body.PRURL),
		Fingerprint: clientIP,
	})
	if err != nil {
		errStr := err.Error()
		code := "upstream_error"
		status := http.StatusBadRequest
		switch {
		case strings.HasPrefix(errStr, "rate_limiter_unavailable"):
			code = "service_unavailable"
			status = http.StatusServiceUnavailable
			w.Header().Set("Retry-After", "5")
		case strings.HasPrefix(errStr, "rate_limited"):
			code = "rate_limited"
			status = http.StatusTooManyRequests
		case strings.HasPrefix(errStr, "too_large"):
			code = "too_large"
		case strings.HasPrefix(errStr, "requires_auth"):
			code = "requires_auth"
		case strings.HasPrefix(errStr, "invalid_url"):
			code = "invalid_url"
		}
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"code":    code,
			"message": errStr,
		})
		return
	}

	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(res)
}

func (c *PublicTryController) handleGetPublicJobStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if c.publicService == nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "Public review service not initialized"})
		return
	}

	jobID, err := uuid.Parse(chi.URLParam(r, "jobId"))
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "Invalid job UUID"})
		return
	}

	omitPayload := r.URL.Query().Get("omit") == "payload"
	job, found := c.publicService.GetJob(jobID, omitPayload)
	if !found || job == nil {
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "Job not found"})
		return
	}

	_ = json.NewEncoder(w).Encode(job)
}

func (c *PublicTryController) handleListFeaturedReviews(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(c.featuredRegistry.ListSummaries())
}

func (c *PublicTryController) handleGetFeaturedReviewBySlug(w http.ResponseWriter, r *http.Request) {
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

func (c *PublicTryController) handleRecordPublicConsent(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if c.consentStore == nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "consent storage unavailable"})
		return
	}

	clientIP := scandrixMiddleware.ExtractClientIP(r)
	if c.consentLimiter != nil && clientIP != "" {
		limRes := c.consentLimiter.CheckAndRecordWithContext(r.Context(), "consent:"+clientIP)
		if limRes.Unavailable {
			w.Header().Set("Retry-After", "5")
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "rate limiter unavailable, please retry shortly"})
			return
		}
		if !limRes.Allowed {
			w.WriteHeader(http.StatusTooManyRequests)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "too many consent submissions, please retry shortly"})
			return
		}
	}

	var body struct {
		Source               string `json:"source"`
		InquiryID            string `json:"inquiryId"`
		Email                string `json:"email"`
		ConsentPrivacyTerms  bool   `json:"consentPrivacyTerms"`
		MarketingOptIn       bool   `json:"marketingOptIn"`
		ConsentNoticeVersion string `json:"consentNoticeVersion"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16*1024)
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid consent payload"})
		return
	}

	source := strings.TrimSpace(body.Source)
	if source == "" || len(source) > 64 {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "source is required (max 64 characters)"})
		return
	}
	if !body.ConsentPrivacyTerms {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "consentPrivacyTerms must be true"})
		return
	}

	email := strings.TrimSpace(body.Email)
	if email != "" {
		addr, err := mail.ParseAddress(email)
		if err != nil || addr.Address == "" {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid email address"})
			return
		}
		email = addr.Address
	}

	inquiryID := strings.TrimSpace(body.InquiryID)
	if email == "" && inquiryID == "" {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "email or inquiryId is required"})
		return
	}
	if len(inquiryID) > 64 {
		inquiryID = inquiryID[:64]
	}

	noticeVersion := strings.TrimSpace(body.ConsentNoticeVersion)
	if noticeVersion == "" {
		noticeVersion = "2026-12"
	}
	if len(noticeVersion) > 32 {
		noticeVersion = noticeVersion[:32]
	}

	consentedAt := time.Now().UTC()
	id, err := c.consentStore.RecordPublicConsent(r.Context(), database.PublicConsentRecord{
		Source:               source,
		InquiryID:            inquiryID,
		EmailSHA256:          database.HashConsentIdentifier(email),
		ConsentPrivacyTerms:  true,
		MarketingOptIn:       body.MarketingOptIn,
		ConsentNoticeVersion: noticeVersion,
		IPSHA256:             database.HashConsentIdentifier(clientIP),
		UserAgentSHA256:      database.HashConsentIdentifier(r.UserAgent()),
		ConsentedAt:          consentedAt,
	})
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "failed recording consent"})
		return
	}

	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"recorded":             true,
		"consentId":            id.String(),
		"consentNoticeVersion": noticeVersion,
		"consentedAt":          consentedAt.Format(time.RFC3339),
	})
}
