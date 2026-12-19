package controllers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	apiservices "github.com/scandrix/backend/internal/api/services"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/enterprise/rbac"
	sandboxContracts "github.com/scandrix/backend/internal/sandbox/contracts"
	"github.com/scandrix/backend/internal/security/kms"
	"github.com/scandrix/backend/internal/storage"
	"github.com/scandrix/backend/internal/verify"
	"github.com/scandrix/backend/pkg/models"
)

type verifyRunLifecycleStore interface {
	CreateRun(ctx context.Context, run verify.VerifyRun) (*verify.VerifyRun, error)
	GetRunWithExecutions(ctx context.Context, wsID, runID uuid.UUID, mediaStore storage.RawMediaStorage) (*verify.VerifyRun, []verify.ScenarioExecution, error)
	SaveScenarioExecution(ctx context.Context, exec verify.ScenarioExecution) (*verify.ScenarioExecution, error)
	RecordOrDedupFinding(ctx context.Context, finding verify.VerifyFinding) (*verify.VerifyFinding, error)
	UpdateRunState(ctx context.Context, workspaceID, runID uuid.UUID, stage verify.VerifyStage, outcome verify.VerifyOutcome, actionsUsed int, errSummary string) error
}

type verifyOutboxWriter interface {
	InsertOutboxEvent(ctx context.Context, event *models.OutboxRecord) error
}

// VerifyController serves Wave 6.2 CodeRabbit Verify endpoints:
// Repository Verify Configs, Coding Environment Verify Spec (KMS-sealed env secrets),
// User Journeys + Auto-Discovery, Cron Schedules, Verify Runs + Scenario Executions + 5-min CMEK Media Presign,
// and Cross-Run Deduplicated Bugs & Blockers.
type VerifyController struct {
	repo        *database.Repository
	store       *verify.PostgresStore
	runStore    verifyRunLifecycleStore
	outbox      verifyOutboxWriter
	scmResolver *apiservices.SCMContextResolver
	sandboxProv sandboxContracts.ISandboxProvider
	mediaStore  storage.RawMediaStorage
	kmsRouter   *kms.TenantKMSRouter
}

// NewVerifyController constructs the Verify REST controller.
func NewVerifyController(
	repo *database.Repository,
	scmResolver *apiservices.SCMContextResolver,
	sandboxProv sandboxContracts.ISandboxProvider,
	mediaStore storage.RawMediaStorage,
	kmsRouter *kms.TenantKMSRouter,
) *VerifyController {
	var dbc *database.Client
	if repo != nil {
		dbc = repo.Client()
	}
	st := verify.NewPostgresStore(dbc)
	c := &VerifyController{
		repo:        repo,
		store:       st,
		scmResolver: scmResolver,
		sandboxProv: sandboxProv,
		mediaStore:  mediaStore,
		kmsRouter:   kmsRouter,
	}
	if st != nil {
		c.runStore = st
	}
	if repo != nil {
		c.outbox = repo
	}
	return c
}

// WithVerifyTestOverrides overrides the run store and outbox writer for controller unit tests.
func (c *VerifyController) WithVerifyTestOverrides(runStore verifyRunLifecycleStore, outbox verifyOutboxWriter) *VerifyController {
	if c != nil {
		if runStore != nil {
			c.runStore = runStore
		}
		if outbox != nil {
			c.outbox = outbox
		}
	}
	return c
}

func (c *VerifyController) runBackend() verifyRunLifecycleStore {
	if c.runStore != nil {
		return c.runStore
	}
	if c.store != nil {
		return c.store
	}
	return nil
}

// Routes mounts CodeRabbit Verify endpoints under /verify.
func (c *VerifyController) Routes(pe *rbac.PolicyEngine) chi.Router {
	r := chi.NewRouter()
	wrap := func(action rbac.Action, res rbac.Resource, fn http.HandlerFunc) http.Handler {
		if pe == nil {
			return fn
		}
		return rbac.RequirePolicy(pe, action, res)(fn)
	}

	r.Method(http.MethodGet, "/status", wrap(rbac.ActionRead, rbac.ResourceReviews, c.handleGetStatus))
	r.Method(http.MethodPost, "/target-env", wrap(rbac.ActionManage, rbac.ResourceWorkspace, c.handleUpsertTargetEnv))
	r.Method(http.MethodGet, "/config/{repositoryId}", wrap(rbac.ActionRead, rbac.ResourceReviews, c.handleGetRepoConfig))
	r.Method(http.MethodPut, "/config/{repositoryId}", wrap(rbac.ActionManage, rbac.ResourceWorkspace, c.handleUpsertRepoConfig))
	r.Method(http.MethodPut, "/environments/{envId}/verify-spec", wrap(rbac.ActionManage, rbac.ResourceWorkspace, c.handleUpdateEnvSpec))

	r.Method(http.MethodGet, "/journeys", wrap(rbac.ActionRead, rbac.ResourceReviews, c.handleListJourneys))
	r.Method(http.MethodPost, "/journeys", wrap(rbac.ActionUpdate, rbac.ResourceReviews, c.handleUpsertJourney))
	r.Method(http.MethodPost, "/journeys/discover", wrap(rbac.ActionUpdate, rbac.ResourceReviews, c.handleDiscoverJourneys))
	r.Method(http.MethodDelete, "/journeys/{journeyId}", wrap(rbac.ActionUpdate, rbac.ResourceReviews, c.handleDeleteJourney))

	r.Method(http.MethodGet, "/schedules", wrap(rbac.ActionRead, rbac.ResourceReviews, c.handleListSchedules))
	r.Method(http.MethodPost, "/schedules", wrap(rbac.ActionManage, rbac.ResourceWorkspace, c.handleUpsertSchedule))
	r.Method(http.MethodDelete, "/schedules/{scheduleId}", wrap(rbac.ActionManage, rbac.ResourceWorkspace, c.handleDeleteSchedule))

	r.Method(http.MethodGet, "/runs", wrap(rbac.ActionRead, rbac.ResourceReviews, c.handleListRuns))
	r.Method(http.MethodPost, "/runs", wrap(rbac.ActionUpdate, rbac.ResourceReviews, c.handleCreateRun))
	r.Method(http.MethodGet, "/runs/{runId}", wrap(rbac.ActionRead, rbac.ResourceReviews, c.handleGetRun))
	r.Method(http.MethodPost, "/runs/{runId}/executions", wrap(rbac.ActionUpdate, rbac.ResourceReviews, c.handleRecordExecution))

	r.Method(http.MethodGet, "/scenarios", wrap(rbac.ActionRead, rbac.ResourceReviews, c.handleListScenarios))
	r.Method(http.MethodPost, "/scenarios", wrap(rbac.ActionUpdate, rbac.ResourceReviews, c.handleUpsertScenario))

	r.Method(http.MethodGet, "/findings", wrap(rbac.ActionRead, rbac.ResourceReviews, c.handleListFindings))
	r.Method(http.MethodPatch, "/findings/{findingId}", wrap(rbac.ActionUpdate, rbac.ResourceReviews, c.handleUpdateFindingStatus))

	return r
}

func (c *VerifyController) requireStoreAndActor(w http.ResponseWriter, r *http.Request) (uuid.UUID, uuid.UUID, bool) {
	wsID, profile, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return uuid.Nil, uuid.Nil, false
	}
	if c.store == nil && c.runStore == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "verify store unavailable", nil)
		return uuid.Nil, uuid.Nil, false
	}
	return wsID, profile.ID, true
}

func (c *VerifyController) resolveVerifyRepositoryID(ctx context.Context, wsID uuid.UUID, raw string) (uuid.UUID, bool) {
	if c.repo == nil {
		return uuid.Nil, false
	}
	return c.repo.ResolveTrackedRepositoryIDByIdentifier(ctx, wsID, raw)
}

func (c *VerifyController) handleGetRepoConfig(w http.ResponseWriter, r *http.Request) {
	wsID, _, ok := c.requireStoreAndActor(w, r)
	if !ok {
		return
	}
	rawRepoID := chi.URLParam(r, "repositoryId")
	repoID, found := c.resolveVerifyRepositoryID(r.Context(), wsID, rawRepoID)
	if !found {
		writePlatformJSON(w, http.StatusOK, map[string]any{"config": nil})
		return
	}
	cfg, err := c.store.GetRepoConfig(r.Context(), wsID, repoID)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed loading verify config", err)
		return
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{"config": cfg})
}

func (c *VerifyController) handleUpsertRepoConfig(w http.ResponseWriter, r *http.Request) {
	wsID, _, ok := c.requireStoreAndActor(w, r)
	if !ok {
		return
	}
	repoID, found := c.resolveVerifyRepositoryID(r.Context(), wsID, chi.URLParam(r, "repositoryId"))
	if !found {
		writeJSONError(w, r, http.StatusBadRequest, "invalid repositoryId", nil)
		return
	}
	var cfg verify.VerifyRepoConfig
	if !decodeBoundedJSON(w, r, &cfg, 128<<10) {
		return
	}
	cfg.WorkspaceID = wsID
	cfg.RepositoryID = repoID
	saved, err := c.store.UpsertRepoConfig(r.Context(), cfg)
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, err.Error(), err)
		return
	}
	writePlatformJSON(w, http.StatusOK, saved)
}

func (c *VerifyController) handleUpdateEnvSpec(w http.ResponseWriter, r *http.Request) {
	wsID, userID, ok := c.requireStoreAndActor(w, r)
	if !ok {
		return
	}
	envID, err := uuid.Parse(chi.URLParam(r, "envId"))
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid envId", err)
		return
	}
	var body struct {
		StartupInstructions string            `json:"startup_instructions"`
		HealthChecks        json.RawMessage   `json:"health_checks_json"`
		EnvVarsPlain        map[string]string `json:"env_vars_plain"`
		EnvSecrets          map[string]string `json:"env_secrets"`
	}
	if !decodeBoundedJSON(w, r, &body, 256<<10) {
		return
	}
	plainB, _ := json.Marshal(body.EnvVarsPlain)
	var encSecrets []byte
	if len(body.EnvSecrets) > 0 {
		rawSecretsB, _ := json.Marshal(body.EnvSecrets)
		if c.kmsRouter == nil {
			writeJSONError(w, r, http.StatusServiceUnavailable, "tenant KMS router unavailable to seal environment secrets", nil)
			return
		}
		sealed, encErr := kms.EncryptWithTenantKMS(r.Context(), c.kmsRouter, wsID, kms.PurposeVerifyEnvSecrets, string(rawSecretsB))
		if encErr != nil {
			writeJSONError(w, r, http.StatusInternalServerError, "failed encrypting environment secrets", encErr)
			return
		}
		encSecrets = []byte(sealed)
	}
	if err := c.store.UpdateEnvironmentVerifySpec(r.Context(), wsID, envID, userID, body.StartupInstructions, body.HealthChecks, plainB, encSecrets); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, err.Error(), err)
		return
	}
	writePlatformJSON(w, http.StatusOK, map[string]string{"status": "updated"})
}

func (c *VerifyController) handleListJourneys(w http.ResponseWriter, r *http.Request) {
	wsID, _, ok := c.requireStoreAndActor(w, r)
	if !ok {
		return
	}
	var repoID *uuid.UUID
	if raw := strings.TrimSpace(r.URL.Query().Get("repository_id")); raw != "" {
		if resolved, ok := c.resolveVerifyRepositoryID(r.Context(), wsID, raw); ok {
			repoID = &resolved
		}
	}
	journeys, err := c.store.ListJourneys(r.Context(), wsID, repoID)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed loading journeys", err)
		return
	}
	if journeys == nil {
		journeys = []verify.UserJourney{}
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{"journeys": journeys})
}

func (c *VerifyController) handleUpsertJourney(w http.ResponseWriter, r *http.Request) {
	wsID, userID, ok := c.requireStoreAndActor(w, r)
	if !ok {
		return
	}
	var j verify.UserJourney
	if !decodeBoundedJSON(w, r, &j, 256<<10) {
		return
	}
	j.WorkspaceID = wsID
	if j.CreatedBy == nil {
		j.CreatedBy = &userID
	}
	saved, err := c.store.UpsertJourney(r.Context(), j)
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, err.Error(), err)
		return
	}
	writePlatformJSON(w, http.StatusOK, saved)
}

func (c *VerifyController) handleDiscoverJourneys(w http.ResponseWriter, r *http.Request) {
	wsID, userID, ok := c.requireStoreAndActor(w, r)
	if !ok {
		return
	}
	var body struct {
		RepositoryID string   `json:"repository_id"`
		Branch       string   `json:"branch"`
		RoutePaths   []string `json:"route_paths"`
	}
	if !decodeBoundedJSON(w, r, &body, 128<<10) {
		return
	}
	repoID, okRepo := c.resolveVerifyRepositoryID(r.Context(), wsID, body.RepositoryID)
	if !okRepo {
		writeJSONError(w, r, http.StatusBadRequest, "valid repository_id required", nil)
		return
	}
	routes := body.RoutePaths
	if len(routes) == 0 && c.scmResolver != nil {
		if scmCtx, sErr := c.scmResolver.Resolve(r.Context(), wsID, repoID); sErr == nil && scmCtx != nil && scmCtx.Adapter != nil {
			branch := strings.TrimSpace(body.Branch)
			if branch == "" && scmCtx.Tracked != nil {
				branch = scmCtx.Tracked.DefaultBranch
			}
			if branch == "" {
				branch = "main"
			}
			if files, fErr := scmCtx.Adapter.GetRepositoryAllFiles(r.Context(), scmCtx.OrgData, scmCtx.Descriptor, branch, []string{"**/page.tsx", "**/routes/*.tsx"}, nil, 40); fErr == nil {
				for _, f := range files {
					p := strings.TrimSuffix(strings.TrimPrefix(f.Path, "src/app"), "/page.tsx")
					p = strings.TrimPrefix(p, "(app)")
					if p == "" {
						p = "/"
					}
					routes = append(routes, p)
				}
			}
		}
	}
	if len(routes) == 0 {
		routes = []string{"/"}
	}
	discovered := verify.DiscoverJourneysFromRoutes(wsID, repoID, &userID, routes)
	saved := make([]verify.UserJourney, 0, len(discovered))
	for _, j := range discovered {
		if item, uErr := c.store.UpsertJourney(r.Context(), j); uErr == nil {
			saved = append(saved, *item)
		}
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{"discovered": saved})
}

func (c *VerifyController) handleDeleteJourney(w http.ResponseWriter, r *http.Request) {
	wsID, _, ok := c.requireStoreAndActor(w, r)
	if !ok {
		return
	}
	jID, err := uuid.Parse(chi.URLParam(r, "journeyId"))
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid journeyId", err)
		return
	}
	if err := c.store.DeleteJourney(r.Context(), wsID, jID); err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed deleting journey", err)
		return
	}
	writePlatformJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}

func (c *VerifyController) handleListSchedules(w http.ResponseWriter, r *http.Request) {
	wsID, _, ok := c.requireStoreAndActor(w, r)
	if !ok {
		return
	}
	var repoID *uuid.UUID
	if raw := strings.TrimSpace(r.URL.Query().Get("repository_id")); raw != "" {
		if resolved, ok := c.resolveVerifyRepositoryID(r.Context(), wsID, raw); ok {
			repoID = &resolved
		}
	}
	scheds, err := c.store.ListSchedules(r.Context(), wsID, repoID)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed loading verify schedules", err)
		return
	}
	if scheds == nil {
		scheds = []verify.VerifySchedule{}
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{"schedules": scheds})
}

func (c *VerifyController) handleUpsertSchedule(w http.ResponseWriter, r *http.Request) {
	wsID, _, ok := c.requireStoreAndActor(w, r)
	if !ok {
		return
	}
	var sc verify.VerifySchedule
	if !decodeBoundedJSON(w, r, &sc, 128<<10) {
		return
	}
	sc.WorkspaceID = wsID
	saved, err := c.store.UpsertSchedule(r.Context(), sc)
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, err.Error(), err)
		return
	}
	writePlatformJSON(w, http.StatusOK, saved)
}

func (c *VerifyController) handleDeleteSchedule(w http.ResponseWriter, r *http.Request) {
	wsID, _, ok := c.requireStoreAndActor(w, r)
	if !ok {
		return
	}
	sID, err := uuid.Parse(chi.URLParam(r, "scheduleId"))
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid scheduleId", err)
		return
	}
	if err := c.store.DeleteSchedule(r.Context(), wsID, sID); err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed deleting schedule", err)
		return
	}
	writePlatformJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}

func (c *VerifyController) handleListRuns(w http.ResponseWriter, r *http.Request) {
	wsID, _, ok := c.requireStoreAndActor(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	var repoID *uuid.UUID
	if raw := strings.TrimSpace(q.Get("repository_id")); raw != "" {
		if resolved, ok := c.resolveVerifyRepositoryID(r.Context(), wsID, raw); ok {
			repoID = &resolved
		}
	}
	var prNum *int
	if raw := strings.TrimSpace(q.Get("pull_number")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			prNum = &n
		}
	}
	runs, err := c.store.ListRuns(r.Context(), wsID, repoID, prNum, 50)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed loading verify runs", err)
		return
	}
	if runs == nil {
		runs = []verify.VerifyRun{}
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{"runs": runs})
}

func (c *VerifyController) handleCreateRun(w http.ResponseWriter, r *http.Request) {
	wsID, userID, ok := c.requireStoreAndActor(w, r)
	if !ok {
		return
	}
	var run verify.VerifyRun
	if !decodeBoundedJSON(w, r, &run, 128<<10) {
		return
	}
	run.WorkspaceID = wsID
	if run.TriggeredByUserID == nil {
		run.TriggeredByUserID = &userID
	}
	if run.RunType == "" {
		run.RunType = "user_journey"
	}
	if run.TriggerSource == "" {
		run.TriggerSource = "manual_journey"
	}
	runStore := c.runBackend()
	if runStore == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "verify run store unavailable", nil)
		return
	}
	saved, err := runStore.CreateRun(r.Context(), run)
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, err.Error(), err)
		return
	}

	// Queue durable worker execution for non-CLI remote runs when DB outbox exists.
	if run.RunType != "local_cli" && c.outbox != nil {
		payload, _ := json.Marshal(map[string]any{
			"run_id":        saved.ID.String(),
			"workspace_id":  wsID.String(),
			"repository_id": saved.RepositoryID.String(),
		})
		outboxID := uuid.NewSHA1(uuid.NameSpaceOID, []byte("verify.run.requested:"+saved.ID.String()))
		if outErr := c.outbox.InsertOutboxEvent(r.Context(), &models.OutboxRecord{
			ID:          outboxID,
			WorkspaceID: wsID,
			EventType:   "verify.run.requested",
			Payload:     payload,
			Status:      models.OutboxPending,
		}); outErr != nil {
			_ = runStore.UpdateRunState(r.Context(), wsID, saved.ID, verify.StageDone, verify.OutcomeFailed, 0, "failed queueing verify run outbox event")
			writeJSONError(w, r, http.StatusInternalServerError, "failed queueing verify run outbox event", outErr)
			return
		}
	}
	writePlatformJSON(w, http.StatusCreated, saved)
}

func (c *VerifyController) handleGetRun(w http.ResponseWriter, r *http.Request) {
	wsID, _, ok := c.requireStoreAndActor(w, r)
	if !ok {
		return
	}
	runStore := c.runBackend()
	if runStore == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "verify run store unavailable", nil)
		return
	}
	runID, err := uuid.Parse(chi.URLParam(r, "runId"))
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid runId", err)
		return
	}
	run, execs, err := runStore.GetRunWithExecutions(r.Context(), wsID, runID, c.mediaStore)
	if err != nil {
		if errors.Is(err, verify.ErrRunNotFound) {
			writeJSONError(w, r, http.StatusNotFound, err.Error(), err)
			return
		}
		writeJSONError(w, r, http.StatusInternalServerError, "failed loading verify run", err)
		return
	}
	if execs == nil {
		execs = []verify.ScenarioExecution{}
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{"run": run, "executions": execs})
}

// handleRecordExecution ingests scenario execution results from `scandrix verify` local CLI
// or sandbox worker runners, saves redacted traces, updates run outcome, and deduplicates bugs.
func (c *VerifyController) handleRecordExecution(w http.ResponseWriter, r *http.Request) {
	wsID, _, ok := c.requireStoreAndActor(w, r)
	if !ok {
		return
	}
	runStore := c.runBackend()
	if runStore == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "verify run store unavailable", nil)
		return
	}
	runID, err := uuid.Parse(chi.URLParam(r, "runId"))
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid runId", err)
		return
	}
	run, _, err := runStore.GetRunWithExecutions(r.Context(), wsID, runID, nil)
	if err != nil {
		writeJSONError(w, r, http.StatusNotFound, "verify run not found", err)
		return
	}

	var body struct {
		Execution   verify.ScenarioExecution `json:"execution"`
		Finding     *verify.VerifyFinding    `json:"finding,omitempty"`
		FinishStage bool                     `json:"finish_stage"`
	}
	if !decodeBoundedJSON(w, r, &body, 512<<10) {
		return
	}
	body.Execution.WorkspaceID = wsID
	body.Execution.RunID = runID
	// Defense-in-depth redaction before saving traces from CLI/clients.
	body.Execution.APIRequests = verify.RedactHTTPTraces(body.Execution.APIRequests, nil)
	if body.Execution.RunSummary != nil {
		s := verify.RedactSecrets(*body.Execution.RunSummary, nil)
		body.Execution.RunSummary = &s
	}

	savedExec, err := runStore.SaveScenarioExecution(r.Context(), body.Execution)
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, err.Error(), err)
		return
	}

	var savedFinding *verify.VerifyFinding
	if body.Finding != nil && strings.TrimSpace(body.Finding.Title) != "" {
		f := *body.Finding
		f.WorkspaceID = wsID
		f.RepositoryID = run.RepositoryID
		if f.ScopeKind == "" {
			if run.RunType == "pull_request" {
				f.ScopeKind = "pull_request"
			} else {
				f.ScopeKind = "repository_journey"
			}
		}
		f.FirstRunID = run.ID
		f.LastRunID = run.ID
		f.LatestExecutionID = savedExec.ID
		var findErr error
		savedFinding, findErr = runStore.RecordOrDedupFinding(r.Context(), f)
		if findErr != nil {
			writeJSONError(w, r, http.StatusInternalServerError, "failed recording verify finding", findErr)
			return
		}
	}

	if body.FinishStage {
		_, allExecs, listErr := runStore.GetRunWithExecutions(r.Context(), wsID, runID, nil)
		if listErr != nil {
			writeJSONError(w, r, http.StatusInternalServerError, "failed aggregating verify run executions", listErr)
			return
		}
		outcomes := make([]verify.VerifyOutcome, 0, len(allExecs))
		totalActions := 0
		for _, e := range allExecs {
			outcomes = append(outcomes, e.Outcome)
			totalActions += e.ActionsUsed
		}
		if updErr := runStore.UpdateRunState(r.Context(), wsID, runID, verify.StageDone, verify.AggregateRunOutcome(outcomes), totalActions, ""); updErr != nil {
			writeJSONError(w, r, http.StatusInternalServerError, "failed finalizing verify run state", updErr)
			return
		}
	}

	writePlatformJSON(w, http.StatusOK, map[string]any{
		"execution": savedExec,
		"finding":   savedFinding,
	})
}

func (c *VerifyController) handleListScenarios(w http.ResponseWriter, r *http.Request) {
	wsID, _, ok := c.requireStoreAndActor(w, r)
	if !ok {
		return
	}
	repoID, err := uuid.Parse(strings.TrimSpace(r.URL.Query().Get("repository_id")))
	if err != nil || repoID == uuid.Nil {
		writeJSONError(w, r, http.StatusBadRequest, "repository_id required", err)
		return
	}
	var prNum *int
	if raw := strings.TrimSpace(r.URL.Query().Get("pull_number")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			prNum = &n
		}
	}
	list, err := c.store.ListScenarios(r.Context(), wsID, repoID, prNum)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed loading scenarios", err)
		return
	}
	if list == nil {
		list = []verify.VerifyScenario{}
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{"scenarios": list})
}

func (c *VerifyController) handleUpsertScenario(w http.ResponseWriter, r *http.Request) {
	wsID, _, ok := c.requireStoreAndActor(w, r)
	if !ok {
		return
	}
	var sc verify.VerifyScenario
	if !decodeBoundedJSON(w, r, &sc, 256<<10) {
		return
	}
	sc.WorkspaceID = wsID
	saved, err := c.store.UpsertScenario(r.Context(), sc)
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, err.Error(), err)
		return
	}
	writePlatformJSON(w, http.StatusOK, saved)
}

func (c *VerifyController) handleListFindings(w http.ResponseWriter, r *http.Request) {
	wsID, _, ok := c.requireStoreAndActor(w, r)
	if !ok {
		return
	}
	var repoID *uuid.UUID
	if raw := strings.TrimSpace(r.URL.Query().Get("repository_id")); raw != "" {
		if resolved, ok := c.resolveVerifyRepositoryID(r.Context(), wsID, raw); ok {
			repoID = &resolved
		}
	}
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	findings, err := c.store.ListFindings(r.Context(), wsID, repoID, status)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed loading verify findings", err)
		return
	}
	if findings == nil {
		findings = []verify.VerifyFinding{}
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{"findings": findings})
}

func (c *VerifyController) handleGetStatus(w http.ResponseWriter, r *http.Request) {
	wsID, _, ok := c.requireStoreAndActor(w, r)
	if !ok {
		return
	}
	envCount := 0
	hasTargetURL := false
	if c.repo != nil {
		envCount, hasTargetURL, _ = c.repo.GetVerifyEnvironmentStatus(r.Context(), wsID)
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{
		"sandbox_configured": c.sandboxProv != nil,
		"media_configured":   c.mediaStore != nil,
		"environment_count":  envCount,
		"target_url_ready":   hasTargetURL,
	})
}

func (c *VerifyController) handleUpsertTargetEnv(w http.ResponseWriter, r *http.Request) {
	wsID, userID, ok := c.requireStoreAndActor(w, r)
	if !ok {
		return
	}
	if c.repo == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "database unavailable", nil)
		return
	}
	var body struct {
		RepositoryID string `json:"repository_id"`
		Name         string `json:"name"`
		TargetURL    string `json:"target_url"`
	}
	if !decodeBoundedJSON(w, r, &body, 32<<10) {
		return
	}
	target := strings.TrimSpace(body.TargetURL)
	if !strings.HasPrefix(target, "http://") && !strings.HasPrefix(target, "https://") {
		writeJSONError(w, r, http.StatusBadRequest, "target_url must start with http:// or https://", nil)
		return
	}
	var repoID *uuid.UUID
	if strings.TrimSpace(body.RepositoryID) != "" {
		if resolved, found := c.resolveVerifyRepositoryID(r.Context(), wsID, body.RepositoryID); found {
			repoID = &resolved
		}
	}
	name := strings.TrimSpace(body.Name)
	if name == "" {
		name = "verify-preview"
	}
	envID, err := c.repo.UpsertVerifyTargetEnvironment(r.Context(), wsID, repoID, name, target, userID)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed saving target environment", err)
		return
	}
	if repoID != nil {
		existing, _ := c.store.GetRepoConfig(r.Context(), wsID, *repoID)
		cfg := verify.VerifyRepoConfig{
			WorkspaceID:          wsID,
			RepositoryID:         *repoID,
			EnvironmentID:        envID,
			DefaultJourneyBranch: "main",
			PRTestingEnabled:     true,
			AutoVerifyOnOpen:     true,
		}
		if existing != nil {
			cfg = *existing
			cfg.EnvironmentID = envID
			if strings.TrimSpace(cfg.DefaultJourneyBranch) == "" {
				cfg.DefaultJourneyBranch = "main"
			}
		}
		_, _ = c.store.UpsertRepoConfig(r.Context(), cfg)
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{
		"environment_id": envID,
		"target_url":     target,
	})
}

func (c *VerifyController) handleUpdateFindingStatus(w http.ResponseWriter, r *http.Request) {
	wsID, _, ok := c.requireStoreAndActor(w, r)
	if !ok {
		return
	}
	findingID, err := uuid.Parse(chi.URLParam(r, "findingId"))
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid findingId", err)
		return
	}
	var body struct {
		Status string `json:"status"`
	}
	if !decodeBoundedJSON(w, r, &body, 32<<10) {
		return
	}
	if body.Status != "open" && body.Status != "closed" {
		writeJSONError(w, r, http.StatusBadRequest, "status must be open or closed", nil)
		return
	}
	if err := c.store.UpdateFindingStatus(r.Context(), wsID, findingID, body.Status); err != nil {
		if errors.Is(err, verify.ErrFindingNotFound) {
			writeJSONError(w, r, http.StatusNotFound, err.Error(), err)
			return
		}
		writeJSONError(w, r, http.StatusInternalServerError, "failed updating finding status", err)
		return
	}
	writePlatformJSON(w, http.StatusOK, map[string]string{"status": body.Status})
}

// Unused import guards when S3 env overrides are absent in minimal unit tests.
var _ context.Context
var _ = os.Getenv
