package controllers

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/analytics/suite"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/enterprise/rbac"
)

// AnalyticsSuiteController exposes the CodeRabbit-parity PR review, Pre-merge checks,
// Review details, IDE/CLI, and domain analytics endpoints under /v1/analytics/*.
type AnalyticsSuiteController struct {
	svc *suite.Service
}

// NewAnalyticsSuiteController wires the PostgreSQL-backed analytics suite service.
func NewAnalyticsSuiteController(repo *database.Repository) *AnalyticsSuiteController {
	var client *database.Client
	if repo != nil {
		client = repo.Client()
	}
	return &AnalyticsSuiteController{
		svc: suite.NewService(client),
	}
}

// MountOn registers all /analytics/* suite endpoints without shadowing sibling /analytics/dora or /analytics/warehouse paths.
func (c *AnalyticsSuiteController) MountOn(r chi.Router, pe *rbac.PolicyEngine) {
	guard := func(fn http.HandlerFunc) http.Handler {
		if pe == nil {
			return fn
		}
		return rbac.RequirePolicy(pe, rbac.ActionRead, rbac.ResourceReviews)(fn)
	}

	r.Method(http.MethodGet, "/analytics/filters", guard(c.handleFilters))
	r.Method(http.MethodGet, "/analytics/pr-reviews/summary", guard(c.handlePRSummary))
	r.Method(http.MethodGet, "/analytics/pr-reviews/quality", guard(c.handlePRQuality))
	r.Method(http.MethodGet, "/analytics/pr-reviews/time", guard(c.handlePRTime))
	r.Method(http.MethodGet, "/analytics/pr-reviews/knowledge-base", guard(c.handlePRKnowledgeBase))
	r.Method(http.MethodGet, "/analytics/pr-reviews/trends", guard(c.handlePRTrends))
	r.Method(http.MethodGet, "/analytics/pr-reviews/pre-merge-checks", guard(c.handlePreMergeChecks))
	r.Method(http.MethodGet, "/analytics/pr-reviews/review-details", guard(c.handleReviewDetails))
	r.Method(http.MethodGet, "/analytics/pr-reviews/export", guard(c.handlePRExport))
	r.Method(http.MethodGet, "/analytics/ide-cli", guard(c.handleIDECLI))
	r.Method(http.MethodGet, "/analytics/domains/{domain}", guard(c.handleDomain))
}

// Routes returns an isolated chi router (useful for unit tests).
func (c *AnalyticsSuiteController) Routes(pe *rbac.PolicyEngine) chi.Router {
	r := chi.NewRouter()
	c.MountOn(r, pe)
	return r
}

func parseSuiteFilter(w http.ResponseWriter, r *http.Request) (suite.QueryFilter, bool) {
	end := time.Now().UTC()
	start := end.AddDate(0, 0, -30)
	q := r.URL.Query()

	for key, target := range map[string]*time.Time{"start": &start, "startDate": &start, "end": &end, "endDate": &end} {
		raw := strings.TrimSpace(q.Get(key))
		if raw == "" {
			continue
		}
		if parsed, err := time.Parse(time.RFC3339, raw); err == nil {
			*target = parsed.UTC()
		} else if parsed, err := time.Parse("2006-01-02", raw); err == nil {
			if key == "end" || key == "endDate" {
				*target = parsed.UTC().Add(24 * time.Hour)
			} else {
				*target = parsed.UTC()
			}
		} else {
			writeCockpitError(w, http.StatusBadRequest, "start and end must be RFC3339 or YYYY-MM-DD dates")
			return suite.QueryFilter{}, false
		}
	}

	if !start.Before(end) || end.Sub(start) > 366*24*time.Hour {
		writeCockpitError(w, http.StatusBadRequest, "reporting window must be positive and at most 366 days")
		return suite.QueryFilter{}, false
	}

	filter := suite.QueryFilter{
		Start:    start,
		End:      end,
		Author:   strings.TrimSpace(q.Get("author")),
		Severity: strings.ToUpper(strings.TrimSpace(q.Get("severity"))),
		Status:   strings.TrimSpace(q.Get("status")),
		Mode:     strings.TrimSpace(q.Get("mode")),
		Search:   strings.TrimSpace(q.Get("q")),
		Page:     1,
		Limit:    25,
	}

	if rawRepo := strings.TrimSpace(q.Get("repositoryId")); rawRepo != "" && rawRepo != "all" {
		id, err := uuid.Parse(rawRepo)
		if err != nil || id == uuid.Nil {
			writeCockpitError(w, http.StatusBadRequest, "invalid repositoryId")
			return suite.QueryFilter{}, false
		}
		filter.RepositoryID = &id
	}
	if len(filter.Search) > 200 || len(filter.Author) > 120 {
		writeCockpitError(w, http.StatusBadRequest, "filter parameter too long")
		return suite.QueryFilter{}, false
	}
	for key, target := range map[string]*int{"page": &filter.Page, "limit": &filter.Limit} {
		if raw := strings.TrimSpace(q.Get(key)); raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil || n < 1 || (key == "limit" && n > 100) {
				writeCockpitError(w, http.StatusBadRequest, "invalid pagination parameters")
				return suite.QueryFilter{}, false
			}
			*target = n
		}
	}
	return filter, true
}

func (c *AnalyticsSuiteController) requireService(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	wsID, _, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return uuid.Nil, false
	}
	if c == nil || c.svc == nil {
		writeCockpitError(w, http.StatusServiceUnavailable, "analytics service unavailable")
		return uuid.Nil, false
	}
	return wsID, true
}

func writeSuiteJSON(w http.ResponseWriter, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(payload)
}

func (c *AnalyticsSuiteController) handleFilters(w http.ResponseWriter, r *http.Request) {
	wsID, ok := c.requireService(w, r)
	if !ok {
		return
	}
	res, err := c.svc.GetFilters(r.Context(), wsID)
	if err != nil {
		writeCockpitError(w, http.StatusInternalServerError, "failed to load analytics filters")
		return
	}
	writeSuiteJSON(w, res)
}

func (c *AnalyticsSuiteController) handlePRSummary(w http.ResponseWriter, r *http.Request) {
	wsID, ok := c.requireService(w, r)
	if !ok {
		return
	}
	filter, ok := parseSuiteFilter(w, r)
	if !ok {
		return
	}
	res, err := c.svc.GetPRReviewsSummary(r.Context(), wsID, filter)
	if err != nil {
		writeCockpitError(w, http.StatusInternalServerError, "failed to load PR review summary")
		return
	}
	writeSuiteJSON(w, res)
}

func (c *AnalyticsSuiteController) handlePRQuality(w http.ResponseWriter, r *http.Request) {
	wsID, ok := c.requireService(w, r)
	if !ok {
		return
	}
	filter, ok := parseSuiteFilter(w, r)
	if !ok {
		return
	}
	res, err := c.svc.GetPRQualityMetrics(r.Context(), wsID, filter)
	if err != nil {
		writeCockpitError(w, http.StatusInternalServerError, "failed to load quality metrics")
		return
	}
	writeSuiteJSON(w, res)
}

func (c *AnalyticsSuiteController) handlePRTime(w http.ResponseWriter, r *http.Request) {
	wsID, ok := c.requireService(w, r)
	if !ok {
		return
	}
	filter, ok := parseSuiteFilter(w, r)
	if !ok {
		return
	}
	res, err := c.svc.GetPRTimeMetrics(r.Context(), wsID, filter)
	if err != nil {
		writeCockpitError(w, http.StatusInternalServerError, "failed to load time metrics")
		return
	}
	writeSuiteJSON(w, res)
}

func (c *AnalyticsSuiteController) handlePRKnowledgeBase(w http.ResponseWriter, r *http.Request) {
	wsID, ok := c.requireService(w, r)
	if !ok {
		return
	}
	filter, ok := parseSuiteFilter(w, r)
	if !ok {
		return
	}
	res, err := c.svc.GetPRKnowledgeBase(r.Context(), wsID, filter)
	if err != nil {
		writeCockpitError(w, http.StatusInternalServerError, "failed to load knowledge base metrics")
		return
	}
	writeSuiteJSON(w, res)
}

func (c *AnalyticsSuiteController) handlePRTrends(w http.ResponseWriter, r *http.Request) {
	wsID, ok := c.requireService(w, r)
	if !ok {
		return
	}
	filter, ok := parseSuiteFilter(w, r)
	if !ok {
		return
	}
	res, err := c.svc.GetPROrgTrends(r.Context(), wsID, filter)
	if err != nil {
		writeCockpitError(w, http.StatusInternalServerError, "failed to load organization trends")
		return
	}
	writeSuiteJSON(w, res)
}

func (c *AnalyticsSuiteController) handlePreMergeChecks(w http.ResponseWriter, r *http.Request) {
	wsID, ok := c.requireService(w, r)
	if !ok {
		return
	}
	filter, ok := parseSuiteFilter(w, r)
	if !ok {
		return
	}
	res, err := c.svc.GetPreMergeChecks(r.Context(), wsID, filter)
	if err != nil {
		writeCockpitError(w, http.StatusInternalServerError, "failed to load pre-merge check metrics")
		return
	}
	writeSuiteJSON(w, res)
}

func (c *AnalyticsSuiteController) handleReviewDetails(w http.ResponseWriter, r *http.Request) {
	wsID, ok := c.requireService(w, r)
	if !ok {
		return
	}
	filter, ok := parseSuiteFilter(w, r)
	if !ok {
		return
	}
	res, err := c.svc.GetReviewDetails(r.Context(), wsID, filter)
	if err != nil {
		writeCockpitError(w, http.StatusInternalServerError, "failed to load review details")
		return
	}
	writeSuiteJSON(w, res)
}

func (c *AnalyticsSuiteController) handlePRExport(w http.ResponseWriter, r *http.Request) {
	wsID, ok := c.requireService(w, r)
	if !ok {
		return
	}
	filter, ok := parseSuiteFilter(w, r)
	if !ok {
		return
	}
	format := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("format")))
	if format == "json" {
		summary, err := c.svc.GetPRReviewsSummary(r.Context(), wsID, filter)
		if err != nil {
			writeCockpitError(w, http.StatusInternalServerError, "failed to export JSON analytics")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Disposition", `attachment; filename="scandrix-analytics.json"`)
		_ = json.NewEncoder(w).Encode(summary)
		return
	}
	csvBytes, err := c.svc.ExportPRReviewsCSV(r.Context(), wsID, filter)
	if err != nil {
		writeCockpitError(w, http.StatusInternalServerError, "failed to export CSV analytics")
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="scandrix-pr-reviews.csv"`)
	_, _ = w.Write(csvBytes)
}

func (c *AnalyticsSuiteController) handleIDECLI(w http.ResponseWriter, r *http.Request) {
	wsID, ok := c.requireService(w, r)
	if !ok {
		return
	}
	filter, ok := parseSuiteFilter(w, r)
	if !ok {
		return
	}
	res, err := c.svc.GetIDECLIAnalytics(r.Context(), wsID, filter)
	if err != nil {
		writeCockpitError(w, http.StatusInternalServerError, "failed to load IDE/CLI analytics")
		return
	}
	writeSuiteJSON(w, res)
}

func (c *AnalyticsSuiteController) handleDomain(w http.ResponseWriter, r *http.Request) {
	wsID, ok := c.requireService(w, r)
	if !ok {
		return
	}
	filter, ok := parseSuiteFilter(w, r)
	if !ok {
		return
	}
	domain := strings.ToLower(strings.TrimSpace(chi.URLParam(r, "domain")))
	switch domain {
	case "secure", "triage", "chatops", "automations", "coding-agent":
	default:
		writeCockpitError(w, http.StatusBadRequest, "unsupported analytics domain")
		return
	}
	res, err := c.svc.GetDomainAnalytics(r.Context(), wsID, domain, filter)
	if err != nil {
		writeCockpitError(w, http.StatusInternalServerError, "failed to load domain analytics")
		return
	}
	writeSuiteJSON(w, res)
}
