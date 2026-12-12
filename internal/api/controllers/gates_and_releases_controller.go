package controllers

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/enterprise/rbac"
	"github.com/scandrix/backend/internal/review/gates"
	"github.com/scandrix/backend/internal/review/releasenotes"
)

// GatePolicyRepository abstracts tenant workspace parameter storage for pre-merge gate defaults.
type GatePolicyRepository interface {
	GetWorkspaceParameters(ctx context.Context, wsID uuid.UUID) (reviewParams, orgParams []byte, err error)
	UpdateWorkspaceOrgParameters(ctx context.Context, wsID uuid.UUID, orgParams []byte) error
}

// GatesAndReleasesController exposes pre-merge gate audit queries, policy settings, and release-notes endpoints.
type GatesAndReleasesController struct {
	gateStore    gates.GateStore
	releaseStore releasenotes.Store
	releaseGen   *releasenotes.Generator
	policyStore  GatePolicyRepository
}

// NewGatesAndReleasesController constructs a controller backed by tenant RLS gate and release stores.
func NewGatesAndReleasesController(
	gateStore gates.GateStore,
	releaseStore releasenotes.Store,
	releaseGen *releasenotes.Generator,
) *GatesAndReleasesController {
	if isNilInterface(gateStore) {
		gateStore = nil
	}
	if isNilInterface(releaseStore) {
		releaseStore = nil
	}
	if releaseGen == nil && releaseStore != nil {
		releaseGen = releasenotes.NewGenerator(releaseStore, nil)
	}
	return &GatesAndReleasesController{
		gateStore:    gateStore,
		releaseStore: releaseStore,
		releaseGen:   releaseGen,
	}
}

// WithPolicyStore attaches workspace parameter storage for /gates/policy CRUD.
func (c *GatesAndReleasesController) WithPolicyStore(repo GatePolicyRepository) *GatesAndReleasesController {
	if c != nil && !isNilInterface(repo) {
		c.policyStore = repo
	}
	return c
}

func (c *GatesAndReleasesController) GateRoutes() chi.Router {
	r := chi.NewRouter()
	r.Get("/evaluations", c.handleListGateEvaluations)
	r.Get("/policy", c.handleGetGatePolicy)
	r.Put("/policy", c.handleUpdateGatePolicy)
	return r
}

func (c *GatesAndReleasesController) ReleaseNoteRoutes() chi.Router {
	r := chi.NewRouter()
	r.Get("/", c.handleListReleaseNotes)
	r.Post("/", c.handleGenerateReleaseNotes)
	return r
}

func (c *GatesAndReleasesController) handleListGateEvaluations(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || wsID == uuid.Nil {
		writeJSONError(w, r, http.StatusUnauthorized, "Organization context required", err)
		return
	}
	if c.gateStore == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "Gate evaluation store unavailable", nil)
		return
	}
	repoID := strings.TrimSpace(r.URL.Query().Get("repositoryId"))
	prNum, _ := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get("pullNumber")))
	if repoID == "" || prNum <= 0 {
		writeJSONError(w, r, http.StatusBadRequest, "repositoryId and positive pullNumber are required", nil)
		return
	}

	items, listErr := c.gateStore.ListGateEvaluations(r.Context(), wsID, repoID, prNum)
	if listErr != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "Failed loading gate evaluations", listErr)
		return
	}
	if items == nil {
		items = []gates.GateCheckResult{}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{"evaluations": items})
}

func (c *GatesAndReleasesController) handleListReleaseNotes(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || wsID == uuid.Nil {
		writeJSONError(w, r, http.StatusUnauthorized, "Organization context required", err)
		return
	}
	if c.releaseStore == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "Release notes store unavailable", nil)
		return
	}
	repoID := strings.TrimSpace(r.URL.Query().Get("repositoryId"))
	limit := 20
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		if n, convErr := strconv.Atoi(raw); convErr == nil && n > 0 && n <= 100 {
			limit = n
		}
	}
	items, listErr := c.releaseStore.ListReleaseNotes(r.Context(), wsID, repoID, limit)
	if listErr != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "Failed loading release notes", listErr)
		return
	}
	if items == nil {
		items = []releasenotes.ReleaseNoteRecord{}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{"releaseNotes": items})
}

type generateReleaseNotesRequest struct {
	RepositoryID  string                     `json:"repositoryId"`
	RepoNamespace string                     `json:"repoNamespace"`
	TagFrom       string                     `json:"tagFrom"`
	TagTo         string                     `json:"tagTo"`
	Commits       []releasenotes.CommitEntry `json:"commits"`
}

func (c *GatesAndReleasesController) handleGenerateReleaseNotes(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || wsID == uuid.Nil {
		writeJSONError(w, r, http.StatusUnauthorized, "Organization context required", err)
		return
	}
	if c.releaseGen == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "Release notes generator unavailable", nil)
		return
	}

	var req generateReleaseNotesRequest
	r.Body = http.MaxBytesReader(w, r.Body, 2<<20)
	if decErr := json.NewDecoder(r.Body).Decode(&req); decErr != nil {
		writeJSONError(w, r, http.StatusBadRequest, "Invalid release notes request payload", decErr)
		return
	}
	if strings.TrimSpace(req.TagTo) == "" || (strings.TrimSpace(req.RepositoryID) == "" && strings.TrimSpace(req.RepoNamespace) == "") {
		writeJSONError(w, r, http.StatusBadRequest, "repositoryId/repoNamespace and tagTo are required", nil)
		return
	}

	var actor string
	if profile, ok := auth.AccountProfileFromContext(r.Context()); ok && profile != nil {
		actor = profile.Email
	}

	rec, genErr := c.releaseGen.Generate(r.Context(), releasenotes.GenerateInput{
		WorkspaceID:   wsID,
		RepositoryID:  req.RepositoryID,
		RepoNamespace: req.RepoNamespace,
		TagFrom:       req.TagFrom,
		TagTo:         req.TagTo,
		Commits:       req.Commits,
		GeneratedBy:   actor,
	})
	if genErr != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "Failed generating release notes", genErr)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(rec)
}

func (c *GatesAndReleasesController) handleGetGatePolicy(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || wsID == uuid.Nil {
		writeJSONError(w, r, http.StatusUnauthorized, "Organization context required", err)
		return
	}
	policy := gates.DefaultGatePolicyConfig()
	if c.policyStore != nil {
		_, orgRaw, gErr := c.policyStore.GetWorkspaceParameters(r.Context(), wsID)
		if gErr == nil && len(orgRaw) > 2 {
			var orgMap map[string]json.RawMessage
			if json.Unmarshal(orgRaw, &orgMap) == nil {
				if rawPolicy, ok := orgMap["pre_merge_gates"]; ok {
					var stored gates.GatePolicyConfig
					if json.Unmarshal(rawPolicy, &stored) == nil {
						stored.FromProtectedBranch = true
						policy = stored
					}
				}
			}
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"policy": policy})
}

func (c *GatesAndReleasesController) handleUpdateGatePolicy(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || wsID == uuid.Nil {
		writeJSONError(w, r, http.StatusUnauthorized, "Organization context required", err)
		return
	}
	if profile, ok := auth.AccountProfileFromContext(r.Context()); ok && profile != nil {
		if !rbac.NewPolicyEngine().Can(profile.Role, rbac.ActionUpdate, rbac.ResourceWorkspace) {
			writeJSONError(w, r, http.StatusForbidden, "Admin or Owner role required to modify pre-merge gate policy", nil)
			return
		}
	}
	if c.policyStore == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "Workspace policy store unavailable", nil)
		return
	}
	var req gates.GatePolicyConfig
	if decErr := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64*1024)).Decode(&req); decErr != nil {
		writeJSONError(w, r, http.StatusBadRequest, "Invalid pre-merge gate policy JSON", decErr)
		return
	}
	req.FromProtectedBranch = true

	_, orgRaw, _ := c.policyStore.GetWorkspaceParameters(r.Context(), wsID)
	orgMap := make(map[string]any)
	if len(orgRaw) > 2 {
		_ = json.Unmarshal(orgRaw, &orgMap)
	}
	orgMap["pre_merge_gates"] = req
	encoded, _ := json.Marshal(orgMap)
	if uErr := c.policyStore.UpdateWorkspaceOrgParameters(r.Context(), wsID, encoded); uErr != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "Failed persisting gate policy", uErr)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"policy": req})
}
