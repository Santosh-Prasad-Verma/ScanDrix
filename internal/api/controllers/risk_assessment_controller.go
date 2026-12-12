package controllers

import (
	"encoding/json"
	"fmt"
	"net/http"
	"path"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	apiservices "github.com/scandrix/backend/internal/api/services"
	"github.com/scandrix/backend/internal/auth"
)

// RiskAssessmentController exposes /code-review/risk endpoints.
type RiskAssessmentController struct {
	scmResolver *apiservices.SCMContextResolver
}

// NewRiskAssessmentController constructs the risk assessment controller.
func NewRiskAssessmentController(scmResolver *apiservices.SCMContextResolver) *RiskAssessmentController {
	return &RiskAssessmentController{scmResolver: scmResolver}
}

// Routes mounts /code-review/risk endpoints.
func (c *RiskAssessmentController) Routes() chi.Router {
	r := chi.NewRouter()

	r.Get("/default-criteria", c.handleDefaultCriteria)
	r.Post("/preview", c.handlePreview)
	r.Post("/approval-preview", c.handleApprovalPreview)

	return r
}

func defaultScanDrixRiskCriteria() []map[string]any {
	return []map[string]any{
		{
			"id":            "scandrix-auth-rbac",
			"name":          "Authentication & Access Control",
			"enabled":       true,
			"instructions":  "Flag changes to auth middleware, JWT verification, session cookies, RBAC policies, or tenant isolation checks.",
			"includedFiles": []string{"**/auth/**", "**/middleware/**", "**/rbac/**", "**/permissions/**"},
		},
		{
			"id":            "scandrix-db-migrations",
			"name":          "Database Schema & Migrations",
			"enabled":       true,
			"instructions":  "Flag destructive column drops, missing indexes on large tables, or changes to Row-Level Security policies.",
			"includedFiles": []string{"**/migrations/**", "**/*.sql", "**/prisma/**", "**/drizzle/**"},
		},
		{
			"id":            "scandrix-billing-payments",
			"name":          "Billing & Payment Flows",
			"enabled":       true,
			"instructions":  "Flag changes to checkout, webhook signature verification, credit ledger updates, or subscription entitlements.",
			"includedFiles": []string{"**/billing/**", "**/payments/**", "**/razorpay/**", "**/stripe/**"},
		},
		{
			"id":            "scandrix-infra-secrets",
			"name":          "CI/CD & Infrastructure Config",
			"enabled":       true,
			"instructions":  "Flag modifications to Dockerfiles, Terraform, Kubernetes manifests, GitHub Actions, or deployment secrets.",
			"includedFiles": []string{".github/workflows/**", "**/terraform/**", "**/Dockerfile*", "**/docker-compose*"},
		},
	}
}

func (c *RiskAssessmentController) handleDefaultCriteria(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"criteria":   defaultScanDrixRiskCriteria(),
		"retiredIds": []string{},
	})
}

func (c *RiskAssessmentController) handlePreview(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}

	var req struct {
		TeamID       string `json:"teamId"`
		RepositoryID string `json:"repositoryId"`
		PRNumber     int    `json:"prNumber"`
		Criteria     []struct {
			ID            string   `json:"id"`
			Name          string   `json:"name"`
			Enabled       bool     `json:"enabled"`
			Instructions  string   `json:"instructions"`
			IncludedFiles []string `json:"includedFiles"`
			ExcludedFiles []string `json:"excludedFiles"`
		} `json:"criteria"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid request payload", err)
		return
	}

	repoID, err := uuid.Parse(strings.TrimSpace(req.RepositoryID))
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid repositoryId", err)
		return
	}
	if req.PRNumber <= 0 {
		writeJSONError(w, r, http.StatusBadRequest, "prNumber must be positive", nil)
		return
	}

	if c.scmResolver == nil {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"assessment": map[string]any{
				"status": "unavailable",
				"reason": "SCM integration resolver is unavailable on this deployment.",
			},
			"files": []any{},
		})
		return
	}

	scmCtx, scmErr := c.scmResolver.Resolve(r.Context(), wsID, repoID)
	if scmErr != nil {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"assessment": map[string]any{
				"status": "unavailable",
				"reason": scmErr.Error(),
			},
			"files": []any{},
		})
		return
	}

	prFiles, filesErr := scmCtx.Adapter.GetFilesByPullRequestId(r.Context(), scmCtx.OrgData, &scmCtx.Descriptor, req.PRNumber)
	if filesErr != nil {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"assessment": map[string]any{
				"status": "unavailable",
				"reason": fmt.Sprintf("Could not read PR #%d files: %v", req.PRNumber, filesErr),
			},
			"files": []any{},
		})
		return
	}

	outFiles := make([]map[string]any, 0, len(prFiles))
	matchedRules := make([]string, 0)
	matchedSet := map[string]bool{}

	for _, f := range prFiles {
		if f == nil {
			continue
		}
		outFiles = append(outFiles, map[string]any{
			"path":   f.Filename,
			"status": f.Status,
		})
		for _, crit := range req.Criteria {
			if !crit.Enabled {
				continue
			}
			if matchesCriteriaPatterns(f.Filename, crit.IncludedFiles, crit.ExcludedFiles) {
				label := crit.Name
				if label == "" {
					label = crit.ID
				}
				if !matchedSet[label] {
					matchedSet[label] = true
					matchedRules = append(matchedRules, label)
				}
			}
		}
	}

	riskFound := len(matchedRules) > 0
	reason := fmt.Sprintf("Evaluated %d changed file(s) with no enabled risk criteria triggered.", len(outFiles))
	if riskFound {
		reason = fmt.Sprintf("Matched risk rule(s): %s across %d changed file(s).", strings.Join(matchedRules, ", "), len(outFiles))
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"assessment": map[string]any{
			"status":         "assessed",
			"riskIdentified": riskFound,
			"reason":         reason,
		},
		"files": outFiles,
	})
}

func (c *RiskAssessmentController) handleApprovalPreview(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}

	var req struct {
		TeamID        string `json:"teamId"`
		RepositoryID  string `json:"repositoryId"`
		PRNumber      int    `json:"prNumber"`
		AssumeClean   bool   `json:"assumeClean"`
		AssumeEnabled bool   `json:"assumeEnabled"`
		Policies      []struct {
			ID                     string   `json:"id"`
			Name                   string   `json:"name"`
			Enabled                bool     `json:"enabled"`
			IncludedFiles          []string `json:"includedFiles"`
			ExcludedFiles          []string `json:"excludedFiles"`
			MaxChangedLines        *int     `json:"maxChangedLines"`
			LineCountExcludedFiles []string `json:"lineCountExcludedFiles"`
		} `json:"policies"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid request payload", err)
		return
	}

	repoID, err := uuid.Parse(strings.TrimSpace(req.RepositoryID))
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid repositoryId", err)
		return
	}
	if req.PRNumber <= 0 {
		writeJSONError(w, r, http.StatusBadRequest, "prNumber must be positive", nil)
		return
	}

	assumptions := map[string]any{
		"cleanReview":       req.AssumeClean,
		"automaticApproval": req.AssumeEnabled,
		"draftPolicies":     len(req.Policies) > 0,
	}

	if c.scmResolver == nil {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"snapshot":    map[string]any{},
			"assumptions": assumptions,
			"decision": map[string]any{
				"kind":   "disabled",
				"reason": "SCM integration resolver is unavailable on this deployment.",
			},
		})
		return
	}

	scmCtx, scmErr := c.scmResolver.Resolve(r.Context(), wsID, repoID)
	if scmErr != nil {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"snapshot":    map[string]any{},
			"assumptions": assumptions,
			"decision": map[string]any{
				"kind":   "disabled",
				"reason": scmErr.Error(),
			},
		})
		return
	}

	prFiles, filesErr := scmCtx.Adapter.GetFilesByPullRequestId(r.Context(), scmCtx.OrgData, &scmCtx.Descriptor, req.PRNumber)
	if filesErr != nil {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"snapshot":    map[string]any{},
			"assumptions": assumptions,
			"decision": map[string]any{
				"kind":   "out-of-scope",
				"reason": fmt.Sprintf("Could not read PR #%d files: %v", req.PRNumber, filesErr),
			},
		})
		return
	}

	if !req.AssumeEnabled && len(req.Policies) == 0 {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"snapshot":    map[string]any{},
			"assumptions": assumptions,
			"decision": map[string]any{
				"kind":   "disabled",
				"reason": "Automatic approval is not enabled or no policies were supplied.",
			},
		})
		return
	}

	policyResults := make([]map[string]any, 0, len(req.Policies))
	var matchedPolicy map[string]any
	for _, pol := range req.Policies {
		if !pol.Enabled {
			policyResults = append(policyResults, map[string]any{
				"policyId":   pol.ID,
				"policyName": pol.Name,
				"status":     "skipped",
				"reason":     "Policy is disabled.",
			})
			continue
		}

		allInScope := len(prFiles) > 0
		changedLines := 0
		for _, f := range prFiles {
			if f == nil {
				continue
			}
			if len(pol.IncludedFiles) > 0 && !matchesCriteriaPatterns(f.Filename, pol.IncludedFiles, pol.ExcludedFiles) {
				allInScope = false
				break
			}
			if !matchesCriteriaPatterns(f.Filename, pol.LineCountExcludedFiles, nil) {
				changedLines += f.Changes
			}
		}

		if allInScope && pol.MaxChangedLines != nil && changedLines > *pol.MaxChangedLines {
			policyResults = append(policyResults, map[string]any{
				"policyId":   pol.ID,
				"policyName": pol.Name,
				"status":     "hold",
				"reason":     fmt.Sprintf("Changed lines (%d) exceed maxChangedLines (%d).", changedLines, *pol.MaxChangedLines),
			})
			continue
		}

		if allInScope {
			matchedPolicy = map[string]any{"id": pol.ID, "name": pol.Name}
			policyResults = append(policyResults, map[string]any{
				"policyId":   pol.ID,
				"policyName": pol.Name,
				"status":     "matched",
				"reason":     fmt.Sprintf("All %d changed file(s) satisfy policy constraints.", len(prFiles)),
			})
		} else {
			policyResults = append(policyResults, map[string]any{
				"policyId":   pol.ID,
				"policyName": pol.Name,
				"status":     "out-of-scope",
				"reason":     "One or more changed files fall outside includedFiles.",
			})
		}
	}

	decisionKind := "out-of-scope"
	decisionReason := fmt.Sprintf("Evaluated %d PR file(s); no approval policy matched.", len(prFiles))
	if matchedPolicy != nil {
		if req.AssumeClean {
			decisionKind = "approve"
			decisionReason = fmt.Sprintf("Matched approval policy %q under clean-review assumption.", matchedPolicy["name"])
		} else {
			decisionKind = "hold"
			decisionReason = fmt.Sprintf("Matched policy %q, held pending clean review verification.", matchedPolicy["name"])
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"snapshot":    map[string]any{},
		"assumptions": assumptions,
		"decision": map[string]any{
			"kind":          decisionKind,
			"reason":        decisionReason,
			"matchedPolicy": matchedPolicy,
			"policies":      policyResults,
		},
	})
}

func matchesCriteriaPatterns(filePath string, include, exclude []string) bool {
	for _, ex := range exclude {
		if matchSimpleGlob(ex, filePath) {
			return false
		}
	}
	if len(include) == 0 {
		return false
	}
	for _, inc := range include {
		if matchSimpleGlob(inc, filePath) {
			return true
		}
	}
	return false
}

func matchSimpleGlob(pattern, target string) bool {
	p := strings.TrimSpace(pattern)
	if p == "" {
		return false
	}
	cleaned := strings.ReplaceAll(p, "**/", "")
	if ok, _ := path.Match(cleaned, target); ok {
		return true
	}
	if ok, _ := path.Match(cleaned, path.Base(target)); ok {
		return true
	}
	trimmed := strings.Trim(cleaned, "/*")
	if trimmed != "" && strings.Contains(strings.ToLower(target), strings.ToLower(trimmed)) {
		return true
	}
	return false
}
