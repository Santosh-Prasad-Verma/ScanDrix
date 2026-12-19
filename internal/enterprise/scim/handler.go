package scim

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/enterprise/license"
)

// SCIMRepository defines the persistence contract required by SCIMService.
// *database.Repository implements this interface.
type SCIMRepository interface {
	ResolveSCIMWorkspace(ctx context.Context) (uuid.UUID, error)
	ResolveSCIMWorkspaceByToken(ctx context.Context, tokenHash string) (uuid.UUID, error)
	SetSCIMToken(ctx context.Context, wsID uuid.UUID, tokenHash, prefix string) error
	HasSCIMToken(ctx context.Context, wsID uuid.UUID) (bool, error)
	ListSCIMUsers(ctx context.Context, wsID uuid.UUID, userName string, startIndex, count int) ([]database.SCIMUserRecord, error)
	CountSCIMUsers(ctx context.Context, wsID uuid.UUID, userName string) (int, error)
	AllocateSeatAndCreateUserTx(ctx context.Context, email, passwordHash, role string, orgID *uuid.UUID, seatCap int) (*database.UserRecord, error)
	GetSCIMUserByID(ctx context.Context, wsID uuid.UUID, id string) (*database.SCIMUserRecord, error)
	SetSCIMUserActive(ctx context.Context, wsID uuid.UUID, id string, active bool) error
	GetUserByEmail(ctx context.Context, email string) (*database.UserRecord, error)
	InvalidateAllUserRefreshTokens(ctx context.Context, userUUID uuid.UUID) error
	UpdateUserStatus(ctx context.Context, userUUID uuid.UUID, status string) error
	ListSCIMGroups(ctx context.Context, wsID uuid.UUID) ([]database.SCIMGroupRecord, error)
	GetSCIMGroup(ctx context.Context, wsID uuid.UUID, scimID string) (*database.SCIMGroupRecord, error)
	UpsertSCIMGroup(ctx context.Context, wsID uuid.UUID, g database.SCIMGroupRecord) error
	DeleteSCIMGroup(ctx context.Context, wsID uuid.UUID, scimID string) (bool, error)
}

// SCIMService provides in-memory/database backed SCIM 2.0 provisioning.
type SCIMService struct {
	mu sync.RWMutex
	// users is an in-process cache. Groups are NOT cached: they are read from
	// and written to the database on every request, because group state that
	// only lives in memory disappears on restart and diverges between replicas.
	users       map[string]SCIMUser
	repo        SCIMRepository
	bearerToken string
	// workspaceID scopes single-tenant self-hosted fallback provisioning.
	// Multi-tenant requests resolve workspaceID per request from the bearer token.
	workspaceID uuid.UUID
	resolver    *license.Resolver
}

// NewSCIMService initializes the SCIM 2.0 provisioning engine with optional database persistence.
func NewSCIMService(repo ...*database.Repository) *SCIMService {
	var r SCIMRepository
	if len(repo) > 0 && repo[0] != nil {
		r = repo[0]
	}
	return NewSCIMServiceWithRepo(r)
}

// NewSCIMServiceWithRepo initializes the SCIM 2.0 provisioning engine with an explicit SCIMRepository.
func NewSCIMServiceWithRepo(repo SCIMRepository) *SCIMService {
	return &SCIMService{
		users: make(map[string]SCIMUser),
		repo:  repo,
	}
}

// SetEntitlementResolver configures the entitlement resolver unconditionally for per-request
// multi-tenant SCIM authorization and seat metering without requiring a single static workspace.
func (s *SCIMService) SetEntitlementResolver(resolver *license.Resolver) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.resolver = resolver
}

// SetEntitlement binds the service to a tenant and its entitlement resolver.
func (s *SCIMService) SetEntitlement(workspaceID uuid.UUID, resolver *license.Resolver) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.workspaceID = workspaceID
	s.resolver = resolver
}

// SetBearerToken configures the required Bearer token for SCIM operations.
func (s *SCIMService) SetBearerToken(token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.bearerToken = token
}

func (s *SCIMService) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeader := r.Header.Get("Authorization")
		if !strings.HasPrefix(authHeader, "Bearer ") {
			s.writeError(w, http.StatusUnauthorized, "unauthorized", "Invalid or missing Bearer authorization token")
			return
		}
		providedToken := strings.TrimSpace(strings.TrimPrefix(authHeader, "Bearer "))
		if providedToken == "" {
			s.writeError(w, http.StatusUnauthorized, "unauthorized", "Invalid or missing Bearer authorization token")
			return
		}

		s.mu.RLock()
		resolver, fallbackWS := s.resolver, s.workspaceID
		s.mu.RUnlock()

		if resolver == nil && s.repo == nil {
			s.writeError(w, http.StatusServiceUnavailable, "mutability",
				"SCIM provisioning is not bound to an organization")
			return
		}

		// Resolve the workspace per request from the presented bearer token (or explicit
		// single-tenant self-hosted fallback) BEFORE checking resolver state so invalid/unknown
		// tokens always receive 401 and multi-tenant workspaces never hit a global 503.
		wsID, err := s.resolveWorkspace(r.Context(), providedToken, fallbackWS)
		if err != nil {
			slog.Error("SCIM tenant resolution failed", "error", err)
			s.writeError(w, http.StatusServiceUnavailable, "mutability",
				"SCIM tenant could not be resolved; no change was made")
			return
		}
		if wsID == uuid.Nil {
			// A valid-looking token that no workspace owns is unauthorized, not
			// a server fault.
			s.writeError(w, http.StatusUnauthorized, "unauthorized", "Invalid or missing Bearer authorization token")
			return
		}

		if resolver == nil {
			s.writeError(w, http.StatusServiceUnavailable, "mutability",
				"SCIM entitlement resolver is not configured")
			return
		}

		if !resolver.Allows(r.Context(), wsID, license.FeatureSCIM) {
			slog.Warn("SCIM request refused: workspace is not entitled",
				"workspace_id", wsID.String())
			s.writeError(w, http.StatusForbidden, "mutability",
				"SCIM provisioning is not included in this organization's plan")
			return
		}

		next.ServeHTTP(w, r.WithContext(WithSCIMWorkspace(r.Context(), wsID)))
	})
}

// resolveWorkspace maps a presented token to the workspace that owns it.
//
// A per-workspace token is authoritative. The single-tenant fallback is only
// consulted when the deployment genuinely has one workspace and the token
// matches the server-wide secret, which keeps self-hosted installs working
// without reintroducing cross-tenant resolution.
func (s *SCIMService) resolveWorkspace(ctx context.Context, providedToken string, fallbackWS uuid.UUID) (uuid.UUID, error) {
	if s.repo != nil {
		wsID, err := s.repo.ResolveSCIMWorkspaceByToken(ctx, hashSCIMToken(providedToken))
		if err != nil {
			return uuid.Nil, err
		}
		if wsID != uuid.Nil {
			return wsID, nil
		}
	}

	// No per-workspace token matched. Fall back only for a single-tenant
	// install presenting the configured secret.
	s.mu.RLock()
	serverToken := s.bearerToken
	s.mu.RUnlock()
	if serverToken == "" || fallbackWS == uuid.Nil {
		return uuid.Nil, nil
	}
	if subtle.ConstantTimeCompare([]byte(providedToken), []byte(serverToken)) != 1 {
		return uuid.Nil, nil
	}
	if s.repo == nil {
		return fallbackWS, nil
	}
	// Only accept the fallback when there is no ambiguity about the tenant.
	wsID, err := s.repo.ResolveSCIMWorkspace(ctx)
	if err != nil {
		return uuid.Nil, err
	}
	return wsID, nil
}

// hashSCIMToken returns the SHA-256 hex digest of a provisioning token. The
// plaintext is never persisted or logged.
func hashSCIMToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// errSCIMWorkspaceRequired is returned when a tenant-scoped operation is asked
// for without a workspace. Callers use it to distinguish a bad request from an
// internal failure.
var errSCIMWorkspaceRequired = errors.New("workspace is required")

// ErrSCIMWorkspaceRequired exposes that sentinel so HTTP callers can map a
// missing workspace to 400 rather than 500.
var ErrSCIMWorkspaceRequired = errSCIMWorkspaceRequired

// scimTokenPrefixLabel is the fixed, non-secret leading marker on every token so
// a leaked one is identifiable in a log or a config paste.
const scimTokenPrefixLabel = "scim_"

// scimTokenPrefixChars is how much of the random body is kept alongside the
// marker. Enough to recognise a key, far too little to reconstruct it.
const scimTokenPrefixChars = 6

// IssueToken mints a provisioning token for a workspace and returns the
// plaintext exactly once.
//
// Only the SHA-256 hash is stored, so the token cannot be recovered later. A
// caller that loses it must rotate: IssueToken again.
//
// The token is not usable until the workspace is entitled for SCIM; the
// entitlement check in authMiddleware is what gates provisioning, not issuance.
func (s *SCIMService) IssueToken(ctx context.Context, wsID uuid.UUID) (plaintext, prefix string, err error) {
	if s.repo == nil {
		return "", "", errors.New("scim persistence is not configured")
	}
	if wsID == uuid.Nil {
		return "", "", errSCIMWorkspaceRequired
	}

	// 32 bytes of entropy, URL-safe so the value can be pasted into an IdP
	// secret field without escaping.
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", "", fmt.Errorf("failed generating scim token: %w", err)
	}
	body := base64.RawURLEncoding.EncodeToString(raw)
	plaintext = scimTokenPrefixLabel + body
	prefix = scimTokenPrefixLabel + body[:scimTokenPrefixChars]

	if err := s.repo.SetSCIMToken(ctx, wsID, hashSCIMToken(plaintext), prefix); err != nil {
		return "", "", err
	}
	slog.Info("SCIM provisioning token issued",
		"workspace_id", wsID.String(), "prefix", prefix)
	return plaintext, prefix, nil
}

// RevokeToken disables SCIM provisioning for a workspace by clearing its token.
func (s *SCIMService) RevokeToken(ctx context.Context, wsID uuid.UUID) error {
	if s.repo == nil {
		return errors.New("scim persistence is not configured")
	}
	if wsID == uuid.Nil {
		return errSCIMWorkspaceRequired
	}
	return s.repo.SetSCIMToken(ctx, wsID, "", "")
}

// TokenState reports whether SCIM is enabled for a workspace, for a settings
// screen that must not invent an answer.
func (s *SCIMService) TokenState(ctx context.Context, wsID uuid.UUID) (bool, error) {
	if s.repo == nil {
		return false, errors.New("scim persistence is not configured")
	}
	return s.repo.HasSCIMToken(ctx, wsID)
}

// ListGroups returns the SCIM groups stored for the given workspace.
func (s *SCIMService) ListGroups(ctx context.Context, wsID uuid.UUID) ([]database.SCIMGroupRecord, error) {
	if s.repo == nil {
		return nil, errors.New("scim persistence is not configured")
	}
	return s.repo.ListSCIMGroups(ctx, wsID)
}

// Routes mounts the standard SCIM 2.0 sub-router.
func (s *SCIMService) Routes() chi.Router {
	r := chi.NewRouter()

	r.Get("/ServiceProviderConfig", s.handleServiceProviderConfig)
	r.Get("/Schemas", s.handleSchemas)

	r.Group(func(gu chi.Router) {
		gu.Use(s.authMiddleware)
		gu.Route("/Users", func(u chi.Router) {
			u.Get("/", s.handleListUsers)
			u.Post("/", s.handleCreateUser)
			u.Get("/{id}", s.handleGetUser)
			u.Patch("/{id}", s.handlePatchUser)
			u.Delete("/{id}", s.handleDeleteUser)
		})
		gu.Route("/Groups", func(g chi.Router) {
			g.Get("/", s.handleListGroups)
			g.Post("/", s.handleCreateGroup)
			g.Get("/{id}", s.handleGetGroup)
			g.Put("/{id}", s.handleUpdateGroup)
			g.Patch("/{id}", s.handlePatchGroup)
			g.Delete("/{id}", s.handleDeleteGroup)
		})
	})

	return r
}

func (s *SCIMService) handleServiceProviderConfig(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/scim+json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"schemas":        []string{"urn:ietf:params:scim:schemas:core:2.0:ServiceProviderConfig"},
		"patch":          map[string]bool{"supported": true},
		"bulk":           map[string]bool{"supported": false},
		"filter":         map[string]any{"supported": true, "maxResults": 100},
		"changePassword": map[string]bool{"supported": false},
		"sort":           map[string]bool{"supported": false},
		"etag":           map[string]bool{"supported": false},
		"authenticationSchemes": []map[string]any{
			{
				"name":        "OAuth Bearer Token",
				"description": "Authentication scheme using the OAuth Bearer Token Standard",
				"specUri":     "http://www.rfc-editor.org/info/rfc6750",
				"type":        "oauthbearertoken",
				"primary":     true,
			},
		},
	})
}

func (s *SCIMService) handleSchemas(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/scim+json")
	_ = json.NewEncoder(w).Encode(SCIMListResponse{
		Schemas:      []string{ListResponseURN},
		TotalResults: 2,
		StartIndex:   1,
		ItemsPerPage: 2,
		Resources: []map[string]any{
			{"id": UserSchemaURN, "name": "User"},
			{"id": GroupSchemaURN, "name": "Group"},
		},
	})
}

func (s *SCIMService) handleListUsers(w http.ResponseWriter, r *http.Request) {
	startIndex, _ := strconv.Atoi(r.URL.Query().Get("startIndex"))
	if startIndex < 1 {
		startIndex = 1
	}
	count, _ := strconv.Atoi(r.URL.Query().Get("count"))
	if count <= 0 || count > 100 {
		count = 100
	}

	filter := r.URL.Query().Get("filter")

	filterUser := ""
	if filter != "" && strings.Contains(filter, "userName eq") {
		parts := strings.Split(filter, "\"")
		if len(parts) >= 2 {
			filterUser = parts[1]
		}
	}

	// Prefer the database: it is the record of who actually has a seat, and it
	// survives a restart. The in-memory map is only a fallback for a deployment
	// with no database bound.
	if s.repo != nil {
		records, err := s.repo.ListSCIMUsers(r.Context(), s.workspaceFor(r), filterUser, startIndex, count)
		if err != nil {
			slog.Error("SCIM user list failed", "workspace_id", s.workspaceFor(r).String(), "error", err)
			s.writeError(w, http.StatusServiceUnavailable, "mutability", "user directory is temporarily unavailable")
			return
		}
		resources := make([]SCIMUser, 0, len(records))
		for _, rec := range records {
			resources = append(resources, scimUserFromRecord(rec))
		}

		total, err := s.repo.CountSCIMUsers(r.Context(), s.workspaceFor(r), filterUser)
		if err != nil {
			slog.Error("SCIM user count failed", "workspace_id", s.workspaceFor(r).String(), "error", err)
			s.writeError(w, http.StatusServiceUnavailable, "mutability", "user directory is temporarily unavailable")
			return
		}
		w.Header().Set("Content-Type", "application/scim+json")
		_ = json.NewEncoder(w).Encode(SCIMListResponse{
			Schemas:      []string{ListResponseURN},
			TotalResults: total,
			StartIndex:   startIndex,
			ItemsPerPage: len(resources),
			Resources:    resources,
		})
		return
	}

	// The in-memory map is not keyed by workspace. Serving it without a
	// resolved tenant would hand one customer every user any customer created,
	// and answering 200 with an empty list would claim the directory is simply
	// empty. Both are wrong; refuse instead.
	if s.workspaceFor(r) == uuid.Nil {
		slog.Error("SCIM user list refused: tenant could not be resolved")
		s.writeError(w, http.StatusServiceUnavailable, "mutability",
			"SCIM tenant could not be resolved; the directory was not read")
		return
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	userList := make([]SCIMUser, 0, len(s.users))
	for _, u := range s.users {
		if filterUser != "" && u.UserName != filterUser {
			continue
		}
		userList = append(userList, u)
	}

	if len(userList) > count {
		userList = userList[:count]
	}

	w.Header().Set("Content-Type", "application/scim+json")
	_ = json.NewEncoder(w).Encode(SCIMListResponse{
		Schemas:      []string{ListResponseURN},
		TotalResults: len(userList),
		StartIndex:   startIndex,
		ItemsPerPage: len(userList),
		Resources:    userList,
	})
}

func (s *SCIMService) handleCreateUser(w http.ResponseWriter, r *http.Request) {
	var input SCIMUser
	if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
		s.writeError(w, http.StatusBadRequest, "invalidSyntax", "Invalid SCIM JSON payload")
		return
	}

	if input.UserName == "" {
		s.writeError(w, http.StatusBadRequest, "invalidValue", "userName is required")
		return
	}

	email := input.UserName
	if len(input.Emails) > 0 && input.Emails[0].Value != "" {
		email = input.Emails[0].Value
	}

	// Provisioning consumes a seat, so the quota is checked before any write.
	//
	// Unbound is a refusal, not a skip. When the service has no tenant or no
	// resolver there is nothing to meter against, and quietly provisioning anyway
	// is how seats go out unmetered - which is the state both binaries were in
	// before BindTenant existed.
	s.mu.RLock()
	resolver := s.resolver
	s.mu.RUnlock()

	wsID := s.workspaceFor(r)
	if resolver == nil || wsID == uuid.Nil {
		slog.Error("SCIM provisioning refused: service is not configured for tenant seat metering")
		s.writeError(w, http.StatusServiceUnavailable, "mutability",
			"SCIM provisioning is not bound to an organization; no user was provisioned")
		return
	}

	if err := resolver.CheckSeats(r.Context(), wsID, 1); err != nil {
		var limitErr *license.SeatLimitError
		if errors.As(err, &limitErr) {
			s.writeError(w, http.StatusConflict, "mutability", limitErr.Error())
			return
		}
		var invalidErr *license.EntitlementInvalidError
		if errors.As(err, &invalidErr) {
			// The workspace has no valid license: 409, not 503. Nothing is
			// broken, the customer simply is not entitled.
			s.writeError(w, http.StatusConflict, "mutability", invalidErr.Error())
			return
		}
		s.writeError(w, http.StatusServiceUnavailable, "mutability",
			"seat quota could not be verified; no user was provisioned")
		return
	}

	// Persist before mutating the in-memory map, so a failed insert does not
	// leave a user that exists in memory but not in the database.
	var orgID *uuid.UUID
	if wsID != uuid.Nil {
		orgID = &wsID
	}
	var createdID string
	if s.repo != nil {
		seatCap := resolver.Resolve(r.Context(), wsID).SeatLimit()
		createdUser, err := s.repo.AllocateSeatAndCreateUserTx(r.Context(), email, "scim-sso-managed", "member", orgID, seatCap)
		if err != nil {
			if errors.Is(err, database.ErrSeatQuotaExceeded) {
				s.writeError(w, http.StatusConflict, "mutability", err.Error())
				return
			}
			s.writeError(w, http.StatusInternalServerError, "mutability",
				"failed to persist the provisioned user")
			return
		}
		if createdUser != nil && createdUser.UUID != uuid.Nil {
			createdID = createdUser.UUID.String()
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if createdID == "" {
		createdID = uuid.New().String()
	}
	input.ID = createdID
	input.Schemas = []string{UserSchemaURN}
	input.Meta.ResourceType = "User"
	input.Meta.Location = "/scim/v2/Users/" + createdID
	s.users[createdID] = input

	w.Header().Set("Content-Type", "application/scim+json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(input)
}

func (s *SCIMService) handleGetUser(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")

	// The database is the record of who exists. The in-memory map is a fallback
	// for a deployment with no store bound; reading it first made every
	// database-backed user 404 on GET, PATCH and DELETE, which silently disabled
	// IdP deprovisioning.
	if s.repo != nil {
		rec, err := s.repo.GetSCIMUserByID(r.Context(), s.workspaceFor(r), id)
		if err != nil {
			slog.Error("SCIM user read failed", "workspace_id", s.workspaceFor(r).String(), "id", id, "error", err)
			s.writeError(w, http.StatusServiceUnavailable, "mutability", "user directory is temporarily unavailable")
			return
		}
		if rec == nil {
			s.writeError(w, http.StatusNotFound, "", "User not found")
			return
		}
		w.Header().Set("Content-Type", "application/scim+json")
		_ = json.NewEncoder(w).Encode(scimUserFromRecord(*rec))
		return
	}

	s.mu.RLock()
	user, exists := s.users[id]
	s.mu.RUnlock()

	if !exists {
		s.writeError(w, http.StatusNotFound, "", "User not found")
		return
	}

	w.Header().Set("Content-Type", "application/scim+json")
	_ = json.NewEncoder(w).Encode(user)
}

func (s *SCIMService) handlePatchUser(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")

	var patch SCIMPatchRequest
	if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
		s.writeError(w, http.StatusBadRequest, "invalidSyntax", "Invalid SCIM patch payload")
		return
	}

	// Resolve the user from the database. The in-memory map does not know about
	// users provisioned by an earlier process, so a deprovisioning request for a
	// real user used to 404 - the one request an enterprise depends on.
	var (
		email  string
		active = true
	)
	if s.repo != nil {
		rec, err := s.repo.GetSCIMUserByID(r.Context(), s.workspaceFor(r), id)
		if err != nil {
			slog.Error("SCIM user read failed", "workspace_id", s.workspaceFor(r).String(), "id", id, "error", err)
			s.writeError(w, http.StatusServiceUnavailable, "mutability", "user directory is temporarily unavailable")
			return
		}
		if rec == nil {
			s.writeError(w, http.StatusNotFound, "", "User not found")
			return
		}
		email = rec.Email
		if email == "" {
			email = rec.UserName
		}
		active = rec.Active
	} else {
		s.mu.RLock()
		user, exists := s.users[id]
		s.mu.RUnlock()
		if !exists {
			s.writeError(w, http.StatusNotFound, "", "User not found")
			return
		}
		email, active = user.UserName, user.Active
	}

	for _, op := range patch.Operations {
		if strings.EqualFold(op.Op, "replace") && strings.EqualFold(op.Path, "active") {
			if activeBool, ok := op.Value.(bool); ok {
				active = activeBool
			}
		}
	}

	// Persist before revoking, so a failed write cannot leave sessions revoked
	// for a user the product still treats as active.
	if s.repo != nil {
		if err := s.repo.SetSCIMUserActive(r.Context(), s.workspaceFor(r), id, active); err != nil {
			slog.Error("SCIM user update failed", "workspace_id", s.workspaceFor(r).String(), "id", id, "error", err)
			s.writeError(w, http.StatusInternalServerError, "mutability", "failed to update user")
			return
		}
	} else {
		s.mu.Lock()
		user := s.users[id]
		user.Active = active
		s.users[id] = user
		s.mu.Unlock()
	}

	// Deprovisioning Enforcement (SEC-011): fail closed on errors, check workspace ownership,
	// revoke refresh & access tokens, deactivate user status, and never log plaintext email PII.
	if !active && s.repo != nil {
		if err := s.deprovisionLinkedAccount(r.Context(), s.workspaceFor(r), email); err != nil {
			s.writeError(w, http.StatusServiceUnavailable, "mutability", "failed completing user deprovisioning")
			return
		}
	}

	w.Header().Set("Content-Type", "application/scim+json")
	if s.repo != nil {
		if rec, err := s.repo.GetSCIMUserByID(r.Context(), s.workspaceFor(r), id); err == nil && rec != nil {
			_ = json.NewEncoder(w).Encode(scimUserFromRecord(*rec))
			return
		}
	}
	_ = json.NewEncoder(w).Encode(SCIMUser{
		Schemas:  []string{UserSchemaURN},
		ID:       id,
		UserName: email,
		Active:   active,
	})
}

func (s *SCIMService) handleDeleteUser(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")

	// If database repository is bound, resolve and deprovision from PostgreSQL so
	// deletion succeeds across process restarts and multi-replica topologies (§8.3).
	if s.repo != nil {
		rec, err := s.repo.GetSCIMUserByID(r.Context(), s.workspaceFor(r), id)
		if err != nil {
			slog.Error("SCIM user read failed on delete", "workspace_id", s.workspaceFor(r).String(), "id", id, "error", err)
			s.writeError(w, http.StatusServiceUnavailable, "mutability", "user directory is temporarily unavailable")
			return
		}
		if rec == nil {
			s.writeError(w, http.StatusNotFound, "", "User not found")
			return
		}

		wsID := s.workspaceFor(r)
		if err := s.repo.SetSCIMUserActive(r.Context(), wsID, id, false); err != nil {
			slog.Error("SCIM user deactivation failed on delete", "workspace_id", wsID.String(), "id", id, "error", err)
			s.writeError(w, http.StatusServiceUnavailable, "mutability", "failed deactivating SCIM user")
			return
		}
		deprovEmail := rec.Email
		if deprovEmail == "" {
			deprovEmail = rec.UserName
		}
		if err := s.deprovisionLinkedAccount(r.Context(), wsID, deprovEmail); err != nil {
			s.writeError(w, http.StatusServiceUnavailable, "mutability", "failed completing user deprovisioning")
			return
		}

		s.mu.Lock()
		delete(s.users, id)
		s.mu.Unlock()

		w.WriteHeader(http.StatusNoContent)
		return
	}

	s.mu.Lock()
	_, exists := s.users[id]
	if exists {
		delete(s.users, id)
	}
	s.mu.Unlock()

	if !exists {
		s.writeError(w, http.StatusNotFound, "", "User not found")
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

func (s *SCIMService) writeError(w http.ResponseWriter, statusCode int, scimType, detail string) {
	w.Header().Set("Content-Type", "application/scim+json")
	w.WriteHeader(statusCode)
	_ = json.NewEncoder(w).Encode(SCIMError{
		Schemas:  []string{ErrorSchemaURN},
		Status:   strconv.Itoa(statusCode),
		ScimType: scimType,
		Detail:   detail,
	})
}

func hashSCIMEmail(email string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(email))))
	return hex.EncodeToString(sum[:8])
}

func (s *SCIMService) deprovisionLinkedAccount(ctx context.Context, wsID uuid.UUID, email string) error {
	if s.repo == nil || strings.TrimSpace(email) == "" {
		return nil
	}
	emailHash := hashSCIMEmail(email)
	dbUser, err := s.repo.GetUserByEmail(ctx, email)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) || strings.Contains(strings.ToLower(err.Error()), "not found") {
			slog.Warn("SCIM deprovisioning: no user record matched", "workspace_id", wsID, "email_hash", emailHash)
			return nil
		}
		slog.Error("SCIM deprovisioning: user lookup failed", "workspace_id", wsID, "email_hash", emailHash, "error", err)
		return err
	}
	if dbUser == nil {
		slog.Warn("SCIM deprovisioning: no user record matched", "workspace_id", wsID, "email_hash", emailHash)
		return nil
	}
	if wsID != uuid.Nil && (dbUser.OrganizationID == nil || *dbUser.OrganizationID != wsID) {
		slog.Warn("SCIM deprovisioning refused: user belongs to a different workspace",
			"scim_workspace_id", wsID, "user_id", dbUser.UUID.String(), "email_hash", emailHash)
		return fmt.Errorf("user belongs to a different workspace")
	}
	if err := s.repo.InvalidateAllUserRefreshTokens(ctx, dbUser.UUID); err != nil {
		slog.Error("SCIM deprovisioning: refresh token revocation failed", "user_id", dbUser.UUID.String(), "email_hash", emailHash, "error", err)
		return err
	}
	if accessRevoker, ok := s.repo.(interface {
		RevokeAccessTokensUpTo(ctx context.Context, userUUID uuid.UUID, cutoffIssuedAt int64) error
	}); ok {
		if err := accessRevoker.RevokeAccessTokensUpTo(ctx, dbUser.UUID, time.Now().UTC().Unix()); err != nil {
			slog.Error("SCIM deprovisioning: access token revocation failed", "user_id", dbUser.UUID.String(), "email_hash", emailHash, "error", err)
			return err
		}
	}
	if err := s.repo.UpdateUserStatus(ctx, dbUser.UUID, "inactive"); err != nil {
		slog.Error("SCIM deprovisioning: status update failed", "user_id", dbUser.UUID.String(), "email_hash", emailHash, "error", err)
		return err
	}
	slog.Info("SCIM deprovisioning: sessions revoked and account deactivated",
		"workspace_id", wsID, "user_id", dbUser.UUID.String(), "email_hash", emailHash)
	return nil
}

func (s *SCIMService) handleListGroups(w http.ResponseWriter, r *http.Request) {
	if !s.bound(r) {
		s.writeError(w, http.StatusServiceUnavailable, "", "SCIM storage is not configured")
		return
	}

	wsID := s.workspaceFor(r)
	groups, err := s.repo.ListSCIMGroups(r.Context(), wsID)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "", "failed to list groups")
		return
	}

	all := make([]SCIMGroup, 0, len(groups))
	for _, rec := range groups {
		all = append(all, scimGroupFromRecord(rec))
	}

	startIndex, _ := strconv.Atoi(r.URL.Query().Get("startIndex"))
	if startIndex < 1 {
		startIndex = 1
	}
	count, _ := strconv.Atoi(r.URL.Query().Get("count"))
	if count <= 0 {
		count = len(all)
	}

	total := len(all)
	start := startIndex - 1
	if start > total {
		start = total
	}
	end := start + count
	if end > total {
		end = total
	}

	_ = json.NewEncoder(w).Encode(SCIMListResponse{
		Schemas:      []string{ListResponseURN},
		TotalResults: total,
		StartIndex:   startIndex,
		ItemsPerPage: end - start,
		Resources:    all[start:end],
	})
}

func (s *SCIMService) handleCreateGroup(w http.ResponseWriter, r *http.Request) {
	if !s.bound(r) {
		s.writeError(w, http.StatusServiceUnavailable, "", "SCIM storage is not configured")
		return
	}

	var group SCIMGroup
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&group); err != nil {
		s.writeError(w, http.StatusBadRequest, "invalidSyntax", "Malformed SCIM Group JSON")
		return
	}
	if strings.TrimSpace(group.DisplayName) == "" {
		s.writeError(w, http.StatusBadRequest, "invalidValue", "displayName is required for SCIM Group")
		return
	}
	group.Schemas = []string{GroupSchemaURN}
	group.ID = strings.TrimSpace(group.ID)
	if group.ID == "" {
		group.ID = uuid.NewString()
	}
	group.Meta = SCIMMeta{
		ResourceType: "Group",
		Created:      time.Now().UTC(),
		LastModified: time.Now().UTC(),
		Location:     "/v2/Groups/" + group.ID,
	}

	if err := s.repo.UpsertSCIMGroup(r.Context(), s.workspaceFor(r), group.toRecord()); err != nil {
		s.writeError(w, http.StatusInternalServerError, "", "failed to store group")
		return
	}

	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(group)
}

func (s *SCIMService) handleGetGroup(w http.ResponseWriter, r *http.Request) {
	if !s.bound(r) {
		s.writeError(w, http.StatusServiceUnavailable, "", "SCIM storage is not configured")
		return
	}
	id := chi.URLParam(r, "id")

	rec, err := s.repo.GetSCIMGroup(r.Context(), s.workspaceFor(r), id)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "", "failed to load group")
		return
	}
	if rec == nil {
		s.writeError(w, http.StatusNotFound, "", "Group not found")
		return
	}

	_ = json.NewEncoder(w).Encode(scimGroupFromRecord(*rec))
}

func (s *SCIMService) handleUpdateGroup(w http.ResponseWriter, r *http.Request) {
	if !s.bound(r) {
		s.writeError(w, http.StatusServiceUnavailable, "", "SCIM storage is not configured")
		return
	}
	id := chi.URLParam(r, "id")

	var updated SCIMGroup
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&updated); err != nil {
		s.writeError(w, http.StatusBadRequest, "invalidSyntax", "Malformed SCIM Group JSON")
		return
	}

	existing, err := s.repo.GetSCIMGroup(r.Context(), s.workspaceFor(r), id)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "", "failed to load group")
		return
	}
	if existing == nil {
		s.writeError(w, http.StatusNotFound, "", "Group not found")
		return
	}

	updated.ID = id
	updated.Schemas = []string{GroupSchemaURN}
	updated.DisplayName = strings.TrimSpace(updated.DisplayName)
	updated.Meta = SCIMMeta{
		ResourceType: "Group",
		Created:      existing.CreatedAt.UTC(),
		LastModified: time.Now().UTC(),
		Location:     existing.ID,
	}
	if updated.Members == nil {
		updated.Members = []SCIMGroupMember{}
	}

	// PUT replaces the group including its membership, so the stored membership
	// is rewritten wholesale rather than merged.
	if err := s.repo.UpsertSCIMGroup(r.Context(), s.workspaceFor(r), updated.toRecord()); err != nil {
		s.writeError(w, http.StatusInternalServerError, "", "failed to store group")
		return
	}

	w.Header().Set("Content-Type", "application/scim+json")
	_ = json.NewEncoder(w).Encode(updated)
}

func (s *SCIMService) handlePatchGroup(w http.ResponseWriter, r *http.Request) {
	if !s.bound(r) {
		s.writeError(w, http.StatusServiceUnavailable, "", "SCIM storage is not configured")
		return
	}
	id := chi.URLParam(r, "id")

	var patchReq SCIMPatchRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&patchReq); err != nil {
		s.writeError(w, http.StatusBadRequest, "invalidSyntax", "Malformed SCIM PATCH payload")
		return
	}

	rec, err := s.repo.GetSCIMGroup(r.Context(), s.workspaceFor(r), id)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "", "failed to load group")
		return
	}
	if rec == nil {
		s.writeError(w, http.StatusNotFound, "", "Group not found")
		return
	}

	group := scimGroupFromRecord(*rec)
	for _, op := range patchReq.Operations {
		opLower := strings.ToLower(strings.TrimSpace(op.Op))
		pathTrimmed := strings.TrimSpace(op.Path)
		pathLower := strings.ToLower(pathTrimmed)

		switch opLower {
		case "replace":
			if pathLower == "displayname" {
				if strVal, ok := op.Value.(string); ok && strVal != "" {
					group.DisplayName = strVal
				}
			} else if pathLower == "members" {
				group.Members = appendUniqueGroupMembers(nil, op.Value)
			}
		case "add":
			if pathLower == "members" || pathLower == "" {
				group.Members = appendUniqueGroupMembers(group.Members, op.Value)
			}
		case "remove":
			if strings.HasPrefix(pathLower, "members") || (pathLower == "" && op.Value != nil) {
				group.Members = removeMatchingGroupMembers(group.Members, pathTrimmed, op.Value)
			}
		}
	}

	group.Meta.LastModified = time.Now().UTC()
	if err := s.repo.UpsertSCIMGroup(r.Context(), s.workspaceFor(r), group.toRecord()); err != nil {
		s.writeError(w, http.StatusInternalServerError, "", "failed to store group")
		return
	}

	w.Header().Set("Content-Type", "application/scim+json")
	_ = json.NewEncoder(w).Encode(group)
}

var scimMemberFilterRegex = regexp.MustCompile(`(?i)^members\[\s*value\s+eq\s+(?:"([^"]+)"|'([^']+)'|([^\s\]]+))\s*\]$`)

func extractSCIMMemberCandidates(value any) []SCIMGroupMember {
	var out []SCIMGroupMember
	appendObj := func(mMap map[string]any) {
		val, _ := mMap["value"].(string)
		disp, _ := mMap["display"].(string)
		val = strings.TrimSpace(val)
		if val != "" {
			out = append(out, SCIMGroupMember{Value: val, Display: disp})
		}
	}
	switch v := value.(type) {
	case []any:
		for _, item := range v {
			switch m := item.(type) {
			case map[string]any:
				appendObj(m)
			case string:
				if id := strings.TrimSpace(m); id != "" {
					out = append(out, SCIMGroupMember{Value: id})
				}
			}
		}
	case map[string]any:
		appendObj(v)
	case string:
		if id := strings.TrimSpace(v); id != "" {
			out = append(out, SCIMGroupMember{Value: id})
		}
	}
	return out
}

func appendUniqueGroupMembers(existing []SCIMGroupMember, value any) []SCIMGroupMember {
	result := make([]SCIMGroupMember, len(existing))
	copy(result, existing)
	indexByVal := make(map[string]int, len(result))
	for i, m := range result {
		if id := strings.TrimSpace(m.Value); id != "" {
			indexByVal[id] = i
		}
	}
	for _, cand := range extractSCIMMemberCandidates(value) {
		if idx, exists := indexByVal[cand.Value]; exists {
			if result[idx].Display == "" && cand.Display != "" {
				result[idx].Display = cand.Display
			}
			continue
		}
		indexByVal[cand.Value] = len(result)
		result = append(result, cand)
	}
	return result
}

func removeMatchingGroupMembers(existing []SCIMGroupMember, path string, value any) []SCIMGroupMember {
	targets := make(map[string]struct{})
	if m := scimMemberFilterRegex.FindStringSubmatch(strings.TrimSpace(path)); len(m) == 4 {
		target := strings.TrimSpace(m[1])
		if target == "" {
			target = strings.TrimSpace(m[2])
		}
		if target == "" {
			target = strings.TrimSpace(m[3])
		}
		if target != "" {
			targets[target] = struct{}{}
		}
	}
	if value != nil {
		for _, cand := range extractSCIMMemberCandidates(value) {
			targets[cand.Value] = struct{}{}
		}
	}

	// Per RFC 7644 §3.5.2.2, only clear all members when path is bare "members"
	// with no path filter and value is omitted/nil.
	pathLower := strings.ToLower(strings.TrimSpace(path))
	if len(targets) == 0 {
		if pathLower == "members" && value == nil {
			return []SCIMGroupMember{}
		}
		return existing
	}

	kept := make([]SCIMGroupMember, 0, len(existing))
	for _, m := range existing {
		if _, remove := targets[strings.TrimSpace(m.Value)]; remove {
			continue
		}
		kept = append(kept, m)
	}
	return kept
}

func (s *SCIMService) handleDeleteGroup(w http.ResponseWriter, r *http.Request) {
	if !s.bound(r) {
		s.writeError(w, http.StatusServiceUnavailable, "", "SCIM storage is not configured")
		return
	}
	id := chi.URLParam(r, "id")

	deleted, err := s.repo.DeleteSCIMGroup(r.Context(), s.workspaceFor(r), id)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "", "failed to delete group")
		return
	}
	if !deleted {
		s.writeError(w, http.StatusNotFound, "", "Group not found")
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// scimGroupFromRecord renders a stored group as a SCIM resource.
func scimGroupFromRecord(rec database.SCIMGroupRecord) SCIMGroup {
	g := SCIMGroup{
		Schemas:     []string{GroupSchemaURN},
		ID:          rec.ID,
		DisplayName: rec.DisplayName,
		Members:     make([]SCIMGroupMember, 0, len(rec.Members)),
		Meta: SCIMMeta{
			ResourceType: "Group",
			Created:      rec.CreatedAt.UTC(),
			LastModified: rec.UpdatedAt.UTC(),
			Location:     "/v2/Groups/" + rec.ID,
		},
	}
	for _, m := range rec.Members {
		g.Members = append(g.Members, SCIMGroupMember{Value: m.Ref, Display: m.Display})
	}
	return g
}

// toRecord converts an outbound SCIM group into its storage shape.
func (g SCIMGroup) toRecord() database.SCIMGroupRecord {
	rec := database.SCIMGroupRecord{ID: g.ID, DisplayName: g.DisplayName}
	rec.Members = make([]database.SCIMGroupMemberRecord, 0, len(g.Members))
	for _, m := range g.Members {
		rec.Members = append(rec.Members, database.SCIMGroupMemberRecord{Ref: m.Value, Display: m.Display})
	}
	return rec
}

// bound reports whether the service has a tenant and a database, which is the
// only configuration in which group state is durable. Without both we answer
// 503 rather than serving in-memory state that silently disappears on restart.
// bound reports whether this request has both persistence and a tenant.
//
// It takes the request because the tenant is now resolved per request. The old
// signature checked only the startup-bound workspace, so a deployment that had
// not yet called BindTenant would 503 even when the presented token named a
// valid tenant.
func (s *SCIMService) bound(r *http.Request) bool {
	return s.repo != nil && s.workspaceFor(r) != uuid.Nil
}

// scimUserFromRecord renders a neutral directory record as a SCIM user
// resource. The email doubles as userName, matching what every IdP sends.
func scimUserFromRecord(rec database.SCIMUserRecord) SCIMUser {
	user := SCIMUser{
		Schemas:  []string{UserSchemaURN},
		ID:       rec.ID,
		UserName: rec.UserName,
		Active:   rec.Active,
		Emails: []SCIMEmail{
			{Value: rec.Email, Primary: true, Type: "work"},
		},
		Meta: SCIMMeta{
			ResourceType: "User",
			Created:      rec.CreatedAt.UTC(),
			LastModified: rec.ModifiedAt.UTC(),
			Location:     "/scim/v2/Users/" + rec.ID,
		},
	}
	if rec.GivenName != "" || rec.FamilyName != "" {
		user.Name = SCIMName{GivenName: rec.GivenName, FamilyName: rec.FamilyName}
	}
	return user
}

// BindTenant resolves the workspace a SCIM connection provisions into and binds
// it, with an entitlement resolver, to the service.
//
// Both binaries must call this. The seat-quota check in handleCreateUser reads
// the workspace and resolver from the service, and until they are set the check
// is skipped - which is how an IdP could provision past the licensed seat count
// while every log said the quota was enforced.
//
// Returns the bound workspace id, or uuid.Nil when the instance has no
// workspace yet (a fresh install, before the first signup), in which case
// provisioning stays unbound and the caller should surface that.
// BindTenant attaches the entitlement resolver unconditionally so multi-tenant
// per-token SCIM requests always validate workspace licenses and seat limits.
// When the database holds a single unambiguous workspace (self-hosted installs),
// it also binds that workspace as the single-tenant fallback ID.
func BindTenant(ctx context.Context, repo *database.Repository, svc *SCIMService, resolver *license.Resolver) uuid.UUID {
	if svc == nil {
		return uuid.Nil
	}
	if resolver != nil {
		svc.SetEntitlementResolver(resolver)
	}
	if repo == nil {
		return uuid.Nil
	}

	wsID, err := repo.ResolveSCIMWorkspace(ctx)
	if err != nil {
		slog.Info("SCIM operating in multi-tenant token-resolved mode", "reason", err.Error())
		return uuid.Nil
	}
	if wsID == uuid.Nil {
		slog.Warn("No workspace exists yet; SCIM single-tenant fallback inactive until token issuance")
		return uuid.Nil
	}

	svc.SetEntitlement(wsID, resolver)
	return wsID
}

// ═══════════════════════════════════════════════════════════════════════════
// TENANT SCOPE PROPAGATION
//
// The workspace is resolved per request from the presented token and carried on
// the context. Reading it from a field on the service instead would make every
// concurrent request share one tenant, which is how a second customer's sync
// ended up writing into the first customer's workspace.
// ═══════════════════════════════════════════════════════════════════════════

type scimWorkspaceKey struct{}

// WithSCIMWorkspace returns a context carrying the tenant resolved for this
// request.
func WithSCIMWorkspace(ctx context.Context, wsID uuid.UUID) context.Context {
	return context.WithValue(ctx, scimWorkspaceKey{}, wsID)
}

// SCIMWorkspaceFrom returns the tenant resolved by authMiddleware. It returns
// uuid.Nil when the request did not pass through that middleware, so a handler
// mounted outside it fails closed rather than reading a default.
func SCIMWorkspaceFrom(ctx context.Context) uuid.UUID {
	wsID, _ := ctx.Value(scimWorkspaceKey{}).(uuid.UUID)
	return wsID
}

// workspaceFor resolves the tenant for a request, falling back to the
// startup-bound workspace only when the request carries no scope. Handlers use
// this so they cannot silently operate on a stale global.
func (s *SCIMService) workspaceFor(r *http.Request) uuid.UUID {
	if wsID := SCIMWorkspaceFrom(r.Context()); wsID != uuid.Nil {
		return wsID
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.workspaceID
}
