// ═══════════════════════════════════════════════════════════════
// ScanDrix AI - Enterprise Rule System
// File: drixy_rules_controller.go
// ═══════════════════════════════════════════════════════════════

package controllers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"

	"errors"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	apiservices "github.com/scandrix/backend/internal/api/services"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/enterprise/license"
	"github.com/scandrix/backend/internal/enterprise/rbac"
	"github.com/scandrix/backend/internal/platform/domain/commands"
	"github.com/scandrix/backend/internal/rules/drixy/application/usecases"
	"github.com/scandrix/backend/internal/rules/drixy/domain/contracts"
	"github.com/scandrix/backend/internal/rules/drixy/domain/interfaces"
	"github.com/scandrix/backend/internal/rules/drixy/domain/utils"
	"github.com/scandrix/backend/internal/rules/drixy/dtos"
	"github.com/scandrix/backend/pkg/models"
)

// DrixyRulesUseCases aggregates all business use cases for the Drixy rules domain.
type DrixyRulesUseCases struct {
	CreateOrUpdateUseCase               *usecases.CreateOrUpdateDrixyRuleUseCase
	FindByOrganizationIDUseCase         *usecases.FindByOrganizationIDDrixyRulesUseCase
	FindRulesByFilterUseCase            *usecases.FindRulesInOrganizationByFilterDrixyRulesUseCase
	DeleteRuleInOrgByIDUseCase          *usecases.DeleteRuleInOrganizationByIDDrixyRulesUseCase
	FindLibraryDrixyRulesUseCase        *usecases.FindLibraryDrixyRulesUseCase
	FindLibraryDrixyRulesWithFeedbackUC *usecases.FindLibraryDrixyRulesWithFeedbackUseCase
	FindLibraryDrixyRulesBucketsUC      *usecases.FindLibraryDrixyRulesBucketsUseCase
	FindRecommendedDrixyRulesUC         *usecases.FindRecommendedDrixyRulesUseCase
	AddLibraryDrixyRulesUseCase         *usecases.AddLibraryDrixyRulesUseCase
	GenerateDrixyRulesUseCase           *usecases.GenerateDrixyRulesUseCase
	ApplyPendingDrixyRulesUseCase       *usecases.ApplyPendingDrixyRulesUseCase
	GetPendingDrixyRulesUseCase         *usecases.GetPendingDrixyRulesUseCase
	ChangeStatusDrixyRulesUseCase       *usecases.ChangeStatusDrixyRulesUseCase
	CheckSyncStatusUseCase              *usecases.CheckSyncStatusUseCase
	ListPastReviewersUseCase            *usecases.ListPastReviewersUseCase
	SyncSelectedReposUseCase            *usecases.SyncSelectedRepositoriesDrixyRulesUseCase
	GetGlobalRulesSourceRepositoriesUC  *usecases.GetGlobalRulesSourceRepositoriesUseCase
	UpdateGlobalRulesSourceReposUC      *usecases.UpdateGlobalRulesSourceRepositoriesUseCase
	ResyncGlobalRulesUseCase            *usecases.ResyncGlobalRulesUseCase
	GetGlobalRulesImportStatusUC        *usecases.GetGlobalRulesImportStatusUseCase
	GetInheritedRulesUseCase            *usecases.GetInheritedDrixyRulesUseCase
	GetRulesLimitStatusUseCase          *usecases.GetRulesLimitStatusUseCase
	FindSuggestionsByRuleUseCase        *usecases.FindSuggestionsByRuleUseCase
	ResyncRulesFromIdeUseCase           *usecases.ResyncRulesFromIdeUseCase
	FastSyncIdeRulesUseCase             *usecases.FastSyncIdeRulesUseCase
	ImportFastDrixyRulesUseCase         *usecases.ImportFastDrixyRulesUseCase
	ConvertPendingUpdatesToNewUseCase   *usecases.ConvertPendingUpdatesToNewUseCase
	ManageImportedDrixyRulesUseCase     *usecases.ManageImportedDrixyRulesUseCase
	CountRulesByRepositoryUseCase       *usecases.CountRulesByRepositoryUseCase
	BackfillRuleDetectorsUseCase        *usecases.BackfillRuleDetectorsUseCase
}

type drixyTrackedRepoReader interface {
	ListTrackedRepositories(ctx context.Context, wsID uuid.UUID) ([]models.TrackedRepository, error)
}

// InstructionSourceStore persists and retrieves discovered in-repo agent instruction sources.
type InstructionSourceStore interface {
	ListInstructionSources(ctx context.Context, wsID uuid.UUID, repoID, status string, limit int) ([]database.InstructionFileSourceRecord, error)
	SetInstructionSourceApproval(ctx context.Context, wsID, sourceID, actorID uuid.UUID, status string) (*database.InstructionFileSourceRecord, error)
}

// DrixyRulesController exposes REST API endpoints for Drixy Rules.
type DrixyRulesController struct {
	useCases         DrixyRulesUseCases
	repo             drixyTrackedRepoReader
	instructionStore InstructionSourceStore
	cmdPrefsStore    commands.PreferencesStore
	scmResolver      *apiservices.SCMContextResolver
	entitlements     *license.Resolver
}

// NewDrixyRulesController initializes the REST controller with injected use cases.
func NewDrixyRulesController(useCases DrixyRulesUseCases) *DrixyRulesController {
	return &DrixyRulesController{useCases: useCases}
}

// WithEntitlements attaches workspace tier resolution for server-side custom rule caps.
func (c *DrixyRulesController) WithEntitlements(resolver *license.Resolver) *DrixyRulesController {
	if c != nil {
		c.entitlements = resolver
	}
	return c
}

func (c *DrixyRulesController) enforceActiveRuleQuota(ctx context.Context, orgID string, additionalActive int) (bool, string) {
	if c == nil || c.entitlements == nil || additionalActive <= 0 {
		return true, ""
	}
	wsID, err := uuid.Parse(strings.TrimSpace(orgID))
	if err != nil || wsID == uuid.Nil {
		return true, ""
	}
	ent := c.entitlements.Resolve(ctx, wsID)
	if ent == nil {
		return false, "workspace entitlement could not be verified"
	}
	cap := license.MaxCustomRulesForPlan(ent.Tier, ent.IsTrial)
	if cap <= 0 || c.useCases.GetRulesLimitStatusUseCase == nil {
		return true, ""
	}
	status, err := c.useCases.GetRulesLimitStatusUseCase.Execute(ctx, orgID, "")
	if err != nil {
		return false, "failed verifying active custom rules quota"
	}
	if status.Total+additionalActive > cap {
		return false, fmt.Sprintf("free Community plan supports up to %d active custom rules (%d currently active); upgrade to ScanDrix Teams for unlimited custom rules", cap, status.Total)
	}
	return true, ""
}

// WithSCMContext attaches tracked-repository and live SCM inspection dependencies.
func (c *DrixyRulesController) WithSCMContext(repo drixyTrackedRepoReader, resolver *apiservices.SCMContextResolver) *DrixyRulesController {
	if c != nil {
		if !isNilInterface(repo) {
			c.repo = repo
			if store, ok := repo.(InstructionSourceStore); ok {
				c.instructionStore = store
			}
		}
		c.scmResolver = resolver
	}
	return c
}

// WithInstructionSourceStore attaches the discovered instruction-file provenance store.
func (c *DrixyRulesController) WithInstructionSourceStore(store InstructionSourceStore) *DrixyRulesController {
	if c != nil && !isNilInterface(store) {
		c.instructionStore = store
	}
	return c
}

// WithCommandPreferencesStore attaches PR command pause preferences and conversation learnings persistence.
func (c *DrixyRulesController) WithCommandPreferencesStore(store commands.PreferencesStore) *DrixyRulesController {
	if c != nil && !isNilInterface(store) {
		c.cmdPrefsStore = store
	}
	return c
}

// Routes mounts all Drixy rules endpoints matching the enterprise API contract.
func (c *DrixyRulesController) Routes() chi.Router {
	r := chi.NewRouter()

	r.Post("/", c.handleCreateOrUpdate)
	r.Get("/", c.handleFindByOrganizationID)
	r.Post("/create-or-update", c.handleCreateOrUpdate)
	r.Get("/find-by-organization-id", c.handleFindByOrganizationID)
	r.Get("/limits", c.handleGetRulesLimitStatus)
	r.Get("/counts-by-repository", c.handleCountRulesByRepository)
	r.Get("/suggestions", c.handleFindSuggestionsByRule)
	r.Get("/find-rules-in-organization-by-filter", c.handleFindRulesByFilter)
	r.Delete("/delete-rule-in-organization-by-id", c.handleDeleteRuleInOrgByID)
	r.Get("/find-library-drixy-rules", c.handleFindLibraryDrixyRules)
	r.Get("/find-library-drixy-rules-with-feedback", c.handleFindLibraryDrixyRulesWithFeedback)
	r.Get("/find-library-drixy-rules-buckets", c.handleFindLibraryDrixyRulesBuckets)
	r.Get("/find-recommended-drixy-rules", c.handleFindRecommendedDrixyRules)
	r.Post("/add-library-drixy-rules", c.handleAddLibraryDrixyRules)
	r.Post("/generate-drixy-rules", c.handleGenerateDrixyRules)
	r.Post("/change-status-drixy-rules", c.handleChangeStatusDrixyRules)
	r.Post("/change-status-kody-rules", c.handleChangeStatusDrixyRules)
	r.Post("/pending/apply", c.handleApplyPendingDrixyRules)
	r.Post("/pending/discard", c.handleDiscardPendingDrixyRules)
	r.Post("/pending/convert-updates-to-new", c.handleConvertPendingUpdatesToNew)
	r.Get("/check-sync-status", c.handleCheckSyncStatus)
	r.Get("/past-reviewers", c.handleListPastReviewers)
	r.Post("/sync-ide-rules", c.handleSyncIdeRules)
	r.Post("/fast-sync-ide-rules", c.handleFastSyncIdeRules)
	r.Get("/global-source-repositories", c.handleGetGlobalSourceRepositories)
	r.Get("/global-source-repositories/import-status", c.handleGetGlobalImportStatus)
	r.Post("/global-source-repositories", c.handleUpdateGlobalSourceRepositories)
	r.Post("/resync-global-rules", c.handleResyncGlobalRules)
	r.Get("/pending", c.handleGetPendingDrixyRules)
	r.Get("/pending-ide-rules", c.handleGetPendingIdeRules)
	r.Post("/import-fast-ide-rules", c.handleImportFastIdeRules)
	r.Post("/review-fast-ide-rules", c.handleReviewFastIdeRules)
	r.Get("/inherited-rules", c.handleGetInheritedRules)
	r.Get("/index", c.handleIndex)
	r.Post("/resync-ide-rules", c.handleResyncIdeRules)
	r.Post("/imported/manage", c.handleManageImportedDrixyRules)
	r.Get("/imported/count", c.handleCountImportedDrixyRules)
	r.Get("/agent-instruction-files", c.handleGetAgentInstructionFiles)
	r.Get("/discovered", c.handleListDiscoveredInstructionSources)
	r.Post("/{sourceId}/approve", c.handleApproveInstructionSource)
	r.Post("/{sourceId}/reject", c.handleRejectInstructionSource)
	r.Get("/command-preferences", c.handleListCommandPreferences)
	r.Post("/command-preferences/resume", c.handleResumeCommandPreferences)
	r.Get("/command-learnings", c.handleListCommandLearnings)
	r.Delete("/command-learnings/{learningId}", c.handleDeleteCommandLearning)

	return r
}

// ─────────────────────────────────────────────────────────────
// Context Helpers
// ─────────────────────────────────────────────────────────────

func (c *DrixyRulesController) getOrgAndUserInfo(r *http.Request) (string, *contracts.UserAuditInfo) {
	orgID := ""
	var userInfo *contracts.UserAuditInfo

	if profile, ok := auth.AccountProfileFromContext(r.Context()); ok && profile != nil {
		orgID = profile.WorkspaceID.String()
		userInfo = &contracts.UserAuditInfo{
			UserID:    profile.ID.String(),
			UserEmail: profile.Email,
		}
	} else if wsID, err := auth.WorkspaceFromContext(r.Context()); err == nil {
		orgID = wsID.String()
		userInfo = &contracts.UserAuditInfo{
			UserID: wsID.String(),
		}
	}

	return orgID, userInfo
}

func (c *DrixyRulesController) jsonResponse(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if data != nil {
		_ = json.NewEncoder(w).Encode(data)
	}
}

func (c *DrixyRulesController) jsonError(w http.ResponseWriter, status int, msg string) {
	c.jsonResponse(w, status, map[string]string{"error": msg})
}

// ─────────────────────────────────────────────────────────────
// Route Handlers
// ─────────────────────────────────────────────────────────────

func (c *DrixyRulesController) handleCreateOrUpdate(w http.ResponseWriter, r *http.Request) {
	orgID, userInfo := c.getOrgAndUserInfo(r)
	if orgID == "" {
		c.jsonError(w, http.StatusUnauthorized, "Organization context required")
		return
	}

	var dto dtos.CreateDrixyRuleDto
	if err := json.NewDecoder(r.Body).Decode(&dto); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "Invalid JSON payload", err)
		return
	}

	if strings.TrimSpace(dto.UUID) == "" && (dto.Status == "" || dto.Status == interfaces.DrixyRulesStatusActive) {
		if ok, reason := c.enforceActiveRuleQuota(r.Context(), orgID, 1); !ok {
			c.jsonError(w, http.StatusForbidden, reason)
			return
		}
	}

	res, err := c.useCases.CreateOrUpdateUseCase.Execute(r.Context(), dto, orgID, userInfo)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "Failed to process rule request", err)
		return
	}

	c.jsonResponse(w, http.StatusOK, res)
}

type drixyRuleIndexEntry struct {
	UUID         string                    `json:"uuid"`
	Title        string                    `json:"title"`
	RepositoryID string                    `json:"repositoryId"`
	DirectoryID  string                    `json:"directoryId,omitempty"`
	Type         interfaces.DrixyRulesType `json:"type,omitempty"`
}

func (c *DrixyRulesController) handleFindByOrganizationID(w http.ResponseWriter, r *http.Request) {
	orgID, _ := c.getOrgAndUserInfo(r)
	if orgID == "" {
		c.jsonError(w, http.StatusUnauthorized, "Organization context required")
		return
	}

	res, err := c.useCases.FindByOrganizationIDUseCase.Execute(r.Context(), orgID)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "Failed to process rule request", err)
		return
	}

	c.jsonResponse(w, http.StatusOK, res)
}

func (c *DrixyRulesController) handleIndex(w http.ResponseWriter, r *http.Request) {
	orgID, _ := c.getOrgAndUserInfo(r)
	if orgID == "" {
		c.jsonError(w, http.StatusUnauthorized, "Organization context required")
		return
	}
	if c.useCases.FindByOrganizationIDUseCase == nil {
		c.jsonError(w, http.StatusServiceUnavailable, "Rules service unavailable")
		return
	}

	res, err := c.useCases.FindByOrganizationIDUseCase.Execute(r.Context(), orgID)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "Failed to process rule request", err)
		return
	}

	if res == nil || len(res.Rules) == 0 {
		c.jsonResponse(w, http.StatusOK, []drixyRuleIndexEntry{})
		return
	}

	entries := make([]drixyRuleIndexEntry, 0, len(res.Rules))
	for _, rule := range res.Rules {
		entries = append(entries, drixyRuleIndexEntry{
			UUID:         rule.UUID,
			Title:        rule.Title,
			RepositoryID: rule.RepositoryID,
			DirectoryID:  rule.DirectoryID,
			Type:         rule.Type,
		})
	}
	c.jsonResponse(w, http.StatusOK, entries)
}

func (c *DrixyRulesController) handleGetRulesLimitStatus(w http.ResponseWriter, r *http.Request) {
	orgID, _ := c.getOrgAndUserInfo(r)
	if orgID == "" {
		c.jsonError(w, http.StatusUnauthorized, "Organization context required")
		return
	}
	teamID := r.URL.Query().Get("teamId")

	res, err := c.useCases.GetRulesLimitStatusUseCase.Execute(r.Context(), orgID, teamID)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "Failed to process rule request", err)
		return
	}

	c.jsonResponse(w, http.StatusOK, res)
}

func (c *DrixyRulesController) handleCountRulesByRepository(w http.ResponseWriter, r *http.Request) {
	orgID, _ := c.getOrgAndUserInfo(r)
	if orgID == "" {
		c.jsonError(w, http.StatusUnauthorized, "Organization context required")
		return
	}

	res, err := c.useCases.CountRulesByRepositoryUseCase.Execute(r.Context(), orgID, nil)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "Failed to process rule request", err)
		return
	}

	c.jsonResponse(w, http.StatusOK, res)
}

func (c *DrixyRulesController) handleFindSuggestionsByRule(w http.ResponseWriter, r *http.Request) {
	orgID, _ := c.getOrgAndUserInfo(r)
	if orgID == "" {
		c.jsonError(w, http.StatusUnauthorized, "Organization context required")
		return
	}
	ruleID := r.URL.Query().Get("ruleId")

	res, err := c.useCases.FindSuggestionsByRuleUseCase.Execute(r.Context(), orgID, ruleID)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "Failed to process rule request", err)
		return
	}

	c.jsonResponse(w, http.StatusOK, res)
}

func (c *DrixyRulesController) handleFindRulesByFilter(w http.ResponseWriter, r *http.Request) {
	orgID, _ := c.getOrgAndUserInfo(r)
	if orgID == "" {
		c.jsonError(w, http.StatusUnauthorized, "Organization context required")
		return
	}

	filter := make(map[string]any)
	repoID := r.URL.Query().Get("repositoryId")
	dirID := r.URL.Query().Get("directoryId")
	status := r.URL.Query().Get("status")
	if status != "" {
		filter["status"] = status
	}

	res, err := c.useCases.FindRulesByFilterUseCase.Execute(r.Context(), orgID, filter, repoID, dirID)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "Failed to process rule request", err)
		return
	}

	c.jsonResponse(w, http.StatusOK, res)
}

func (c *DrixyRulesController) handleDeleteRuleInOrgByID(w http.ResponseWriter, r *http.Request) {
	orgID, userInfo := c.getOrgAndUserInfo(r)
	if orgID == "" {
		c.jsonError(w, http.StatusUnauthorized, "Organization context required")
		return
	}
	ruleID := r.URL.Query().Get("ruleId")
	teamID := r.URL.Query().Get("teamId")

	if ruleID == "" {
		c.jsonError(w, http.StatusBadRequest, "ruleId query parameter is required")
		return
	}

	deleted, err := c.useCases.DeleteRuleInOrgByIDUseCase.Execute(r.Context(), orgID, teamID, ruleID, userInfo)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "Failed to process rule request", err)
		return
	}

	c.jsonResponse(w, http.StatusOK, map[string]bool{"success": deleted})
}

func (c *DrixyRulesController) handleFindLibraryDrixyRules(w http.ResponseWriter, r *http.Request) {
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))

	dto := dtos.FindLibraryDrixyRulesDto{
		Page:     page,
		Limit:    limit,
		Search:   r.URL.Query().Get("search"),
		Language: r.URL.Query().Get("language"),
		Scope:    r.URL.Query().Get("scope"),
		Severity: r.URL.Query().Get("severity"),
	}

	res, err := c.useCases.FindLibraryDrixyRulesUseCase.Execute(r.Context(), dto)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "Failed to process rule request", err)
		return
	}

	c.jsonResponse(w, http.StatusOK, res)
}

func (c *DrixyRulesController) handleFindLibraryDrixyRulesWithFeedback(w http.ResponseWriter, r *http.Request) {
	_, userInfo := c.getOrgAndUserInfo(r)
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))

	filterDTO := dtos.FindLibraryDrixyRulesDto{
		Page:     page,
		Limit:    limit,
		Search:   r.URL.Query().Get("search"),
		Language: r.URL.Query().Get("language"),
		Scope:    r.URL.Query().Get("scope"),
		Severity: r.URL.Query().Get("severity"),
	}

	// The workspace comes from the verified session, never the request, and
	// selects the RLS tenant context for the feedback read
	// (AUDIT_REMEDIATION.md F-37).
	feedbackWorkspace, wsErr := auth.WorkspaceFromContext(r.Context())
	if wsErr != nil || feedbackWorkspace == uuid.Nil {
		c.jsonError(w, http.StatusUnauthorized, "missing workspace context")
		return
	}

	res, err := c.useCases.FindLibraryDrixyRulesWithFeedbackUC.Execute(
		r.Context(), feedbackWorkspace.String(), filterDTO, userInfo.UserID)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "Failed to process rule request", err)
		return
	}

	c.jsonResponse(w, http.StatusOK, res)
}

func (c *DrixyRulesController) handleFindLibraryDrixyRulesBuckets(w http.ResponseWriter, r *http.Request) {
	res, err := c.useCases.FindLibraryDrixyRulesBucketsUC.Execute(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "Failed to process rule request", err)
		return
	}

	c.jsonResponse(w, http.StatusOK, res)
}

func (c *DrixyRulesController) handleFindRecommendedDrixyRules(w http.ResponseWriter, r *http.Request) {
	orgID, _ := c.getOrgAndUserInfo(r)
	if orgID == "" {
		c.jsonError(w, http.StatusUnauthorized, "Organization context required")
		return
	}
	teamID := r.URL.Query().Get("teamId")
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))

	res, err := c.useCases.FindRecommendedDrixyRulesUC.Execute(r.Context(), orgID, teamID, limit)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "Failed to process rule request", err)
		return
	}

	c.jsonResponse(w, http.StatusOK, res)
}

func (c *DrixyRulesController) handleAddLibraryDrixyRules(w http.ResponseWriter, r *http.Request) {
	orgID, userInfo := c.getOrgAndUserInfo(r)
	if orgID == "" {
		c.jsonError(w, http.StatusUnauthorized, "Organization context required")
		return
	}

	var dto dtos.AddLibraryDrixyRulesDto
	if err := json.NewDecoder(r.Body).Decode(&dto); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "Invalid request body", err)
		return
	}

	res, err := c.useCases.AddLibraryDrixyRulesUseCase.Execute(r.Context(), orgID, dto, userInfo)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "Failed to process rule request", err)
		return
	}

	c.jsonResponse(w, http.StatusOK, res)
}

func (c *DrixyRulesController) handleGenerateDrixyRules(w http.ResponseWriter, r *http.Request) {
	orgID, _ := c.getOrgAndUserInfo(r)
	if orgID == "" {
		c.jsonError(w, http.StatusUnauthorized, "Organization context required")
		return
	}

	var dto usecases.GenerateDrixyRulesDTO
	if err := json.NewDecoder(r.Body).Decode(&dto); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "Invalid request body", err)
		return
	}

	res, err := c.useCases.GenerateDrixyRulesUseCase.Execute(r.Context(), dto, orgID)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "Failed to process rule request", err)
		return
	}

	c.jsonResponse(w, http.StatusOK, res)
}

func (c *DrixyRulesController) handleChangeStatusDrixyRules(w http.ResponseWriter, r *http.Request) {
	orgID, _ := c.getOrgAndUserInfo(r)
	if orgID == "" {
		c.jsonError(w, http.StatusUnauthorized, "Organization context required")
		return
	}

	var dto dtos.ChangeStatusDrixyRulesDTO
	if err := json.NewDecoder(r.Body).Decode(&dto); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "Invalid request body", err)
		return
	}

	if dto.Status == interfaces.DrixyRulesStatusActive && len(dto.RuleIDs) > 0 && c.useCases.FindByOrganizationIDUseCase != nil {
		delta := len(dto.RuleIDs)
		if existing, fErr := c.useCases.FindByOrganizationIDUseCase.Execute(r.Context(), orgID); fErr == nil && existing != nil {
			targetSet := make(map[string]bool, len(dto.RuleIDs))
			for _, id := range dto.RuleIDs {
				targetSet[id] = true
			}
			newlyActivated := 0
			for _, rule := range existing.Rules {
				if targetSet[rule.UUID] && rule.Status != interfaces.DrixyRulesStatusActive {
					newlyActivated++
				}
			}
			delta = newlyActivated
		}
		if ok, reason := c.enforceActiveRuleQuota(r.Context(), orgID, delta); !ok {
			c.jsonError(w, http.StatusForbidden, reason)
			return
		}
	}

	res, err := c.useCases.ChangeStatusDrixyRulesUseCase.Execute(r.Context(), orgID, dto)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "Failed to process rule request", err)
		return
	}

	c.jsonResponse(w, http.StatusOK, res)
}

func (c *DrixyRulesController) handleApplyPendingDrixyRules(w http.ResponseWriter, r *http.Request) {
	orgID, userInfo := c.getOrgAndUserInfo(r)
	if orgID == "" {
		c.jsonError(w, http.StatusUnauthorized, "Organization context required")
		return
	}

	var dto dtos.RuleIdsDto
	if err := json.NewDecoder(r.Body).Decode(&dto); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "Invalid request body", err)
		return
	}

	res, err := c.useCases.ApplyPendingDrixyRulesUseCase.Execute(r.Context(), orgID, dto, userInfo)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "Failed to process rule request", err)
		return
	}

	c.jsonResponse(w, http.StatusOK, res)
}

func (c *DrixyRulesController) handleDiscardPendingDrixyRules(w http.ResponseWriter, r *http.Request) {
	orgID, _ := c.getOrgAndUserInfo(r)
	if orgID == "" {
		c.jsonError(w, http.StatusUnauthorized, "Organization context required")
		return
	}

	var dto dtos.RuleIdsDto
	if err := json.NewDecoder(r.Body).Decode(&dto); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "Invalid request body", err)
		return
	}

	statusDTO := dtos.ChangeStatusDrixyRulesDTO{
		TeamID:  dto.TeamID,
		RuleIDs: dto.RuleIDs,
		Status:  interfaces.DrixyRulesStatusDeleted,
	}

	res, err := c.useCases.ChangeStatusDrixyRulesUseCase.Execute(r.Context(), orgID, statusDTO)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "Failed to process rule request", err)
		return
	}

	c.jsonResponse(w, http.StatusOK, res)
}

func (c *DrixyRulesController) handleConvertPendingUpdatesToNew(w http.ResponseWriter, r *http.Request) {
	orgID, userInfo := c.getOrgAndUserInfo(r)
	if orgID == "" {
		c.jsonError(w, http.StatusUnauthorized, "Organization context required")
		return
	}

	var dto dtos.RuleIdsDto
	if err := json.NewDecoder(r.Body).Decode(&dto); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "Invalid request body", err)
		return
	}

	res, err := c.useCases.ConvertPendingUpdatesToNewUseCase.Execute(r.Context(), orgID, dto, userInfo)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "Failed to process rule request", err)
		return
	}

	c.jsonResponse(w, http.StatusOK, res)
}

func (c *DrixyRulesController) handleCheckSyncStatus(w http.ResponseWriter, r *http.Request) {
	orgID, _ := c.getOrgAndUserInfo(r)
	if orgID == "" {
		c.jsonError(w, http.StatusUnauthorized, "Organization context required")
		return
	}
	teamID := r.URL.Query().Get("teamId")
	repoID := r.URL.Query().Get("repositoryId")

	res, err := c.useCases.CheckSyncStatusUseCase.Execute(r.Context(), orgID, teamID, repoID)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "Failed to process rule request", err)
		return
	}

	c.jsonResponse(w, http.StatusOK, res)
}

func (c *DrixyRulesController) handleListPastReviewers(w http.ResponseWriter, r *http.Request) {
	orgID, _ := c.getOrgAndUserInfo(r)
	if orgID == "" {
		c.jsonError(w, http.StatusUnauthorized, "Organization context required")
		return
	}
	teamID := r.URL.Query().Get("teamId")
	repoID := r.URL.Query().Get("repositoryId")
	months, _ := strconv.Atoi(r.URL.Query().Get("months"))

	res, err := c.useCases.ListPastReviewersUseCase.Execute(r.Context(), orgID, teamID, repoID, months)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "Failed to process rule request", err)
		return
	}

	c.jsonResponse(w, http.StatusOK, res)
}

func (c *DrixyRulesController) handleSyncIdeRules(w http.ResponseWriter, r *http.Request) {
	orgID, _ := c.getOrgAndUserInfo(r)
	if orgID == "" {
		c.jsonError(w, http.StatusUnauthorized, "Organization context required")
		return
	}

	var params usecases.ResyncRulesFromIdeParams
	if err := json.NewDecoder(r.Body).Decode(&params); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "Invalid request body", err)
		return
	}

	err := c.useCases.ResyncRulesFromIdeUseCase.Execute(r.Context(), orgID, params)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "Failed to process rule request", err)
		return
	}

	c.jsonResponse(w, http.StatusOK, map[string]bool{"success": true})
}

func (c *DrixyRulesController) handleFastSyncIdeRules(w http.ResponseWriter, r *http.Request) {
	orgID, _ := c.getOrgAndUserInfo(r)
	if orgID == "" {
		c.jsonError(w, http.StatusUnauthorized, "Organization context required")
		return
	}

	var params usecases.FastSyncIdeRulesParams
	if err := json.NewDecoder(r.Body).Decode(&params); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "Invalid request body", err)
		return
	}

	res, err := c.useCases.FastSyncIdeRulesUseCase.Execute(r.Context(), orgID, params)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "Failed to process rule request", err)
		return
	}

	c.jsonResponse(w, http.StatusOK, res)
}

func (c *DrixyRulesController) handleGetGlobalSourceRepositories(w http.ResponseWriter, r *http.Request) {
	orgID, _ := c.getOrgAndUserInfo(r)
	if orgID == "" {
		c.jsonError(w, http.StatusUnauthorized, "Organization context required")
		return
	}
	teamID := r.URL.Query().Get("teamId")

	res, err := c.useCases.GetGlobalRulesSourceRepositoriesUC.Execute(r.Context(), orgID, teamID)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "Failed to process rule request", err)
		return
	}

	c.jsonResponse(w, http.StatusOK, res)
}

func (c *DrixyRulesController) handleGetGlobalImportStatus(w http.ResponseWriter, r *http.Request) {
	orgID, _ := c.getOrgAndUserInfo(r)
	if orgID == "" {
		c.jsonError(w, http.StatusUnauthorized, "Organization context required")
		return
	}
	teamID := r.URL.Query().Get("teamId")

	res, err := c.useCases.GetGlobalRulesImportStatusUC.Execute(r.Context(), orgID, teamID)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "Failed to process rule request", err)
		return
	}

	c.jsonResponse(w, http.StatusOK, res)
}

func (c *DrixyRulesController) handleUpdateGlobalSourceRepositories(w http.ResponseWriter, r *http.Request) {
	orgID, _ := c.getOrgAndUserInfo(r)
	if orgID == "" {
		c.jsonError(w, http.StatusUnauthorized, "Organization context required")
		return
	}

	var body struct {
		TeamID       string                                   `json:"teamId"`
		Repositories []interfaces.GlobalRulesSourceRepository `json:"repositories"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "Invalid request body", err)
		return
	}

	res, err := c.useCases.UpdateGlobalRulesSourceReposUC.Execute(r.Context(), orgID, body.TeamID, body.Repositories)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "Failed to process rule request", err)
		return
	}

	c.jsonResponse(w, http.StatusOK, res)
}

func (c *DrixyRulesController) handleResyncGlobalRules(w http.ResponseWriter, r *http.Request) {
	orgID, _ := c.getOrgAndUserInfo(r)
	if orgID == "" {
		c.jsonError(w, http.StatusUnauthorized, "Organization context required")
		return
	}
	teamID := r.URL.Query().Get("teamId")

	res, err := c.useCases.ResyncGlobalRulesUseCase.Execute(r.Context(), orgID, teamID)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "Failed to process rule request", err)
		return
	}

	c.jsonResponse(w, http.StatusOK, res)
}

func (c *DrixyRulesController) handleGetPendingDrixyRules(w http.ResponseWriter, r *http.Request) {
	orgID, _ := c.getOrgAndUserInfo(r)
	if orgID == "" {
		c.jsonError(w, http.StatusUnauthorized, "Organization context required")
		return
	}
	repoID := r.URL.Query().Get("repositoryId")

	res, err := c.useCases.GetPendingDrixyRulesUseCase.Execute(r.Context(), orgID, repoID)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "Failed to process rule request", err)
		return
	}

	c.jsonResponse(w, http.StatusOK, res)
}

func (c *DrixyRulesController) handleGetPendingIdeRules(w http.ResponseWriter, r *http.Request) {
	orgID, _ := c.getOrgAndUserInfo(r)
	if orgID == "" {
		c.jsonError(w, http.StatusUnauthorized, "Organization context required")
		return
	}
	repoID := r.URL.Query().Get("repositoryId")

	res, err := c.useCases.GetPendingDrixyRulesUseCase.Execute(r.Context(), orgID, repoID)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "Failed to process rule request", err)
		return
	}

	c.jsonResponse(w, http.StatusOK, res)
}

func (c *DrixyRulesController) handleImportFastIdeRules(w http.ResponseWriter, r *http.Request) {
	orgID, userInfo := c.getOrgAndUserInfo(r)
	if orgID == "" {
		c.jsonError(w, http.StatusUnauthorized, "Organization context required")
		return
	}

	var dto dtos.ImportFastDrixyRulesDto
	if err := json.NewDecoder(r.Body).Decode(&dto); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "Invalid request body", err)
		return
	}

	res, err := c.useCases.ImportFastDrixyRulesUseCase.Execute(r.Context(), orgID, dto, userInfo)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "Failed to process rule request", err)
		return
	}

	c.jsonResponse(w, http.StatusOK, res)
}

func (c *DrixyRulesController) handleReviewFastIdeRules(w http.ResponseWriter, r *http.Request) {
	orgID, _ := c.getOrgAndUserInfo(r)
	if orgID == "" {
		c.jsonError(w, http.StatusUnauthorized, "Organization context required")
		return
	}

	var dto dtos.ReviewFastDrixyRulesDto
	if err := json.NewDecoder(r.Body).Decode(&dto); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "Invalid request body", err)
		return
	}

	if len(dto.ActivateRuleIDs) > 0 {
		_, _ = c.useCases.ChangeStatusDrixyRulesUseCase.Execute(r.Context(), orgID, dtos.ChangeStatusDrixyRulesDTO{
			RuleIDs: dto.ActivateRuleIDs,
			Status:  interfaces.DrixyRulesStatusActive,
		})
	}
	if len(dto.DeleteRuleIDs) > 0 {
		_, _ = c.useCases.ChangeStatusDrixyRulesUseCase.Execute(r.Context(), orgID, dtos.ChangeStatusDrixyRulesDTO{
			RuleIDs: dto.DeleteRuleIDs,
			Status:  interfaces.DrixyRulesStatusDeleted,
		})
	}

	c.jsonResponse(w, http.StatusOK, map[string]bool{"success": true})
}

func (c *DrixyRulesController) handleGetInheritedRules(w http.ResponseWriter, r *http.Request) {
	orgID, _ := c.getOrgAndUserInfo(r)
	if orgID == "" {
		c.jsonError(w, http.StatusUnauthorized, "Organization context required")
		return
	}
	repoID := r.URL.Query().Get("repositoryId")
	dirID := r.URL.Query().Get("directoryId")

	res, err := c.useCases.GetInheritedRulesUseCase.Execute(r.Context(), orgID, repoID, dirID)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "Failed to process rule request", err)
		return
	}

	c.jsonResponse(w, http.StatusOK, res)
}

func (c *DrixyRulesController) handleResyncIdeRules(w http.ResponseWriter, r *http.Request) {
	orgID, _ := c.getOrgAndUserInfo(r)
	if orgID == "" {
		c.jsonError(w, http.StatusUnauthorized, "Organization context required")
		return
	}

	var params usecases.ResyncRulesFromIdeParams
	if err := json.NewDecoder(r.Body).Decode(&params); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "Invalid request body", err)
		return
	}

	err := c.useCases.ResyncRulesFromIdeUseCase.Execute(r.Context(), orgID, params)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "Failed to process rule request", err)
		return
	}

	c.jsonResponse(w, http.StatusOK, map[string]bool{"success": true})
}

func (c *DrixyRulesController) handleManageImportedDrixyRules(w http.ResponseWriter, r *http.Request) {
	orgID, _ := c.getOrgAndUserInfo(r)
	if orgID == "" {
		c.jsonError(w, http.StatusUnauthorized, "Organization context required")
		return
	}
	teamID := r.URL.Query().Get("teamId")

	var dto dtos.ManageImportedDrixyRulesDto
	if err := json.NewDecoder(r.Body).Decode(&dto); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "Invalid request body", err)
		return
	}

	res, err := c.useCases.ManageImportedDrixyRulesUseCase.Execute(r.Context(), orgID, teamID, dto)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "Failed to process rule request", err)
		return
	}

	c.jsonResponse(w, http.StatusOK, res)
}

func (c *DrixyRulesController) handleCountImportedDrixyRules(w http.ResponseWriter, r *http.Request) {
	orgID, _ := c.getOrgAndUserInfo(r)
	if orgID == "" {
		c.jsonError(w, http.StatusUnauthorized, "Organization context required")
		return
	}
	teamID := r.URL.Query().Get("teamId")
	repoID := r.URL.Query().Get("repositoryId")

	counts, err := c.useCases.ManageImportedDrixyRulesUseCase.Count(r.Context(), orgID, teamID, repoID)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "Failed to process rule request", err)
		return
	}

	c.jsonResponse(w, http.StatusOK, counts)
}

func isAgentInstructionFilename(relPath string) bool {
	if utils.IsIdeRuleSource(relPath) {
		return true
	}
	base := strings.ToLower(filepath.Base(filepath.ToSlash(strings.TrimSpace(relPath))))
	return base == "gemini.md" || base == "conventions.md"
}

func (c *DrixyRulesController) handleListDiscoveredInstructionSources(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || wsID == uuid.Nil {
		c.jsonError(w, http.StatusUnauthorized, "Organization context required")
		return
	}
	if c.instructionStore == nil {
		c.jsonError(w, http.StatusServiceUnavailable, "Instruction source store unavailable")
		return
	}
	repoID := strings.TrimSpace(r.URL.Query().Get("repositoryId"))
	status := strings.ToUpper(strings.TrimSpace(r.URL.Query().Get("status")))
	limit := 200
	if rawLim := strings.TrimSpace(r.URL.Query().Get("limit")); rawLim != "" {
		if v, convErr := strconv.Atoi(rawLim); convErr == nil && v > 0 && v <= 500 {
			limit = v
		}
	}
	items, err := c.instructionStore.ListInstructionSources(r.Context(), wsID, repoID, status, limit)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "Failed loading discovered instruction sources", err)
		return
	}
	if items == nil {
		items = []database.InstructionFileSourceRecord{}
	}
	c.jsonResponse(w, http.StatusOK, map[string]any{"sources": items})
}

func (c *DrixyRulesController) handleApproveInstructionSource(w http.ResponseWriter, r *http.Request) {
	c.mutateInstructionSourceApproval(w, r, "APPROVED")
}

func (c *DrixyRulesController) handleRejectInstructionSource(w http.ResponseWriter, r *http.Request) {
	c.mutateInstructionSourceApproval(w, r, "REJECTED")
}

func (c *DrixyRulesController) mutateInstructionSourceApproval(w http.ResponseWriter, r *http.Request, targetStatus string) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || wsID == uuid.Nil {
		c.jsonError(w, http.StatusUnauthorized, "Organization context required")
		return
	}
	if c.instructionStore == nil {
		c.jsonError(w, http.StatusServiceUnavailable, "Instruction source store unavailable")
		return
	}
	sourceID, err := uuid.Parse(strings.TrimSpace(chi.URLParam(r, "sourceId")))
	if err != nil || sourceID == uuid.Nil {
		c.jsonError(w, http.StatusBadRequest, "Valid instruction source ID is required")
		return
	}
	var actorID uuid.UUID
	if profile, ok := auth.AccountProfileFromContext(r.Context()); ok && profile != nil {
		actorID = profile.ID
	}
	updated, err := c.instructionStore.SetInstructionSourceApproval(r.Context(), wsID, sourceID, actorID, targetStatus)
	if err != nil {
		if errors.Is(err, database.ErrInstructionSourceNotFound) {
			c.jsonError(w, http.StatusNotFound, "Instruction file source not found")
			return
		}
		writeJSONError(w, r, http.StatusInternalServerError, "Failed updating instruction source approval", err)
		return
	}
	c.jsonResponse(w, http.StatusOK, updated)
}

func (c *DrixyRulesController) handleGetAgentInstructionFiles(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || wsID == uuid.Nil {
		c.jsonError(w, http.StatusUnauthorized, "Organization context required")
		return
	}
	if c.repo == nil {
		c.jsonResponse(w, http.StatusOK, []any{})
		return
	}
	repos, err := c.repo.ListTrackedRepositories(r.Context(), wsID)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "Failed loading tracked repositories", err)
		return
	}
	results := make([]map[string]any, 0, len(repos))
	for _, tr := range repos {
		if !tr.IsActive {
			continue
		}
		entry := map[string]any{
			"repositoryId":   tr.ID.String(),
			"repositoryName": tr.NamespacePath,
			"files":          []string{},
		}
		if c.scmResolver == nil {
			entry["unavailable"] = true
			results = append(results, entry)
			continue
		}
		resolved, resErr := c.scmResolver.Resolve(r.Context(), wsID, tr.ID)
		if resErr != nil || resolved == nil || resolved.Adapter == nil {
			entry["unavailable"] = true
			results = append(results, entry)
			continue
		}
		branch := tr.DefaultBranch
		if branch == "" {
			branch = "main"
		}
		allFiles, listErr := resolved.Adapter.GetRepositoryAllFiles(r.Context(), resolved.OrgData, resolved.Descriptor, branch, nil, nil, 500)
		if listErr != nil {
			// Fallback to direct candidate batch fetch when tree listing fails.
			candidates := []string{"CLAUDE.md", "AGENTS.md", "GEMINI.md", ".cursorrules", ".windsurfrules", ".github/copilot-instructions.md", "CONVENTIONS.md"}
			batch, batchErr := resolved.Adapter.GetRepositoryContentBatch(r.Context(), resolved.OrgData, resolved.Descriptor, candidates, branch)
			if batchErr != nil {
				entry["unavailable"] = true
				results = append(results, entry)
				continue
			}
			found := make([]string, 0)
			for _, candidate := range candidates {
				if f, ok := batch[candidate]; ok && f != nil && f.Content != "" {
					found = append(found, candidate)
				}
			}
			entry["files"] = found
			results = append(results, entry)
			continue
		}
		found := make([]string, 0)
		for _, f := range allFiles {
			if f != nil && isAgentInstructionFilename(f.Path) {
				found = append(found, f.Path)
			}
		}
		entry["files"] = found
		results = append(results, entry)
	}
	c.jsonResponse(w, http.StatusOK, results)
}

func (c *DrixyRulesController) handleListCommandPreferences(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || wsID == uuid.Nil {
		c.jsonError(w, http.StatusUnauthorized, "Organization context required")
		return
	}
	if c.cmdPrefsStore == nil {
		c.jsonError(w, http.StatusServiceUnavailable, "Command preferences store unavailable")
		return
	}
	repoID := strings.TrimSpace(r.URL.Query().Get("repositoryId"))
	items, err := c.cmdPrefsStore.ListWorkspacePreferences(r.Context(), wsID, repoID, 50)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "Failed listing command preferences", err)
		return
	}
	if items == nil {
		items = []commands.PRReviewPreferences{}
	}
	c.jsonResponse(w, http.StatusOK, map[string]any{"preferences": items})
}

func (c *DrixyRulesController) handleResumeCommandPreferences(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || wsID == uuid.Nil {
		c.jsonError(w, http.StatusUnauthorized, "Organization context required")
		return
	}
	if profile, ok := auth.AccountProfileFromContext(r.Context()); ok && profile != nil {
		if !rbac.NewPolicyEngine().Can(profile.Role, rbac.ActionManage, rbac.ResourceRules) {
			c.jsonError(w, http.StatusForbidden, "Admin or Owner role required")
			return
		}
	}
	if c.cmdPrefsStore == nil {
		c.jsonError(w, http.StatusServiceUnavailable, "Command preferences store unavailable")
		return
	}
	var req struct {
		RepositoryID string   `json:"repositoryId"`
		PullNumber   int      `json:"pullNumber"`
		Paths        []string `json:"paths"`
	}
	if decErr := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64*1024)).Decode(&req); decErr != nil {
		c.jsonError(w, http.StatusBadRequest, "Invalid resume payload")
		return
	}
	var actor string
	if profile, ok := auth.AccountProfileFromContext(r.Context()); ok && profile != nil {
		actor = profile.Email
	}
	updated, rErr := c.cmdPrefsStore.Resume(r.Context(), wsID, req.RepositoryID, req.PullNumber, req.Paths, actor)
	if rErr != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "Failed resuming review preferences", rErr)
		return
	}
	c.jsonResponse(w, http.StatusOK, updated)
}

func (c *DrixyRulesController) handleListCommandLearnings(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || wsID == uuid.Nil {
		c.jsonError(w, http.StatusUnauthorized, "Organization context required")
		return
	}
	if c.cmdPrefsStore == nil {
		c.jsonError(w, http.StatusServiceUnavailable, "Command learnings store unavailable")
		return
	}
	repoID := strings.TrimSpace(r.URL.Query().Get("repositoryId"))
	items, err := c.cmdPrefsStore.ListLearnings(r.Context(), wsID, repoID, 100)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "Failed listing command learnings", err)
		return
	}
	if items == nil {
		items = []commands.ConversationLearningRecord{}
	}
	c.jsonResponse(w, http.StatusOK, map[string]any{"learnings": items})
}

func (c *DrixyRulesController) handleDeleteCommandLearning(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || wsID == uuid.Nil {
		c.jsonError(w, http.StatusUnauthorized, "Organization context required")
		return
	}
	if profile, ok := auth.AccountProfileFromContext(r.Context()); ok && profile != nil {
		if !rbac.NewPolicyEngine().Can(profile.Role, rbac.ActionManage, rbac.ResourceRules) {
			c.jsonError(w, http.StatusForbidden, "Admin or Owner role required")
			return
		}
	}
	if c.cmdPrefsStore == nil {
		c.jsonError(w, http.StatusServiceUnavailable, "Command learnings store unavailable")
		return
	}
	learningID, parseErr := uuid.Parse(strings.TrimSpace(chi.URLParam(r, "learningId")))
	if parseErr != nil || learningID == uuid.Nil {
		c.jsonError(w, http.StatusBadRequest, "Valid learningId required")
		return
	}
	if dErr := c.cmdPrefsStore.DeleteLearning(r.Context(), wsID, learningID); dErr != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "Failed deleting command learning", dErr)
		return
	}
	c.jsonResponse(w, http.StatusOK, map[string]any{"deleted": true, "id": learningID})
}
