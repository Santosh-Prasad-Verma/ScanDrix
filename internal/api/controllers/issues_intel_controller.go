package controllers

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	apiservices "github.com/scandrix/backend/internal/api/services"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/enterprise/rbac"
	"github.com/scandrix/backend/internal/issues"
	"github.com/scandrix/backend/internal/llm"
	"github.com/scandrix/backend/pkg/models"
)

// IssuesIntelController serves Wave 4.2 endpoints:
// PR-to-issue linked validation (`assess_linked_issues` + public-repo fail-closed Jira/Linear gate),
// indexed_issues hybrid vector+BM25 enrichment, and safe `chat.integrations.jira.issue_template` creation.
type IssuesIntelController struct {
	repo        *database.Repository
	intelStore  *issues.PostgresIntelStore
	scmResolver *apiservices.SCMContextResolver
	llmGw       *llm.Gateway
}

// NewIssuesIntelController constructs the Issue Intelligence controller.
func NewIssuesIntelController(
	repo *database.Repository,
	scmResolver *apiservices.SCMContextResolver,
	llmGw *llm.Gateway,
) *IssuesIntelController {
	var dbc *database.Client
	if repo != nil {
		dbc = repo.Client()
	}
	return &IssuesIntelController{
		repo:        repo,
		intelStore:  issues.NewPostgresIntelStore(dbc),
		scmResolver: scmResolver,
		llmGw:       llmGw,
	}
}

// Routes mounts Issue Intelligence endpoints under /issues.
func (c *IssuesIntelController) Routes(pe *rbac.PolicyEngine) chi.Router {
	r := chi.NewRouter()
	wrap := func(action rbac.Action, fn http.HandlerFunc) http.Handler {
		if pe == nil {
			return fn
		}
		return rbac.RequirePolicy(pe, action, rbac.ResourceReviews)(fn)
	}

	r.Method(http.MethodGet, "/tracker-connections", wrap(rbac.ActionRead, c.handleListTrackerConnections))
	r.Method(http.MethodPut, "/tracker-connections", wrap(rbac.ActionManage, c.handleUpsertTrackerConnection))

	r.Method(http.MethodGet, "/indexed", wrap(rbac.ActionRead, c.handleListIndexedIssues))
	r.Method(http.MethodPost, "/indexed", wrap(rbac.ActionUpdate, c.handleIndexIssue))
	r.Method(http.MethodGet, "/indexed/{issueId}/enrichment", wrap(rbac.ActionRead, c.handleGetEnrichment))
	r.Method(http.MethodPost, "/indexed/{issueId}/enrichment", wrap(rbac.ActionUpdate, c.handleEnrichIssue))

	r.Method(http.MethodPost, "/create-from-context", wrap(rbac.ActionUpdate, c.handleCreateIssueFromContext))
	r.Method(http.MethodGet, "/linked-assessments", wrap(rbac.ActionRead, c.handleListLinkedAssessments))
	r.Method(http.MethodPost, "/linked-assessments/validate", wrap(rbac.ActionUpdate, c.handleValidateLinkedIssues))

	return r
}

func (c *IssuesIntelController) handleListTrackerConnections(w http.ResponseWriter, r *http.Request) {
	wsID, _, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	if c.intelStore == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "issue intelligence store unavailable", nil)
		return
	}
	conns, err := c.intelStore.ListTrackerConnections(r.Context(), wsID)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed listing tracker connections", err)
		return
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{"connections": conns})
}

func (c *IssuesIntelController) handleUpsertTrackerConnection(w http.ResponseWriter, r *http.Request) {
	wsID, _, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	if c.intelStore == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "issue intelligence store unavailable", nil)
		return
	}
	var body struct {
		Provider            string   `json:"provider"`
		ExternalWorkspaceID string   `json:"externalWorkspaceId"`
		AllowOnPublicRepos  bool     `json:"allowOnPublicRepos"`
		JiraCustomFields    []string `json:"jiraCustomFields"`
		JiraIssueTemplate   string   `json:"jiraIssueTemplate"`
		ProjectKeyAllowlist []string `json:"projectKeyAllowlist"`
		CredentialsPlain    string   `json:"credentials"`
		CredentialPlainAlt  string   `json:"credentialPlain"`
		Status              string   `json:"status"`
	}
	if !decodeBoundedJSON(w, r, &body, 128<<10) {
		return
	}
	if strings.TrimSpace(body.CredentialsPlain) == "" {
		body.CredentialsPlain = body.CredentialPlainAlt
	}
	prov := strings.ToLower(strings.TrimSpace(body.Provider))
	switch prov {
	case "github", "gitlab", "azure_devops", "jira", "linear":
	default:
		writeJSONError(w, r, http.StatusBadRequest, "provider must be github, gitlab, azure_devops, jira, or linear", nil)
		return
	}
	var enc string
	if strings.TrimSpace(body.CredentialsPlain) != "" && c.repo != nil {
		var encErr error
		enc, encErr = c.repo.EncryptWorkspaceSecret(r.Context(), wsID, "issue_tracker_credentials", body.CredentialsPlain)
		if encErr != nil {
			writeJSONError(w, r, http.StatusInternalServerError, "failed encrypting tracker credentials", encErr)
			return
		}
	}
	saved, err := c.intelStore.UpsertTrackerConnection(r.Context(), issues.IssueTrackerConnection{
		WorkspaceID:         wsID,
		Provider:            prov,
		ExternalWorkspaceID: strings.TrimSpace(body.ExternalWorkspaceID),
		AllowOnPublicRepos:  body.AllowOnPublicRepos,
		JiraCustomFields:    body.JiraCustomFields,
		JiraIssueTemplate:   body.JiraIssueTemplate,
		ProjectKeyAllowlist: body.ProjectKeyAllowlist,
		Status:              nonEmptyExplainStr(body.Status, "active"),
	}, enc)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed saving tracker connection", err)
		return
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{"connection": saved})
}

func (c *IssuesIntelController) handleListIndexedIssues(w http.ResponseWriter, r *http.Request) {
	wsID, _, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	if c.intelStore == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "issue intelligence store unavailable", nil)
		return
	}
	var repoPtr *uuid.UUID
	if raw := strings.TrimSpace(r.URL.Query().Get("repositoryId")); raw != "" {
		if id, err := uuid.Parse(raw); err == nil && id != uuid.Nil {
			repoPtr = &id
		}
	}
	vis := strings.TrimSpace(r.URL.Query().Get("visibility"))
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	limit := parseBoundedInt(r.URL.Query().Get("limit"), 50, 1, 100)
	list, err := c.intelStore.ListIndexedIssues(r.Context(), wsID, repoPtr, vis, q, limit)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed listing indexed issues", err)
		return
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{"issues": list})
}

func (c *IssuesIntelController) handleIndexIssue(w http.ResponseWriter, r *http.Request) {
	wsID, profile, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	if profile.Role == models.RoleViewer {
		writeJSONError(w, r, http.StatusForbidden, "viewers cannot index issues", nil)
		return
	}
	var body struct {
		RepositoryID     string            `json:"repositoryId"`
		RepoVisibility   string            `json:"repoVisibility"` // public | private
		Provider         string            `json:"provider"`
		ExternalIssueKey string            `json:"externalIssueKey"`
		ExternalIssueID  string            `json:"externalIssueId"`
		Title            string            `json:"title"`
		BodyText         string            `json:"bodyText"`
		CustomFields     map[string]string `json:"customFields"`
		State            string            `json:"state"`
		Priority         string            `json:"priority"`
		Labels           []string          `json:"labels"`
		AuthorHandle     string            `json:"authorHandle"`
	}
	if !decodeBoundedJSON(w, r, &body, 256<<10) {
		return
	}
	if strings.TrimSpace(body.Title) == "" || strings.TrimSpace(body.ExternalIssueKey) == "" {
		writeJSONError(w, r, http.StatusBadRequest, "externalIssueKey and title are required", nil)
		return
	}
	var repoPtr *uuid.UUID
	if id, err := uuid.Parse(strings.TrimSpace(body.RepositoryID)); err == nil && id != uuid.Nil {
		repoPtr = &id
	}
	extID := strings.TrimSpace(body.ExternalIssueID)
	if extID == "" {
		extID = strings.TrimSpace(body.ExternalIssueKey)
	}
	vis := strings.ToLower(strings.TrimSpace(body.RepoVisibility))
	if vis != "public" {
		vis = "private"
	}
	saved, err := c.intelStore.UpsertIndexedIssue(r.Context(), issues.IndexedIssue{
		WorkspaceID:      wsID,
		RepositoryID:     repoPtr,
		RepoVisibility:   vis,
		Provider:         nonEmptyExplainStr(body.Provider, "github"),
		ExternalIssueKey: strings.TrimSpace(body.ExternalIssueKey),
		ExternalIssueID:  extID,
		Title:            strings.TrimSpace(body.Title),
		BodyText:         body.BodyText,
		CustomFields:     body.CustomFields,
		State:            nonEmptyExplainStr(body.State, "open"),
		Priority:         body.Priority,
		Labels:           body.Labels,
		AuthorHandle:     body.AuthorHandle,
		ContentSHA256:    issues.ComputeIssueContentSHA256(body.Title, body.BodyText),
	}, nil)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed indexing issue", err)
		return
	}
	writePlatformJSON(w, http.StatusCreated, map[string]any{"issue": saved})
}

func (c *IssuesIntelController) handleGetEnrichment(w http.ResponseWriter, r *http.Request) {
	wsID, _, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	issueID, err := uuid.Parse(strings.TrimSpace(chi.URLParam(r, "issueId")))
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "valid issueId is required", err)
		return
	}
	enr, err := c.intelStore.GetIssueEnrichment(r.Context(), wsID, issueID)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed loading issue enrichment", err)
		return
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{"enrichment": enr})
}

func (c *IssuesIntelController) handleEnrichIssue(w http.ResponseWriter, r *http.Request) {
	wsID, profile, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	if profile.Role == models.RoleViewer {
		writeJSONError(w, r, http.StatusForbidden, "viewers cannot run issue enrichment", nil)
		return
	}
	issueID, err := uuid.Parse(strings.TrimSpace(chi.URLParam(r, "issueId")))
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "valid issueId is required", err)
		return
	}
	iss, err := c.intelStore.GetIndexedIssue(r.Context(), wsID, issueID)
	if err != nil || iss == nil {
		writeJSONError(w, r, http.StatusNotFound, "indexed issue not found", err)
		return
	}

	var body struct {
		ExistingRepoLabels []issues.RepoLabelDef `json:"existingRepoLabels"`
		RepoLabelsAlt      []issues.RepoLabelDef `json:"repoLabels"`
		ContributorHandles []string              `json:"contributorHandles"`
		Force              bool                  `json:"force"`
		CreatePlanChecked  bool                  `json:"createPlanChecked"`
		PostToSCM          bool                  `json:"postToScm"`
	}
	if r.ContentLength > 0 {
		if !decodeBoundedJSON(w, r, &body, 128<<10) {
			return
		}
	}
	repoLabels := body.ExistingRepoLabels
	if len(repoLabels) == 0 && len(body.RepoLabelsAlt) > 0 {
		repoLabels = body.RepoLabelsAlt
	}

	existing, _ := c.intelStore.GetIssueEnrichment(r.Context(), wsID, issueID)
	if !body.Force && issues.ShouldDebounceEnrichment(existing, iss.ContentSHA256, time.Now().UTC()) {
		writePlatformJSON(w, http.StatusOK, map[string]any{
			"enrichment": existing,
			"debounced":  true,
		})
		return
	}

	// Strictly partitioned by (workspace_id, repo_visibility, repository_id)
	matches, authors, err := c.intelStore.SearchHybridIssues(
		r.Context(), wsID, iss.RepositoryID, iss.RepoVisibility, iss.ID,
		iss.Title+" "+iss.BodyText, nil, 10,
	)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "hybrid issue retrieval failed", err)
		return
	}

	var duplicates, similar []issues.HybridIssueMatch
	for _, m := range matches {
		if m.IsDuplicate {
			duplicates = append(duplicates, m)
		} else {
			similar = append(similar, m)
		}
	}
	if duplicates == nil {
		duplicates = []issues.HybridIssueMatch{}
	}
	if similar == nil {
		similar = []issues.HybridIssueMatch{}
	}

	var activeMembers map[string]bool
	if len(body.ContributorHandles) > 0 {
		activeMembers = make(map[string]bool, len(body.ContributorHandles))
		for _, h := range body.ContributorHandles {
			clean := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(h, "@")))
			if clean != "" {
				activeMembers[clean] = true
			}
		}
	}
	relatedPRs, _ := c.intelStore.FindRelatedPRs(r.Context(), wsID, iss.RepositoryID, iss.Title+" "+iss.BodyText, 5)
	assignees := issues.BuildNonPingingAssignees(similar, authors, relatedPRs, activeMembers)
	appliedLabels := issues.ClassifyExistingTaxonomyLabels(iss.Title, iss.BodyText, repoLabels)

	debounceUntil := time.Now().UTC().Add(issues.DefaultEnrichmentDebounce)
	enr := issues.IssueEnrichment{
		WorkspaceID:        wsID,
		IndexedIssueID:     iss.ID,
		Duplicates:         duplicates,
		SimilarIssues:      similar,
		RelatedPRs:         relatedPRs,
		SuggestedAssignees: assignees,
		AppliedLabels:      appliedLabels,
		CreatePlanChecked:  body.CreatePlanChecked,
		LastContentSHA256:  iss.ContentSHA256,
		DebounceUntil:      &debounceUntil,
	}
	if existing != nil {
		enr.EnrichmentCommentID = existing.EnrichmentCommentID
	}
	livingMD := issues.RenderEnrichmentLivingComment(&enr)

	// Optional live SCM living comment post/upsert when repository & SCM adapter are connected
	if body.PostToSCM && iss.RepositoryID != nil && c.scmResolver != nil {
		if issueNum, pErr := strconv.Atoi(strings.TrimPrefix(iss.ExternalIssueKey, "#")); pErr == nil && issueNum > 0 {
			if scmCtx, sErr := c.scmResolver.Resolve(r.Context(), wsID, *iss.RepositoryID); sErr == nil && scmCtx != nil && scmCtx.Adapter != nil {
				if cmt, cErr := scmCtx.Adapter.CreateIssueComment(r.Context(), scmCtx.OrgData, &scmCtx.Descriptor, issueNum, livingMD); cErr == nil && cmt != nil && enr.EnrichmentCommentID == "" {
					enr.EnrichmentCommentID = fmt.Sprintf("posted:%d", time.Now().Unix())
				}
			}
		}
	}

	saved, err := c.intelStore.SaveIssueEnrichment(r.Context(), enr)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed saving issue enrichment", err)
		return
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{
		"enrichment": saved,
		"debounced":  false,
	})
}

func (c *IssuesIntelController) handleCreateIssueFromContext(w http.ResponseWriter, r *http.Request) {
	wsID, profile, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	if profile.Role == models.RoleViewer {
		writeJSONError(w, r, http.StatusForbidden, "viewers cannot create tracker issues", nil)
		return
	}
	var body struct {
		Provider          string   `json:"provider"`
		ProjectKey        string   `json:"projectKey"`
		IssueType         string   `json:"issueType"`
		Title             string   `json:"title"`
		Summary           string   `json:"summary"`
		FilePath          string   `json:"filePath"`
		FilePaths         []string `json:"filePaths"`
		Severity          string   `json:"severity"`
		StartLine         int      `json:"startLine"`
		EndLine           int      `json:"endLine"`
		CodeHunk          string   `json:"codeHunk"`
		SourcePRURL       string   `json:"sourcePrUrl"`
		ParentIssue       string   `json:"parentIssue"`
		Labels            []string `json:"labels"`
		JiraIssueTemplate string   `json:"jiraIssueTemplate"`
	}
	if !decodeBoundedJSON(w, r, &body, 128<<10) {
		return
	}
	if strings.TrimSpace(body.Title) == "" {
		writeJSONError(w, r, http.StatusBadRequest, "title is required", nil)
		return
	}
	filePath := strings.TrimSpace(body.FilePath)
	if filePath == "" && len(body.FilePaths) > 0 {
		filePath = strings.Join(body.FilePaths, ", ")
	}

	// Look up `chat.integrations.jira.issue_template` from tracker connection (or explicit preview override)
	templateMD := strings.TrimSpace(body.JiraIssueTemplate)
	if templateMD == "" {
		if conns, err := c.intelStore.ListTrackerConnections(r.Context(), wsID); err == nil {
			for _, cn := range conns {
				if cn.Provider == "jira" && strings.TrimSpace(cn.JiraIssueTemplate) != "" {
					templateMD = cn.JiraIssueTemplate
					break
				}
			}
		}
	}

	rendered := issues.RenderSafeJiraDescription(templateMD, issues.IssueCreationContext{
		Title:       body.Title,
		Summary:     body.Summary,
		FilePath:    filePath,
		StartLine:   body.StartLine,
		EndLine:     body.EndLine,
		CodeHunk:    body.CodeHunk,
		SourcePRURL: body.SourcePRURL,
		Reporter:    profile.Email,
		ParentIssue: body.ParentIssue,
	})

	// Index newly created issue locally so enrichment & plan workflows can reference it immediately.
	prov := nonEmptyExplainStr(strings.ToLower(body.Provider), "jira")
	extKey := fmt.Sprintf("%s-%d", nonEmptyExplainStr(strings.ToUpper(body.ProjectKey), "ISSUE"), time.Now().Unix()%100000)
	indexed, err := c.intelStore.UpsertIndexedIssue(r.Context(), issues.IndexedIssue{
		WorkspaceID:      wsID,
		RepoVisibility:   "private",
		Provider:         prov,
		ExternalIssueKey: extKey,
		ExternalIssueID:  uuid.NewString(),
		Title:            body.Title,
		BodyText:         rendered.DescriptionMarkdown,
		State:            "open",
		Labels:           body.Labels,
		AuthorHandle:     profile.Email,
		ContentSHA256:    issues.ComputeIssueContentSHA256(body.Title, rendered.DescriptionMarkdown),
	}, nil)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed recording created issue context", err)
		return
	}

	warnings := rendered.StrippedDirectives
	if warnings == nil {
		warnings = []string{}
	}
	structured := map[string]any{
		"projectKey": body.ProjectKey,
		"issueType":  nonEmptyExplainStr(body.IssueType, "Task"),
		"labels":     body.Labels,
		"severity":   body.Severity,
	}
	writePlatformJSON(w, http.StatusCreated, map[string]any{
		"provider":           prov,
		"issue":              indexed,
		"renderedTemplate":   rendered,
		"sanitizedProse":     rendered.DescriptionMarkdown,
		"templateWarnings":   warnings,
		"draftPayload":       structured,
		"structuredSettings": structured,
	})
}

func (c *IssuesIntelController) handleListLinkedAssessments(w http.ResponseWriter, r *http.Request) {
	wsID, _, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	repoID, err := uuid.Parse(strings.TrimSpace(r.URL.Query().Get("repositoryId")))
	if err != nil || repoID == uuid.Nil {
		writeJSONError(w, r, http.StatusBadRequest, "valid repositoryId is required", err)
		return
	}
	prNum, err := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get("prNumber")))
	if err != nil || prNum <= 0 {
		writeJSONError(w, r, http.StatusBadRequest, "positive prNumber is required", err)
		return
	}
	commitSHA := strings.TrimSpace(r.URL.Query().Get("commitSha"))
	items, err := c.intelStore.ListLinkedIssueAssessments(r.Context(), wsID, repoID, prNum, commitSHA)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed loading linked issue assessments", err)
		return
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{"assessments": items})
}

func (c *IssuesIntelController) handleValidateLinkedIssues(w http.ResponseWriter, r *http.Request) {
	wsID, profile, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	if profile.Role == models.RoleViewer {
		writeJSONError(w, r, http.StatusForbidden, "viewers cannot trigger linked issue validation", nil)
		return
	}
	var body struct {
		RepositoryID string                     `json:"repositoryId"`
		PullNumber   int                        `json:"pullNumber"`
		CommitSHA    string                     `json:"commitSha"`
		PRTitle      string                     `json:"prTitle"`
		SourceBranch string                     `json:"sourceBranch"`
		PRBody       string                     `json:"prBody"`
		IsPublicRepo *bool                      `json:"isPublicRepo"`
		NativeLinked []issues.NativeLinkedIssue `json:"nativeLinked"`
		ChangedFiles []string                   `json:"changedFiles"`
		CombinedDiff string                     `json:"combinedDiff"`
	}
	if !decodeBoundedJSON(w, r, &body, 1<<20) {
		return
	}
	repoID, err := uuid.Parse(strings.TrimSpace(body.RepositoryID))
	if err != nil || repoID == uuid.Nil || body.PullNumber <= 0 {
		writeJSONError(w, r, http.StatusBadRequest, "valid repositoryId and positive pullNumber are required", err)
		return
	}

	provider := "github"
	// Always fail closed as public; only server-side SCM metadata may mark a repo private.
	// Client-supplied isPublicRepo is intentionally ignored to prevent disclosing private tracker issues.
	isPublic := true
	if c.repo != nil {
		if tr, tErr := c.repo.GetTrackedRepositoryByID(r.Context(), wsID, repoID); tErr == nil && tr != nil {
			provider = strings.ToLower(string(tr.Provider))
		}
	}
	if c.scmResolver != nil {
		if scmCtx, sErr := c.scmResolver.Resolve(r.Context(), wsID, repoID); sErr == nil && scmCtx != nil && scmCtx.Adapter != nil {
			if repoInfo, rErr := scmCtx.Adapter.FindRepositoryByName(r.Context(), scmCtx.OrgData, scmCtx.Descriptor.Name); rErr == nil && repoInfo != nil {
				isPublic = !(repoInfo.IsPrivate || repoInfo.Private)
			}
			if len(body.ChangedFiles) == 0 || body.CommitSHA == "" {
				if prDet, dErr := scmCtx.Adapter.GetPullRequestByNumber(r.Context(), scmCtx.OrgData, &scmCtx.Descriptor, body.PullNumber); dErr == nil && prDet != nil {
					if body.CommitSHA == "" {
						if prDet.HeadSHA != "" {
							body.CommitSHA = prDet.HeadSHA
						} else {
							body.CommitSHA = prDet.Head.SHA
						}
					}
					if body.PRTitle == "" {
						body.PRTitle = prDet.Title
					}
					if body.PRBody == "" {
						body.PRBody = prDet.Body
						if body.PRBody == "" {
							body.PRBody = prDet.Description
						}
					}
					if body.SourceBranch == "" {
						body.SourceBranch = prDet.SourceBranch
						if body.SourceBranch == "" {
							body.SourceBranch = prDet.Head.Ref
						}
					}
				}
				if len(body.ChangedFiles) == 0 {
					if files, fErr := scmCtx.Adapter.GetFilesByPullRequestId(r.Context(), scmCtx.OrgData, &scmCtx.Descriptor, body.PullNumber); fErr == nil {
						var diffBuf strings.Builder
						for _, f := range files {
							if f == nil {
								continue
							}
							body.ChangedFiles = append(body.ChangedFiles, f.Filename)
							if diffBuf.Len() < 128<<10 && f.Patch != "" {
								diffBuf.WriteString(f.Patch + "\n")
							}
						}
						if body.CombinedDiff == "" {
							body.CombinedDiff = diffBuf.String()
						}
					}
				}
			}
		}
	}
	if body.CommitSHA == "" {
		body.CommitSHA = "HEAD"
	}

	connsList, _ := c.intelStore.ListTrackerConnections(r.Context(), wsID)
	conns := make(map[string]issues.IssueTrackerConnection, len(connsList))
	var allowlist []string
	for _, cn := range connsList {
		conns[cn.Provider] = cn
		allowlist = append(allowlist, cn.ProjectKeyAllowlist...)
	}

	links := issues.ExtractPRIssueLinks(provider, body.PRTitle, body.SourceBranch, body.PRBody, body.NativeLinked, allowlist)
	vis := "private"
	if isPublic {
		vis = "public"
	}

	assessments := issues.AssessLinkedIssues(
		r.Context(), wsID, repoID, body.PullNumber, body.CommitSHA, isPublic, conns, links,
		issues.DiffEvidence{ChangedFiles: body.ChangedFiles, CombinedDiff: body.CombinedDiff},
		func(ctx context.Context, link issues.ExtractedIssueLink) (*issues.ScopedIssuePayload, error) {
			idx, fErr := c.intelStore.FindIndexedIssueByKey(ctx, wsID, vis, link.Key)
			if fErr != nil || idx == nil {
				return &issues.ScopedIssuePayload{
					Accessible:      false,
					InaccessibleMsg: "Linked issue not found in indexed tracker cache — sync or check tracker permissions.",
				}, nil
			}
			return &issues.ScopedIssuePayload{
				IndexedIssueID: &idx.ID,
				Provider:       idx.Provider,
				Key:            idx.ExternalIssueKey,
				Title:          idx.Title,
				BodyText:       idx.BodyText,
				CustomFields:   idx.CustomFields,
				Accessible:     true,
			}, nil
		},
	)

	if err := c.intelStore.SaveLinkedIssueAssessments(r.Context(), assessments); err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed saving linked issue assessments", err)
		return
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{
		"assessments":         assessments,
		"walkthroughMarkdown": issues.RenderLinkedIssuesWalkthroughMarkdown(assessments),
	})
}
