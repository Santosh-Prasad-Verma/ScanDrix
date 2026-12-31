package controllers

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/api/dtos"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/auth/mailer"
	"github.com/scandrix/backend/internal/cache"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/enterprise/license"
	"github.com/scandrix/backend/internal/notifications/templates"
	teamusecases "github.com/scandrix/backend/internal/organization/application/usecases/team"
	memberusecases "github.com/scandrix/backend/internal/organization/application/usecases/teammembers"
	memberdomain "github.com/scandrix/backend/internal/organization/domain/teammembers"
	"github.com/scandrix/backend/pkg/models"
)

// TeamRepository defines the legacy data access contract for teams and team members.
type TeamRepository interface {
	CreateTeam(ctx context.Context, wsID uuid.UUID, name, description string) (*models.Team, error)
	ListTeams(ctx context.Context, wsID uuid.UUID) ([]models.Team, error)
	ListTeamMembers(ctx context.Context, wsID, teamID uuid.UUID) ([]models.TeamMember, error)
	GetUserByEmail(ctx context.Context, email string) (*database.UserRecord, error)
	AddTeamMember(ctx context.Context, wsID, teamID, userID uuid.UUID, email, role string) error
	RemoveTeamMember(ctx context.Context, wsID, teamID, userID uuid.UUID) error
}

// TeamInvitationStore defines invitation lookup and acceptance persistence.
type TeamInvitationStore interface {
	GetTeamInvitation(ctx context.Context, invID uuid.UUID) (*database.TeamInvitationRecord, error)
	AcceptTeamInvitation(ctx context.Context, invID, callerUserID uuid.UUID, callerEmail string) (*database.TeamInvitationRecord, error)
	DeclineTeamInvitation(ctx context.Context, invID uuid.UUID, callerEmail string) (*database.TeamInvitationRecord, error)
}

type teamInvitationWriter interface {
	CreateOrRefreshTeamInvitation(ctx context.Context, inv database.TeamInvitationRecord) error
}

// TeamController manages developer teams and member assignments via Clean Architecture.
type TeamController struct {
	repo                        TeamRepository
	invitationStore             TeamInvitationStore
	cache                       *cache.Client
	createTeamUC                *teamusecases.CreateTeamUseCase
	listTeamsUC                 *teamusecases.ListTeamsUseCase
	listTeamsWithIntegrationsUC *teamusecases.ListTeamsWithIntegrationsUseCase
	createMemberUC              *memberusecases.CreateOrUpdateTeamMembersUseCase
	deleteMemberUC              *memberusecases.DeleteTeamMemberUseCase
	getMembersUC                *memberusecases.GetTeamMembersUseCase
	entitlementResolver         *license.Resolver
	mailer                      mailer.EmailSender
	appBaseURL                  string
}

// NewTeamController initializes the team controller with repository persistence.
func NewTeamController(repo TeamRepository) *TeamController {
	if isNilInterface(repo) {
		repo = nil
	}
	var invStore TeamInvitationStore
	if s, ok := repo.(TeamInvitationStore); ok && !isNilInterface(s) {
		invStore = s
	}
	return &TeamController{repo: repo, invitationStore: invStore}
}

// WithInvitationStore attaches persistent team invitation storage.
func (c *TeamController) WithInvitationStore(store TeamInvitationStore) *TeamController {
	if c != nil && !isNilInterface(store) {
		c.invitationStore = store
	}
	return c
}

// WithMailer attaches transactional email delivery for role and membership updates.
func (c *TeamController) WithMailer(sender mailer.EmailSender, appBaseURL string) *TeamController {
	if c != nil {
		c.mailer = sender
		c.appBaseURL = normalizeMailBaseURL(appBaseURL)
	}
	return c
}

// SetCacheClient attaches a Redis cache client to cache team listings and invalidate on writes.
func (c *TeamController) SetCacheClient(client *cache.Client) {
	if c != nil {
		c.cache = client
	}
}

func (c *TeamController) invalidateTeamCache(ctx context.Context, wsID uuid.UUID) {
	if c == nil || c.cache == nil || wsID == uuid.Nil {
		return
	}
	prefix := "scandrix:v1:ws:" + wsID.String() + ":"
	_ = c.cache.Delete(ctx, prefix+"teams", prefix+"teams_list", prefix+"seats", prefix+"checklist")
}

// WithEntitlements attaches the entitlement resolver used to enforce seat
// quotas when members are invited.
func (c *TeamController) WithEntitlements(r *license.Resolver) *TeamController {
	c.entitlementResolver = r
	return c
}

// WithUseCases injects the Clean Architecture domain use cases and services.
func (c *TeamController) WithUseCases(
	createTeam *teamusecases.CreateTeamUseCase,
	listTeams *teamusecases.ListTeamsUseCase,
	listIntegrations *teamusecases.ListTeamsWithIntegrationsUseCase,
	createMember *memberusecases.CreateOrUpdateTeamMembersUseCase,
	deleteMember *memberusecases.DeleteTeamMemberUseCase,
	getMembers *memberusecases.GetTeamMembersUseCase,
) *TeamController {
	c.createTeamUC = createTeam
	c.listTeamsUC = listTeams
	c.listTeamsWithIntegrationsUC = listIntegrations
	c.createMemberUC = createMember
	c.deleteMemberUC = deleteMember
	c.getMembersUC = getMembers
	return c
}

// Routes mounts team endpoints.
func (c *TeamController) Routes() chi.Router {
	r := chi.NewRouter()

	r.Post("/", c.handleCreateTeam)
	r.Get("/", c.handleListTeams)
	r.Put("/", auth.RoleGuard(models.RoleAdmin, c.handleUpdateTeamByBody))
	r.Delete("/", auth.RoleGuard(models.RoleAdmin, c.handleDeleteTeamByQueryOrBody))
	r.Get("/get-by-id", c.handleGetTeamByID)
	r.Get("/first-created", c.handleFirstCreatedTeam)
	r.Patch("/{id}", auth.RoleGuard(models.RoleAdmin, c.handleUpdateTeam))
	r.Delete("/{id}", auth.RoleGuard(models.RoleAdmin, c.handleDeleteTeam))
	r.Get("/list-with-integrations", c.handleListWithIntegrations)
	r.Get("/{id}/members", c.handleListTeamMembers)
	r.Post("/{id}/members", c.handleAddTeamMember)
	r.Patch("/{id}/members/{userId}", auth.RoleGuard(models.RoleAdmin, c.handleUpdateTeamMemberRole))
	r.Delete("/{id}/members/{userId}", auth.RoleGuard(models.RoleAdmin, c.handleRemoveTeamMember))

	return r
}

func (c *TeamController) handleCreateTeam(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}

	var req dtos.CreateTeamRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Name) == "" {
		writeJSONError(w, r, http.StatusBadRequest, "team name is required", nil)
		return
	}
	cleanName, nameErr := auth.SanitizeHumanName(req.Name, 80)
	if nameErr != nil {
		writeJSONError(w, r, http.StatusBadRequest, "team name contains unsupported characters or exceeds allowed length", nil)
		return
	}
	req.Name = cleanName
	req.Description = auth.NormalizeHeaderSafeText(req.Description, 500)

	if c.repo == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "database service unavailable", nil)
		return
	}

	if c.createTeamUC != nil {
		team, err := c.createTeamUC.Execute(r.Context(), wsID, req.Name, req.Description, "least_busy")
		if err != nil {
			errMsg := err.Error()
			if errors.Is(err, database.ErrTeamAlreadyExists) || strings.Contains(errMsg, "already exists") {
				writeJSONError(w, r, http.StatusConflict, errMsg, nil)
				return
			}
			if strings.Contains(errMsg, "required") {
				writeJSONError(w, r, http.StatusBadRequest, errMsg, nil)
				return
			}
			slog.Error("Failed creating team via usecase", "error", err, "workspace_id", wsID)
			writeJSONError(w, r, http.StatusInternalServerError, "failed creating team", nil)
			return
		}
		c.invalidateTeamCache(r.Context(), wsID)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(dtos.TeamResponse{
			ID:          team.UUID,
			WorkspaceID: team.WorkspaceID,
			Name:        team.Name,
			Description: team.Description,
			MemberCount: 0,
			CreatedAt:   team.CreatedAt,
		})
		return
	}

	team, err := c.repo.CreateTeam(r.Context(), wsID, req.Name, req.Description)
	if err != nil {
		if errors.Is(err, database.ErrTeamAlreadyExists) || strings.Contains(err.Error(), "already exists") {
			writeJSONError(w, r, http.StatusConflict, database.ErrTeamAlreadyExists.Error(), nil)
			return
		}
		writeJSONError(w, r, http.StatusInternalServerError, "failed creating team", nil)
		return
	}
	c.invalidateTeamCache(r.Context(), wsID)

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(dtos.TeamResponse{
		ID:          team.ID,
		WorkspaceID: team.WorkspaceID,
		Name:        team.Name,
		Description: team.Description,
		MemberCount: 0,
		CreatedAt:   team.CreatedAt,
	})
}

type teamUpdater interface {
	UpdateTeam(ctx context.Context, wsID, teamID uuid.UUID, name, description string) (*models.Team, error)
}

type teamDeleter interface {
	DeleteTeam(ctx context.Context, wsID, teamID uuid.UUID) error
}

type teamMemberCountBulkReader interface {
	CountTeamMembersByWorkspace(ctx context.Context, wsID uuid.UUID) (map[uuid.UUID]int, error)
}

type teamMemberRoleUpdater interface {
	UpdateTeamMemberRole(ctx context.Context, wsID, teamID, userID uuid.UUID, role string) error
}

func (c *TeamController) handleUpdateTeam(w http.ResponseWriter, r *http.Request) {
	teamID, err := uuid.Parse(strings.TrimSpace(chi.URLParam(r, "id")))
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid team id", nil)
		return
	}
	var req dtos.CreateTeamRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Name) == "" {
		writeJSONError(w, r, http.StatusBadRequest, "team name is required", nil)
		return
	}
	c.applyTeamUpdate(w, r, teamID, req.Name, req.Description)
}

func (c *TeamController) handleUpdateTeamByBody(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID          string `json:"id"`
		UUID        string `json:"uuid"`
		TeamID      string `json:"teamId"`
		Name        string `json:"name"`
		Description string `json:"description"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || strings.TrimSpace(body.Name) == "" {
		writeJSONError(w, r, http.StatusBadRequest, "team name is required", nil)
		return
	}
	rawID := strings.TrimSpace(body.ID)
	if rawID == "" {
		rawID = strings.TrimSpace(body.UUID)
	}
	if rawID == "" {
		rawID = strings.TrimSpace(body.TeamID)
	}
	if rawID == "" {
		rawID = strings.TrimSpace(r.URL.Query().Get("id"))
	}
	teamID, err := uuid.Parse(rawID)
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid team id", nil)
		return
	}
	c.applyTeamUpdate(w, r, teamID, body.Name, body.Description)
}

func (c *TeamController) applyTeamUpdate(w http.ResponseWriter, r *http.Request, teamID uuid.UUID, name, description string) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}
	updater, ok := c.repo.(teamUpdater)
	if !ok || updater == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "team update is unavailable on this repository", nil)
		return
	}
	cleanName, nameErr := auth.SanitizeHumanName(name, 80)
	if nameErr != nil {
		writeJSONError(w, r, http.StatusBadRequest, "team name contains unsupported characters or exceeds allowed length", nil)
		return
	}
	cleanDesc := auth.NormalizeHeaderSafeText(description, 500)
	updated, err := updater.UpdateTeam(r.Context(), wsID, teamID, cleanName, cleanDesc)
	if err != nil {
		if errors.Is(err, database.ErrTeamAlreadyExists) || strings.Contains(err.Error(), "already exists") {
			writeJSONError(w, r, http.StatusConflict, database.ErrTeamAlreadyExists.Error(), nil)
			return
		}
		writeJSONError(w, r, http.StatusInternalServerError, "failed updating team", nil)
		return
	}
	c.invalidateTeamCache(r.Context(), wsID)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(dtos.TeamResponse{
		ID:          updated.ID,
		WorkspaceID: updated.WorkspaceID,
		Name:        updated.Name,
		Description: updated.Description,
		CreatedAt:   updated.CreatedAt,
	})
}

func (c *TeamController) handleDeleteTeam(w http.ResponseWriter, r *http.Request) {
	teamID, err := uuid.Parse(strings.TrimSpace(chi.URLParam(r, "id")))
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid team id", nil)
		return
	}
	c.applyTeamDelete(w, r, teamID)
}

func (c *TeamController) handleDeleteTeamByQueryOrBody(w http.ResponseWriter, r *http.Request) {
	rawID := strings.TrimSpace(r.URL.Query().Get("id"))
	if rawID == "" {
		rawID = strings.TrimSpace(r.URL.Query().Get("teamId"))
	}
	if rawID == "" && r.Body != nil {
		var body struct {
			ID     string `json:"id"`
			UUID   string `json:"uuid"`
			TeamID string `json:"teamId"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err == nil {
			rawID = strings.TrimSpace(body.ID)
			if rawID == "" {
				rawID = strings.TrimSpace(body.UUID)
			}
			if rawID == "" {
				rawID = strings.TrimSpace(body.TeamID)
			}
		}
	}
	teamID, err := uuid.Parse(rawID)
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid team id", nil)
		return
	}
	c.applyTeamDelete(w, r, teamID)
}

func (c *TeamController) applyTeamDelete(w http.ResponseWriter, r *http.Request, teamID uuid.UUID) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}
	deleter, ok := c.repo.(teamDeleter)
	if !ok || deleter == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "team deletion is unavailable on this repository", nil)
		return
	}
	if err := deleter.DeleteTeam(r.Context(), wsID, teamID); err != nil {
		writeJSONError(w, r, http.StatusNotFound, "failed deleting team", nil)
		return
	}
	c.invalidateTeamCache(r.Context(), wsID)
	w.WriteHeader(http.StatusNoContent)
}

func (c *TeamController) resolveWorkspaceTeamResponses(ctx context.Context, wsID uuid.UUID) ([]dtos.TeamResponse, error) {
	var bulkCounts map[uuid.UUID]int
	if bulkReader, ok := c.repo.(teamMemberCountBulkReader); ok && bulkReader != nil && wsID != uuid.Nil {
		bulkCounts, _ = bulkReader.CountTeamMembersByWorkspace(ctx, wsID)
	}
	if c.listTeamsUC != nil {
		profile, ok := auth.AccountProfileFromContext(ctx)
		var userID *uuid.UUID
		var userRole string
		if ok && profile != nil {
			userID = &profile.ID
			userRole = string(profile.Role)
		}
		teams, err := c.listTeamsUC.ExecuteWithRole(ctx, wsID, userID, userRole)
		if err != nil {
			return nil, err
		}
		res := make([]dtos.TeamResponse, 0, len(teams))
		for _, t := range teams {
			memberCount := 0
			if bulkCounts != nil {
				memberCount = bulkCounts[t.UUID]
			} else if c.getMembersUC != nil {
				mems, _ := c.getMembersUC.Execute(ctx, wsID, t.UUID, false)
				memberCount = len(mems)
			}
			res = append(res, dtos.TeamResponse{
				ID:          t.UUID,
				WorkspaceID: t.WorkspaceID,
				Name:        t.Name,
				Description: t.Description,
				MemberCount: memberCount,
				CreatedAt:   t.CreatedAt,
			})
		}
		return res, nil
	}
	if c.repo == nil {
		return []dtos.TeamResponse{}, nil
	}
	teams, err := c.repo.ListTeams(ctx, wsID)
	if err != nil {
		return nil, err
	}
	res := make([]dtos.TeamResponse, 0, len(teams))
	for _, t := range teams {
		memberCount := 0
		if bulkCounts != nil {
			memberCount = bulkCounts[t.ID]
		} else {
			members, _ := c.repo.ListTeamMembers(ctx, wsID, t.ID)
			memberCount = len(members)
		}
		res = append(res, dtos.TeamResponse{
			ID:          t.ID,
			WorkspaceID: t.WorkspaceID,
			Name:        t.Name,
			Description: t.Description,
			MemberCount: memberCount,
			CreatedAt:   t.CreatedAt,
		})
	}
	return res, nil
}

func (c *TeamController) handleGetTeamByID(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}
	rawID := strings.TrimSpace(r.URL.Query().Get("id"))
	if rawID == "" {
		rawID = strings.TrimSpace(r.URL.Query().Get("teamId"))
	}
	teamID, err := uuid.Parse(rawID)
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid team id", nil)
		return
	}
	teams, err := c.resolveWorkspaceTeamResponses(r.Context(), wsID)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed loading teams", nil)
		return
	}
	for _, t := range teams {
		if t.ID == teamID {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(t)
			return
		}
	}
	writeJSONError(w, r, http.StatusNotFound, "team not found", nil)
}

func (c *TeamController) handleFirstCreatedTeam(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}
	teams, err := c.resolveWorkspaceTeamResponses(r.Context(), wsID)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed loading teams", nil)
		return
	}
	if len(teams) == 0 {
		writeJSONError(w, r, http.StatusNotFound, "no teams found in workspace", nil)
		return
	}
	first := teams[0]
	for _, candidate := range teams[1:] {
		if candidate.CreatedAt.Before(first.CreatedAt) {
			first = candidate
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(first)
}

type teamAuditLogger interface {
	InsertAuditLog(ctx context.Context, wsID uuid.UUID, actorID, actorEmail, ipAddress, action, targetType, targetID string, metadata []byte) error
}

func (c *TeamController) recordAudit(r *http.Request, wsID uuid.UUID, action, targetType, targetID string, meta map[string]any) {
	if c == nil || c.repo == nil || wsID == uuid.Nil {
		return
	}
	logger, ok := c.repo.(teamAuditLogger)
	if !ok || logger == nil {
		return
	}
	actorID, actorEmail := "", ""
	if p, ok := auth.AccountProfileFromContext(r.Context()); ok && p != nil {
		if p.ID != uuid.Nil {
			actorID = p.ID.String()
		}
		actorEmail = p.Email
	}
	raw, _ := json.Marshal(meta)
	if err := logger.InsertAuditLog(r.Context(), wsID, actorID, actorEmail, r.RemoteAddr, action, targetType, targetID, raw); err != nil {
		slog.Warn("team.audit_log_failed", "workspace_id", wsID, "action", action, "target_id", targetID, "error", err)
	}
}

func (c *TeamController) handleUpdateTeamMemberRole(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}
	teamID, err := uuid.Parse(strings.TrimSpace(chi.URLParam(r, "id")))
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid team id", nil)
		return
	}
	userID, err := uuid.Parse(strings.TrimSpace(chi.URLParam(r, "userId")))
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid user id", nil)
		return
	}
	var req struct {
		Role string `json:"role"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Role) == "" {
		writeJSONError(w, r, http.StatusBadRequest, "role is required", nil)
		return
	}
	normRole := strings.ToLower(strings.TrimSpace(req.Role))
	if normRole != "owner" && normRole != "admin" && normRole != "member" && normRole != "viewer" {
		writeJSONError(w, r, http.StatusBadRequest, "invalid role: must be owner, admin, member, or viewer", nil)
		return
	}
	updater, ok := c.repo.(teamMemberRoleUpdater)
	if !ok || updater == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "member role update is unavailable", nil)
		return
	}
	if err := updater.UpdateTeamMemberRole(r.Context(), wsID, teamID, userID, normRole); err != nil {
		writeJSONError(w, r, http.StatusNotFound, "team member not found", nil)
		return
	}
	c.recordAudit(r, wsID, "team.member_role_updated", "team_member", userID.String(), map[string]any{
		"team_id": teamID.String(),
		"role":    normRole,
	})
	if c.mailer != nil {
		targetEmail, targetName := resolveMemberEmailAndName(r.Context(), c.repo, wsID, teamID, userID)
		if targetEmail != "" {
			_, _, orgName := resolveWorkspaceOwnerAndName(r.Context(), c.repo, wsID)
			if mailErr := c.mailer.SendRoleOrMembershipChangedEmail(r.Context(), targetEmail, templates.RoleOrMembershipChangedDetails{
				RecipientName: targetName,
				OrgName:       orgName,
				Action:        "Role permissions updated",
				NewRole:       normRole,
				ActorEmail:    actorEmailFromContext(r.Context()),
				SettingsURL:   normalizeMailBaseURL(c.appBaseURL) + "/organization/general",
			}); mailErr != nil {
				slog.Warn("team.email.role_changed_failed", "workspace_id", wsID, "user_id", userID, "error", mailErr)
			}
		}
	}
	c.invalidateTeamCache(r.Context(), wsID)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "role": normRole})
}

func (c *TeamController) loadTeamsCached(ctx context.Context, wsID uuid.UUID) ([]dtos.TeamResponse, error) {
	cKey := ""
	if wsID != uuid.Nil {
		cKey = "scandrix:v1:ws:" + wsID.String() + ":teams_list"
		if cached, ok := cache.GetJSON[[]dtos.TeamResponse](ctx, c.cache, cKey); ok {
			return cached, nil
		}
	}
	res, err := c.resolveWorkspaceTeamResponses(ctx, wsID)
	if err != nil {
		return nil, err
	}
	if cKey != "" {
		cache.SetJSON(ctx, c.cache, cKey, res, 30*time.Second)
	}
	return res, nil
}

func (c *TeamController) handleListTeams(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}

	res, err := c.loadTeamsCached(r.Context(), wsID)
	if err != nil {
		slog.Error("Failed to list teams", "workspace_id", wsID, "error", err)
		writeJSONError(w, r, http.StatusInternalServerError, "failed listing teams", nil)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(res)
}

func (c *TeamController) handleListWithIntegrations(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}

	if c.listTeamsWithIntegrationsUC != nil {
		teams, err := c.listTeamsWithIntegrationsUC.Execute(r.Context(), wsID)
		if err != nil {
			slog.Error("Failed to list teams with integrations", "workspace_id", wsID, "error", err)
			writeJSONError(w, r, http.StatusInternalServerError, "failed to list teams with integrations", nil)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(teams)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode([]any{})
}

func (c *TeamController) handleListTeamMembers(w http.ResponseWriter, r *http.Request) {
	wsID, _ := auth.WorkspaceFromContext(r.Context())
	idStr := chi.URLParam(r, "id")
	teamID, err := uuid.Parse(idStr)
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid team id", nil)
		return
	}

	if c.getMembersUC != nil && wsID != uuid.Nil {
		members, err := c.getMembersUC.Execute(r.Context(), wsID, teamID, false)
		if err != nil {
			slog.Error("Failed to list team members", "workspace_id", wsID, "team_id", teamID, "error", err)
			writeJSONError(w, r, http.StatusInternalServerError, "failed to list team members", nil)
			return
		}
		res := make([]dtos.TeamMemberResponse, 0, len(members))
		for _, m := range members {
			displayName := strings.TrimSpace(m.Name)
			if displayName == "" {
				displayName = m.Email
			}
			res = append(res, dtos.TeamMemberResponse{
				ID:          m.UUID,
				TeamID:      m.TeamID,
				UserID:      m.UserID,
				Email:       m.Email,
				DisplayName: displayName,
				Avatar:      m.Avatar,
				Role:        models.UserRole(m.Role),
				JoinedAt:    m.JoinedAt,
			})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(res)
		return
	}

	if c.repo == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "database service unavailable", nil)
		return
	}

	members, err := c.repo.ListTeamMembers(r.Context(), wsID, teamID)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed listing members", nil)
		return
	}

	res := make([]dtos.TeamMemberResponse, 0, len(members))
	for _, m := range members {
		displayName := strings.TrimSpace(m.Name)
		if displayName == "" {
			displayName = m.Email
		}
		res = append(res, dtos.TeamMemberResponse{
			ID:          m.ID,
			TeamID:      m.TeamID,
			UserID:      m.UserID,
			Email:       m.Email,
			DisplayName: displayName,
			Avatar:      m.Avatar,
			Role:        models.UserRole(m.Role),
			JoinedAt:    m.CreatedAt,
		})
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(res)
}

func (c *TeamController) handleAddTeamMember(w http.ResponseWriter, r *http.Request) {
	wsID, _ := auth.WorkspaceFromContext(r.Context())
	idStr := chi.URLParam(r, "id")
	teamID, err := uuid.Parse(idStr)
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid team id", nil)
		return
	}

	var req dtos.AddTeamMemberRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Email == "" {
		writeJSONError(w, r, http.StatusBadRequest, "email is required", nil)
		return
	}

	if req.Role == "" {
		req.Role = models.RoleMember
	}

	inviterEmail := ""
	if p, ok := auth.AccountProfileFromContext(r.Context()); ok && p != nil {
		inviterEmail = p.Email
	}

	// Seat quota is enforced on the backend before any member is written, so a
	// workspace at its limit cannot grow past it (Master Rule 4.3).
	if c.entitlementResolver != nil && wsID != uuid.Nil {
		if err := c.entitlementResolver.CheckSeats(r.Context(), wsID, 1); err != nil {
			writeSeatError(w, err)
			return
		}
	}

	if c.createMemberUC != nil && wsID != uuid.Nil {
		role := memberdomain.RoleMember
		if req.Role == models.RoleAdmin || req.Role == models.RoleOwner {
			role = memberdomain.RoleAdmin
		}
		results, err := c.createMemberUC.Execute(r.Context(), wsID, teamID, []memberdomain.MemberItem{
			{Email: req.Email, TeamRole: role, Active: true},
		}, inviterEmail)
		if err != nil {
			slog.Error("CreateOrUpdateTeamMembers failed", "workspace_id", wsID, "team_id", teamID, "email_hash", hashEmailKey(req.Email), "error", err)
			writeJSONError(w, r, http.StatusBadRequest, err.Error(), nil)
			return
		}
		if results != nil && len(results.Results) > 0 {
			res := results.Results[0]
			switch res.Status {
			case memberdomain.StatusError:
				slog.Error("Team member persistence failed", "workspace_id", wsID, "team_id", teamID, "email_hash", hashEmailKey(res.Email), "error", res.Message)
				writeJSONError(w, r, http.StatusInternalServerError, res.Message, nil)
				return
			case memberdomain.StatusUserAlreadyRegisteredInOtherOrg:
				writeJSONError(w, r, http.StatusConflict, res.Message, nil)
				return
			}
			memberID := uuid.New()
			if res.UUID != nil && *res.UUID != uuid.Nil {
				memberID = *res.UUID
			}
			c.recordInvitationMetadata(r.Context(), wsID, teamID, memberID, res.Email, string(req.Role), inviterEmail)
			c.recordAudit(r, wsID, "team.member_added", "team_member", memberID.String(), map[string]any{
				"team_id": teamID.String(),
				"role":    string(req.Role),
			})
			c.invalidateTeamCache(r.Context(), wsID)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(dtos.TeamMemberResponse{
				ID:          memberID,
				TeamID:      teamID,
				UserID:      memberID,
				Email:       res.Email,
				DisplayName: res.Email,
				Role:        req.Role,
				JoinedAt:    time.Now().UTC(),
			})
			return
		}
	}

	if c.repo == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "database service unavailable", nil)
		return
	}

	var userID uuid.UUID
	if user, err := c.repo.GetUserByEmail(r.Context(), req.Email); err == nil && user != nil {
		userID = user.UUID
	} else {
		userID = uuid.New()
	}

	if allocator, ok := c.repo.(interface {
		AllocateTeamMemberSeatTx(ctx context.Context, wsID, teamID, userID uuid.UUID, email, role string, seatCap int) error
	}); ok {
		seatCap := 0
		if c.entitlementResolver != nil && wsID != uuid.Nil {
			seatCap = c.entitlementResolver.Resolve(r.Context(), wsID).SeatLimit()
		}
		err = allocator.AllocateTeamMemberSeatTx(r.Context(), wsID, teamID, userID, req.Email, string(req.Role), seatCap)
	} else {
		err = c.repo.AddTeamMember(r.Context(), wsID, teamID, userID, req.Email, string(req.Role))
	}
	if err != nil {
		if errors.Is(err, database.ErrSeatQuotaExceeded) {
			writeJSONError(w, r, http.StatusForbidden, err.Error(), nil)
			return
		}
		writeJSONError(w, r, http.StatusInternalServerError, "failed adding member", nil)
		return
	}
	c.recordAudit(r, wsID, "team.member_added", "team_member", userID.String(), map[string]any{
		"team_id": teamID.String(),
		"role":    string(req.Role),
	})
	c.invalidateTeamCache(r.Context(), wsID)

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(dtos.TeamMemberResponse{
		ID:          uuid.New(),
		TeamID:      teamID,
		UserID:      userID,
		Email:       req.Email,
		DisplayName: req.Email,
		Role:        req.Role,
		JoinedAt:    time.Now().UTC(),
	})
}

func (c *TeamController) handleRemoveTeamMember(w http.ResponseWriter, r *http.Request) {
	wsID, _ := auth.WorkspaceFromContext(r.Context())
	idStr := chi.URLParam(r, "id")
	teamID, err := uuid.Parse(idStr)
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid team id", nil)
		return
	}

	userIDStr := chi.URLParam(r, "userId")
	userID, err := uuid.Parse(userIDStr)
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid user id", nil)
		return
	}

	targetEmail, targetName := "", ""
	if c.mailer != nil {
		targetEmail, targetName = resolveMemberEmailAndName(r.Context(), c.repo, wsID, teamID, userID)
	}

	if c.deleteMemberUC != nil && wsID != uuid.Nil {
		if err := c.deleteMemberUC.ExecuteByID(r.Context(), wsID, teamID, userID); err != nil {
			slog.Error("Failed to delete team member", "workspace_id", wsID, "team_id", teamID, "user_id", userID, "error", err)
			writeJSONError(w, r, http.StatusInternalServerError, "failed to delete team member", nil)
			return
		}
		c.recordAudit(r, wsID, "team.member_removed", "team_member", userID.String(), map[string]any{
			"team_id": teamID.String(),
		})
		if c.mailer != nil && targetEmail != "" {
			_, _, orgName := resolveWorkspaceOwnerAndName(r.Context(), c.repo, wsID)
			_ = c.mailer.SendRoleOrMembershipChangedEmail(r.Context(), targetEmail, templates.RoleOrMembershipChangedDetails{
				RecipientName: targetName,
				OrgName:       orgName,
				Action:        "Removed from team",
				ActorEmail:    actorEmailFromContext(r.Context()),
				SettingsURL:   normalizeMailBaseURL(c.appBaseURL) + "/organization/general",
			})
		}
		c.invalidateTeamCache(r.Context(), wsID)
		w.WriteHeader(http.StatusNoContent)
		return
	}

	if c.repo == nil {
		// This answered 204 No Content without removing anything, so a caller
		// would believe a team member had been removed while the membership
		// remained active (AUDIT_REMEDIATION.md F-10).
		writeJSONError(w, r, http.StatusServiceUnavailable, "cannot remove team member: no data source", nil)
		return
	}

	if err := c.repo.RemoveTeamMember(r.Context(), wsID, teamID, userID); err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed removing team member", nil)
		return
	}
	c.recordAudit(r, wsID, "team.member_removed", "team_member", userID.String(), map[string]any{
		"team_id": teamID.String(),
	})
	if c.mailer != nil && targetEmail != "" {
		_, _, orgName := resolveWorkspaceOwnerAndName(r.Context(), c.repo, wsID)
		_ = c.mailer.SendRoleOrMembershipChangedEmail(r.Context(), targetEmail, templates.RoleOrMembershipChangedDetails{
			RecipientName: targetName,
			OrgName:       orgName,
			Action:        "Removed from team",
			ActorEmail:    actorEmailFromContext(r.Context()),
			SettingsURL:   normalizeMailBaseURL(c.appBaseURL) + "/organization/general",
		})
	}
	c.invalidateTeamCache(r.Context(), wsID)

	w.WriteHeader(http.StatusNoContent)
}

// TeamMembersRoutes mounts /team-members routes used by the web dashboard.
func (c *TeamController) TeamMembersRoutes() chi.Router {
	r := chi.NewRouter()
	r.Post("/", c.handleInviteTeamMembers)
	r.Get("/", c.handleListTeamMembersGeneric)
	r.Delete("/{uuid}", c.handleDeleteTeamMemberGeneric)
	return r
}

func (c *TeamController) handleInviteTeamMembers(w http.ResponseWriter, r *http.Request) {
	wsID, _ := auth.WorkspaceFromContext(r.Context())
	var req struct {
		TeamID  string `json:"teamId"`
		Members []struct {
			UUID              *uuid.UUID                                  `json:"uuid,omitempty"`
			Active            *bool                                       `json:"active,omitempty"`
			Email             string                                      `json:"email"`
			Name              string                                      `json:"name,omitempty"`
			Role              string                                      `json:"role,omitempty"`
			TeamRole          string                                      `json:"teamRole,omitempty"`
			Avatar            string                                      `json:"avatar,omitempty"`
			CommunicationID   string                                      `json:"communicationId,omitempty"`
			Communication     *memberdomain.CommunicationMemberConfig     `json:"communication,omitempty"`
			CodeManagement    *memberdomain.CodeManagementMemberConfig    `json:"codeManagement,omitempty"`
			ProjectManagement *memberdomain.ProjectManagementMemberConfig `json:"projectManagement,omitempty"`
			UserID            *uuid.UUID                                  `json:"userId,omitempty"`
		} `json:"members"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid request payload", nil)
		return
	}

	var teamID uuid.UUID
	if strings.TrimSpace(req.TeamID) == "" {
		if c.repo != nil && wsID != uuid.Nil {
			if teams, listErr := c.repo.ListTeams(r.Context(), wsID); listErr == nil && len(teams) > 0 {
				teamID = teams[0].ID
			} else if created, createErr := c.repo.CreateTeam(r.Context(), wsID, "Engineering", "Default engineering team"); createErr == nil && created != nil {
				teamID = created.ID
			}
		}
		if teamID == uuid.Nil {
			writeJSONError(w, r, http.StatusBadRequest, "teamId is required", nil)
			return
		}
	} else {
		var parseErr error
		teamID, parseErr = uuid.Parse(req.TeamID)
		if parseErr != nil {
			writeJSONError(w, r, http.StatusBadRequest, "invalid team ID", nil)
			return
		}
	}

	inviterEmail := ""
	if p, ok := auth.AccountProfileFromContext(r.Context()); ok && p != nil {
		inviterEmail = p.Email
	}

	// Seat quota is enforced on the backend before any member is written, so a
	// workspace at its limit cannot grow past it (Master Rule 4.3).
	if c.entitlementResolver != nil && wsID != uuid.Nil {
		if err := c.entitlementResolver.CheckSeats(r.Context(), wsID, len(req.Members)); err != nil {
			writeSeatError(w, err)
			return
		}
	}

	if c.createMemberUC != nil && wsID != uuid.Nil {
		memberItems := make([]memberdomain.MemberItem, 0, len(req.Members))
		for _, m := range req.Members {
			cleanEmail := strings.TrimSpace(m.Email)
			if cleanEmail != "" {
				var emailErr error
				_, cleanEmail, emailErr = auth.ValidateEmailSyntax(cleanEmail)
				if emailErr != nil {
					writeJSONError(w, r, http.StatusBadRequest, emailErr.Error(), nil)
					return
				}
			}
			cleanMemberName := ""
			if strings.TrimSpace(m.Name) != "" {
				var nameErr error
				cleanMemberName, nameErr = auth.SanitizeHumanName(m.Name, 80)
				if nameErr != nil {
					writeJSONError(w, r, http.StatusBadRequest, "member name contains unsupported characters or exceeds allowed length", nil)
					return
				}
			}
			role := memberdomain.RoleMember
			if m.Role == "admin" || m.Role == "lead" || m.TeamRole == "admin" || m.TeamRole == "lead" {
				role = memberdomain.RoleAdmin
			}
			active := true
			if m.Active != nil {
				active = *m.Active
			}
			memberItems = append(memberItems, memberdomain.MemberItem{
				UUID:              m.UUID,
				Active:            active,
				CommunicationID:   m.CommunicationID,
				TeamRole:          role,
				Role:              m.Role,
				Avatar:            m.Avatar,
				Name:              cleanMemberName,
				Communication:     m.Communication,
				CodeManagement:    m.CodeManagement,
				ProjectManagement: m.ProjectManagement,
				Email:             cleanEmail,
				UserID:            m.UserID,
			})
		}

		results, err := c.createMemberUC.Execute(r.Context(), wsID, teamID, memberItems, inviterEmail)
		if err != nil {
			if errors.Is(err, database.ErrSeatQuotaExceeded) || strings.Contains(strings.ToLower(err.Error()), "seat") {
				writeSeatError(w, err)
				return
			}
			writeJSONError(w, r, http.StatusBadRequest, err.Error(), nil)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(results)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"success": true,
		"results": []any{},
	})
}

func (c *TeamController) handleListTeamMembersGeneric(w http.ResponseWriter, r *http.Request) {
	wsID, _ := auth.WorkspaceFromContext(r.Context())
	teamIDStr := r.URL.Query().Get("teamId")
	teamID := uuid.Nil
	if teamIDStr != "" {
		if tid, err := uuid.Parse(teamIDStr); err == nil {
			teamID = tid
		}
	}

	if c.getMembersUC != nil && wsID != uuid.Nil {
		formattedMembers, err := c.getMembersUC.ExecuteFormatted(r.Context(), wsID, teamID)
		if err != nil {
			slog.Error("Failed to get team members", "workspace_id", wsID, "team_id", teamID, "error", err)
			writeJSONError(w, r, http.StatusInternalServerError, "failed to get team members", nil)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"members": formattedMembers,
		})
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"members": []any{},
	})
}

func (c *TeamController) handleDeleteTeamMemberGeneric(w http.ResponseWriter, r *http.Request) {
	wsID, _ := auth.WorkspaceFromContext(r.Context())
	uuidStr := chi.URLParam(r, "uuid")
	memberUUID, err := uuid.Parse(uuidStr)
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid member uuid", nil)
		return
	}

	removeAll := r.URL.Query().Get("removeAll") == "true"

	var actorUserID *uuid.UUID
	if p, ok := auth.AccountProfileFromContext(r.Context()); ok && p != nil && p.ID != uuid.Nil {
		actorUserID = &p.ID
	}

	if c.deleteMemberUC != nil && wsID != uuid.Nil {
		targetEmail, targetName := "", ""
		if c.mailer != nil {
			targetEmail, targetName = resolveMemberEmailAndName(r.Context(), c.repo, wsID, uuid.Nil, memberUUID)
		}
		otherTeams, err := c.deleteMemberUC.Execute(r.Context(), wsID, memberUUID, actorUserID, removeAll)
		if err != nil {
			writeJSONError(w, r, http.StatusBadRequest, err.Error(), nil)
			return
		}
		c.recordAudit(r, wsID, "team.member_removed", "team_member", memberUUID.String(), map[string]any{
			"remove_all": removeAll,
		})
		if c.mailer != nil && targetEmail != "" {
			_, _, orgName := resolveWorkspaceOwnerAndName(r.Context(), c.repo, wsID)
			actionLabel := "Removed from team"
			if removeAll {
				actionLabel = "Removed from workspace"
			}
			_ = c.mailer.SendRoleOrMembershipChangedEmail(r.Context(), targetEmail, templates.RoleOrMembershipChangedDetails{
				RecipientName: targetName,
				OrgName:       orgName,
				Action:        actionLabel,
				ActorEmail:    actorEmailFromContext(r.Context()),
				SettingsURL:   normalizeMailBaseURL(c.appBaseURL) + "/organization/general",
			})
		}
		if len(otherTeams) > 0 {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": otherTeams,
			})
			return
		}
	}

	w.WriteHeader(http.StatusNoContent)
}

// writeSeatError maps a seat-quota failure onto an HTTP response. A quota
// refusal is 409 Conflict because the request is well formed but conflicts with
// the workspace's current entitlement; an unreadable seat count is 503, because
// the check failed closed and retrying may succeed.
func writeSeatError(w http.ResponseWriter, err error) {
	var limitErr *license.SeatLimitError
	if errors.As(err, &limitErr) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error":          limitErr.Error(),
			"code":           "seat_quota_exceeded",
			"seatsLimit":     limitErr.Limit,
			"seatsUsed":      limitErr.Used,
			"seatsRequested": limitErr.Requested,
		})
		return
	}

	if errors.Is(err, license.ErrSeatsUnavailable) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error": "seat quota could not be verified; no members were added",
			"code":  "seat_check_unavailable",
		})
		return
	}

	http.Error(w, `{"error":"failed processing member request"}`, http.StatusInternalServerError)
}

func (c *TeamController) recordInvitationMetadata(ctx context.Context, wsID, teamID, memberID uuid.UUID, email, role, inviterEmail string) {
	writer, ok := c.invitationStore.(teamInvitationWriter)
	if (!ok || writer == nil) && c.repo != nil {
		writer, ok = c.repo.(teamInvitationWriter)
	}
	if !ok || writer == nil || wsID == uuid.Nil || teamID == uuid.Nil || strings.TrimSpace(email) == "" {
		return
	}
	_ = writer.CreateOrRefreshTeamInvitation(ctx, database.TeamInvitationRecord{
		ID:           memberID,
		WorkspaceID:  wsID,
		TeamID:       teamID,
		TeamMemberID: &memberID,
		Email:        email,
		Role:         role,
		InviterEmail: inviterEmail,
		ExpiresAt:    time.Now().UTC().Add(7 * 24 * time.Hour),
	})
}

// InvitationRoutes mounts /invitations endpoints for authenticated recipients.
func (c *TeamController) InvitationRoutes() chi.Router {
	r := chi.NewRouter()
	r.Get("/{id}", c.handleGetInvitation)
	r.Post("/{id}/accept", c.handleAcceptInvitation)
	r.Post("/{id}/decline", c.handleDeclineInvitation)
	return r
}

func (c *TeamController) resolveInvitationStore() TeamInvitationStore {
	if c.invitationStore != nil {
		return c.invitationStore
	}
	if s, ok := c.repo.(TeamInvitationStore); ok && !isNilInterface(s) {
		return s
	}
	return nil
}

func writeInvitationStoreError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, database.ErrInvitationNotFound):
		http.Error(w, `{"error":"invitation not found"}`, http.StatusNotFound)
	case errors.Is(err, database.ErrInvitationForbidden):
		http.Error(w, `{"error":"this invitation is addressed to a different email account"}`, http.StatusForbidden)
	case errors.Is(err, database.ErrInvitationExpired):
		http.Error(w, `{"error":"this invitation has expired"}`, http.StatusGone)
	case errors.Is(err, database.ErrInvitationAlreadyProcessed):
		http.Error(w, `{"error":"this invitation has already been processed"}`, http.StatusConflict)
	default:
		http.Error(w, `{"error":"failed processing invitation"}`, http.StatusInternalServerError)
	}
}

func (c *TeamController) handleGetInvitation(w http.ResponseWriter, r *http.Request) {
	profile, ok := authenticatedProfile(w, r)
	if !ok {
		return
	}
	invID, err := uuid.Parse(strings.TrimSpace(chi.URLParam(r, "id")))
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid invitation id", nil)
		return
	}
	store := c.resolveInvitationStore()
	if store == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "invitations service unavailable", nil)
		return
	}
	inv, err := store.GetTeamInvitation(r.Context(), invID)
	if err != nil {
		writeInvitationStoreError(w, err)
		return
	}
	if inv == nil {
		writeJSONError(w, r, http.StatusNotFound, "invitation not found", nil)
		return
	}
	if auth.CanonicalizeEmail(profile.Email) != auth.CanonicalizeEmail(inv.Email) {
		writeJSONError(w, r, http.StatusForbidden, "this invitation is addressed to a different email account", nil)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(inv)
}

func (c *TeamController) handleAcceptInvitation(w http.ResponseWriter, r *http.Request) {
	profile, ok := authenticatedProfile(w, r)
	if !ok {
		return
	}
	invID, err := uuid.Parse(strings.TrimSpace(chi.URLParam(r, "id")))
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid invitation id", nil)
		return
	}
	store := c.resolveInvitationStore()
	if store == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "invitations service unavailable", nil)
		return
	}
	inv, err := store.GetTeamInvitation(r.Context(), invID)
	if err != nil {
		writeInvitationStoreError(w, err)
		return
	}
	if inv == nil {
		writeJSONError(w, r, http.StatusNotFound, "invitation not found", nil)
		return
	}
	if auth.CanonicalizeEmail(profile.Email) != auth.CanonicalizeEmail(inv.Email) {
		writeJSONError(w, r, http.StatusForbidden, "this invitation is addressed to a different email account", nil)
		return
	}

	accepted, err := store.AcceptTeamInvitation(r.Context(), invID, profile.ID, profile.Email)
	if err != nil {
		if errors.Is(err, database.ErrSeatQuotaExceeded) {
			writeSeatError(w, err)
			return
		}
		writeInvitationStoreError(w, err)
		return
	}
	if accepted != nil {
		c.invalidateTeamCache(r.Context(), accepted.WorkspaceID)
		if c.mailer != nil {
			notifyEmail := strings.TrimSpace(accepted.InviterEmail)
			notifyName := emailLocalPart(notifyEmail)
			if notifyEmail == "" {
				notifyEmail, notifyName, _ = resolveWorkspaceOwnerAndName(r.Context(), c.repo, accepted.WorkspaceID)
			}
			if notifyEmail != "" {
				_ = c.mailer.SendInvitationAcceptedEmail(r.Context(), notifyEmail, templates.InvitationAcceptedDetails{
					InviterName:  notifyName,
					InviteeName:  firstNonEmptyString(profile.DisplayName, emailLocalPart(profile.Email)),
					InviteeEmail: profile.Email,
					OrgName:      accepted.OrganizationName,
					Role:         accepted.Role,
					TeamURL:      normalizeMailBaseURL(c.appBaseURL) + "/organization/general",
				})
			}
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(accepted)
}

func (c *TeamController) handleDeclineInvitation(w http.ResponseWriter, r *http.Request) {
	profile, ok := authenticatedProfile(w, r)
	if !ok {
		return
	}
	invID, err := uuid.Parse(strings.TrimSpace(chi.URLParam(r, "id")))
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid invitation id", nil)
		return
	}
	store := c.resolveInvitationStore()
	if store == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "invitations service unavailable", nil)
		return
	}
	inv, err := store.GetTeamInvitation(r.Context(), invID)
	if err != nil {
		writeInvitationStoreError(w, err)
		return
	}
	if inv == nil {
		writeJSONError(w, r, http.StatusNotFound, "invitation not found", nil)
		return
	}
	if auth.CanonicalizeEmail(profile.Email) != auth.CanonicalizeEmail(inv.Email) {
		writeJSONError(w, r, http.StatusForbidden, "this invitation is addressed to a different email account", nil)
		return
	}

	declined, err := store.DeclineTeamInvitation(r.Context(), invID, profile.Email)
	if err != nil {
		writeInvitationStoreError(w, err)
		return
	}
	if declined != nil {
		c.invalidateTeamCache(r.Context(), declined.WorkspaceID)
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(declined)
}

func firstNonEmptyString(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}
