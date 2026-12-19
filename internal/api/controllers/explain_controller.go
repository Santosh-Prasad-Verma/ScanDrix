package controllers

import (
	"context"
	"errors"
	"fmt"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/scandrix/backend/internal/agentharness/contracts"
	harnessDomain "github.com/scandrix/backend/internal/agentharness/domain"
	apiservices "github.com/scandrix/backend/internal/api/services"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/enterprise/rbac"
	"github.com/scandrix/backend/internal/explain"
	"github.com/scandrix/backend/internal/issues"
	"github.com/scandrix/backend/internal/llm"
	"github.com/scandrix/backend/internal/netguard"
	scmTypes "github.com/scandrix/backend/internal/platform/domain/types"
	platformgithub "github.com/scandrix/backend/internal/platform/github"
	"github.com/scandrix/backend/internal/review/docdiscovery"
	"github.com/scandrix/backend/pkg/models"
	"net/http"
	"strconv"
	"strings"
	"sync"
)

type voiceDayUsage struct {
	day      string
	requests int
	bytes    int64
}

const (
	defaultVoiceMaxDailyRequests = 120
	defaultVoiceMaxDailyBytes    = 50 << 20 // 50 MiB/day per workspace
)

// ExplainController serves Wave 4.1 CodeRabbit Explain endpoints:
// immutable snapshots (max 25/PR), AST semantic diffs, 5-stage Change Stack layers,
// snapshot-pinned range-anchored Q&A with 3-kind traces & voice transcription,
// and strict acting-user-OAuth live review drafts, thread resolution & merge queue controls.
type ExplainController struct {
	repo               *database.Repository
	store              *explain.PostgresStore
	intelStore         *issues.PostgresIntelStore
	kbStore            *docdiscovery.PostgresKnowledgeRepoStore
	scmResolver        *apiservices.SCMContextResolver
	llmGw              *llm.Gateway
	ghAdv              *platformgithub.GitHubAdvancedService
	ghGraphQL          *platformgithub.GitHubGraphQLService
	httpClient         *http.Client
	voiceRedis         *redis.Client
	budgetLimiter      *llm.TokenBudgetLimiter
	voiceEndpoint      string
	voiceMaxDailyReqs  int
	voiceMaxDailyBytes int64
	voiceMu            sync.Mutex
	voiceDaily         map[uuid.UUID]voiceDayUsage
}

// NewExplainController constructs the Explain REST controller.
func NewExplainController(
	repo *database.Repository,
	scmResolver *apiservices.SCMContextResolver,
	llmGw *llm.Gateway,
) *ExplainController {
	var dbc *database.Client
	if repo != nil {
		dbc = repo.Client()
	}
	return &ExplainController{
		repo:               repo,
		store:              explain.NewPostgresStore(dbc),
		intelStore:         issues.NewPostgresIntelStore(dbc),
		kbStore:            docdiscovery.NewPostgresKnowledgeRepoStore(dbc),
		scmResolver:        scmResolver,
		llmGw:              llmGw,
		ghAdv:              platformgithub.NewGitHubAdvancedService(nil),
		ghGraphQL:          platformgithub.NewGitHubGraphQLService(nil),
		httpClient:         netguard.NewClient(30, netguard.Options{BlockPrivateNetworks: true}),
		voiceEndpoint:      "https://api.openai.com/v1/audio/transcriptions",
		voiceMaxDailyReqs:  defaultVoiceMaxDailyRequests,
		voiceMaxDailyBytes: defaultVoiceMaxDailyBytes,
		voiceDaily:         make(map[uuid.UUID]voiceDayUsage),
	}
}

// WithVoiceQuota configures distributed/in-memory daily voice STT quota & token metering per workspace (SEC-013).
func (c *ExplainController) WithVoiceQuota(rdb *redis.Client, budgetLimiter *llm.TokenBudgetLimiter, maxDailyReqs int, maxDailyBytes int64) *ExplainController {
	c.voiceRedis = rdb
	c.budgetLimiter = budgetLimiter
	if maxDailyReqs > 0 {
		c.voiceMaxDailyReqs = maxDailyReqs
	}
	if maxDailyBytes > 0 {
		c.voiceMaxDailyBytes = maxDailyBytes
	}
	return c
}

// SubRoutes mounts Explain endpoints relative to /{repositoryId}/{prNumber}/explain.
func (c *ExplainController) SubRoutes(pe *rbac.PolicyEngine) chi.Router {
	r := chi.NewRouter()
	wrap := func(action rbac.Action, fn http.HandlerFunc) http.Handler {
		if pe == nil {
			return fn
		}
		return rbac.RequirePolicy(pe, action, rbac.ResourceReviews)(fn)
	}

	r.Method(http.MethodGet, "/snapshots", wrap(rbac.ActionRead, c.handleListSnapshots))
	r.Method(http.MethodGet, "/snapshots/{snapshotId}", wrap(rbac.ActionRead, c.handleGetSnapshot))
	r.Method(http.MethodGet, "/preferences", wrap(rbac.ActionRead, c.handleGetPreferences))
	r.Method(http.MethodGet, "/threads", wrap(rbac.ActionRead, c.handleListThreads))
	r.Method(http.MethodGet, "/threads/{threadId}/messages", wrap(rbac.ActionRead, c.handleListMessages))
	r.Method(http.MethodGet, "/draft-reviews", wrap(rbac.ActionRead, c.handleGetDraftReview))
	r.Method(http.MethodGet, "/merge-status", wrap(rbac.ActionRead, c.handleGetMergeStatus))

	r.Method(http.MethodPost, "/snapshots", wrap(rbac.ActionUpdate, c.handleCompileSnapshot))
	r.Method(http.MethodPost, "/snapshots/{snapshotId}/regenerate", wrap(rbac.ActionUpdate, c.handleRegenerateSnapshot))
	r.Method(http.MethodPut, "/preferences", wrap(rbac.ActionRead, c.handleSavePreferences))
	r.Method(http.MethodPost, "/viewed-files", wrap(rbac.ActionRead, c.handleToggleViewedFile))
	r.Method(http.MethodPost, "/threads", wrap(rbac.ActionUpdate, c.handleCreateThread))
	r.Method(http.MethodPost, "/threads/{threadId}/messages", wrap(rbac.ActionUpdate, c.handleSendMessage))
	r.Method(http.MethodPost, "/threads/{threadId}/stop", wrap(rbac.ActionUpdate, c.handleStopGeneration))
	r.Method(http.MethodPost, "/voice/transcribe", wrap(rbac.ActionUpdate, c.handleVoiceTranscribe))
	r.Method(http.MethodPut, "/draft-reviews", wrap(rbac.ActionUpdate, c.handleUpsertDraftReview))
	r.Method(http.MethodPost, "/draft-reviews/submit", wrap(rbac.ActionUpdate, c.handleSubmitDraftReview))
	r.Method(http.MethodPost, "/comments/image", wrap(rbac.ActionUpdate, c.handleValidateCommentImage))
	r.Method(http.MethodPost, "/threads/resolve", wrap(rbac.ActionUpdate, c.handleResolveProviderThread))
	r.Method(http.MethodPost, "/merge", wrap(rbac.ActionUpdate, c.handleMergePR))
	r.Method(http.MethodPost, "/mark-ready", wrap(rbac.ActionUpdate, c.handleMarkReady))

	return r
}

// Routes mounts Explain workspace endpoints protected by RBAC.
func (c *ExplainController) Routes(pe *rbac.PolicyEngine) chi.Router {
	r := chi.NewRouter()
	wrap := func(action rbac.Action, fn http.HandlerFunc) http.Handler {
		if pe == nil {
			return fn
		}
		return rbac.RequirePolicy(pe, action, rbac.ResourceReviews)(fn)
	}

	// Read endpoints
	r.Method(http.MethodGet, "/{repositoryId}/{prNumber}/explain/snapshots", wrap(rbac.ActionRead, c.handleListSnapshots))
	r.Method(http.MethodGet, "/{repositoryId}/{prNumber}/explain/snapshots/{snapshotId}", wrap(rbac.ActionRead, c.handleGetSnapshot))
	r.Method(http.MethodGet, "/{repositoryId}/{prNumber}/explain/preferences", wrap(rbac.ActionRead, c.handleGetPreferences))
	r.Method(http.MethodGet, "/{repositoryId}/{prNumber}/explain/threads", wrap(rbac.ActionRead, c.handleListThreads))
	r.Method(http.MethodGet, "/{repositoryId}/{prNumber}/explain/threads/{threadId}/messages", wrap(rbac.ActionRead, c.handleListMessages))
	r.Method(http.MethodGet, "/{repositoryId}/{prNumber}/explain/draft-reviews", wrap(rbac.ActionRead, c.handleGetDraftReview))
	r.Method(http.MethodGet, "/{repositoryId}/{prNumber}/explain/merge-status", wrap(rbac.ActionRead, c.handleGetMergeStatus))

	// Write / generation / user-OAuth live SCM actions
	r.Method(http.MethodPost, "/{repositoryId}/{prNumber}/explain/snapshots", wrap(rbac.ActionUpdate, c.handleCompileSnapshot))
	r.Method(http.MethodPost, "/{repositoryId}/{prNumber}/explain/snapshots/{snapshotId}/regenerate", wrap(rbac.ActionUpdate, c.handleRegenerateSnapshot))
	r.Method(http.MethodPut, "/{repositoryId}/{prNumber}/explain/preferences", wrap(rbac.ActionRead, c.handleSavePreferences))
	r.Method(http.MethodPost, "/{repositoryId}/{prNumber}/explain/viewed-files", wrap(rbac.ActionRead, c.handleToggleViewedFile))
	r.Method(http.MethodPost, "/{repositoryId}/{prNumber}/explain/threads", wrap(rbac.ActionUpdate, c.handleCreateThread))
	r.Method(http.MethodPost, "/{repositoryId}/{prNumber}/explain/threads/{threadId}/messages", wrap(rbac.ActionUpdate, c.handleSendMessage))
	r.Method(http.MethodPost, "/{repositoryId}/{prNumber}/explain/threads/{threadId}/stop", wrap(rbac.ActionUpdate, c.handleStopGeneration))
	r.Method(http.MethodPost, "/{repositoryId}/{prNumber}/explain/voice/transcribe", wrap(rbac.ActionUpdate, c.handleVoiceTranscribe))
	r.Method(http.MethodPut, "/{repositoryId}/{prNumber}/explain/draft-reviews", wrap(rbac.ActionUpdate, c.handleUpsertDraftReview))
	r.Method(http.MethodPost, "/{repositoryId}/{prNumber}/explain/draft-reviews/submit", wrap(rbac.ActionUpdate, c.handleSubmitDraftReview))
	r.Method(http.MethodPost, "/{repositoryId}/{prNumber}/explain/comments/image", wrap(rbac.ActionUpdate, c.handleValidateCommentImage))
	r.Method(http.MethodPost, "/{repositoryId}/{prNumber}/explain/threads/resolve", wrap(rbac.ActionUpdate, c.handleResolveProviderThread))
	r.Method(http.MethodPost, "/{repositoryId}/{prNumber}/explain/merge", wrap(rbac.ActionUpdate, c.handleMergePR))
	r.Method(http.MethodPost, "/{repositoryId}/{prNumber}/explain/mark-ready", wrap(rbac.ActionUpdate, c.handleMarkReady))

	return r
}

func parseExplainRouteParams(w http.ResponseWriter, r *http.Request) (uuid.UUID, int, bool) {
	repoID, err := uuid.Parse(strings.TrimSpace(chi.URLParam(r, "repositoryId")))
	if err != nil || repoID == uuid.Nil {
		writeJSONError(w, r, http.StatusBadRequest, "valid repositoryId is required", err)
		return uuid.Nil, 0, false
	}
	prNum, err := strconv.Atoi(strings.TrimSpace(chi.URLParam(r, "prNumber")))
	if err != nil || prNum <= 0 {
		writeJSONError(w, r, http.StatusBadRequest, "positive prNumber is required", err)
		return uuid.Nil, 0, false
	}
	return repoID, prNum, true
}

// resolveUserOAuthToken retrieves ONLY the acting user's personal SCM OAuth token.
// Never falls back to an organization-wide GitHub App installation token.
func (c *ExplainController) resolveUserOAuthToken(ctx context.Context, wsID, userID uuid.UUID, provider string) (string, string, error) {
	if c.repo == nil {
		return "", "", errors.New("repository store unavailable")
	}
	return c.repo.GetUserSCMOAuthToken(ctx, wsID, userID, provider)
}

func (c *ExplainController) resolveLivePRMetadata(ctx context.Context, wsID, repoID uuid.UUID, prNum int) (provider, repoNS, liveHeadSHA, baseSHA string, isPublic, isDraft bool, mergeable *bool, mergeState string) {
	provider = "github"
	if c.repo != nil {
		if tracked, err := c.repo.GetTrackedRepositoryByID(ctx, wsID, repoID); err == nil && tracked != nil {
			provider = strings.ToLower(string(tracked.Provider))
			repoNS = tracked.NamespacePath
		}
		if res, err := c.repo.ListPullRequestExecutions(ctx, wsID, models.PullRequestExecutionFilter{
			RepositoryID:      &repoID,
			PullRequestNumber: &prNum,
			Limit:             1,
		}); err == nil && res != nil && len(res.Data) > 0 {
			liveHeadSHA = res.Data[0].HeadSHA
			baseSHA = res.Data[0].BaseSHA
		}
	}
	if c.scmResolver != nil {
		if scmCtx, err := c.scmResolver.Resolve(ctx, wsID, repoID); err == nil && scmCtx != nil && scmCtx.Adapter != nil {
			if prDetails, prErr := scmCtx.Adapter.GetPullRequestByNumber(ctx, scmCtx.OrgData, &scmCtx.Descriptor, prNum); prErr == nil && prDetails != nil {
				if prDetails.HeadSHA != "" {
					liveHeadSHA = prDetails.HeadSHA
				} else if prDetails.Head.SHA != "" {
					liveHeadSHA = prDetails.Head.SHA
				}
				if prDetails.BaseSHA != "" {
					baseSHA = prDetails.BaseSHA
				} else if prDetails.Base.SHA != "" {
					baseSHA = prDetails.Base.SHA
				}
				isDraft = prDetails.IsDraft
			}
			if repoInfo, rErr := scmCtx.Adapter.FindRepositoryByName(ctx, scmCtx.OrgData, scmCtx.Descriptor.Name); rErr == nil && repoInfo != nil {
				isPublic = !(repoInfo.IsPrivate || repoInfo.Private)
			} else {
				isPublic = true
			}
			// Check GitHub live mergeability if token is present
			if provider == "github" {
				if tok, _ := scmCtx.OrgData.IntegrationCredentials["token"].(string); tok != "" && c.ghAdv != nil {
					if m, mErr := c.ghAdv.CheckMergeability(ctx, tok, scmCtx.Descriptor.Owner, scmCtx.Descriptor.Name, prNum); mErr == nil && m != nil {
						mergeable = m.Mergeable
						mergeState = m.MergeableState
					}
				}
			}
		}
	}
	return
}

func (c *ExplainController) handleListSnapshots(w http.ResponseWriter, r *http.Request) {
	wsID, profile, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	repoID, prNum, ok := parseExplainRouteParams(w, r)
	if !ok {
		return
	}
	if c.store == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "explain store unavailable", nil)
		return
	}
	snaps, err := c.store.ListSnapshots(r.Context(), wsID, repoID, prNum)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed listing explain snapshots", err)
		return
	}
	provider, _, liveHeadSHA, _, isPublic, _, _, _ := c.resolveLivePRMetadata(r.Context(), wsID, repoID, prNum)
	if len(snaps) > 0 && snaps[0].Provider != "" {
		provider = snaps[0].Provider
	}
	userTok, userLogin, _ := c.resolveUserOAuthToken(r.Context(), wsID, profile.ID, provider)
	viewed, _ := c.store.ListViewedFiles(r.Context(), wsID, profile.ID, repoID, prNum)
	prefs, _ := c.store.GetUserPreferences(r.Context(), wsID, profile.ID)

	writePlatformJSON(w, http.StatusOK, map[string]any{
		"snapshots":         snaps,
		"maxSnapshots":      explain.MaxSnapshotsPerPR,
		"liveHeadSha":       liveHeadSHA,
		"isPublicRepo":      isPublic,
		"capabilities":      explain.CapabilitiesForProvider(provider),
		"hasPersonalOAuth":  userTok != "",
		"oauthAccountLogin": userLogin,
		"viewedFiles":       viewed,
		"preferences":       prefs,
	})
}

func (c *ExplainController) handleGetSnapshot(w http.ResponseWriter, r *http.Request) {
	wsID, _, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	repoID, prNum, ok := parseExplainRouteParams(w, r)
	if !ok {
		return
	}
	snapID, err := uuid.Parse(strings.TrimSpace(chi.URLParam(r, "snapshotId")))
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "valid snapshotId is required", err)
		return
	}
	if c.store == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "explain store unavailable", nil)
		return
	}
	snap, err := c.store.GetSnapshot(r.Context(), wsID, snapID)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed loading explain snapshot", err)
		return
	}
	if snap == nil || snap.RepositoryID != repoID || snap.PullNumber != prNum {
		writeJSONError(w, r, http.StatusNotFound, "explain snapshot not found", nil)
		return
	}
	_, _, liveHeadSHA, _, _, isDraft, mergeable, mergeState := c.resolveLivePRMetadata(r.Context(), wsID, repoID, prNum)
	stale := liveHeadSHA != "" && snap.HeadSHA != "" && liveHeadSHA != snap.HeadSHA

	writePlatformJSON(w, http.StatusOK, map[string]any{
		"snapshot":     snap,
		"capabilities": explain.CapabilitiesForProvider(snap.Provider),
		"freshness": map[string]any{
			"liveHeadSha":        liveHeadSHA,
			"snapshotHeadSha":    snap.HeadSHA,
			"stale":              stale,
			"staticSnapshotOnly": explain.CapabilitiesForProvider(snap.Provider).StaticSnapshotOnly,
		},
		"liveMergeability": map[string]any{
			"isDraft":        isDraft,
			"mergeable":      mergeable,
			"mergeableState": mergeState,
		},
	})
}

type compileSnapshotRequest struct {
	ReviewRunID      string                      `json:"reviewRunId"`
	HeadSHA          string                      `json:"headSha"`
	BaseSHA          string                      `json:"baseSha"`
	IgnoreWhitespace bool                        `json:"ignoreWhitespace"`
	IgnoreGlobs      []string                    `json:"ignoreGlobs"`
	Files            []explain.SemanticFileInput `json:"files"`
}

func (c *ExplainController) compileAndSaveSnapshot(
	ctx context.Context,
	wsID, repoID uuid.UUID,
	prNum int,
	body compileSnapshotRequest,
) (*explain.ExplainSnapshot, error) {
	provider, _, liveHeadSHA, liveBaseSHA, isPublic, _, _, _ := c.resolveLivePRMetadata(ctx, wsID, repoID, prNum)
	headSHA := strings.TrimSpace(body.HeadSHA)
	if headSHA == "" {
		headSHA = liveHeadSHA
	}
	if headSHA == "" {
		headSHA = "HEAD"
	}
	baseSHA := strings.TrimSpace(body.BaseSHA)
	if baseSHA == "" {
		baseSHA = liveBaseSHA
	}

	// Pull real files from SCM if caller did not submit inline file blobs
	files := body.Files
	if len(files) == 0 && c.scmResolver != nil {
		if scmCtx, err := c.scmResolver.Resolve(ctx, wsID, repoID); err == nil && scmCtx != nil && scmCtx.Adapter != nil {
			if prFiles, fErr := scmCtx.Adapter.GetFilesByPullRequestId(ctx, scmCtx.OrgData, &scmCtx.Descriptor, prNum); fErr == nil {
				paths := make([]string, 0, len(prFiles))
				for _, pf := range prFiles {
					if pf != nil {
						paths = append(paths, pf.Filename)
					}
				}
				var headContents, baseContents map[string]*scmTypes.RepositoryFile
				if len(paths) > 0 && len(paths) <= 40 {
					if headSHA != "" && headSHA != "HEAD" {
						headContents, _ = scmCtx.Adapter.GetRepositoryContentBatch(ctx, scmCtx.OrgData, scmCtx.Descriptor, paths, headSHA)
					}
					if baseSHA != "" {
						baseContents, _ = scmCtx.Adapter.GetRepositoryContentBatch(ctx, scmCtx.OrgData, scmCtx.Descriptor, paths, baseSHA)
					}
				}
				for _, pf := range prFiles {
					if pf == nil {
						continue
					}
					item := explain.SemanticFileInput{
						FilePath: pf.Filename,
						Patch:    pf.Patch,
						Status:   pf.Status,
					}
					if hc, ok := headContents[pf.Filename]; ok && hc != nil {
						item.NewContent = hc.Content
					}
					if bc, ok := baseContents[pf.Filename]; ok && bc != nil {
						item.OldContent = bc.Content
					}
					files = append(files, item)
				}
			}
		}
	}

	// Pull real review findings & prior layer title hints
	var findings []models.CodeFinding
	reviewRunID := uuid.New()
	if parsed, err := uuid.Parse(strings.TrimSpace(body.ReviewRunID)); err == nil && parsed != uuid.Nil {
		reviewRunID = parsed
	} else if c.repo != nil {
		if execs, err := c.repo.ListPullRequestExecutions(ctx, wsID, models.PullRequestExecutionFilter{
			RepositoryID:      &repoID,
			PullRequestNumber: &prNum,
			Limit:             1,
		}); err == nil && execs != nil && len(execs.Data) > 0 {
			reviewRunID = execs.Data[0].UUID
		}
	}
	if c.repo != nil && reviewRunID != uuid.Nil {
		findings, _ = c.repo.GetReviewFindings(ctx, reviewRunID, wsID)
	}

	priorTitles := make(map[string]string)
	if existing, err := c.store.ListSnapshots(ctx, wsID, repoID, prNum); err == nil && len(existing) > 0 {
		if latest, lErr := c.store.GetSnapshot(ctx, wsID, existing[0].ID); lErr == nil && latest != nil {
			for _, l := range latest.Layers {
				priorTitles[l.CohortName] = l.Title
			}
		}
	}

	snap := explain.CompileChangeStack(explain.CompileInput{
		WorkspaceID:      wsID,
		RepositoryID:     repoID,
		Provider:         provider,
		PullNumber:       prNum,
		ReviewRunID:      reviewRunID,
		HeadSHA:          headSHA,
		BaseSHA:          baseSHA,
		IsPublicRepo:     isPublic,
		IgnoreWhitespace: body.IgnoreWhitespace,
		IgnoreGlobs:      body.IgnoreGlobs,
		Files:            files,
		Findings:         findings,
		PriorLayerTitles: priorTitles,
	})
	return c.store.SaveSnapshot(ctx, snap)
}

func (c *ExplainController) handleCompileSnapshot(w http.ResponseWriter, r *http.Request) {
	wsID, _, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	repoID, prNum, ok := parseExplainRouteParams(w, r)
	if !ok {
		return
	}
	if c.store == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "explain store unavailable", nil)
		return
	}

	var body compileSnapshotRequest
	if r.ContentLength > 0 {
		if !decodeBoundedJSON(w, r, &body, 4<<20) {
			return
		}
	}

	saved, err := c.compileAndSaveSnapshot(r.Context(), wsID, repoID, prNum, body)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed persisting explain snapshot", err)
		return
	}
	writePlatformJSON(w, http.StatusCreated, map[string]any{
		"snapshot":     saved,
		"capabilities": explain.CapabilitiesForProvider(saved.Provider),
	})
}

func (c *ExplainController) handleRegenerateSnapshot(w http.ResponseWriter, r *http.Request) {
	wsID, _, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	repoID, prNum, ok := parseExplainRouteParams(w, r)
	if !ok {
		return
	}
	snapID, err := uuid.Parse(strings.TrimSpace(chi.URLParam(r, "snapshotId")))
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "valid snapshotId is required", err)
		return
	}
	var body struct {
		Mode             string `json:"mode"` // summary_only | graph_refresh | full
		Granularity      string `json:"granularity"`
		ExtraNotes       string `json:"extraNotes"`
		IgnoreWhitespace bool   `json:"ignoreWhitespace"`
	}
	if r.ContentLength > 0 {
		if !decodeBoundedJSON(w, r, &body, 32<<10) {
			return
		}
	}
	mode := strings.ToLower(strings.TrimSpace(body.Mode))
	if mode == "" {
		mode = "summary_only"
	}
	if c.store == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "explain store unavailable", nil)
		return
	}
	snap, err := c.store.GetSnapshot(r.Context(), wsID, snapID)
	if err != nil || snap == nil || snap.RepositoryID != repoID || snap.PullNumber != prNum {
		writeJSONError(w, r, http.StatusNotFound, "explain snapshot not found", err)
		return
	}

	switch mode {
	case "summary_only":
		// Regenerate layer & overview summaries in place from real AST entities/range complexities (and LLM when configured),
		// keeping snapshotId, share URLs, and pinned chat threads intact.
		diffByPath := make(map[string]explain.FileSemanticDiff, len(snap.SemanticDiffs))
		for _, sd := range snap.SemanticDiffs {
			diffByPath[sd.FilePath] = sd
		}
		var layerDescriptions []string
		for i := range snap.Layers {
			fileSet := make(map[string]bool)
			var entLabels []string
			for _, r := range snap.Layers[i].FileRanges {
				fileSet[r.FilePath] = true
				for _, ent := range diffByPath[r.FilePath].Entities {
					if ent.State != explain.EntityUnchanged {
						entLabels = append(entLabels, fmt.Sprintf("%s (%s)", ent.Name, ent.State))
					}
				}
			}
			if len(entLabels) > 8 {
				entLabels = entLabels[:8]
			}
			summary := fmt.Sprintf("Covers %d file(s) across %d range(s) in **%s**.", len(fileSet), len(snap.Layers[i].FileRanges), snap.Layers[i].Title)
			if len(entLabels) > 0 {
				summary += " Changed entities: " + strings.Join(entLabels, ", ") + "."
			}
			if strings.TrimSpace(body.ExtraNotes) != "" {
				summary += " Note: " + strings.TrimSpace(body.ExtraNotes)
			}
			snap.Layers[i].SummaryMD = summary
			layerDescriptions = append(layerDescriptions, fmt.Sprintf("- Layer %d (%s): %s", snap.Layers[i].LayerIndex, snap.Layers[i].Title, summary))
		}
		// Synthesize enriched overview via workspace LLM when available.
		if c.llmGw != nil && c.llmGw.Engine() != nil {
			if slot, slotErr := resolveWorkspaceModelSlot(r.Context(), c.repo, c.llmGw, wsID, "", ""); slotErr == nil && slot != nil {
				if runner, rErr := c.llmGw.Engine().BuildAgentRunner(*slot); rErr == nil && runner != nil {
					prompt := fmt.Sprintf("Summarize PR #%d (%s) at %s across these layers:\n%s\nGranularity: %s\nExtra instructions: %s",
						prNum, snap.ReadinessBand, snap.HeadSHA, strings.Join(layerDescriptions, "\n"), nonEmptyExplainStr(body.Granularity, "detailed"), body.ExtraNotes)
					if res, runErr := runner.Run(r.Context(), contracts.AgentSpec{
						ID:           "explain-summary-regen",
						AgentName:    "explain-summary-regen",
						SystemPrompt: "You are ScanDrix Explain. Summarize ONLY from the provided layer & entity facts in concise Markdown.",
						MaxSteps:     1,
					}, contracts.AgentRunInput{Prompt: prompt}, contracts.ToolContext{Context: r.Context()}); runErr == nil && res != nil {
						if txt := strings.TrimSpace(harnessDomain.FinalText(res)); txt != "" {
							snap.OverviewSummaryMD = txt
						}
					}
				}
			}
		}
		if err := c.store.UpdateSnapshotSummariesInPlace(r.Context(), snap); err != nil {
			writeJSONError(w, r, http.StatusInternalServerError, "failed regenerating snapshot summaries", err)
			return
		}
		writePlatformJSON(w, http.StatusOK, map[string]any{"snapshot": snap, "mode": "summary_only", "updatedInPlace": true})

	case "graph_refresh":
		// Re-run Change Stack compiler over existing semantic diffs & findings, updating snapshot in place.
		files := make([]explain.SemanticFileInput, 0, len(snap.SemanticDiffs))
		for _, sd := range snap.SemanticDiffs {
			files = append(files, explain.SemanticFileInput{
				FilePath:   sd.FilePath,
				OldPath:    sd.OldPath,
				OldContent: sd.OldContent,
				NewContent: sd.NewContent,
				Patch:      sd.Patch,
			})
		}
		var findings []models.CodeFinding
		if c.repo != nil && snap.ReviewRunID != uuid.Nil {
			findings, _ = c.repo.GetReviewFindings(r.Context(), snap.ReviewRunID, wsID)
		}
		recompiled := explain.CompileChangeStack(explain.CompileInput{
			WorkspaceID:      wsID,
			RepositoryID:     repoID,
			Provider:         snap.Provider,
			PullNumber:       prNum,
			ReviewRunID:      snap.ReviewRunID,
			HeadSHA:          snap.HeadSHA,
			BaseSHA:          snap.BaseSHA,
			IsPublicRepo:     snap.IsPublicRepo,
			IgnoreWhitespace: body.IgnoreWhitespace,
			Files:            files,
			Findings:         findings,
		})
		recompiled.ID = snap.ID
		recompiled.CreatedAt = snap.CreatedAt
		saved, sErr := c.store.SaveSnapshot(r.Context(), recompiled)
		if sErr != nil {
			writeJSONError(w, r, http.StatusInternalServerError, "failed refreshing Change Stack graph", sErr)
			return
		}
		writePlatformJSON(w, http.StatusOK, map[string]any{"snapshot": saved, "mode": "graph_refresh", "updatedInPlace": true})

	case "full":
		saved, cErr := c.compileAndSaveSnapshot(r.Context(), wsID, repoID, prNum, compileSnapshotRequest{
			HeadSHA:          snap.HeadSHA,
			BaseSHA:          snap.BaseSHA,
			IgnoreWhitespace: body.IgnoreWhitespace,
		})
		if cErr != nil {
			writeJSONError(w, r, http.StatusInternalServerError, "failed recompiling explain snapshot", cErr)
			return
		}
		writePlatformJSON(w, http.StatusOK, map[string]any{"snapshot": saved, "mode": "full", "updatedInPlace": false})

	default:
		writeJSONError(w, r, http.StatusBadRequest, "mode must be summary_only, graph_refresh, or full", nil)
	}
}

func (c *ExplainController) handleGetPreferences(w http.ResponseWriter, r *http.Request) {
	wsID, profile, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	if c.store == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "explain store unavailable", nil)
		return
	}
	prefs, err := c.store.GetUserPreferences(r.Context(), wsID, profile.ID)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed loading explain preferences", err)
		return
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{"preferences": prefs})
}

func (c *ExplainController) handleSavePreferences(w http.ResponseWriter, r *http.Request) {
	wsID, profile, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	var body explain.ExplainUserPreferences
	if !decodeBoundedJSON(w, r, &body, 32<<10) {
		return
	}
	body.WorkspaceID = wsID
	body.UserID = profile.ID
	if body.DiffMode != "semantic" && body.DiffMode != "line" {
		body.DiffMode = "semantic"
	}
	if body.DiffLayout != "split" && body.DiffLayout != "unified" {
		body.DiffLayout = "split"
	}
	if body.CollapseComplexity != "none" && body.CollapseComplexity != "low" && body.CollapseComplexity != "low_and_medium" {
		body.CollapseComplexity = "low"
	}
	saved, err := c.store.SaveUserPreferences(r.Context(), body)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed saving explain preferences", err)
		return
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{"preferences": saved})
}
