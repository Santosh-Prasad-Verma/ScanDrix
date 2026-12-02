package controllers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	teamclikeydomain "github.com/scandrix/backend/internal/organization/domain/teamclikey"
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
	ListAPIKeys(ctx context.Context, workspaceID uuid.UUID) ([]*models.TeamCLIKey, error)
	SaveAPIKey(ctx context.Context, id, workspaceID uuid.UUID, name, keyHash, prefix string, expiresAt *time.Time) error
	RevokeAPIKey(ctx context.Context, workspaceID, keyID uuid.UUID) error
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

// TeamController manages developer teams, member assignments, and CLI access keys via Clean Architecture.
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
	cliKeyService               teamclikeydomain.ITeamCliKeyService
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

// HandleListWorkspaceCLIKeys lists every active CLI key in the workspace.
//
// The dashboard needs a workspace-scoped view of CLI credentials, and the
// team-scoped route only covers one team. This reads the same table through the
// existing repository query; the key material itself is never returned, only the
// prefix and metadata, because the plaintext key is shown once at creation.
func (c *TeamController) HandleListWorkspaceCLIKeys(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}

	if c.repo == nil {
		http.Error(w, `{"error":"database service unavailable"}`, http.StatusServiceUnavailable)
		return
	}

	keys, err := c.repo.ListAPIKeys(r.Context(), wsID)
	if err != nil {
		slog.Error("Failed listing workspace CLI keys", "error", err)
		http.Error(w, `{"error":"failed listing CLI keys"}`, http.StatusInternalServerError)
		return
	}

	type cliKeyResponse struct {
		ID         string  `json:"id"`
		Name       string  `json:"name"`
		Prefix     string  `json:"prefix"`
		Active     bool    `json:"active"`
		TeamID     *string `json:"teamId,omitempty"`
		CreatedAt  string  `json:"createdAt"`
		LastUsedAt *string `json:"lastUsedAt,omitempty"`
		ExpiresAt  *string `json:"expiresAt,omitempty"`
	}

	out := make([]cliKeyResponse, 0, len(keys))
	for _, k := range keys {
		if k == nil {
			continue
		}
		item := cliKeyResponse{
			ID:        k.ID.String(),
			Name:      k.Name,
			Prefix:    k.KeyPrefix,
			Active:    k.Active,
			CreatedAt: k.CreatedAt.UTC().Format(time.RFC3339),
		}
		if k.TeamID != nil {
			teamID := k.TeamID.String()
			item.TeamID = &teamID
		}
		if k.LastUsedAt != nil {
			formatted := k.LastUsedAt.UTC().Format(time.RFC3339)
			item.LastUsedAt = &formatted
		}
		if k.ExpiresAt != nil {
			formatted := k.ExpiresAt.UTC().Format(time.RFC3339)
			item.ExpiresAt = &formatted
		}
		out = append(out, item)
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"data": out, "total": len(out)})
}

// HandleRevokeWorkspaceCLIKey deactivates a CLI key in the workspace.
//
// The key row is kept and marked inactive rather than deleted, so the audit
// trail retains the record that a credential existed. Ownership is enforced by
// the workspace scope in the repository query, not by the caller-supplied id.
func (c *TeamController) HandleRevokeWorkspaceCLIKey(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}

	keyID, err := uuid.Parse(strings.TrimSpace(chi.URLParam(r, "keyId")))
	if err != nil {
		http.Error(w, `{"error":"invalid key id"}`, http.StatusBadRequest)
		return
	}

	if c.repo == nil {
		http.Error(w, `{"error":"database service unavailable"}`, http.StatusServiceUnavailable)
		return
	}

	if err := c.repo.RevokeAPIKey(r.Context(), wsID, keyID); err != nil {
		slog.Error("Failed revoking CLI key", "error", err)
		http.Error(w, `{"error":"failed revoking CLI key"}`, http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"id": keyID.String(), "active": false})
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
	cliKeyService teamclikeydomain.ITeamCliKeyService,
) *TeamController {
	c.createTeamUC = createTeam
	c.listTeamsUC = listTeams
	c.listTeamsWithIntegrationsUC = listIntegrations
	c.createMemberUC = createMember
	c.deleteMemberUC = deleteMember
	c.getMembersUC = getMembers
	c.cliKeyService = cliKeyService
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

	// Team CLI keys management (/teams/:id/cli-keys)
	r.Get("/{id}/cli-keys", c.handleListTeamCLIKeys)
	r.Post("/{id}/cli-keys", auth.RoleGuard(models.RoleAdmin, c.handleCreateTeamCLIKey))
	r.Patch("/{id}/cli-keys/{keyId}/config", auth.RoleGuard(models.RoleAdmin, c.handleUpdateTeamCLIKeyConfig))
	r.Patch("/{id}/cli-keys/{keyId}", auth.RoleGuard(models.RoleAdmin, c.handleUpdateTeamCLIKeyConfig))
	r.Delete("/{id}/cli-keys/{keyId}", auth.RoleGuard(models.RoleAdmin, c.handleRevokeTeamCLIKey))

	return r
}

func (c *TeamController) handleCreateTeam(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}

	var req dtos.CreateTeamRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Name) == "" {
		http.Error(w, `{"error":"team name is required"}`, http.StatusBadRequest)
		return
	}
	cleanName, nameErr := auth.SanitizeHumanName(req.Name, 80)
	if nameErr != nil {
		http.Error(w, `{"error":"team name contains unsupported characters or exceeds allowed length"}`, http.StatusBadRequest)
		return
	}
	req.Name = cleanName
	req.Description = auth.NormalizeHeaderSafeText(req.Description, 500)

	if c.repo == nil {
		http.Error(w, `{"error":"database service unavailable"}`, http.StatusServiceUnavailable)
		return
	}

	if c.createTeamUC != nil {
		team, err := c.createTeamUC.Execute(r.Context(), wsID, req.Name, req.Description, "least_busy")
		if err != nil {
			errMsg := err.Error()
			if errors.Is(err, database.ErrTeamAlreadyExists) || strings.Contains(errMsg, "already exists") {
				http.Error(w, fmt.Sprintf(`{"error":%q}`, errMsg), http.StatusConflict)
				return
			}
			if strings.Contains(errMsg, "required") {
				http.Error(w, fmt.Sprintf(`{"error":%q}`, errMsg), http.StatusBadRequest)
				return
			}
			slog.Error("Failed creating team via usecase", "error", err, "workspace_id", wsID)
			http.Error(w, `{"error":"failed creating team"}`, http.StatusInternalServerError)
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
			http.Error(w, fmt.Sprintf(`{"error":%q}`, database.ErrTeamAlreadyExists.Error()), http.StatusConflict)
			return
		}
		http.Error(w, `{"error":"failed creating team"}`, http.StatusInternalServerError)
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
		http.Error(w, `{"error":"invalid team id"}`, http.StatusBadRequest)
		return
	}
	var req dtos.CreateTeamRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Name) == "" {
		http.Error(w, `{"error":"team name is required"}`, http.StatusBadRequest)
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
		http.Error(w, `{"error":"team name is required"}`, http.StatusBadRequest)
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
		http.Error(w, `{"error":"invalid team id"}`, http.StatusBadRequest)
		return
	}
	c.applyTeamUpdate(w, r, teamID, body.Name, body.Description)
}

func (c *TeamController) applyTeamUpdate(w http.ResponseWriter, r *http.Request, teamID uuid.UUID, name, description string) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}
	updater, ok := c.repo.(teamUpdater)
	if !ok || updater == nil {
		http.Error(w, `{"error":"team update is unavailable on this repository"}`, http.StatusServiceUnavailable)
		return
	}
	cleanName, nameErr := auth.SanitizeHumanName(name, 80)
	if nameErr != nil {
		http.Error(w, `{"error":"team name contains unsupported characters or exceeds allowed length"}`, http.StatusBadRequest)
		return
	}
	cleanDesc := auth.NormalizeHeaderSafeText(description, 500)
	updated, err := updater.UpdateTeam(r.Context(), wsID, teamID, cleanName, cleanDesc)
	if err != nil {
		if errors.Is(err, database.ErrTeamAlreadyExists) || strings.Contains(err.Error(), "already exists") {
			http.Error(w, fmt.Sprintf(`{"error":%q}`, database.ErrTeamAlreadyExists.Error()), http.StatusConflict)
			return
		}
		http.Error(w, `{"error":"failed updating team"}`, http.StatusInternalServerError)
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
		http.Error(w, `{"error":"invalid team id"}`, http.StatusBadRequest)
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
		http.Error(w, `{"error":"invalid team id"}`, http.StatusBadRequest)
		return
	}
	c.applyTeamDelete(w, r, teamID)
}

func (c *TeamController) applyTeamDelete(w http.ResponseWriter, r *http.Request, teamID uuid.UUID) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}
	deleter, ok := c.repo.(teamDeleter)
	if !ok || deleter == nil {
		http.Error(w, `{"error":"team deletion is unavailable on this repository"}`, http.StatusServiceUnavailable)
		return
	}
	if err := deleter.DeleteTeam(r.Context(), wsID, teamID); err != nil {
		http.Error(w, `{"error":"failed deleting team"}`, http.StatusNotFound)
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
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}
	rawID := strings.TrimSpace(r.URL.Query().Get("id"))
	if rawID == "" {
		rawID = strings.TrimSpace(r.URL.Query().Get("teamId"))
	}
	teamID, err := uuid.Parse(rawID)
	if err != nil {
		http.Error(w, `{"error":"invalid team id"}`, http.StatusBadRequest)
		return
	}
	teams, err := c.resolveWorkspaceTeamResponses(r.Context(), wsID)
	if err != nil {
		http.Error(w, `{"error":"failed loading teams"}`, http.StatusInternalServerError)
		return
	}
	for _, t := range teams {
		if t.ID == teamID {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(t)
			return
		}
	}
	http.Error(w, `{"error":"team not found"}`, http.StatusNotFound)
}

func (c *TeamController) handleFirstCreatedTeam(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}
	teams, err := c.resolveWorkspaceTeamResponses(r.Context(), wsID)
	if err != nil {
		http.Error(w, `{"error":"failed loading teams"}`, http.StatusInternalServerError)
		return
	}
	if len(teams) == 0 {
		http.Error(w, `{"error":"no teams found in workspace"}`, http.StatusNotFound)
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

func (c *TeamController) handleUpdateTeamMemberRole(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}
	teamID, err := uuid.Parse(strings.TrimSpace(chi.URLParam(r, "id")))
	if err != nil {
		http.Error(w, `{"error":"invalid team id"}`, http.StatusBadRequest)
		return
	}
	userID, err := uuid.Parse(strings.TrimSpace(chi.URLParam(r, "userId")))
	if err != nil {
		http.Error(w, `{"error":"invalid user id"}`, http.StatusBadRequest)
		return
	}
	var req struct {
		Role string `json:"role"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Role) == "" {
		http.Error(w, `{"error":"role is required"}`, http.StatusBadRequest)
		return
	}
	normRole := strings.ToLower(strings.TrimSpace(req.Role))
	if normRole != "owner" && normRole != "admin" && normRole != "member" && normRole != "viewer" {
		http.Error(w, `{"error":"invalid role: must be owner, admin, member, or viewer"}`, http.StatusBadRequest)
		return
	}
	updater, ok := c.repo.(teamMemberRoleUpdater)
	if !ok || updater == nil {
		http.Error(w, `{"error":"member role update is unavailable"}`, http.StatusServiceUnavailable)
		return
	}
	if err := updater.UpdateTeamMemberRole(r.Context(), wsID, teamID, userID, normRole); err != nil {
		http.Error(w, `{"error":"team member not found"}`, http.StatusNotFound)
		return
	}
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
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}

	res, err := c.loadTeamsCached(r.Context(), wsID)
	if err != nil {
		slog.Error("Failed to list teams", "workspace_id", wsID, "error", err)
		http.Error(w, `{"error":"failed listing teams"}`, http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(res)
}

func (c *TeamController) handleListWithIntegrations(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}

	if c.listTeamsWithIntegrationsUC != nil {
		teams, err := c.listTeamsWithIntegrationsUC.Execute(r.Context(), wsID)
		if err != nil {
			slog.Error("Failed to list teams with integrations", "workspace_id", wsID, "error", err)
			http.Error(w, `{"error":"failed to list teams with integrations"}`, http.StatusInternalServerError)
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
		http.Error(w, `{"error":"invalid team id"}`, http.StatusBadRequest)
		return
	}

	if c.getMembersUC != nil && wsID != uuid.Nil {
		members, err := c.getMembersUC.Execute(r.Context(), wsID, teamID, false)
		if err != nil {
			slog.Error("Failed to list team members", "workspace_id", wsID, "team_id", teamID, "error", err)
			http.Error(w, `{"error":"failed to list team members"}`, http.StatusInternalServerError)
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
		http.Error(w, `{"error":"database service unavailable"}`, http.StatusServiceUnavailable)
		return
	}

	members, err := c.repo.ListTeamMembers(r.Context(), wsID, teamID)
	if err != nil {
		http.Error(w, `{"error":"failed listing members"}`, http.StatusInternalServerError)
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
		http.Error(w, `{"error":"invalid team id"}`, http.StatusBadRequest)
		return
	}

	var req dtos.AddTeamMemberRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Email == "" {
		http.Error(w, `{"error":"email is required"}`, http.StatusBadRequest)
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
			http.Error(w, fmt.Sprintf(`{"error":%q}`, err.Error()), http.StatusBadRequest)
			return
		}
		if results != nil && len(results.Results) > 0 {
			res := results.Results[0]
			switch res.Status {
			case memberdomain.StatusError:
				slog.Error("Team member persistence failed", "workspace_id", wsID, "team_id", teamID, "email_hash", hashEmailKey(res.Email), "error", res.Message)
				http.Error(w, fmt.Sprintf(`{"error":%q}`, res.Message), http.StatusInternalServerError)
				return
			case memberdomain.StatusUserAlreadyRegisteredInOtherOrg:
				http.Error(w, fmt.Sprintf(`{"error":%q}`, res.Message), http.StatusConflict)
				return
			}
			memberID := uuid.New()
			if res.UUID != nil && *res.UUID != uuid.Nil {
				memberID = *res.UUID
			}
			c.recordInvitationMetadata(r.Context(), wsID, teamID, memberID, res.Email, string(req.Role), inviterEmail)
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
		http.Error(w, `{"error":"database service unavailable"}`, http.StatusServiceUnavailable)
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
			http.Error(w, fmt.Sprintf(`{"error":%q}`, err.Error()), http.StatusForbidden)
			return
		}
		http.Error(w, `{"error":"failed adding member"}`, http.StatusInternalServerError)
		return
	}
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
		http.Error(w, `{"error":"invalid team id"}`, http.StatusBadRequest)
		return
	}

	userIDStr := chi.URLParam(r, "userId")
	userID, err := uuid.Parse(userIDStr)
	if err != nil {
		http.Error(w, `{"error":"invalid user id"}`, http.StatusBadRequest)
		return
	}

	targetEmail, targetName := "", ""
	if c.mailer != nil {
		targetEmail, targetName = resolveMemberEmailAndName(r.Context(), c.repo, wsID, teamID, userID)
	}

	if c.deleteMemberUC != nil && wsID != uuid.Nil {
		if err := c.deleteMemberUC.ExecuteByID(r.Context(), wsID, teamID, userID); err != nil {
			slog.Error("Failed to delete team member", "workspace_id", wsID, "team_id", teamID, "user_id", userID, "error", err)
			http.Error(w, `{"error":"failed to delete team member"}`, http.StatusInternalServerError)
			return
		}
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
		http.Error(w, `{"error":"cannot remove team member: no data source"}`, http.StatusServiceUnavailable)
		return
	}

	if err := c.repo.RemoveTeamMember(r.Context(), wsID, teamID, userID); err != nil {
		http.Error(w, `{"error":"failed removing team member"}`, http.StatusInternalServerError)
		return
	}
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
		http.Error(w, `{"error":"invalid request payload"}`, http.StatusBadRequest)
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
			http.Error(w, `{"error":"teamId is required"}`, http.StatusBadRequest)
			return
		}
	} else {
		var parseErr error
		teamID, parseErr = uuid.Parse(req.TeamID)
		if parseErr != nil {
			http.Error(w, `{"error":"invalid team ID"}`, http.StatusBadRequest)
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
					http.Error(w, fmt.Sprintf(`{"error":%q}`, emailErr.Error()), http.StatusBadRequest)
					return
				}
			}
			cleanMemberName := ""
			if strings.TrimSpace(m.Name) != "" {
				var nameErr error
				cleanMemberName, nameErr = auth.SanitizeHumanName(m.Name, 80)
				if nameErr != nil {
					http.Error(w, `{"error":"member name contains unsupported characters or exceeds allowed length"}`, http.StatusBadRequest)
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
			http.Error(w, fmt.Sprintf(`{"error":%q}`, err.Error()), http.StatusBadRequest)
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
			http.Error(w, `{"error":"failed to get team members"}`, http.StatusInternalServerError)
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
		http.Error(w, `{"error":"invalid member uuid"}`, http.StatusBadRequest)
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
			http.Error(w, fmt.Sprintf(`{"error":%q}`, err.Error()), http.StatusBadRequest)
			return
		}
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

func (c *TeamController) handleListTeamCLIKeys(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}

	teamIDStr := chi.URLParam(r, "id")
	teamID, err := uuid.Parse(teamIDStr)
	if err != nil {
		http.Error(w, `{"error":"invalid team id"}`, http.StatusBadRequest)
		return
	}

	if c.cliKeyService != nil {
		allKeys, err := c.cliKeyService.ListByWorkspace(r.Context(), wsID)
		if err != nil {
			slog.Error("Failed to list team CLI keys", "workspace_id", wsID, "team_id", teamID, "error", err)
			http.Error(w, `{"error":"failed to list team CLI keys"}`, http.StatusInternalServerError)
			return
		}
		res := make([]dtos.APIKeyResponse, 0, len(allKeys))
		for _, k := range allKeys {
			if k.TeamID != nil && *k.TeamID != teamID {
				continue
			}
			res = append(res, dtos.APIKeyResponse{
				ID:        k.UUID,
				Name:      k.Name,
				KeyPrefix: k.KeyPrefix,
				CreatedAt: k.CreatedAt,
				ExpiresAt: k.ExpiresAt,
				Config:    k.Config,
				Active:    k.Active,
				LastUsedAt: func() *time.Time {
					// Normalised to UTC so the client does not have to guess a zone.
					if k.LastUsedAt == nil {
						return nil
					}
					t := k.LastUsedAt.UTC()
					return &t
				}(),
			})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(res)
		return
	}

	if c.repo == nil {
		http.Error(w, `{"error":"database repository unavailable"}`, http.StatusServiceUnavailable)
		return
	}

	keys, err := c.repo.ListAPIKeys(r.Context(), wsID)
	if err != nil {
		http.Error(w, `{"error":"failed listing CLI keys"}`, http.StatusInternalServerError)
		return
	}

	res := make([]dtos.APIKeyResponse, 0, len(keys))
	for _, k := range keys {
		res = append(res, dtos.APIKeyResponse{
			ID:        k.ID,
			Name:      k.Name,
			KeyPrefix: k.KeyPrefix,
			CreatedAt: k.CreatedAt,
			ExpiresAt: k.ExpiresAt,
		})
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(res)
}

func (c *TeamController) handleCreateTeamCLIKey(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}

	teamIDStr := chi.URLParam(r, "id")
	teamID, err := uuid.Parse(teamIDStr)
	if err != nil {
		http.Error(w, `{"error":"invalid team id"}`, http.StatusBadRequest)
		return
	}

	var req dtos.CreateAPIKeyRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Name == "" {
		http.Error(w, `{"error":"key name is required"}`, http.StatusBadRequest)
		return
	}

	if c.cliKeyService != nil {
		rawKey, keyEntity, err := c.cliKeyService.GenerateKey(r.Context(), wsID, &teamID, req.Name, nil, req.ExpiresAt)
		if err != nil {
			http.Error(w, fmt.Sprintf(`{"error":%q}`, err.Error()), http.StatusBadRequest)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		// Active and Config are included so a freshly created key maps through
		// the same shape as a listed one. The dashboard used to synthesise
		// createdAt locally and assume a key prefix, which made a new key look
		// different from the same key after a refresh.
		_ = json.NewEncoder(w).Encode(dtos.APIKeyResponse{
			ID:        keyEntity.UUID,
			Name:      keyEntity.Name,
			KeyPrefix: keyEntity.KeyPrefix,
			PlainKey:  rawKey,
			CreatedAt: keyEntity.CreatedAt,
			ExpiresAt: keyEntity.ExpiresAt,
			Config:    keyEntity.Config,
			Active:    keyEntity.Active,
		})
		return
	}

	plainKey, hashedKey, err := auth.GenerateAPIKey()
	if err != nil {
		http.Error(w, `{"error":"failed generating key"}`, http.StatusInternalServerError)
		return
	}

	keyID := uuid.New()
	prefix := plainKey[:14]

	if c.repo != nil {
		_ = c.repo.SaveAPIKey(r.Context(), keyID, wsID, req.Name, hashedKey, prefix, req.ExpiresAt)
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(dtos.APIKeyResponse{
		ID:        keyID,
		Name:      req.Name,
		KeyPrefix: prefix,
		PlainKey:  plainKey,
		CreatedAt: time.Now().UTC(),
		ExpiresAt: req.ExpiresAt,
	})
}

func (c *TeamController) handleRevokeTeamCLIKey(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}

	keyIDStr := chi.URLParam(r, "keyId")
	keyID, err := uuid.Parse(keyIDStr)
	if err != nil {
		http.Error(w, `{"error":"invalid key id"}`, http.StatusBadRequest)
		return
	}

	if c.cliKeyService != nil {
		if err := c.cliKeyService.Revoke(r.Context(), wsID, keyID); err != nil {
			slog.Error("Failed to revoke workspace CLI key", "workspace_id", wsID, "key_id", keyID, "error", err)
			http.Error(w, `{"error":"failed to revoke workspace CLI key"}`, http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "key revoked successfully"})
		return
	}

	if c.repo == nil {
		http.Error(w, `{"error":"database repository unavailable"}`, http.StatusServiceUnavailable)
		return
	}

	if err := c.repo.RevokeAPIKey(r.Context(), wsID, keyID); err != nil {
		http.Error(w, `{"error":"failed revoking key"}`, http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"status": "key revoked successfully"})
}

func (c *TeamController) handleUpdateTeamCLIKeyConfig(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}

	keyIDStr := chi.URLParam(r, "keyId")
	keyID, err := uuid.Parse(keyIDStr)
	if err != nil {
		http.Error(w, `{"error":"invalid key id"}`, http.StatusBadRequest)
		return
	}

	var req struct {
		Config map[string]any `json:"config"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"invalid request payload"}`, http.StatusBadRequest)
		return
	}

	if c.cliKeyService != nil {
		configBytes, _ := json.Marshal(req.Config)
		if err := c.cliKeyService.UpdateConfig(r.Context(), wsID, keyID, configBytes); err != nil {
			http.Error(w, fmt.Sprintf(`{"error":%q}`, err.Error()), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"uuid":        keyID,
			"workspaceId": wsID,
			"active":      true,
			"config":      req.Config,
			"updatedAt":   time.Now().UTC(),
		})
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"uuid":        keyID,
		"workspaceId": wsID,
		"active":      true,
		"config":      req.Config,
		"updatedAt":   time.Now().UTC(),
	})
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
		http.Error(w, `{"error":"invalid invitation id"}`, http.StatusBadRequest)
		return
	}
	store := c.resolveInvitationStore()
	if store == nil {
		http.Error(w, `{"error":"invitations service unavailable"}`, http.StatusServiceUnavailable)
		return
	}
	inv, err := store.GetTeamInvitation(r.Context(), invID)
	if err != nil {
		writeInvitationStoreError(w, err)
		return
	}
	if inv == nil {
		http.Error(w, `{"error":"invitation not found"}`, http.StatusNotFound)
		return
	}
	if !strings.EqualFold(strings.TrimSpace(profile.Email), strings.TrimSpace(inv.Email)) {
		http.Error(w, `{"error":"this invitation is addressed to a different email account"}`, http.StatusForbidden)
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
		http.Error(w, `{"error":"invalid invitation id"}`, http.StatusBadRequest)
		return
	}
	store := c.resolveInvitationStore()
	if store == nil {
		http.Error(w, `{"error":"invitations service unavailable"}`, http.StatusServiceUnavailable)
		return
	}
	inv, err := store.GetTeamInvitation(r.Context(), invID)
	if err != nil {
		writeInvitationStoreError(w, err)
		return
	}
	if inv == nil {
		http.Error(w, `{"error":"invitation not found"}`, http.StatusNotFound)
		return
	}
	if auth.CanonicalizeEmail(profile.Email) != auth.CanonicalizeEmail(inv.Email) {
		http.Error(w, `{"error":"this invitation is addressed to a different email account"}`, http.StatusForbidden)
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
		http.Error(w, `{"error":"invalid invitation id"}`, http.StatusBadRequest)
		return
	}
	store := c.resolveInvitationStore()
	if store == nil {
		http.Error(w, `{"error":"invitations service unavailable"}`, http.StatusServiceUnavailable)
		return
	}
	inv, err := store.GetTeamInvitation(r.Context(), invID)
	if err != nil {
		writeInvitationStoreError(w, err)
		return
	}
	if inv == nil {
		http.Error(w, `{"error":"invitation not found"}`, http.StatusNotFound)
		return
	}
	if !strings.EqualFold(strings.TrimSpace(profile.Email), strings.TrimSpace(inv.Email)) {
		http.Error(w, `{"error":"this invitation is addressed to a different email account"}`, http.StatusForbidden)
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
