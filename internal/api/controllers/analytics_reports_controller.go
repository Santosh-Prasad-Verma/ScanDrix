package controllers

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/analytics/olap"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/enterprise/rbac"
)

// AnalyticsReportsController serves ClickHouse OLAP metrics (`30/90/180d`) and
// Natural-Language Scheduled Reports with signed CSV/JSON export.
type AnalyticsReportsController struct {
	db            *database.Client
	ch            *olap.ClickHouseClient
	reports       *olap.ReportsStore
	signingSecret string
}

// NewAnalyticsReportsController initializes OLAP & scheduled reporting routes.
func NewAnalyticsReportsController(repo *database.Repository, signingSecret string) *AnalyticsReportsController {
	var dbc *database.Client
	if repo != nil {
		dbc = repo.Client()
	}
	return &AnalyticsReportsController{
		db:            dbc,
		ch:            olap.NewClickHouseClientFromEnv(),
		reports:       olap.NewReportsStore(dbc),
		signingSecret: signingSecret,
	}
}

// Routes mounts /reports and /reports/olap endpoints cleanly behind RBAC.
func (c *AnalyticsReportsController) Routes(pe *rbac.PolicyEngine) chi.Router {
	r := chi.NewRouter()
	wrap := func(action rbac.Action, res rbac.Resource, fn http.HandlerFunc) http.Handler {
		if pe == nil {
			return fn
		}
		return rbac.RequirePolicy(pe, action, res)(fn)
	}

	r.Method(http.MethodGet, "/olap", wrap(rbac.ActionRead, rbac.ResourceReviews, c.handleQueryOLAP))
	r.Method(http.MethodGet, "/", wrap(rbac.ActionRead, rbac.ResourceReviews, c.handleListReports))
	r.Method(http.MethodPost, "/", wrap(rbac.ActionUpdate, rbac.ResourceReviews, c.handleUpsertReport))
	r.Method(http.MethodPost, "/run-adhoc", wrap(rbac.ActionRead, rbac.ResourceReviews, c.handleRunAdhoc))
	r.Method(http.MethodGet, "/runs", wrap(rbac.ActionRead, rbac.ResourceReviews, c.handleListRuns))
	r.Method(http.MethodGet, "/{reportId}/runs", wrap(rbac.ActionRead, rbac.ResourceReviews, c.handleListRuns))
	r.Method(http.MethodPatch, "/{reportId}", wrap(rbac.ActionUpdate, rbac.ResourceReviews, c.handleToggleReport))
	r.Method(http.MethodDelete, "/{reportId}", wrap(rbac.ActionUpdate, rbac.ResourceReviews, c.handleDeleteReport))
	return r
}

func (c *AnalyticsReportsController) handleQueryOLAP(w http.ResponseWriter, r *http.Request) {
	wsID, _, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	days, _ := strconv.Atoi(r.URL.Query().Get("window_days"))
	metrics, err := c.ch.QueryCockpitWindow(r.Context(), c.db, wsID, days)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed querying OLAP metrics", err)
		return
	}
	writePlatformJSON(w, http.StatusOK, metrics)
}

func (c *AnalyticsReportsController) handleListReports(w http.ResponseWriter, r *http.Request) {
	wsID, _, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	if c.reports == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "reports store unavailable", nil)
		return
	}
	list, err := c.reports.ListReports(r.Context(), wsID)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed listing scheduled reports", err)
		return
	}
	if list == nil {
		list = []olap.ScheduledReport{}
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{"reports": list})
}

func (c *AnalyticsReportsController) handleUpsertReport(w http.ResponseWriter, r *http.Request) {
	wsID, profile, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	if c.reports == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "reports store unavailable", nil)
		return
	}
	var rep olap.ScheduledReport
	if !decodeBoundedJSON(w, r, &rep, 128<<10) {
		return
	}
	rep.WorkspaceID = wsID
	rep.CreatedBy = profile.ID
	saved, err := c.reports.UpsertReport(r.Context(), rep)
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid or rejected scheduled report", err)
		return
	}
	writePlatformJSON(w, http.StatusOK, saved)
}

func (c *AnalyticsReportsController) handleRunAdhoc(w http.ResponseWriter, r *http.Request) {
	wsID, _, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	if c.reports == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "reports store unavailable", nil)
		return
	}
	var body struct {
		NLPrompt   string  `json:"nl_prompt"`
		ReportID   *string `json:"report_id"`
		GroupBy    string  `json:"group_by"`
		SubgroupBy string  `json:"subgroup_by"`
		WindowDays int     `json:"window_days"`
	}
	if !decodeBoundedJSON(w, r, &body, 64<<10) {
		return
	}
	gb, sb, win := olap.CompileNLPrompt(body.NLPrompt)
	if body.GroupBy != "" {
		gb = body.GroupBy
	}
	if body.SubgroupBy != "" {
		sb = body.SubgroupBy
	}
	if body.WindowDays > 0 {
		win = body.WindowDays
	}
	var repID *uuid.UUID
	if body.ReportID != nil && *body.ReportID != "" {
		if id, err := uuid.Parse(*body.ReportID); err == nil {
			repID = &id
		}
	}
	run, csvOut, err := c.reports.ExecuteNLReportQueryWithWindow(r.Context(), wsID, repID, gb, sb, win, c.signingSecret)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed running report", err)
		return
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{"run": run, "csv": csvOut})
}

func (c *AnalyticsReportsController) handleListRuns(w http.ResponseWriter, r *http.Request) {
	wsID, _, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	if c.reports == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "reports store unavailable", nil)
		return
	}
	var repID *uuid.UUID
	if raw := chi.URLParam(r, "reportId"); raw != "" {
		id, err := uuid.Parse(raw)
		if err != nil {
			writeJSONError(w, r, http.StatusBadRequest, "invalid reportId", err)
			return
		}
		repID = &id
	}
	runs, err := c.reports.ListReportRuns(r.Context(), wsID, repID, 50)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed listing report runs", err)
		return
	}
	if runs == nil {
		runs = []olap.ReportRun{}
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{"runs": runs})
}

func (c *AnalyticsReportsController) handleToggleReport(w http.ResponseWriter, r *http.Request) {
	wsID, _, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	if c.reports == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "reports store unavailable", nil)
		return
	}
	reportID, err := uuid.Parse(chi.URLParam(r, "reportId"))
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid reportId", err)
		return
	}
	var body struct {
		Enabled bool `json:"enabled"`
	}
	if !decodeBoundedJSON(w, r, &body, 8<<10) {
		return
	}
	updated, err := c.reports.SetReportEnabled(r.Context(), wsID, reportID, body.Enabled)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeJSONError(w, r, http.StatusNotFound, "report not found", err)
			return
		}
		writeJSONError(w, r, http.StatusBadRequest, "failed updating scheduled report", err)
		return
	}
	writePlatformJSON(w, http.StatusOK, updated)
}

func (c *AnalyticsReportsController) handleDeleteReport(w http.ResponseWriter, r *http.Request) {
	wsID, _, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	if c.reports == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "reports store unavailable", nil)
		return
	}
	reportID, err := uuid.Parse(chi.URLParam(r, "reportId"))
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid reportId", err)
		return
	}
	if err := c.reports.DeleteReport(r.Context(), wsID, reportID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeJSONError(w, r, http.StatusNotFound, "report not found", err)
			return
		}
		writeJSONError(w, r, http.StatusInternalServerError, "failed deleting report", err)
		return
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{"deleted": true})
}
