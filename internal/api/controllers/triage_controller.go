package controllers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	apiservices "github.com/scandrix/backend/internal/api/services"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/enterprise/rbac"
	"github.com/scandrix/backend/internal/triage"
	"github.com/scandrix/backend/pkg/models"
	"os"
)

// TriageController serves Wave 6.1 CodeRabbit Triage endpoints:
// Focus View (Now/Next/Later), PR List/Board + 50 Saved Views, Priority Guidance,
// Close Candidate detection/two-step close/ignore, DNF Rules + Preview + Dual Authority, and Slack App Home/Digests.
type TriageController struct {
	repo        *database.Repository
	store       *triage.PostgresStore
	scmResolver *apiservices.SCMContextResolver
	slackSvc    *triage.SlackService
}

// NewTriageController constructs the Triage REST controller.
func NewTriageController(repo *database.Repository, scmResolver *apiservices.SCMContextResolver, appBaseURL string) *TriageController {
	var dbc *database.Client
	if repo != nil {
		dbc = repo.Client()
	}
	return &TriageController{
		repo:        repo,
		store:       triage.NewPostgresStore(dbc),
		scmResolver: scmResolver,
		slackSvc:    triage.NewSlackService(appBaseURL),
	}
}

// Routes mounts CodeRabbit Triage endpoints under /triage.
func (c *TriageController) Routes(pe *rbac.PolicyEngine) chi.Router {
	r := chi.NewRouter()
	wrap := func(action rbac.Action, res rbac.Resource, fn http.HandlerFunc) http.Handler {
		if pe == nil {
			return fn
		}
		return rbac.RequirePolicy(pe, action, res)(fn)
	}

	r.Method(http.MethodGet, "/prs", wrap(rbac.ActionRead, rbac.ResourceReviews, c.handleListPRs))
	r.Method(http.MethodPost, "/sync", wrap(rbac.ActionUpdate, rbac.ResourceReviews, c.handleSyncFromPlatformPRs))
	r.Method(http.MethodGet, "/focus", wrap(rbac.ActionRead, rbac.ResourceReviews, c.handleFocusView))
	r.Method(http.MethodPost, "/focus/recompute", wrap(rbac.ActionUpdate, rbac.ResourceReviews, c.handleRecomputeCapacity))
	r.Method(http.MethodGet, "/prs/{prId}", wrap(rbac.ActionRead, rbac.ResourceReviews, c.handleGetPR))
	r.Method(http.MethodPut, "/prs/{prId}/priority", wrap(rbac.ActionUpdate, rbac.ResourceReviews, c.handleSetPriority))
	r.Method(http.MethodPost, "/prs/{prId}/close-ignore", wrap(rbac.ActionUpdate, rbac.ResourceReviews, c.handleIgnoreClose))
	r.Method(http.MethodPost, "/prs/{prId}/close-false-positive", wrap(rbac.ActionUpdate, rbac.ResourceReviews, c.handleReportCloseFP))
	r.Method(http.MethodPost, "/prs/{prId}/close", wrap(rbac.ActionUpdate, rbac.ResourceReviews, c.handleTwoStepClose))
	r.Method(http.MethodPost, "/close-candidates/scan", wrap(rbac.ActionUpdate, rbac.ResourceReviews, c.handleScanCloseCandidates))

	r.Method(http.MethodGet, "/views", wrap(rbac.ActionRead, rbac.ResourceReviews, c.handleListViews))
	r.Method(http.MethodPost, "/views", wrap(rbac.ActionUpdate, rbac.ResourceReviews, c.handleCreateView))
	r.Method(http.MethodDelete, "/views/{viewId}", wrap(rbac.ActionUpdate, rbac.ResourceReviews, c.handleDeleteView))

	r.Method(http.MethodGet, "/priority-guidance", wrap(rbac.ActionRead, rbac.ResourceReviews, c.handleGetPriorityGuidance))
	r.Method(http.MethodPut, "/priority-guidance", wrap(rbac.ActionManage, rbac.ResourceWorkspace, c.handleSavePriorityGuidance))

	r.Method(http.MethodGet, "/rules", wrap(rbac.ActionRead, rbac.ResourceReviews, c.handleListRules))
	r.Method(http.MethodPost, "/rules", wrap(rbac.ActionManage, rbac.ResourceWorkspace, c.handleUpsertRule))
	r.Method(http.MethodPost, "/rules/{ruleId}/approve", wrap(rbac.ActionManage, rbac.ResourceWorkspace, c.handleApproveRule))
	r.Method(http.MethodPost, "/rules/preview", wrap(rbac.ActionRead, rbac.ResourceReviews, c.handlePreviewRule))
	r.Method(http.MethodGet, "/rules/executions", wrap(rbac.ActionRead, rbac.ResourceReviews, c.handleListExecutions))

	r.Method(http.MethodGet, "/slack/subscriptions", wrap(rbac.ActionRead, rbac.ResourceReviews, c.handleListSlackSubs))
	r.Method(http.MethodPut, "/slack/subscriptions", wrap(rbac.ActionUpdate, rbac.ResourceReviews, c.handleUpsertSlackSub))
	r.Method(http.MethodDelete, "/slack/subscriptions/{subId}", wrap(rbac.ActionUpdate, rbac.ResourceReviews, c.handleDeleteSlackSub))
	r.Method(http.MethodPut, "/slack/link", wrap(rbac.ActionUpdate, rbac.ResourceReviews, c.handleLinkSlack))
	r.Method(http.MethodPost, "/slack/home/publish", wrap(rbac.ActionUpdate, rbac.ResourceReviews, c.handlePublishAppHome))

	return r
}

func (c *TriageController) requireStoreAndActor(w http.ResponseWriter, r *http.Request) (uuid.UUID, uuid.UUID, bool) {
	wsID, profile, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return uuid.Nil, uuid.Nil, false
	}
	if c.store == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "triage store unavailable", nil)
		return uuid.Nil, uuid.Nil, false
	}
	return wsID, profile.ID, true
}

func (c *TriageController) handleSyncFromPlatformPRs(w http.ResponseWriter, r *http.Request) {
	wsID, _, ok := c.requireStoreAndActor(w, r)
	if !ok {
		return
	}
	synced, err := c.store.SyncFromPlatformPRs(r.Context(), wsID)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed syncing pull requests into triage", err)
		return
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{"synced_count": synced})
}

func (c *TriageController) handleListPRs(w http.ResponseWriter, r *http.Request) {
	wsID, userID, ok := c.requireStoreAndActor(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	var repoID *uuid.UUID
	if raw := strings.TrimSpace(q.Get("repository_id")); raw != "" {
		parsed, err := uuid.Parse(raw)
		if err != nil {
			writeJSONError(w, r, http.StatusBadRequest, "invalid repository_id", err)
			return
		}
		repoID = &parsed
	}
	prs, err := c.store.ListPRs(r.Context(), wsID, userID, triage.ListPRFilter{
		RepositoryID: repoID,
		State:        strings.TrimSpace(q.Get("state")),
		Workflow:     strings.TrimSpace(q.Get("workflow")),
		Priority:     strings.TrimSpace(q.Get("priority")),
		Author:       strings.TrimSpace(q.Get("author")),
		Search:       strings.TrimSpace(q.Get("q")),
		CloseOnly:    q.Get("close_candidates") == "true",
		Limit:        150,
	})
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed loading triage pull requests", err)
		return
	}
	if prs == nil {
		prs = []triage.TriagePR{}
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{"pull_requests": prs})
}

func (c *TriageController) handleFocusView(w http.ResponseWriter, r *http.Request) {
	wsID, userID, ok := c.requireStoreAndActor(w, r)
	if !ok {
		return
	}
	var repoID *uuid.UUID
	if raw := strings.TrimSpace(r.URL.Query().Get("repository_id")); raw != "" {
		if parsed, err := uuid.Parse(raw); err == nil {
			repoID = &parsed
		}
	}
	focus, err := c.store.GetFocusView(r.Context(), wsID, userID, repoID)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed computing focus view", err)
		return
	}
	writePlatformJSON(w, http.StatusOK, focus)
}

func (c *TriageController) handleRecomputeCapacity(w http.ResponseWriter, r *http.Request) {
	wsID, userID, ok := c.requireStoreAndActor(w, r)
	if !ok {
		return
	}
	var body struct {
		AuthorGitID string `json:"author_git_id"`
	}
	_ = decodeBoundedJSON(w, r, &body, 64<<10)
	capVal, err := c.store.RecomputeUserCapacity(r.Context(), wsID, userID, strings.TrimSpace(body.AuthorGitID))
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed recomputing user capacity", err)
		return
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{"rolling_30d_complexity": capVal})
}

func (c *TriageController) handleGetPR(w http.ResponseWriter, r *http.Request) {
	wsID, userID, ok := c.requireStoreAndActor(w, r)
	if !ok {
		return
	}
	prID, err := uuid.Parse(chi.URLParam(r, "prId"))
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid prId", err)
		return
	}
	pr, err := c.store.GetPR(r.Context(), wsID, userID, prID)
	if err != nil {
		if errors.Is(err, triage.ErrPRNotFound) {
			writeJSONError(w, r, http.StatusNotFound, "pull request not found", err)
			return
		}
		writeJSONError(w, r, http.StatusInternalServerError, "failed loading PR", err)
		return
	}
	writePlatformJSON(w, http.StatusOK, pr)
}

func (c *TriageController) handleSetPriority(w http.ResponseWriter, r *http.Request) {
	wsID, userID, ok := c.requireStoreAndActor(w, r)
	if !ok {
		return
	}
	prID, err := uuid.Parse(chi.URLParam(r, "prId"))
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid prId", err)
		return
	}
	var body struct {
		Priority *string `json:"priority"`
		Reason   string  `json:"reason"`
	}
	if !decodeBoundedJSON(w, r, &body, 64<<10) {
		return
	}
	if err := c.store.SetManualPriority(r.Context(), wsID, prID, userID, body.Priority, body.Reason); err != nil {
		if errors.Is(err, triage.ErrPRNotFound) {
			writeJSONError(w, r, http.StatusNotFound, "pull request not found", err)
			return
		}
		writeJSONError(w, r, http.StatusBadRequest, err.Error(), err)
		return
	}
	writePlatformJSON(w, http.StatusOK, map[string]string{"status": "updated"})
}

func (c *TriageController) handleIgnoreClose(w http.ResponseWriter, r *http.Request) {
	wsID, userID, ok := c.requireStoreAndActor(w, r)
	if !ok {
		return
	}
	prID, err := uuid.Parse(chi.URLParam(r, "prId"))
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid prId", err)
		return
	}
	if err := c.store.IgnoreCloseCandidate(r.Context(), wsID, userID, prID); err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed suppressing close nomination", err)
		return
	}
	writePlatformJSON(w, http.StatusOK, map[string]string{"status": "ignored"})
}

func (c *TriageController) handleReportCloseFP(w http.ResponseWriter, r *http.Request) {
	wsID, userID, ok := c.requireStoreAndActor(w, r)
	if !ok {
		return
	}
	prID, err := uuid.Parse(chi.URLParam(r, "prId"))
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid prId", err)
		return
	}
	var body struct {
		Reason string `json:"reason"`
		Notes  string `json:"notes"`
	}
	if !decodeBoundedJSON(w, r, &body, 64<<10) {
		return
	}
	if strings.TrimSpace(body.Reason) == "" {
		writeJSONError(w, r, http.StatusBadRequest, "reason required", nil)
		return
	}
	if err := c.store.ReportCloseFalsePositive(r.Context(), wsID, prID, userID, strings.TrimSpace(body.Reason), strings.TrimSpace(body.Notes)); err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed recording false positive", err)
		return
	}
	writePlatformJSON(w, http.StatusOK, map[string]string{"status": "reported"})
}

// handleTwoStepClose executes the two-step close flow:
// Step 1 ("comment") posts the explanation comment on the SCM PR and records close_comment_posted=true.
// Step 2 ("execute") ensures Step 1 ran and calls ClosePullRequest on the live SCM adapter before closing in DB.
func (c *TriageController) handleTwoStepClose(w http.ResponseWriter, r *http.Request) {
	wsID, userID, ok := c.requireStoreAndActor(w, r)
	if !ok {
		return
	}
	prID, err := uuid.Parse(chi.URLParam(r, "prId"))
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid prId", err)
		return
	}
	var body struct {
		Step    string `json:"step"` // comment | execute
		Comment string `json:"comment"`
	}
	if !decodeBoundedJSON(w, r, &body, 64<<10) {
		return
	}
	pr, err := c.store.GetPR(r.Context(), wsID, userID, prID)
	if err != nil {
		writeJSONError(w, r, http.StatusNotFound, "pull request not found", err)
		return
	}
	commentText := strings.TrimSpace(body.Comment)
	if commentText == "" {
		commentText = fmt.Sprintf("Closing stale/superseded pull request #%d via ScanDrix Triage.", pr.PRNumber)
	}
	if c.scmResolver == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "SCM integration resolver unavailable", nil)
		return
	}
	scmCtx, err := c.scmResolver.Resolve(r.Context(), wsID, pr.RepositoryID)
	if err != nil || scmCtx == nil || scmCtx.Adapter == nil {
		writeJSONError(w, r, http.StatusBadGateway, "failed resolving SCM adapter for repository", err)
		return
	}

	switch strings.TrimSpace(body.Step) {
	case "comment", "":
		if _, err := scmCtx.Adapter.CreateIssueComment(r.Context(), scmCtx.OrgData, &scmCtx.Descriptor, pr.PRNumber, commentText); err != nil {
			writeJSONError(w, r, http.StatusBadGateway, fmt.Sprintf("SCM comment failed: %v", err), err)
			return
		}
		if err := c.store.RecordTwoStepCloseStep(r.Context(), wsID, pr.ID, commentText, false); err != nil {
			writeJSONError(w, r, http.StatusInternalServerError, "failed saving close comment state", err)
			return
		}
		writePlatformJSON(w, http.StatusOK, map[string]string{"status": "comment_posted"})
	case "execute":
		if !pr.CloseCommentPosted {
			if _, err := scmCtx.Adapter.CreateIssueComment(r.Context(), scmCtx.OrgData, &scmCtx.Descriptor, pr.PRNumber, commentText); err != nil {
				writeJSONError(w, r, http.StatusBadGateway, fmt.Sprintf("SCM comment step failed: %v", err), err)
				return
			}
		}
		if err := scmCtx.Adapter.ClosePullRequest(r.Context(), scmCtx.OrgData, &scmCtx.Descriptor, pr.PRNumber, ""); err != nil {
			writeJSONError(w, r, http.StatusBadGateway, fmt.Sprintf("SCM ClosePullRequest failed: %v", err), err)
			return
		}
		if err := c.store.RecordTwoStepCloseStep(r.Context(), wsID, pr.ID, commentText, true); err != nil {
			writeJSONError(w, r, http.StatusInternalServerError, "failed recording closed state", err)
			return
		}
		writePlatformJSON(w, http.StatusOK, map[string]string{"status": "closed"})
	default:
		writeJSONError(w, r, http.StatusBadRequest, "step must be comment or execute", nil)
	}
}

func (c *TriageController) handleScanCloseCandidates(w http.ResponseWriter, r *http.Request) {
	wsID, _, ok := c.requireStoreAndActor(w, r)
	if !ok {
		return
	}
	marked, err := c.store.DetectCloseCandidates(r.Context(), wsID)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed scanning close candidates", err)
		return
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{"marked_count": marked})
}

func (c *TriageController) handleListViews(w http.ResponseWriter, r *http.Request) {
	wsID, userID, ok := c.requireStoreAndActor(w, r)
	if !ok {
		return
	}
	views, err := c.store.ListSavedViews(r.Context(), wsID, userID)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed loading views", err)
		return
	}
	if views == nil {
		views = []triage.SavedView{}
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{"views": views})
}

func (c *TriageController) handleCreateView(w http.ResponseWriter, r *http.Request) {
	wsID, userID, ok := c.requireStoreAndActor(w, r)
	if !ok {
		return
	}
	var v triage.SavedView
	if !decodeBoundedJSON(w, r, &v, 128<<10) {
		return
	}
	v.WorkspaceID = wsID
	v.UserID = userID
	created, err := c.store.CreateSavedView(r.Context(), v)
	if err != nil {
		if errors.Is(err, triage.ErrSavedViewLimitExceeded) {
			writeJSONError(w, r, http.StatusConflict, err.Error(), err)
			return
		}
		writeJSONError(w, r, http.StatusBadRequest, err.Error(), err)
		return
	}
	writePlatformJSON(w, http.StatusCreated, created)
}

func (c *TriageController) handleDeleteView(w http.ResponseWriter, r *http.Request) {
	wsID, userID, ok := c.requireStoreAndActor(w, r)
	if !ok {
		return
	}
	viewID, err := uuid.Parse(chi.URLParam(r, "viewId"))
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid viewId", err)
		return
	}
	if err := c.store.DeleteSavedView(r.Context(), wsID, userID, viewID); err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed deleting view", err)
		return
	}
	writePlatformJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}

func (c *TriageController) handleGetPriorityGuidance(w http.ResponseWriter, r *http.Request) {
	wsID, _, ok := c.requireStoreAndActor(w, r)
	if !ok {
		return
	}
	g, err := c.store.GetPriorityGuidance(r.Context(), wsID)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed loading guidance", err)
		return
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{"guidance": g})
}

func (c *TriageController) handleSavePriorityGuidance(w http.ResponseWriter, r *http.Request) {
	wsID, userID, ok := c.requireStoreAndActor(w, r)
	if !ok {
		return
	}
	var body struct {
		RawInstructions string `json:"raw_instructions"`
	}
	if !decodeBoundedJSON(w, r, &body, 128<<10) {
		return
	}
	g, err := c.store.SavePriorityGuidance(r.Context(), wsID, userID, body.RawInstructions)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed saving priority guidance", err)
		return
	}
	writePlatformJSON(w, http.StatusOK, g)
}

func (c *TriageController) handleListRules(w http.ResponseWriter, r *http.Request) {
	wsID, _, ok := c.requireStoreAndActor(w, r)
	if !ok {
		return
	}
	rules, err := c.store.ListRules(r.Context(), wsID)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed loading automation rules", err)
		return
	}
	if rules == nil {
		rules = []triage.TriageRule{}
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{"rules": rules})
}

func (c *TriageController) handleUpsertRule(w http.ResponseWriter, r *http.Request) {
	wsID, userID, ok := c.requireStoreAndActor(w, r)
	if !ok {
		return
	}
	var rule triage.TriageRule
	if !decodeBoundedJSON(w, r, &rule, 256<<10) {
		return
	}
	rule.WorkspaceID = wsID
	if rule.CreatedBy == uuid.Nil {
		rule.CreatedBy = userID
	}
	saved, err := c.store.UpsertRule(r.Context(), rule)
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, err.Error(), err)
		return
	}
	writePlatformJSON(w, http.StatusOK, saved)
}

func (c *TriageController) handleApproveRule(w http.ResponseWriter, r *http.Request) {
	wsID, userID, ok := c.requireStoreAndActor(w, r)
	if !ok {
		return
	}
	ruleID, err := uuid.Parse(chi.URLParam(r, "ruleId"))
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid ruleId", err)
		return
	}
	var body struct {
		Activate bool `json:"activate"`
	}
	_ = decodeBoundedJSON(w, r, &body, 16<<10)
	updated, err := c.store.ApproveRule(r.Context(), wsID, ruleID, userID, body.Activate)
	if err != nil {
		if errors.Is(err, triage.ErrRuleNotFound) {
			writeJSONError(w, r, http.StatusNotFound, err.Error(), err)
			return
		}
		writeJSONError(w, r, http.StatusBadRequest, err.Error(), err)
		return
	}
	writePlatformJSON(w, http.StatusOK, updated)
}

func (c *TriageController) handlePreviewRule(w http.ResponseWriter, r *http.Request) {
	wsID, userID, ok := c.requireStoreAndActor(w, r)
	if !ok {
		return
	}
	var rule triage.TriageRule
	if !decodeBoundedJSON(w, r, &rule, 256<<10) {
		return
	}
	matches, err := c.store.PreviewRule(r.Context(), wsID, userID, rule)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed previewing rule", err)
		return
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{"matches": matches, "sampled_limit": 50})
}

func (c *TriageController) handleListExecutions(w http.ResponseWriter, r *http.Request) {
	wsID, _, ok := c.requireStoreAndActor(w, r)
	if !ok {
		return
	}
	execs, err := c.store.ListRuleExecutions(r.Context(), wsID, 100)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed loading executions", err)
		return
	}
	if execs == nil {
		execs = []triage.RuleExecution{}
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{"executions": execs})
}

func (c *TriageController) handleListSlackSubs(w http.ResponseWriter, r *http.Request) {
	wsID, userID, ok := c.requireStoreAndActor(w, r)
	if !ok {
		return
	}
	subs, err := c.store.ListSlackSubscriptions(r.Context(), wsID, userID)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed loading Slack subscriptions", err)
		return
	}
	if subs == nil {
		subs = []triage.SlackSubscription{}
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{"subscriptions": subs})
}

func (c *TriageController) handleUpsertSlackSub(w http.ResponseWriter, r *http.Request) {
	wsID, userID, ok := c.requireStoreAndActor(w, r)
	if !ok {
		return
	}
	var sub triage.SlackSubscription
	if !decodeBoundedJSON(w, r, &sub, 64<<10) {
		return
	}
	sub.WorkspaceID = wsID
	sub.UserID = userID
	saved, err := c.store.UpsertSlackSubscription(r.Context(), sub)
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, err.Error(), err)
		return
	}
	writePlatformJSON(w, http.StatusOK, saved)
}

func (c *TriageController) handleDeleteSlackSub(w http.ResponseWriter, r *http.Request) {
	wsID, userID, ok := c.requireStoreAndActor(w, r)
	if !ok {
		return
	}
	subID, err := uuid.Parse(chi.URLParam(r, "subId"))
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid subId", err)
		return
	}
	if err := c.store.DeleteSlackSubscription(r.Context(), wsID, userID, subID); err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed deleting subscription", err)
		return
	}
	writePlatformJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}

func (c *TriageController) handleLinkSlack(w http.ResponseWriter, r *http.Request) {
	wsID, userID, ok := c.requireStoreAndActor(w, r)
	if !ok {
		return
	}
	var link triage.UserSlackLink
	if !decodeBoundedJSON(w, r, &link, 64<<10) {
		return
	}
	link.WorkspaceID = wsID
	link.UserID = userID
	saved, err := c.store.LinkSlackIdentity(r.Context(), link)
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, err.Error(), err)
		return
	}
	writePlatformJSON(w, http.StatusOK, saved)
}

func (c *TriageController) handlePublishAppHome(w http.ResponseWriter, r *http.Request) {
	wsID, userID, ok := c.requireStoreAndActor(w, r)
	if !ok {
		return
	}
	var body struct {
		SlackUserID string `json:"slack_user_id"`
	}
	_ = decodeBoundedJSON(w, r, &body, 32<<10)
	if strings.TrimSpace(body.SlackUserID) == "" {
		writeJSONError(w, r, http.StatusBadRequest, "slack_user_id required", nil)
		return
	}
	botToken := c.resolveWorkspaceSlackBotToken(r.Context(), wsID)
	if botToken == "" {
		writeJSONError(w, r, http.StatusBadRequest, "Slack bot token not configured for workspace", nil)
		return
	}
	focus, err := c.store.GetFocusView(r.Context(), wsID, userID, nil)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed loading focus view", err)
		return
	}
	subs, _ := c.store.ListSlackSubscriptions(r.Context(), wsID, userID)
	followed := make(map[uuid.UUID]bool)
	for _, s := range subs {
		if s.Kind == "pr_home_follow" && s.TriagePRID != nil {
			followed[*s.TriagePRID] = true
		}
	}
	view := c.slackSvc.BuildAppHomeView(wsID, focus, followed)
	if err := c.slackSvc.PublishAppHome(r.Context(), botToken, strings.TrimSpace(body.SlackUserID), view); err != nil {
		writeJSONError(w, r, http.StatusBadGateway, err.Error(), err)
		return
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{"status": "published", "updated_at": time.Now().UTC()})
}

func (c *TriageController) resolveWorkspaceSlackBotToken(ctx context.Context, wsID uuid.UUID) string {
	if c.repo != nil {
		if conn, err := c.repo.GetIntegrationConnection(ctx, wsID, models.SCMProvider("slack")); err == nil && conn != nil {
			if tok := strings.TrimSpace(conn.AccessTokenEnc); tok != "" {
				return tok
			}
		}
	}
	return strings.TrimSpace(os.Getenv("SLACK_BOT_TOKEN"))
}
