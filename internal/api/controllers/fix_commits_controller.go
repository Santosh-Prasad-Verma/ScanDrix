package controllers

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/enterprise/rbac"
	"github.com/scandrix/backend/internal/review/fixcommits"
)

// FixCommitsController exposes guarded automated fix preview/apply and revert endpoints.
type FixCommitsController struct {
	mgr          *fixcommits.Manager
	policyEngine *rbac.PolicyEngine
}

func NewFixCommitsController(mgr *fixcommits.Manager) *FixCommitsController {
	return &FixCommitsController{mgr: mgr}
}

// WithPolicyEngine binds an RBAC policy engine so repository git-mutation modes
// (new_branch, commit_to_pr, revert) enforce repository write authorization while
// allowing dry_run previews under review policy.
func (c *FixCommitsController) WithPolicyEngine(pe *rbac.PolicyEngine) *FixCommitsController {
	if c != nil {
		c.policyEngine = pe
	}
	return c
}

func (c *FixCommitsController) Routes() chi.Router {
	r := chi.NewRouter()
	r.Post("/apply", c.handleApplyFix)
	r.Post("/{fixId}/revert", c.handleRevertFix)
	return r
}

type applyFixHTTPRequest struct {
	RepositoryID      string `json:"repositoryId"`
	RepoNamespace     string `json:"repoNamespace"`
	PullNumber        int    `json:"pullNumber"`
	FindingID         string `json:"findingId"`
	Mode              string `json:"mode"`
	TargetBranch      string `json:"targetBranch"`
	NewBranchName     string `json:"newBranchName"`
	FilePath          string `json:"filePath"`
	ReplacementCode   string `json:"replacementCode"`
	VerifyCommand     string `json:"verifyCommand"`
	ReproCommand      string `json:"reproCommand"`
	ReproTestPath     string `json:"reproTestPath"`
	ReproTestCode     string `json:"reproTestCode"`
	RequireProofOfBug bool   `json:"requireProofOfBug"`
	CommitMessage     string `json:"commitMessage"`
}

func (c *FixCommitsController) requireRepositoryWrite(w http.ResponseWriter, r *http.Request) (string, bool) {
	if c.policyEngine == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "Authorization policy engine unavailable", nil)
		return "", false
	}
	profile, ok := auth.AccountProfileFromContext(r.Context())
	if !ok || profile == nil {
		writeJSONError(w, r, http.StatusUnauthorized, "Authenticated user context required", nil)
		return "", false
	}
	if !c.policyEngine.Can(profile.Role, rbac.ActionUpdate, rbac.ResourceRepository) {
		writeJSONError(w, r, http.StatusForbidden, "Repository write permission required for fix commit mutations", nil)
		return "", false
	}
	return profile.Email, true
}

func (c *FixCommitsController) handleApplyFix(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || wsID == uuid.Nil {
		writeJSONError(w, r, http.StatusUnauthorized, "Organization context required", err)
		return
	}
	if c.mgr == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "Fix commits manager unavailable", nil)
		return
	}

	var req applyFixHTTPRequest
	r.Body = http.MaxBytesReader(w, r.Body, 512*1024)
	if decErr := json.NewDecoder(r.Body).Decode(&req); decErr != nil {
		writeJSONError(w, r, http.StatusBadRequest, "Invalid fix commit payload", decErr)
		return
	}

	mode := fixcommits.NormalizeFixMode(fixcommits.FixMode(req.Mode))
	var actor string
	if mode != fixcommits.ModeDryRun {
		var allowed bool
		actor, allowed = c.requireRepositoryWrite(w, r)
		if !allowed {
			return
		}
	} else if profile, ok := auth.AccountProfileFromContext(r.Context()); ok && profile != nil {
		actor = profile.Email
	}

	rec, appErr := c.mgr.ApplyFix(r.Context(), fixcommits.FixApplyInput{
		WorkspaceID:       wsID,
		RepositoryID:      req.RepositoryID,
		RepoNamespace:     req.RepoNamespace,
		PullNumber:        req.PullNumber,
		FindingID:         req.FindingID,
		Mode:              mode,
		TargetBranch:      req.TargetBranch,
		NewBranchName:     req.NewBranchName,
		FilePath:          req.FilePath,
		ReplacementCode:   req.ReplacementCode,
		VerifyCommand:     req.VerifyCommand,
		ReproCommand:      req.ReproCommand,
		ReproTestPath:     req.ReproTestPath,
		ReproTestCode:     req.ReproTestCode,
		RequireProofOfBug: req.RequireProofOfBug,
		CommitMessage:     req.CommitMessage,
		Actor:             actor,
	})
	if appErr != nil {
		status := http.StatusInternalServerError
		if errors.Is(appErr, fixcommits.ErrUnsafeVerifyCommand) {
			status = http.StatusBadRequest
		} else if errors.Is(appErr, fixcommits.ErrSandboxNotVerified) ||
			errors.Is(appErr, fixcommits.ErrProtectedBranch) ||
			errors.Is(appErr, fixcommits.ErrSecretDetected) {
			status = http.StatusUnprocessableEntity
		}
		writeJSONError(w, r, status, appErr.Error(), appErr)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(rec)
}

func (c *FixCommitsController) handleRevertFix(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || wsID == uuid.Nil {
		writeJSONError(w, r, http.StatusUnauthorized, "Organization context required", err)
		return
	}
	if c.mgr == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "Fix commits manager unavailable", nil)
		return
	}
	actor, allowed := c.requireRepositoryWrite(w, r)
	if !allowed {
		return
	}
	fixID, parseErr := uuid.Parse(strings.TrimSpace(chi.URLParam(r, "fixId")))
	if parseErr != nil || fixID == uuid.Nil {
		writeJSONError(w, r, http.StatusBadRequest, "Valid fixId required", parseErr)
		return
	}
	var body struct {
		RepoNamespace string `json:"repoNamespace"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 64*1024)).Decode(&body)
	rec, revErr := c.mgr.RevertFix(r.Context(), wsID, fixID, body.RepoNamespace, actor)
	if revErr != nil {
		status := http.StatusInternalServerError
		if errors.Is(revErr, fixcommits.ErrFixNotFound) {
			status = http.StatusNotFound
		}
		writeJSONError(w, r, status, revErr.Error(), revErr)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(rec)
}
