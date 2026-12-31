package controllers

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/api/dtos"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/enterprise/license"
	"github.com/scandrix/backend/internal/enterprise/rbac"
	"github.com/scandrix/backend/internal/llm"
	"github.com/scandrix/backend/pkg/models"
)

const (
	bootstrapCacheTTL     = 20 * time.Second
	bootstrapCacheMaxKeys = 500
)

type bootstrapCacheEntry struct {
	payload   []byte
	expiresAt time.Time
}

// BootstrapController consolidates initial workspace shell reads into one
// single parallelized HTTP response while preserving per-section RBAC policies.
type BootstrapController struct {
	policyEngine *rbac.PolicyEngine
	teamCtrl     *TeamController
	paramCtrl    *ParametersController
	orgParamCtrl *OrganizationParametersController
	orgCtrl      *OrganizationController
	permCtrl     *PermissionsController
	capsCtrl     *CapabilitiesController
	licCtrl      *LicenseController
	billingCtrl  *BillingController
	cacheMu      sync.RWMutex
	cacheEntries map[string]bootstrapCacheEntry
}

// BootstrapConfig wires sibling controllers into BootstrapController without duplicating queries.
type BootstrapConfig struct {
	Teams        *TeamController
	Parameters   *ParametersController
	OrgParams    *OrganizationParametersController
	Organization *OrganizationController
	Permissions  *PermissionsController
	Capabilities *CapabilitiesController
	License      *LicenseController
	Billing      *BillingController
}

// NewBootstrapController constructs a BootstrapController sharing existing domain controllers.
func NewBootstrapController(cfg BootstrapConfig) *BootstrapController {
	return &BootstrapController{
		policyEngine: rbac.NewPolicyEngine(),
		teamCtrl:     cfg.Teams,
		paramCtrl:    cfg.Parameters,
		orgParamCtrl: cfg.OrgParams,
		orgCtrl:      cfg.Organization,
		permCtrl:     cfg.Permissions,
		capsCtrl:     cfg.Capabilities,
		licCtrl:      cfg.License,
		billingCtrl:  cfg.Billing,
		cacheEntries: make(map[string]bootstrapCacheEntry),
	}
}

// Routes mounts workspace bootstrap endpoints under /workspace.
func (c *BootstrapController) Routes() chi.Router {
	r := chi.NewRouter()
	r.Get("/bootstrap", c.HandleGetWorkspaceBootstrap)
	return r
}

// HandleGetWorkspaceBootstrap returns the dashboard layout shell payload in one round-trip,
// strictly gating billing and license-seat fields through the caller's RBAC policy.
func (c *BootstrapController) HandleGetWorkspaceBootstrap(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}

	ctx := r.Context()
	requestedTeamID := strings.TrimSpace(r.URL.Query().Get("teamId"))

	role := models.RoleMember
	if profile, ok := auth.AccountProfileFromContext(ctx); ok && profile != nil && profile.Role != "" {
		role = profile.Role
	}

	engine := c.policyEngine
	if engine == nil {
		engine = rbac.NewPolicyEngine()
	}
	canReadBilling := engine.Can(role, rbac.ActionRead, rbac.ResourceBilling)
	canManageMembers := engine.Can(role, rbac.ActionManage, rbac.ResourceMembers)

	// Short-lived per-workspace+role+team composite cache prevents every dashboard
	// navigation from paying 9 concurrent cross-region DB fan-outs.
	cacheKey := wsID.String() + "|" + string(role) + "|" + requestedTeamID
	now := time.Now()
	c.cacheMu.RLock()
	if entry, ok := c.cacheEntries[cacheKey]; ok && now.Before(entry.expiresAt) {
		cached := entry.payload
		c.cacheMu.RUnlock()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "private, max-age=10")
		w.Header().Set("X-ScanDrix-Cache", "HIT")
		_, _ = w.Write(cached)
		return
	}
	c.cacheMu.RUnlock()

	var (
		wg                 sync.WaitGroup
		teams              []dtos.TeamResponse
		platformConfigs    map[string]any
		permsPayload       map[string]any
		orgName            string
		releaseTrack       string
		caps               *license.Capabilities
		llmStatus          *llm.LLMConfigStatus
		entitlementSummary map[string]any
		assignedSeats      []persistedSeatAssignment
	)

	wg.Add(7)
	go func() {
		defer wg.Done()
		if c.teamCtrl != nil {
			if list, tErr := c.teamCtrl.loadTeamsCached(ctx, wsID); tErr == nil {
				teams = list
			}
		}
		if teams == nil {
			teams = []dtos.TeamResponse{}
		}
	}()
	go func() {
		defer wg.Done()
		if c.paramCtrl != nil {
			platformConfigs = c.paramCtrl.loadParameterByKey(ctx, wsID, nil, "platform_configs")
		}
	}()
	go func() {
		defer wg.Done()
		if c.permCtrl != nil {
			resolvedRole, perms := c.permCtrl.loadRoleAndPermissions(ctx)
			permsPayload = map[string]any{
				"role":        resolvedRole,
				"permissions": perms,
			}
		} else {
			permsPayload = map[string]any{
				"role":        role,
				"permissions": engine.GetRolePermissions(role),
			}
		}
	}()
	go func() {
		defer wg.Done()
		if c.orgCtrl != nil {
			orgName = c.orgCtrl.loadOrganizationName(ctx, wsID)
		}
	}()
	go func() {
		defer wg.Done()
		if c.orgCtrl != nil {
			releaseTrack = c.orgCtrl.loadReleaseTrack(ctx, wsID)
		}
	}()
	go func() {
		defer wg.Done()
		if c.capsCtrl != nil {
			caps = c.capsCtrl.loadCapabilities(ctx, wsID)
		} else {
			caps = license.NewCommunityCapabilities()
		}
	}()
	go func() {
		defer wg.Done()
		if c.orgParamCtrl != nil {
			status := c.orgParamCtrl.loadLLMConfigStatus(ctx, wsID)
			llmStatus = &status
		}
	}()

	if canReadBilling && c.billingCtrl != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			entitlementSummary = c.billingCtrl.BuildEntitlementSummary(ctx, wsID)
		}()
	}

	if canManageMembers && c.licCtrl != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			seats, _ := c.licCtrl.loadAssignedSeats(ctx, wsID)
			if seats == nil {
				seats = []persistedSeatAssignment{}
			}
			assignedSeats = seats
		}()
	}

	wg.Wait()

	selectedTeamID := selectWorkspaceTeamID(teams, requestedTeamID)

	body, mErr := json.Marshal(map[string]any{
		"workspaceId":              wsID.String(),
		"teams":                    teams,
		"selectedTeamId":           selectedTeamID,
		"platformConfigs":          platformConfigs,
		"permissions":              permsPayload,
		"organizationName":         orgName,
		"releaseTrack":             releaseTrack,
		"capabilities":             caps,
		"llmConfigStatus":          llmStatus,
		"entitlementSummary":       entitlementSummary,
		"usersWithAssignedLicense": assignedSeats,
		"access": map[string]bool{
			"canReadBilling":   canReadBilling,
			"canManageMembers": canManageMembers,
		},
	})
	if mErr != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed encoding bootstrap response", mErr)
		return
	}
	c.cacheMu.Lock()
	if c.cacheEntries == nil {
		c.cacheEntries = make(map[string]bootstrapCacheEntry)
	}
	if len(c.cacheEntries) >= bootstrapCacheMaxKeys {
		for k, v := range c.cacheEntries {
			if now.After(v.expiresAt) {
				delete(c.cacheEntries, k)
			}
		}
		if len(c.cacheEntries) >= bootstrapCacheMaxKeys {
			c.cacheEntries = make(map[string]bootstrapCacheEntry)
		}
	}
	c.cacheEntries[cacheKey] = bootstrapCacheEntry{
		payload:   body,
		expiresAt: time.Now().Add(bootstrapCacheTTL),
	}
	c.cacheMu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "private, max-age=10")
	w.Header().Set("X-ScanDrix-Cache", "MISS")
	_, _ = w.Write(body)
}

func selectWorkspaceTeamID(teams []dtos.TeamResponse, requested string) string {
	if len(teams) == 0 {
		return ""
	}
	if requested != "" {
		if reqUUID, err := uuid.Parse(requested); err == nil {
			for _, t := range teams {
				if t.ID == reqUUID {
					return t.ID.String()
				}
			}
		}
	}
	first := teams[0]
	for _, candidate := range teams[1:] {
		if candidate.CreatedAt.Before(first.CreatedAt) {
			first = candidate
		}
	}
	return first.ID.String()
}
