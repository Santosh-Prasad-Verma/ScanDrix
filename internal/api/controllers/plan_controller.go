package controllers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/agentharness/contracts"
	harnessDomain "github.com/scandrix/backend/internal/agentharness/domain"
	apiservices "github.com/scandrix/backend/internal/api/services"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/enterprise/rbac"
	"github.com/scandrix/backend/internal/issues"
	"github.com/scandrix/backend/internal/llm"
	"github.com/scandrix/backend/internal/planning"
	"github.com/scandrix/backend/internal/review/docdiscovery"
	sandboxContracts "github.com/scandrix/backend/internal/sandbox/contracts"
	"github.com/scandrix/backend/pkg/models"
)

// PlanController serves Wave 4.3 CodeRabbit Plan endpoints:
// /plan/new freeform creation + networkless sandbox PDF/image parsing,
// 3-step Repo Resolver, 6-section synthesis + Plan Output Sanitizer,
// optimistic-locked refinement chat + Redo, base_commit_sha drift check, and phase-selectable handoffs.
type PlanController struct {
	repo        *database.Repository
	store       *planning.PostgresStore
	intelStore  *issues.PostgresIntelStore
	kbStore     *docdiscovery.PostgresKnowledgeRepoStore
	scmResolver *apiservices.SCMContextResolver
	sandboxProv sandboxContracts.ISandboxProvider
	llmGw       *llm.Gateway
	convStore   contracts.ConversationStore
}

// WithConversationStore binds a persistent ConversationStore for `coding_agent_task` plan handoffs.
func (c *PlanController) WithConversationStore(cs contracts.ConversationStore) *PlanController {
	if c != nil {
		c.convStore = cs
	}
	return c
}

// NewPlanController constructs the CodeRabbit Plan REST controller.
func NewPlanController(
	repo *database.Repository,
	scmResolver *apiservices.SCMContextResolver,
	sandboxProv sandboxContracts.ISandboxProvider,
	llmGw *llm.Gateway,
) *PlanController {
	var dbc *database.Client
	if repo != nil {
		dbc = repo.Client()
	}
	return &PlanController{
		repo:        repo,
		store:       planning.NewPostgresStore(dbc),
		intelStore:  issues.NewPostgresIntelStore(dbc),
		kbStore:     docdiscovery.NewPostgresKnowledgeRepoStore(dbc),
		scmResolver: scmResolver,
		sandboxProv: sandboxProv,
		llmGw:       llmGw,
	}
}

// Routes mounts CodeRabbit Plan endpoints under /plans.
func (c *PlanController) Routes(pe *rbac.PolicyEngine) chi.Router {
	r := chi.NewRouter()
	wrap := func(action rbac.Action, fn http.HandlerFunc) http.Handler {
		if pe == nil {
			return fn
		}
		return rbac.RequirePolicy(pe, action, rbac.ResourceReviews)(fn)
	}

	r.Method(http.MethodGet, "/", wrap(rbac.ActionRead, c.handleListPlans))
	r.Method(http.MethodPost, "/", wrap(rbac.ActionUpdate, c.handleCreatePlan))
	r.Method(http.MethodGet, "/rulesets", wrap(rbac.ActionRead, c.handleListRulesets))
	r.Method(http.MethodPut, "/rulesets", wrap(rbac.ActionManage, c.handleUpsertRuleset))

	r.Method(http.MethodGet, "/{planId}", wrap(rbac.ActionRead, c.handleGetPlan))
	r.Method(http.MethodPost, "/{planId}/resolve-repo", wrap(rbac.ActionUpdate, c.handleResolveRepo))
	r.Method(http.MethodPost, "/{planId}/messages", wrap(rbac.ActionUpdate, c.handleAddMessage))
	r.Method(http.MethodPost, "/{planId}/redo", wrap(rbac.ActionUpdate, c.handleRedoPlan))
	r.Method(http.MethodPost, "/{planId}/versions/{versionId}/activate", wrap(rbac.ActionUpdate, c.handleActivateVersion))
	r.Method(http.MethodPost, "/{planId}/handoffs", wrap(rbac.ActionUpdate, c.handleCreateHandoff))

	return r
}

func (c *PlanController) loadWorkspaceRepoCandidates(ctx context.Context, wsID uuid.UUID) []planning.RepoCandidate {
	if c.repo == nil {
		return nil
	}
	tracked, err := c.repo.ListTrackedRepositories(ctx, wsID)
	if err != nil {
		return nil
	}
	out := make([]planning.RepoCandidate, 0, len(tracked))
	for _, tr := range tracked {
		if !tr.IsActive {
			continue
		}
		out = append(out, planning.RepoCandidate{
			RepositoryID:  tr.ID,
			NamespacePath: tr.NamespacePath,
			Provider:      string(tr.Provider),
			DefaultBranch: tr.DefaultBranch,
		})
	}
	return out
}

func (c *PlanController) gatherRepoGrounding(ctx context.Context, wsID, repoID uuid.UUID, prompt string) (repoNS, headSHA string, files, symbols, kbSources, relatedIssues []string) {
	if c.repo != nil && repoID != uuid.Nil {
		if tr, err := c.repo.GetTrackedRepositoryByID(ctx, wsID, repoID); err == nil && tr != nil {
			repoNS = tr.NamespacePath
			if c.scmResolver != nil {
				if scmCtx, sErr := c.scmResolver.Resolve(ctx, wsID, repoID); sErr == nil && scmCtx != nil && scmCtx.Adapter != nil {
					branch := nonEmptyExplainStr(tr.DefaultBranch, "main")
					repoRef := nonEmptyExplainStr(scmCtx.Descriptor.FullName, tr.NamespacePath)
					if tree, tErr := scmCtx.Adapter.GetRepositoryTree(ctx, scmCtx.OrgData, repoRef); tErr == nil {
						for _, p := range tree {
							if len(files) >= 20 {
								break
							}
							if p != nil && strings.TrimSpace(p.Path) != "" {
								files = append(files, p.Path)
							}
						}
					}
					if commits, cErr := scmCtx.Adapter.GetCommits(ctx, scmCtx.OrgData, &scmCtx.Descriptor, branch, ""); cErr == nil && len(commits) > 0 && commits[0] != nil {
						headSHA = commits[0].SHA
					}
				}
			}
		}
	}
	if c.kbStore != nil {
		if chunks, err := c.kbStore.QueryKnowledgeChunks(ctx, wsID, docdiscovery.KnowledgeChunkQuery{
			Term:               prompt,
			TargetRepoIsPublic: false,
			Limit:              4,
		}); err == nil {
			for _, ch := range chunks {
				kbSources = append(kbSources, fmt.Sprintf("%s: %s", ch.FilePath, ch.Content))
			}
		}
	}
	if c.intelStore != nil {
		var ridPtr *uuid.UUID
		if repoID != uuid.Nil {
			ridPtr = &repoID
		}
		if matches, _, err := c.intelStore.SearchHybridIssues(ctx, wsID, ridPtr, "private", uuid.Nil, prompt, nil, 4); err == nil {
			for _, m := range matches {
				relatedIssues = append(relatedIssues, fmt.Sprintf("%s — %s", m.ExternalIssueKey, m.Title))
			}
		}
	}
	return
}

func (c *PlanController) handleListPlans(w http.ResponseWriter, r *http.Request) {
	wsID, _, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	if c.store == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "plan store unavailable", nil)
		return
	}
	limit := parseBoundedInt(r.URL.Query().Get("limit"), 50, 1, 100)
	plans, err := c.store.ListPlans(r.Context(), wsID, limit)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed listing coding plans", err)
		return
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{"plans": plans})
}

func (c *PlanController) handleCreatePlan(w http.ResponseWriter, r *http.Request) {
	wsID, profile, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	if profile.Role == models.RoleViewer {
		writeJSONError(w, r, http.StatusForbidden, "viewers cannot create coding plans", nil)
		return
	}
	if c.store == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "plan store unavailable", nil)
		return
	}

	var body struct {
		Title            string                    `json:"title"`
		InputPrompt      string                    `json:"inputPrompt"`
		RepositoryID     string                    `json:"repositoryId"`
		SourceKind       string                    `json:"sourceKind"`
		IndexedIssueID   string                    `json:"indexedIssueId"`
		SourcePullNumber int                       `json:"sourcePullNumber"`
		Attachments      []planning.AttachmentSpec `json:"attachments"`
	}
	if !decodeBoundedJSON(w, r, &body, 16<<20) {
		return
	}
	if strings.TrimSpace(body.InputPrompt) == "" {
		writeJSONError(w, r, http.StatusBadRequest, "inputPrompt is required", nil)
		return
	}

	title := strings.TrimSpace(body.Title)
	if title == "" {
		firstLine := strings.Split(strings.TrimSpace(body.InputPrompt), "\n")[0]
		if len(firstLine) > 80 {
			firstLine = firstLine[:80]
		}
		title = firstLine
	}

	// Validate & extract attachments via networkless sandbox parser + magic-byte checks
	validatedAtts := make([]planning.AttachmentSpec, 0, len(body.Attachments))
	var combinedAttText strings.Builder
	for _, att := range body.Attachments {
		parsed, pErr := planning.ParseAndValidateAttachment(r.Context(), att, c.sandboxProv)
		if pErr != nil {
			writeJSONError(w, r, http.StatusBadRequest, pErr.Error(), pErr)
			return
		}
		validatedAtts = append(validatedAtts, parsed)
		if parsed.ExtractedText != "" {
			combinedAttText.WriteString("\n\n" + parsed.ExtractedText)
		}
	}

	// 3-Step Repository Resolver when repositoryId isn't explicitly chosen
	var targetRepoID *uuid.UUID
	var resolution planning.RepoResolutionResult
	if rawRID := strings.TrimSpace(body.RepositoryID); rawRID != "" {
		rid, err := uuid.Parse(rawRID)
		if err != nil || rid == uuid.Nil {
			writeJSONError(w, r, http.StatusBadRequest, "invalid repositoryId", err)
			return
		}
		var nsPath string
		if c.repo != nil {
			tr, trErr := c.repo.GetTrackedRepositoryByID(r.Context(), wsID, rid)
			if trErr != nil || tr == nil {
				writeJSONError(w, r, http.StatusNotFound, "repository not found in workspace", trErr)
				return
			}
			nsPath = tr.NamespacePath
		}
		targetRepoID = &rid
		resolution = planning.RepoResolutionResult{
			Resolved:      true,
			Tier:          "explicit_selection",
			RepositoryID:  &rid,
			NamespacePath: nsPath,
			Confidence:    1.0,
		}
	} else {
		cands := c.loadWorkspaceRepoCandidates(r.Context(), wsID)
		resolution = planning.ResolveRepository(body.InputPrompt+combinedAttText.String(), cands)
		if resolution.Resolved && resolution.RepositoryID != nil {
			targetRepoID = resolution.RepositoryID
		}
	}

	var indexedIssuePtr *uuid.UUID
	if iid, err := uuid.Parse(strings.TrimSpace(body.IndexedIssueID)); err == nil && iid != uuid.Nil {
		indexedIssuePtr = &iid
	}

	sourceKind := strings.TrimSpace(body.SourceKind)
	if sourceKind == "" {
		sourceKind = "web_freeform"
	}

	plan := &planning.CodingPlan{
		ID:               uuid.New(),
		WorkspaceID:      wsID,
		RepositoryID:     targetRepoID,
		SourceKind:       sourceKind,
		IndexedIssueID:   indexedIssuePtr,
		SourcePullNumber: body.SourcePullNumber,
		Title:            title,
		InputPrompt:      body.InputPrompt,
		Attachments:      validatedAtts,
		RepoResolution:   resolution,
		Status:           planning.StatusNeedsReview,
		CreatedByUserID:  &profile.ID,
	}

	if targetRepoID == nil {
		// Pause at Step 3 of Repo Resolver for human disambiguation
		plan.Status = planning.StatusResolvingRepo
		savedPlan, _, err := c.store.CreatePlanWithVersion(r.Context(), plan, nil)
		if err != nil {
			writeJSONError(w, r, http.StatusInternalServerError, "failed saving resolving_repo plan", err)
			return
		}
		writePlatformJSON(w, http.StatusCreated, map[string]any{
			"plan":           savedPlan,
			"activeVersion":  nil,
			"versions":       []planning.CodingPlanVersion{},
			"messages":       []planning.CodingPlanMessage{},
			"repoResolution": resolution,
		})
		return
	}

	repoNS, baseSHA, files, syms, kb, relIssues := c.gatherRepoGrounding(r.Context(), wsID, *targetRepoID, body.InputPrompt)
	ver := c.synthesizePlanVersion(r.Context(), wsID, planning.SynthesisInput{
		WorkspaceID:     wsID,
		PlanID:          plan.ID,
		VersionNum:      1,
		Title:           plan.Title,
		Prompt:          plan.InputPrompt,
		RepoNamespace:   repoNS,
		BaseCommitSHA:   baseSHA,
		Attachments:     validatedAtts,
		RepoFiles:       files,
		RepoSymbols:     syms,
		KBSources:       kb,
		RelatedIssues:   relIssues,
		TriggerReason:   "initial",
		CreatedByUserID: &profile.ID,
	})
	savedPlan, savedVer, err := c.store.CreatePlanWithVersion(r.Context(), plan, ver)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed creating coding plan", err)
		return
	}
	writePlatformJSON(w, http.StatusCreated, map[string]any{
		"plan":           savedPlan,
		"activeVersion":  savedVer,
		"versions":       []planning.CodingPlanVersion{*savedVer},
		"messages":       []planning.CodingPlanMessage{},
		"repoResolution": resolution,
	})
}

func (c *PlanController) handleGetPlan(w http.ResponseWriter, r *http.Request) {
	wsID, _, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	planID, err := uuid.Parse(strings.TrimSpace(chi.URLParam(r, "planId")))
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "valid planId is required", err)
		return
	}
	plan, versions, messages, err := c.store.GetPlanBundle(r.Context(), wsID, planID)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed loading coding plan", err)
		return
	}
	if plan == nil {
		writeJSONError(w, r, http.StatusNotFound, "coding plan not found", nil)
		return
	}
	var activeVer *planning.CodingPlanVersion
	for i := range versions {
		if plan.ActiveVersionID != nil && versions[i].ID == *plan.ActiveVersionID {
			activeVer = &versions[i]
			break
		}
	}
	if activeVer == nil && len(versions) > 0 {
		activeVer = &versions[len(versions)-1]
	}

	drift := planning.PlanDriftReport{}
	if activeVer != nil && plan.RepositoryID != nil {
		_, liveHeadSHA, _, _, _, _ := c.gatherRepoGrounding(r.Context(), wsID, *plan.RepositoryID, "")
		drift = planning.CheckPlanDrift(activeVer, liveHeadSHA, nil)
	}

	writePlatformJSON(w, http.StatusOK, map[string]any{
		"plan":          plan,
		"activeVersion": activeVer,
		"versions":      versions,
		"messages":      messages,
		"drift":         drift,
	})
}

func (c *PlanController) handleResolveRepo(w http.ResponseWriter, r *http.Request) {
	wsID, profile, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	if profile.Role == models.RoleViewer {
		writeJSONError(w, r, http.StatusForbidden, "viewers cannot resolve plan repository", nil)
		return
	}
	planID, err := uuid.Parse(strings.TrimSpace(chi.URLParam(r, "planId")))
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "valid planId is required", err)
		return
	}
	var body struct {
		RepositoryID string `json:"repositoryId"`
	}
	if !decodeBoundedJSON(w, r, &body, 32<<10) {
		return
	}
	repoID, err := uuid.Parse(strings.TrimSpace(body.RepositoryID))
	if err != nil || repoID == uuid.Nil {
		writeJSONError(w, r, http.StatusBadRequest, "valid repositoryId is required", err)
		return
	}
	plan, _, _, err := c.store.GetPlanBundle(r.Context(), wsID, planID)
	if err != nil || plan == nil {
		writeJSONError(w, r, http.StatusNotFound, "coding plan not found", err)
		return
	}

	repoNS, baseSHA, files, syms, kb, relIssues := c.gatherRepoGrounding(r.Context(), wsID, repoID, plan.InputPrompt)
	res := planning.RepoResolutionResult{
		Resolved:      true,
		Tier:          "human_disambiguation",
		RepositoryID:  &repoID,
		NamespacePath: repoNS,
		Confidence:    1.0,
	}
	ver := c.synthesizePlanVersion(r.Context(), wsID, planning.SynthesisInput{
		WorkspaceID:     wsID,
		PlanID:          plan.ID,
		Title:           plan.Title,
		Prompt:          plan.InputPrompt,
		RepoNamespace:   repoNS,
		BaseCommitSHA:   baseSHA,
		Attachments:     plan.Attachments,
		RepoFiles:       files,
		RepoSymbols:     syms,
		KBSources:       kb,
		RelatedIssues:   relIssues,
		TriggerReason:   "initial",
		CreatedByUserID: &profile.ID,
	})
	savedVer, err := c.store.AppendVersion(r.Context(), plan.ID, wsID, &repoID, planning.StatusNeedsReview, &res, ver)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed synthesizing plan after repo resolution", err)
		return
	}
	updatedPlan, versions, messages, _ := c.store.GetPlanBundle(r.Context(), wsID, plan.ID)
	writePlatformJSON(w, http.StatusOK, map[string]any{
		"plan":          updatedPlan,
		"activeVersion": savedVer,
		"versions":      versions,
		"messages":      messages,
	})
}

func (c *PlanController) handleAddMessage(w http.ResponseWriter, r *http.Request) {
	wsID, profile, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	if profile.Role == models.RoleViewer {
		writeJSONError(w, r, http.StatusForbidden, "viewers cannot refine coding plans", nil)
		return
	}
	planID, err := uuid.Parse(strings.TrimSpace(chi.URLParam(r, "planId")))
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "valid planId is required", err)
		return
	}
	var body struct {
		ExpectedActiveVersionID string `json:"expectedActiveVersionId"`
		BodyMD                  string `json:"bodyMd"`
	}
	if !decodeBoundedJSON(w, r, &body, 64<<10) {
		return
	}
	expID, err := uuid.Parse(strings.TrimSpace(body.ExpectedActiveVersionID))
	if err != nil || expID == uuid.Nil {
		writeJSONError(w, r, http.StatusBadRequest, "expectedActiveVersionId is required for optimistic locking", err)
		return
	}
	if strings.TrimSpace(body.BodyMD) == "" {
		writeJSONError(w, r, http.StatusBadRequest, "bodyMd is required", nil)
		return
	}

	userMsg, err := c.store.AddRefinementMessage(r.Context(), wsID, planID, expID, planning.CodingPlanMessage{
		Role:         "user",
		AuthorUserID: &profile.ID,
		BodyMD:       strings.TrimSpace(body.BodyMD),
	})
	if err != nil {
		if errors.Is(err, planning.ErrVersionConflict) {
			writeJSONError(w, r, http.StatusConflict, err.Error(), err)
			return
		}
		writeJSONError(w, r, http.StatusInternalServerError, "failed adding refinement message", err)
		return
	}

	// Record grounded assistant acknowledgement tied to the same active version
	asstMsg, _ := c.store.AddRefinementMessage(r.Context(), wsID, planID, expID, planning.CodingPlanMessage{
		Role:   "assistant",
		BodyMD: "Noted in active plan refinement thread. Click **Redo Plan** to synthesize accumulated feedback into a new immutable version.",
	})

	writePlatformJSON(w, http.StatusCreated, map[string]any{
		"userMessage":      userMsg,
		"assistantMessage": asstMsg,
	})
}

func (c *PlanController) handleRedoPlan(w http.ResponseWriter, r *http.Request) {
	wsID, profile, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	if profile.Role == models.RoleViewer {
		writeJSONError(w, r, http.StatusForbidden, "viewers cannot redo coding plans", nil)
		return
	}
	planID, err := uuid.Parse(strings.TrimSpace(chi.URLParam(r, "planId")))
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "valid planId is required", err)
		return
	}
	plan, versions, messages, err := c.store.GetPlanBundle(r.Context(), wsID, planID)
	if err != nil || plan == nil {
		writeJSONError(w, r, http.StatusNotFound, "coding plan not found", err)
		return
	}
	if plan.RepositoryID == nil {
		writeJSONError(w, r, http.StatusPreconditionFailed, "resolve target repository before redoing plan", nil)
		return
	}
	var feedbackNotes []string
	var appliedMsgIDs []uuid.UUID
	for _, m := range messages {
		if m.Role == "user" && strings.TrimSpace(m.BodyMD) != "" && m.AppliedInVersionID == nil {
			feedbackNotes = append(feedbackNotes, m.BodyMD)
			appliedMsgIDs = append(appliedMsgIDs, m.ID)
		}
	}
	repoNS, baseSHA, files, syms, kb, relIssues := c.gatherRepoGrounding(r.Context(), wsID, *plan.RepositoryID, plan.InputPrompt)
	ver := c.synthesizePlanVersion(r.Context(), wsID, planning.SynthesisInput{
		WorkspaceID:     wsID,
		PlanID:          plan.ID,
		VersionNum:      len(versions) + 1,
		Title:           plan.Title,
		Prompt:          plan.InputPrompt,
		RepoNamespace:   repoNS,
		BaseCommitSHA:   baseSHA,
		Attachments:     plan.Attachments,
		RepoFiles:       files,
		RepoSymbols:     syms,
		KBSources:       kb,
		RelatedIssues:   relIssues,
		FeedbackNotes:   feedbackNotes,
		TriggerReason:   "redo_replan",
		CreatedByUserID: &profile.ID,
	})
	savedVer, err := c.store.AppendVersion(r.Context(), plan.ID, wsID, nil, planning.StatusNeedsReview, nil, ver)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed creating new plan version", err)
		return
	}
	if len(appliedMsgIDs) > 0 && savedVer != nil {
		if mErr := c.store.MarkMessagesAppliedInVersion(r.Context(), wsID, plan.ID, savedVer.ID, appliedMsgIDs); mErr != nil {
			writeJSONError(w, r, http.StatusInternalServerError, "failed marking applied refinement messages", mErr)
			return
		}
	}
	updatedPlan, allVersions, allMessages, _ := c.store.GetPlanBundle(r.Context(), wsID, plan.ID)
	writePlatformJSON(w, http.StatusOK, map[string]any{
		"plan":          updatedPlan,
		"activeVersion": savedVer,
		"versions":      allVersions,
		"messages":      allMessages,
	})
}

func (c *PlanController) handleActivateVersion(w http.ResponseWriter, r *http.Request) {
	wsID, profile, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	if profile.Role == models.RoleViewer {
		writeJSONError(w, r, http.StatusForbidden, "viewers cannot switch active plan versions", nil)
		return
	}
	planID, err := uuid.Parse(strings.TrimSpace(chi.URLParam(r, "planId")))
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "valid planId is required", err)
		return
	}
	versionID, err := uuid.Parse(strings.TrimSpace(chi.URLParam(r, "versionId")))
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "valid versionId is required", err)
		return
	}
	if err := c.store.ActivateVersion(r.Context(), wsID, planID, versionID); err != nil {
		writeJSONError(w, r, http.StatusNotFound, "plan or version not found", err)
		return
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{"activeVersionId": versionID})
}

func (c *PlanController) handleCreateHandoff(w http.ResponseWriter, r *http.Request) {
	wsID, profile, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	if profile.Role == models.RoleViewer {
		writeJSONError(w, r, http.StatusForbidden, "viewers cannot execute plan handoffs", nil)
		return
	}
	planID, err := uuid.Parse(strings.TrimSpace(chi.URLParam(r, "planId")))
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "valid planId is required", err)
		return
	}
	var body struct {
		PlanVersionID    string   `json:"planVersionId"`
		SelectedPhaseIDs []string `json:"selectedPhaseIds"`
		HandoffKind      string   `json:"handoffKind"` // prompt_copy | mcp_fetch | coding_agent_task
	}
	if !decodeBoundedJSON(w, r, &body, 64<<10) {
		return
	}
	kind := strings.TrimSpace(body.HandoffKind)
	if kind != "prompt_copy" && kind != "mcp_fetch" && kind != "coding_agent_task" {
		kind = "prompt_copy"
	}

	plan, versions, _, err := c.store.GetPlanBundle(r.Context(), wsID, planID)
	if err != nil || plan == nil {
		writeJSONError(w, r, http.StatusNotFound, "coding plan not found", err)
		return
	}
	var targetVer *planning.CodingPlanVersion
	wantVerID, _ := uuid.Parse(strings.TrimSpace(body.PlanVersionID))
	for i := range versions {
		if (wantVerID != uuid.Nil && versions[i].ID == wantVerID) ||
			(wantVerID == uuid.Nil && plan.ActiveVersionID != nil && versions[i].ID == *plan.ActiveVersionID) {
			targetVer = &versions[i]
			break
		}
	}
	if targetVer == nil && len(versions) > 0 {
		targetVer = &versions[len(versions)-1]
	}
	if targetVer == nil {
		writeJSONError(w, r, http.StatusPreconditionFailed, "no active plan version available for handoff", nil)
		return
	}

	var drift planning.PlanDriftReport
	if plan.RepositoryID != nil {
		_, liveHeadSHA, _, _, _, _ := c.gatherRepoGrounding(r.Context(), wsID, *plan.RepositoryID, "")
		drift = planning.CheckPlanDrift(targetVer, liveHeadSHA, nil)
	}

	compiledPrompt := planning.CompileSelectedPhasesPrompt(plan, targetVer, body.SelectedPhaseIDs)
	var sessionIDPtr *uuid.UUID
	if kind == "coding_agent_task" && c.convStore != nil {
		sessID := uuid.New()
		repoStr := ""
		if plan.RepositoryID != nil {
			repoStr = plan.RepositoryID.String()
		}
		if err := c.convStore.Append(r.Context(), sessID.String(), []contracts.ConversationMessage{
			{Role: contracts.RoleUser, Content: compiledPrompt},
		}, &contracts.ConversationAppendMeta{
			TenantID:       wsID.String(),
			OrganizationID: wsID.String(),
			RepositoryID:   repoStr,
			Channel:        "plan_handoff",
			CorrelationID:  targetVer.ID.String(),
		}); err != nil {
			writeJSONError(w, r, http.StatusInternalServerError, "failed seeding coding agent session", err)
			return
		}
		sessionIDPtr = &sessID
	}

	handoff, err := c.store.RecordHandoff(r.Context(), planning.CodingPlanHandoff{
		WorkspaceID:          wsID,
		PlanVersionID:        targetVer.ID,
		SelectedPhaseIDs:     body.SelectedPhaseIDs,
		HandoffKind:          kind,
		CodingAgentSessionID: sessionIDPtr,
		ActorUserID:          profile.ID,
		CompiledPrompt:       compiledPrompt,
	})
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed recording plan handoff", err)
		return
	}

	writePlatformJSON(w, http.StatusCreated, map[string]any{
		"handoff":        handoff,
		"compiledPrompt": compiledPrompt,
		"drift":          drift,
	})
}

func (c *PlanController) handleListRulesets(w http.ResponseWriter, r *http.Request) {
	wsID, _, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	rulesets, err := c.store.ListAutoPlanningRulesets(r.Context(), wsID)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed listing auto-planning rulesets", err)
		return
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{"rulesets": rulesets})
}

func (c *PlanController) handleUpsertRuleset(w http.ResponseWriter, r *http.Request) {
	wsID, profile, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	var body planning.AutoPlanningRuleset
	if !decodeBoundedJSON(w, r, &body, 64<<10) {
		return
	}
	body.WorkspaceID = wsID
	body.UpdatedBy = profile.ID
	if body.Provider == "" {
		body.Provider = "github"
	}
	saved, err := c.store.UpsertAutoPlanningRuleset(r.Context(), body)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed saving auto-planning ruleset", err)
		return
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{"ruleset": saved})
}

// synthesizePlanVersion invokes the workspace LLM gateway when configured to produce a
// codebase-grounded 6-section Coding Plan, falling back cleanly to deterministic synthesis
// when no LLM slot is available, and always scrubbing output through Plan Output Sanitizer.
func (c *PlanController) synthesizePlanVersion(ctx context.Context, wsID uuid.UUID, in planning.SynthesisInput) *planning.CodingPlanVersion {
	base := planning.SynthesizeCodingPlanVersion(in)
	if c.llmGw == nil || c.llmGw.Engine() == nil {
		return base
	}
	slot, slotErr := resolveWorkspaceModelSlot(ctx, c.repo, c.llmGw, wsID, "", "")
	if slotErr != nil || slot == nil {
		return base
	}
	runner, rErr := c.llmGw.Engine().BuildAgentRunner(*slot)
	if rErr != nil || runner == nil {
		return base
	}

	sysPrompt := `You are ScanDrix Plan. Produce a codebase-grounded 6-section implementation plan as strict JSON matching:
{
  "summaryMd": "string",
  "designChoices": [{"decision":"string","rationale":"string","alternatives":["string"],"tradeOffs":"string"}],
  "phases": [{"phaseId":"phase-1","order":1,"title":"string","goal":"string","tasks":[{"taskId":"task-1-1","phaseId":"phase-1","title":"string","filePaths":["path"],"details":"string","verifySteps":"string"}],"phaseAgentPrompt":"string"}]
}
Only cite real file paths and context provided. Return valid JSON only.`

	userPrompt := fmt.Sprintf("Title: %s\nRepository: %s (base SHA: %s)\nPrompt:\n%s\n\nFiles:\n%s\n\nKB Sources:\n%s\n\nRelated Issues:\n%s\n\nRefinement Feedback:\n%s",
		in.Title, in.RepoNamespace, in.BaseCommitSHA, in.Prompt,
		strings.Join(in.RepoFiles, "\n"), strings.Join(in.KBSources, "\n"),
		strings.Join(in.RelatedIssues, "\n"), strings.Join(in.FeedbackNotes, "\n"))

	res, runErr := runner.Run(ctx, contracts.AgentSpec{
		ID:           "coderabbit-plan-synth",
		AgentName:    "coderabbit-plan-synth",
		SystemPrompt: sysPrompt,
		MaxSteps:     2,
	}, contracts.AgentRunInput{Prompt: userPrompt}, contracts.ToolContext{Context: ctx})
	if runErr != nil || res == nil {
		return base
	}
	raw := strings.TrimSpace(harnessDomain.FinalText(res))
	raw = strings.TrimPrefix(raw, "```json")
	raw = strings.TrimPrefix(raw, "```")
	raw = strings.TrimSuffix(raw, "```")
	raw = strings.TrimSpace(raw)

	var parsed struct {
		SummaryMD     string                  `json:"summaryMd"`
		DesignChoices []planning.DesignChoice `json:"designChoices"`
		Phases        []planning.PlanPhase    `json:"phases"`
	}
	if json.Unmarshal([]byte(raw), &parsed) != nil || len(parsed.Phases) == 0 {
		return base
	}
	if strings.TrimSpace(parsed.SummaryMD) != "" {
		base.SummaryMD = strings.TrimSpace(parsed.SummaryMD)
	}
	if len(parsed.DesignChoices) > 0 {
		base.DesignChoices = parsed.DesignChoices
	}
	base.Phases = parsed.Phases
	var flatTasks []planning.PlanTask
	var promptParts []string
	promptParts = append(promptParts, fmt.Sprintf("# Coding Plan Execution Prompt: %s\nRepository: %s (base SHA: `%s`)\n\n## Goal\n%s",
		in.Title, in.RepoNamespace, in.BaseCommitSHA, in.Prompt))
	for i := range base.Phases {
		if base.Phases[i].PhaseID == "" {
			base.Phases[i].PhaseID = fmt.Sprintf("phase-%d", i+1)
		}
		if base.Phases[i].Order == 0 {
			base.Phases[i].Order = i + 1
		}
		for j := range base.Phases[i].Tasks {
			base.Phases[i].Tasks[j].PhaseID = base.Phases[i].PhaseID
			flatTasks = append(flatTasks, base.Phases[i].Tasks[j])
		}
		if strings.TrimSpace(base.Phases[i].PhaseAgentPrompt) != "" {
			promptParts = append(promptParts, fmt.Sprintf("## %s\n%s", base.Phases[i].Title, base.Phases[i].PhaseAgentPrompt))
		}
	}
	if len(flatTasks) > 0 {
		base.Tasks = flatTasks
	}
	base.CombinedAgentPrompt = strings.Join(promptParts, "\n\n")
	planning.SanitizePlanAgentPrompts(base)
	return base
}

var _ = auth.WorkspaceFromContext
