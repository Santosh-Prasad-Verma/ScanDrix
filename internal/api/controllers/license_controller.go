package controllers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	stdhtml "html"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/api/dtos"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/cache"
	"github.com/scandrix/backend/internal/enterprise/license"
	"github.com/scandrix/backend/internal/integrations/zoho"
	"github.com/scandrix/backend/internal/netguard"
	"github.com/scandrix/backend/pkg/models"
)

// LicenseRepository defines the data access contract for enterprise licenses (Clean Architecture).
type LicenseRepository interface {
	GetActiveLicense(ctx context.Context, wsID uuid.UUID) (*models.OrganizationLicense, error)
	ActivateLicense(ctx context.Context, wsID uuid.UUID, licenseKey, orgName, planTier string, totalSeats int, expiresAt time.Time, features []string) error
}

// LicenseVerifier verifies a submitted license token against the vendor public key.
type LicenseVerifier interface {
	LoadLicense(token string) (*license.LicensePayload, error)
	Entitlement() *license.Entitlement
}

// LicenseController manages enterprise seat allocations, subscriptions, and air-gapped license files.
type LicenseController struct {
	repo             LicenseRepository
	verifier         LicenseVerifier
	resolver         *license.Resolver
	cache            *cache.Client
	mailer           trialRawEmailSender
	desk             zohoDeskTicketCreator
	appBaseURL       string
	onTierChanged    func(wsID uuid.UUID)
	extCooldownMu    sync.Mutex
	extCooldownUntil map[uuid.UUID]time.Time
}

type trialRawEmailSender interface {
	SendRawHTML(ctx context.Context, recipientEmail, subject, htmlBody, plainBody, category string) error
}

type zohoDeskTicketCreator interface {
	IsEnabled() bool
	CreateTicket(ctx context.Context, req zoho.DeskTicketRequest) (*zoho.DeskTicketResponse, error)
}

// WithZohoDesk attaches a Zoho Desk client for structured trial-extension & support ticketing.
func (c *LicenseController) WithZohoDesk(client any) *LicenseController {
	if c == nil {
		return nil
	}
	if d, ok := client.(zohoDeskTicketCreator); ok && !isNilInterface(client) {
		c.desk = d
	}
	return c
}

// WithMailer configures optional alert email delivery for trial extension requests.
func (c *LicenseController) WithMailer(sender any, appBaseURL ...string) *LicenseController {
	if c == nil {
		return nil
	}
	if s, ok := sender.(trialRawEmailSender); ok && !isNilInterface(sender) {
		c.mailer = s
	}
	if len(appBaseURL) > 0 {
		c.appBaseURL = strings.TrimRight(strings.TrimSpace(appBaseURL[0]), "/")
	}
	return c
}

type trialExtensionRequestRecorder interface {
	RecordTrialExtensionRequestWithCooldown(
		ctx context.Context,
		wsID, requestedBy uuid.UUID,
		teamID string,
		teamSize int,
		message string,
		cooldown time.Duration,
	) (bool, time.Duration, error)
}

// NewLicenseController initializes the license controller with repository persistence.
func NewLicenseController(repo LicenseRepository) *LicenseController {
	if isNilInterface(repo) {
		repo = nil
	}
	return &LicenseController{repo: repo}
}

// SetCacheClient attaches a Redis cache client for workspace license caches.
func (c *LicenseController) SetCacheClient(client *cache.Client) {
	if c != nil {
		c.cache = client
	}
}

// SetOnTierChanged registers an invalidation hook invoked when license tiers change.
func (c *LicenseController) SetOnTierChanged(fn func(wsID uuid.UUID)) {
	if c != nil {
		c.onTierChanged = fn
	}
}

func (c *LicenseController) invalidateLicenseCache(ctx context.Context, wsID uuid.UUID) {
	if wsID == uuid.Nil {
		return
	}
	if c.cache != nil {
		prefix := "scandrix:v1:ws:" + wsID.String() + ":"
		_ = c.cache.Delete(ctx, prefix+"license", prefix+"plan_details", prefix+"capabilities", prefix+"licensed_users", prefix+"checklist")
	}
	if c.onTierChanged != nil {
		c.onTierChanged(wsID)
	}
}

// WithVerifier attaches the signed-license verifier used to validate activation keys.
func (c *LicenseController) WithVerifier(v LicenseVerifier) *LicenseController {
	if isNilInterface(v) {
		c.verifier = nil
	} else {
		c.verifier = v
	}
	c.buildResolver()
	return c
}

// WithResolver attaches a prebuilt entitlement resolver, so this controller and
// the feature gate always agree on what a workspace is entitled to.
func (c *LicenseController) WithResolver(r *license.Resolver) *LicenseController {
	c.resolver = r
	return c
}

func (c *LicenseController) buildResolver() {
	manager, _ := c.verifier.(*license.LicenseManager)
	c.resolver = license.NewResolver(manager, licenseStoreAdapter{repo: c.repo})
}

// licenseStoreAdapter exposes the controller repository as a license.Store.
type licenseStoreAdapter struct {
	repo LicenseRepository
}

func (a licenseStoreAdapter) GetActiveLicense(ctx context.Context, wsID uuid.UUID) (*license.StoredLicense, error) {
	if a.repo == nil {
		return nil, nil
	}
	lic, err := a.repo.GetActiveLicense(ctx, wsID)
	if err != nil || lic == nil {
		return nil, err
	}
	return &license.StoredLicense{
		Tier:       lic.PlanTier,
		Features:   lic.FeaturesEnabled,
		MaxSeats:   lic.TotalSeats,
		CustomerNm: lic.OrganizationName,
		ExpiresAt:  lic.ExpiresAt,
	}, nil
}

// resolveEntitlement produces the single authoritative entitlement for a
// workspace by delegating to the shared resolver.
func (c *LicenseController) resolveEntitlement(ctx context.Context, wsID uuid.UUID) *license.Entitlement {
	if c.resolver == nil {
		c.buildResolver()
	}
	return c.resolver.Resolve(ctx, wsID)
}

// Routes mounts enterprise license management endpoints.
func (c *LicenseController) Routes() chi.Router {
	r := chi.NewRouter()

	r.Get("/", c.handleGetLicense)
	r.Post("/activate", auth.RoleGuard(models.RoleAdmin, c.handleActivateLicense))
	r.Get("/seats", c.handleGetSeats)
	r.Get("/status", c.handleGetStatus)
	r.Get("/org-status", c.handleGetOrgStatus)
	r.Get("/users", c.handleGetUsersWithLicense)
	r.Post("/assign", auth.RoleGuard(models.RoleAdmin, c.handleAssignLicense))
	r.Delete("/users/{id}", auth.RoleGuard(models.RoleAdmin, c.handleRevokeSeatAssignment))
	r.Get("/removable-seats", c.handleGetRemovableSeats)
	r.Post("/prune-seats", auth.RoleGuard(models.RoleAdmin, c.handlePruneSeats))
	r.Post("/prune", auth.RoleGuard(models.RoleAdmin, c.handlePruneSeats))
	r.Post("/trial-extension-request", auth.RoleGuard(models.RoleAdmin, c.handleTrialExtensionRequest))

	return r
}

func (c *LicenseController) handleGetLicense(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}

	ent := c.resolveEntitlement(r.Context(), wsID)

	// OrganizationName is deliberately left empty here. It used to be seeded
	// with string(ent.Tier), which is harmless when a license row exists because
	// the value below overwrites it -- but for a workspace with no active
	// license the response reported the tier ("COMMUNITY") as the organization
	// name, which is simply wrong.
	resp := dtos.LicenseResponse{
		PlanTier:        string(ent.Tier),
		TotalSeats:      ent.SeatLimit(),
		ExpiresAt:       ent.ExpiresAt,
		FeaturesEnabled: ent.FeatureList(),
	}

	var lic *models.OrganizationLicense
	if c.repo != nil {
		if lic, err = c.repo.GetActiveLicense(r.Context(), wsID); err != nil {
			http.Error(w, `{"error":"failed loading license"}`, http.StatusInternalServerError)
			return
		}
	}
	if lic != nil {
		resp.LicenseKey = lic.LicenseKey
		resp.OrganizationName = lic.OrganizationName
		resp.AllocatedSeats = lic.AllocatedSeats
		resp.IsAirGapped = lic.IsAirGapped
	} else {
		resp.LicenseKey = ""
		resp.AllocatedSeats = 0
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func (c *LicenseController) handleActivateLicense(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}

	if c.repo == nil {
		http.Error(w, `{"error":"database service unavailable"}`, http.StatusServiceUnavailable)
		return
	}

	var req dtos.ActivateLicenseRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.LicenseKey) == "" {
		http.Error(w, `{"error":"license_key is required"}`, http.StatusBadRequest)
		return
	}

	if c.verifier == nil {
		http.Error(w, `{"error":"license verification is not configured on this deployment"}`, http.StatusServiceUnavailable)
		return
	}

	payload, err := c.verifier.LoadLicense(strings.TrimSpace(req.LicenseKey))
	if err != nil {
		slog.Warn("Rejected license activation", "error", err)
		http.Error(w, `{"error":"license key is invalid"}`, http.StatusUnprocessableEntity)
		return
	}

	orgName := payload.CustomerName
	if strings.TrimSpace(orgName) == "" {
		orgName = "Licensed Customer"
	}

	if err := c.repo.ActivateLicense(
		r.Context(), wsID, req.LicenseKey, orgName,
		string(payload.Tier), payload.MaxSeats, payload.ExpiresAt, payload.Features,
	); err != nil {
		http.Error(w, `{"error":"failed activating license"}`, http.StatusInternalServerError)
		return
	}
	c.invalidateLicenseCache(r.Context(), wsID)

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status":     "ACTIVATED",
		"tier":       string(payload.Tier),
		"seats":      payload.MaxSeats,
		"features":   payload.Features,
		"expires_at": payload.ExpiresAt.UTC().Format(time.RFC3339),
	})
}

func (c *LicenseController) handleGetSeats(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}

	ent := c.resolveEntitlement(r.Context(), wsID)

	allocatedSeats := 0
	if c.repo != nil {
		if lic, err := c.repo.GetActiveLicense(r.Context(), wsID); err == nil && lic != nil {
			allocatedSeats = lic.AllocatedSeats
		}
	}

	totalSeats := ent.SeatLimit()
	availableSeats := -1
	if totalSeats > 0 {
		availableSeats = totalSeats - allocatedSeats
		if availableSeats < 0 {
			availableSeats = 0
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"total_seats":     totalSeats,
		"allocated_seats": allocatedSeats,
		"available_seats": availableSeats,
		"unlimited":       totalSeats == 0,
	})
}

func (c *LicenseController) handleGetStatus(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}

	ent := c.resolveEntitlement(r.Context(), wsID)

	subStatus := "active"
	if !ent.Valid {
		subStatus = "expired"
	}

	resp := map[string]any{
		"valid":              ent.Valid,
		"subscriptionStatus": subStatus,
		"plan":               string(ent.Tier),
		"seats":              ent.SeatLimit(),
		"features":           ent.FeatureList(),
		"source":             string(ent.Source),
		"repositoryLimit":    ent.RepoLimit(),
	}
	if !ent.ExpiresAt.IsZero() {
		resp["expiresAt"] = ent.ExpiresAt.UTC().Format(time.RFC3339)
	} else {
		resp["expiresAt"] = nil
	}
	if ent.Reason != "" {
		resp["reason"] = ent.Reason
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func (c *LicenseController) handleGetOrgStatus(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}

	ent := c.resolveEntitlement(r.Context(), wsID)

	subStatus := "active"
	if !ent.Valid {
		subStatus = "expired"
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"valid":              ent.Valid,
		"subscriptionStatus": subStatus,
		"plan":               string(ent.Tier),
	})
}

func (c *LicenseController) handleGetUsersWithLicense(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}

	assigned, _ := c.loadAssignedSeats(r.Context(), wsID)
	if assigned == nil {
		assigned = []persistedSeatAssignment{}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(assigned)
}

type assignUserItem struct {
	GitID         string `json:"gitId"`
	GitTool       string `json:"gitTool"`
	LicenseStatus string `json:"licenseStatus"` // "active" | "inactive"
}

type assignLicenseRequest struct {
	TeamID   string           `json:"teamId,omitempty"`
	Users    []assignUserItem `json:"users"`
	UserName string           `json:"userName,omitempty"`
}

type licenseOrgParamStore interface {
	GetOrganizationParameter(ctx context.Context, wsID uuid.UUID, key string) (*models.OrganizationParameter, error)
	SetOrganizationParameter(ctx context.Context, wsID uuid.UUID, key string, val []byte, desc string) error
}

// SeatAssignmentStore persists developer Git ID license seats in normalized relational rows.
type SeatAssignmentStore interface {
	ListLicenseSeatAssignments(ctx context.Context, wsID uuid.UUID) ([]models.LicenseSeatAssignment, error)
	UpsertLicenseSeatAssignment(ctx context.Context, wsID uuid.UUID, a models.LicenseSeatAssignment) error
	RevokeLicenseSeatAssignment(ctx context.Context, wsID uuid.UUID, idOrGitID string) (bool, error)
}

type atomicBatchSeatStore interface {
	AssignLicenseSeatsBatchAtomic(ctx context.Context, wsID uuid.UUID, items []models.LicenseSeatAssignment) (assigned []models.LicenseSeatAssignment, quotaRejected []models.LicenseSeatAssignment, err error)
}

type persistedSeatAssignment struct {
	ID             string `json:"id"`
	GitID          string `json:"gitId"`
	GitTool        string `json:"gitTool"`
	LicenseStatus  string `json:"licenseStatus"`
	AutoRetain     bool   `json:"autoRetain"`
	AssignedAt     string `json:"assignedAt"`
	LastActivityAt string `json:"lastActivityAt,omitempty"`
}

func normalizeGitHandle(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "https://")
	s = strings.TrimPrefix(s, "http://")
	for _, host := range []string{"github.com/", "gitlab.com/", "bitbucket.org/"} {
		if idx := strings.Index(strings.ToLower(s), host); idx >= 0 {
			s = s[idx+len(host):]
			break
		}
	}
	s = strings.Trim(s, "/@")
	if slash := strings.Index(s, "/"); slash > 0 {
		s = s[:slash]
	}
	return strings.TrimSpace(s)
}

func (c *LicenseController) loadAssignedSeats(ctx context.Context, wsID uuid.UUID) ([]persistedSeatAssignment, error) {
	cKey := ""
	if c.cache != nil && wsID != uuid.Nil {
		cKey = "scandrix:v1:ws:" + wsID.String() + ":licensed_users"
		if cached, ok := cache.GetJSON[[]persistedSeatAssignment](ctx, c.cache, cKey); ok {
			return cached, nil
		}
	}
	if seatStore, ok := c.repo.(SeatAssignmentStore); ok && seatStore != nil {
		rows, err := seatStore.ListLicenseSeatAssignments(ctx, wsID)
		if err != nil {
			return nil, err
		}
		out := make([]persistedSeatAssignment, 0, len(rows))
		for _, row := range rows {
			lastAct := ""
			if row.LastActivityAt != nil {
				lastAct = row.LastActivityAt.UTC().Format(time.RFC3339)
			}
			out = append(out, persistedSeatAssignment{
				ID:             row.ID.String(),
				GitID:          row.GitID,
				GitTool:        row.GitTool,
				LicenseStatus:  row.LicenseStatus,
				AutoRetain:     row.AutoRetain,
				AssignedAt:     row.AssignedAt.UTC().Format(time.RFC3339),
				LastActivityAt: lastAct,
			})
		}
		if cKey != "" {
			cache.SetJSON(ctx, c.cache, cKey, out, 30*time.Second)
		}
		return out, nil
	}

	store, ok := c.repo.(licenseOrgParamStore)
	if !ok || store == nil {
		return []persistedSeatAssignment{}, nil
	}
	param, err := store.GetOrganizationParameter(ctx, wsID, "license_assigned_git_ids")
	if err != nil || param == nil || len(param.ConfigValue) == 0 {
		return []persistedSeatAssignment{}, nil
	}
	var list []persistedSeatAssignment
	if err := json.Unmarshal(param.ConfigValue, &list); err != nil {
		return []persistedSeatAssignment{}, nil
	}
	if cKey != "" {
		cache.SetJSON(ctx, c.cache, cKey, list, 30*time.Second)
	}
	return list, nil
}

func (c *LicenseController) saveAssignedSeats(ctx context.Context, wsID uuid.UUID, seats []persistedSeatAssignment) error {
	if seatStore, ok := c.repo.(SeatAssignmentStore); ok && seatStore != nil {
		for _, s := range seats {
			parsedID, err := uuid.Parse(s.ID)
			if err != nil || parsedID == uuid.Nil {
				parsedID = uuid.New()
			}
			assignedAt := time.Now().UTC()
			if t, err := time.Parse(time.RFC3339, s.AssignedAt); err == nil {
				assignedAt = t
			}
			var lastAct *time.Time
			if t, err := time.Parse(time.RFC3339, s.LastActivityAt); err == nil {
				lastAct = &t
			}
			if err := seatStore.UpsertLicenseSeatAssignment(ctx, wsID, models.LicenseSeatAssignment{
				ID:             parsedID,
				WorkspaceID:    wsID,
				GitID:          s.GitID,
				GitTool:        s.GitTool,
				LicenseStatus:  s.LicenseStatus,
				AutoRetain:     s.AutoRetain,
				AssignedAt:     assignedAt,
				LastActivityAt: lastAct,
			}); err != nil {
				return err
			}
		}
		return nil
	}

	store, ok := c.repo.(licenseOrgParamStore)
	if !ok || store == nil {
		return nil
	}
	raw, err := json.Marshal(seats)
	if err != nil {
		return err
	}
	return store.SetOrganizationParameter(ctx, wsID, "license_assigned_git_ids", raw, "Persisted Git author license seat assignments")
}

func (c *LicenseController) handleAssignLicense(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}

	var req assignLicenseRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"invalid JSON request body"}`, http.StatusBadRequest)
		return
	}

	if batchStore, ok := c.repo.(atomicBatchSeatStore); ok && batchStore != nil {
		var items []models.LicenseSeatAssignment
		var successful []assignUserItem
		var failed []assignUserItem
		now := time.Now().UTC()
		for _, u := range req.Users {
			handle := normalizeGitHandle(u.GitID)
			if handle == "" {
				failed = append(failed, u)
				continue
			}
			tool := strings.ToLower(strings.TrimSpace(u.GitTool))
			if tool == "" {
				tool = "github"
			}
			status := strings.ToLower(strings.TrimSpace(u.LicenseStatus))
			if status == "" {
				status = "active"
			}
			items = append(items, models.LicenseSeatAssignment{
				ID:             uuid.New(),
				WorkspaceID:    wsID,
				GitID:          handle,
				GitTool:        tool,
				LicenseStatus:  status,
				AutoRetain:     true,
				AssignedAt:     now,
				LastActivityAt: &now,
			})
		}

		assignedRows, rejectedRows, bErr := batchStore.AssignLicenseSeatsBatchAtomic(r.Context(), wsID, items)
		if bErr != nil {
			http.Error(w, `{"error":"failed persisting seat assignments"}`, http.StatusInternalServerError)
			return
		}
		for _, a := range assignedRows {
			successful = append(successful, assignUserItem{GitID: a.GitID, GitTool: a.GitTool, LicenseStatus: a.LicenseStatus})
		}
		for _, rej := range rejectedRows {
			failed = append(failed, assignUserItem{GitID: rej.GitID, GitTool: rej.GitTool, LicenseStatus: rej.LicenseStatus})
		}
		if len(successful) > 0 {
			c.invalidateLicenseCache(r.Context(), wsID)
		}
		if len(successful) == 0 && len(failed) > 0 && failed[0].LicenseStatus == "seat_limit_reached" {
			http.Error(w, `{"error":"seat quota reached for your current plan"}`, http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"successful": successful,
			"failed":     failed,
		})
		return
	}

	existing, _ := c.loadAssignedSeats(r.Context(), wsID)
	ent := c.resolveEntitlement(r.Context(), wsID)
	seatLimit := -1
	if ent != nil && ent.SeatLimit() > 0 {
		seatLimit = ent.SeatLimit()
	}

	byKey := make(map[string]int, len(existing))
	for idx, item := range existing {
		byKey[strings.ToLower(item.GitTool+":"+item.GitID)] = idx
	}

	var successful []assignUserItem
	var failed []assignUserItem
	now := time.Now().UTC().Format(time.RFC3339)

	for _, u := range req.Users {
		handle := normalizeGitHandle(u.GitID)
		if handle == "" {
			failed = append(failed, u)
			continue
		}
		tool := strings.ToLower(strings.TrimSpace(u.GitTool))
		if tool == "" {
			tool = "github"
		}
		status := strings.ToLower(strings.TrimSpace(u.LicenseStatus))
		if status == "" {
			status = "active"
		}
		key := tool + ":" + strings.ToLower(handle)
		if pos, exists := byKey[key]; exists {
			existing[pos].LicenseStatus = status
			if status == "inactive" {
				existing[pos].LicenseStatus = "inactive"
			}
			successful = append(successful, assignUserItem{GitID: handle, GitTool: tool, LicenseStatus: status})
			continue
		}
		activeCount := 0
		for _, item := range existing {
			if item.LicenseStatus != "inactive" {
				activeCount++
			}
		}
		if seatLimit > 0 && activeCount >= seatLimit {
			failed = append(failed, assignUserItem{GitID: handle, GitTool: tool, LicenseStatus: "seat_limit_reached"})
			continue
		}
		entry := persistedSeatAssignment{
			ID:             uuid.New().String(),
			GitID:          handle,
			GitTool:        tool,
			LicenseStatus:  status,
			AutoRetain:     true,
			AssignedAt:     now,
			LastActivityAt: now,
		}
		byKey[key] = len(existing)
		existing = append(existing, entry)
		successful = append(successful, assignUserItem{GitID: handle, GitTool: tool, LicenseStatus: status})
	}

	if len(successful) > 0 {
		if err := c.saveAssignedSeats(r.Context(), wsID, existing); err != nil {
			http.Error(w, `{"error":"failed persisting seat assignments"}`, http.StatusInternalServerError)
			return
		}
		c.invalidateLicenseCache(r.Context(), wsID)
	}

	if len(successful) == 0 && len(failed) > 0 && failed[0].LicenseStatus == "seat_limit_reached" {
		http.Error(w, `{"error":"seat quota reached for your current plan"}`, http.StatusForbidden)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"successful": successful,
		"failed":     failed,
	})
}

func (c *LicenseController) handleRevokeSeatAssignment(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}
	target := strings.TrimSpace(chi.URLParam(r, "id"))
	if target == "" {
		http.Error(w, `{"error":"seat identifier is required"}`, http.StatusBadRequest)
		return
	}
	if seatStore, ok := c.repo.(SeatAssignmentStore); ok && seatStore != nil {
		removed, err := seatStore.RevokeLicenseSeatAssignment(r.Context(), wsID, target)
		if err != nil {
			http.Error(w, `{"error":"failed removing seat assignment"}`, http.StatusInternalServerError)
			return
		}
		if !removed {
			http.Error(w, `{"error":"assigned seat not found"}`, http.StatusNotFound)
			return
		}
		c.invalidateLicenseCache(r.Context(), wsID)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "removed": target})
		return
	}

	existing, err := c.loadAssignedSeats(r.Context(), wsID)
	if err != nil {
		http.Error(w, `{"error":"failed reading assigned seats"}`, http.StatusInternalServerError)
		return
	}
	next := make([]persistedSeatAssignment, 0, len(existing))
	removed := false
	for _, s := range existing {
		if s.ID == target || strings.EqualFold(s.GitID, target) {
			removed = true
			continue
		}
		next = append(next, s)
	}
	if !removed {
		http.Error(w, `{"error":"assigned seat not found"}`, http.StatusNotFound)
		return
	}
	if err := c.saveAssignedSeats(r.Context(), wsID, next); err != nil {
		http.Error(w, `{"error":"failed removing seat assignment"}`, http.StatusInternalServerError)
		return
	}
	c.invalidateLicenseCache(r.Context(), wsID)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "removed": target})
}

// handleGetRemovableSeats reports the real seat position for the workspace.
// The previous version returned a hardcoded empty list and a constant "ok"
// status without reading anything, which reported success for every workspace
// including over-quota and unlicensed ones.
//
// Candidate seat IDs are not computed here: there is no persisted seat
// assignment model yet, so any identifier list would be invented. When that
// model lands it should populate candidates from real assignments.
func (c *LicenseController) handleGetRemovableSeats(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}

	ent := c.resolveEntitlement(r.Context(), wsID)
	if ent == nil {
		http.Error(w, `{"error":"entitlement unavailable"}`, http.StatusServiceUnavailable)
		return
	}

	allocatedSeats := 0
	candidates := make([]string, 0)
	assigned, _ := c.loadAssignedSeats(r.Context(), wsID)
	if len(assigned) > 0 {
		for _, a := range assigned {
			if a.LicenseStatus != "inactive" {
				allocatedSeats++
			}
			handle := strings.TrimSpace(a.GitID)
			if handle == "" {
				handle = strings.TrimSpace(a.ID)
			}
			if handle != "" && a.LicenseStatus == "inactive" && !a.AutoRetain {
				candidates = append(candidates, handle)
			}
		}
	}
	if c.repo != nil {
		if lic, err := c.repo.GetActiveLicense(r.Context(), wsID); err == nil && lic != nil && lic.AllocatedSeats > allocatedSeats {
			allocatedSeats = lic.AllocatedSeats
		}
	}

	totalSeats := ent.SeatLimit()
	availableSeats := -1
	if totalSeats > 0 {
		availableSeats = totalSeats - allocatedSeats
		if availableSeats < 0 {
			availableSeats = 0
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status":           "ok",
		"candidates":       candidates,
		"revoked":          []string{},
		"failed":           []string{},
		"total_seats":      totalSeats,
		"allocated_seats":  allocatedSeats,
		"available_seats":  availableSeats,
		"seats_remaining":  c.resolver.SeatsRemaining(r.Context(), wsID),
		"tier":             string(ent.Tier),
		"candidates_ready": len(assigned) > 0,
	})
}

func (c *LicenseController) handlePruneSeats(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}

	var req struct {
		TeamID       string   `json:"teamId,omitempty"`
		ConnectionID string   `json:"connectionId,omitempty"`
		GitIDs       []string `json:"gitIds,omitempty"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)

	revoked := make([]string, 0, len(req.GitIDs))
	failed := make([]string, 0)
	if len(req.GitIDs) > 0 {
		if seatStore, ok := c.repo.(SeatAssignmentStore); ok && seatStore != nil {
			for _, id := range req.GitIDs {
				if okRev, _ := seatStore.RevokeLicenseSeatAssignment(r.Context(), wsID, normalizeGitHandle(id)); okRev {
					revoked = append(revoked, id)
				} else if okRev, _ := seatStore.RevokeLicenseSeatAssignment(r.Context(), wsID, strings.TrimSpace(id)); okRev {
					revoked = append(revoked, id)
				} else {
					failed = append(failed, id)
				}
			}
			if len(revoked) > 0 {
				c.invalidateLicenseCache(r.Context(), wsID)
			}
		} else {
			removeSet := make(map[string]bool, len(req.GitIDs))
			for _, id := range req.GitIDs {
				removeSet[strings.ToLower(normalizeGitHandle(id))] = true
				removeSet[strings.ToLower(strings.TrimSpace(id))] = true
			}
			existing, _ := c.loadAssignedSeats(r.Context(), wsID)
			next := make([]persistedSeatAssignment, 0, len(existing))
			matchedLower := make(map[string]bool, len(req.GitIDs))
			for _, s := range existing {
				if removeSet[strings.ToLower(s.GitID)] || removeSet[strings.ToLower(s.ID)] {
					matchedLower[strings.ToLower(s.GitID)] = true
					matchedLower[strings.ToLower(s.ID)] = true
					continue
				}
				next = append(next, s)
			}
			for _, id := range req.GitIDs {
				if matchedLower[strings.ToLower(normalizeGitHandle(id))] || matchedLower[strings.ToLower(strings.TrimSpace(id))] {
					revoked = append(revoked, id)
				} else {
					failed = append(failed, id)
				}
			}
			if len(revoked) > 0 {
				_ = c.saveAssignedSeats(r.Context(), wsID, next)
				c.invalidateLicenseCache(r.Context(), wsID)
			}
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status":      "ok",
		"candidates":  req.GitIDs,
		"revoked":     revoked,
		"failed":      failed,
		"prunedCount": len(revoked),
	})
}

type trialExtensionRequestPayload struct {
	TeamID       string `json:"teamId,omitempty"`
	ContactEmail string `json:"contactEmail,omitempty"`
	TeamSize     int    `json:"teamSize,omitempty"`
	Message      string `json:"message,omitempty"`
}

const trialExtensionCooldown = 24 * time.Hour

func sanitizeDiscordText(raw string, maxLen int) string {
	var b strings.Builder
	b.Grow(len(raw))
	for _, r := range raw {
		if r == '\n' || r == '\r' || r == '\t' {
			b.WriteRune(' ')
			continue
		}
		if unicode.IsControl(r) {
			continue
		}
		b.WriteRune(r)
	}
	cleaned := strings.TrimSpace(b.String())
	cleaned = strings.NewReplacer(
		"@everyone", "@\u200beveryone",
		"@here", "@\u200bhere",
		"@", "@\u200b",
		"<@", "<\u200b@",
		"<#", "<\u200b#",
		"<&", "<\u200b&",
		"```", "`\u200b`\u200b`",
		"[", "\\[",
		"]", "\\]",
		"http://", "http\\://",
		"https://", "https\\://",
	).Replace(cleaned)
	if maxLen > 0 && len(cleaned) > maxLen {
		cleaned = cleaned[:maxLen]
	}
	return cleaned
}

func (c *LicenseController) handleTrialExtensionRequest(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}
	var userID uuid.UUID
	if profile, ok := auth.AccountProfileFromContext(r.Context()); ok && profile != nil {
		userID = profile.ID
	}

	r.Body = http.MaxBytesReader(w, r.Body, 16*1024)
	var req trialExtensionRequestPayload
	if decErr := json.NewDecoder(r.Body).Decode(&req); decErr != nil && decErr != io.EOF {
		http.Error(w, `{"error":"invalid request payload"}`, http.StatusBadRequest)
		return
	}

	safeTeamID := sanitizeDiscordText(req.TeamID, 128)
	note := sanitizeDiscordText(req.Message, 1500)
	if req.TeamSize < 0 {
		req.TeamSize = 0
	}
	if req.TeamSize > 100000 {
		req.TeamSize = 100000
	}

	if recorder, ok := c.repo.(trialExtensionRequestRecorder); ok && c.repo != nil {
		allowed, retryAfter, recErr := recorder.RecordTrialExtensionRequestWithCooldown(
			r.Context(), wsID, userID, safeTeamID, req.TeamSize, note, trialExtensionCooldown,
		)
		if recErr != nil {
			slog.Error("Failed recording trial extension request", "workspace_id", wsID, "error", recErr)
			http.Error(w, `{"error":"could not process trial extension request"}`, http.StatusInternalServerError)
			return
		}
		if !allowed {
			secs := int(retryAfter.Seconds())
			if secs < 1 {
				secs = 1
			}
			w.Header().Set("Retry-After", strconv.Itoa(secs))
			http.Error(w, `{"error":"trial extension already requested recently; please wait before retrying"}`, http.StatusTooManyRequests)
			return
		}
	} else {
		c.extCooldownMu.Lock()
		if c.extCooldownUntil == nil {
			c.extCooldownUntil = make(map[uuid.UUID]time.Time)
		}
		now := time.Now().UTC()
		if until, exists := c.extCooldownUntil[wsID]; exists && now.Before(until) {
			secs := int(until.Sub(now).Seconds())
			c.extCooldownMu.Unlock()
			if secs < 1 {
				secs = 1
			}
			w.Header().Set("Retry-After", strconv.Itoa(secs))
			http.Error(w, `{"error":"trial extension already requested recently; please wait before retrying"}`, http.StatusTooManyRequests)
			return
		}
		c.extCooldownUntil[wsID] = now.Add(trialExtensionCooldown)
		c.extCooldownMu.Unlock()
	}

	rawContactEmail := strings.TrimSpace(req.ContactEmail)
	if rawContactEmail == "" {
		if callerProfile, ok := auth.AccountProfileFromContext(r.Context()); ok && callerProfile != nil {
			rawContactEmail = strings.TrimSpace(callerProfile.Email)
		}
	}
	emailSanitized := strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' || unicode.IsControl(r) {
			return -1
		}
		return r
	}, rawContactEmail)
	if len(emailSanitized) > 160 {
		emailSanitized = emailSanitized[:160]
	}
	discordContactEmail := sanitizeDiscordText(emailSanitized, 160)

	webhookURL := strings.TrimSpace(os.Getenv("API_DISCORD_TRIAL_REQUEST_WEBHOOK_URL"))
	if webhookURL == "" {
		webhookURL = strings.TrimSpace(os.Getenv("SCANDRIX_DISCORD_TRIAL_REQUEST_WEBHOOK_URL"))
	}

	lines := []string{
		"**New trial extension request**",
		fmt.Sprintf("**Workspace:** %s", wsID.String()),
		fmt.Sprintf("**Team:** %s", safeTeamID),
		fmt.Sprintf("**Team size:** %d", req.TeamSize),
	}
	if discordContactEmail != "" {
		lines = append(lines, fmt.Sprintf("**Requester email:** %s", discordContactEmail))
	}
	if note != "" {
		lines = append(lines, fmt.Sprintf("**Message:** %s", note))
	}

	deliveredDiscord := false
	discordConfigured := webhookURL != ""
	discordMisconfigured := false
	if discordConfigured {
		bodyBytes, _ := json.Marshal(map[string]any{
			"content": strings.Join(lines, "\n"),
			"allowed_mentions": map[string]any{
				"parse": []string{},
			},
		})

		// The webhook URL comes from the environment, so it is validated before the
		// server makes a request to it: this is an outbound call originating inside
		// the trust boundary, and an unvalidated value lets whoever can set the
		// variable aim it at the cloud metadata endpoint or an internal service.
		// The destination is Discord, so the host allowlist is the vendor's domain.
		parsedWebhook, err := netguard.Validate(webhookURL, netguard.Options{AllowHostSuffix: "discord.com"})
		if err != nil {
			slog.Error("Trial extension webhook URL rejected", "reason", err)
			discordMisconfigured = true
		} else {
			httpReq, err := http.NewRequestWithContext(r.Context(), http.MethodPost, parsedWebhook.String(), bytes.NewReader(bodyBytes)) // #nosec G704 -- webhookURL is validated by netguard.Validate with a discord.com host allowlist before the request is built
			if err == nil {
				httpReq.Header.Set("Content-Type", "application/json")
				client := netguard.NewClient(5, netguard.Options{AllowHostSuffix: "discord.com"})
				resp, err := client.Do(httpReq) // #nosec G704 -- client is netguard.NewClient, which revalidates every redirect hop
				if err == nil {
					resp.Body.Close()
					if resp.StatusCode < 400 {
						deliveredDiscord = true
					}
				}
			}
		}
	}

	deliveredEmail := false
	if c.mailer != nil {
		alertRecipient := strings.TrimSpace(os.Getenv("ZOHO_SUPPORT_EMAIL"))
		if alertRecipient == "" {
			alertRecipient = strings.TrimSpace(os.Getenv("SMTP_FROM"))
		}
		if alertRecipient == "" {
			alertRecipient = "support@scandrix.dev"
		}
		plainBody := fmt.Sprintf(
			"New ScanDrix trial review extension request\n\nWorkspace: %s\nTeam: %s\nRequester email: %s\nTeam size: %d\nMessage: %s\n",
			wsID.String(), safeTeamID, emailSanitized, req.TeamSize, note,
		)
		htmlBody := fmt.Sprintf(
			"<h3>New ScanDrix Trial Review Extension Request</h3><ul><li><strong>Workspace:</strong> %s</li><li><strong>Team:</strong> %s</li><li><strong>Requester Email:</strong> %s</li><li><strong>Team Size:</strong> %d</li><li><strong>Message:</strong> %s</li></ul>",
			stdhtml.EscapeString(wsID.String()),
			stdhtml.EscapeString(safeTeamID),
			stdhtml.EscapeString(emailSanitized),
			req.TeamSize,
			stdhtml.EscapeString(note),
		)
		if mailErr := c.mailer.SendRawHTML(
			r.Context(),
			alertRecipient,
			fmt.Sprintf("Trial review extension request (%s)", safeTeamID),
			htmlBody,
			plainBody,
			"trial_extension_request",
		); mailErr == nil {
			deliveredEmail = true
		} else {
			slog.Warn("Trial extension alert email failed", "recipient", alertRecipient, "error", mailErr)
		}
	}

	deliveredDesk := false
	deskConfigured := c.desk != nil && c.desk.IsEnabled()
	var deskTicketID, deskTicketNumber string
	if deskConfigured && emailSanitized != "" {
		subjectTarget := safeTeamID
		if subjectTarget == "" {
			subjectTarget = wsID.String()
		}
		ticketDesc := fmt.Sprintf(
			"ScanDrix trial review extension request\nWorkspace: %s\nTeam: %s\nRequester: %s\nTeam Size: %d\nMessage: %s",
			wsID.String(), safeTeamID, emailSanitized, req.TeamSize, note,
		)
		if ticketRes, deskErr := c.desk.CreateTicket(r.Context(), zoho.DeskTicketRequest{
			Subject:     fmt.Sprintf("Trial review extension request (%s)", subjectTarget),
			Description: ticketDesc,
			Email:       emailSanitized,
			Channel:     "Dashboard",
			Priority:    "Medium",
		}); deskErr == nil && ticketRes != nil {
			deliveredDesk = true
			deskTicketID = ticketRes.ID
			deskTicketNumber = ticketRes.TicketNumber
		} else if deskErr != nil {
			slog.Warn("Zoho Desk trial extension ticket creation failed", "workspace_id", wsID, "error", deskErr)
		}
	}

	if deliveredDiscord || deliveredEmail || deliveredDesk {
		respBody := map[string]any{"success": true}
		if deskTicketID != "" {
			respBody["ticketId"] = deskTicketID
		}
		if deskTicketNumber != "" {
			respBody["ticketNumber"] = deskTicketNumber
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(respBody)
		return
	}

	if !discordConfigured && c.mailer == nil && !deskConfigured {
		slog.Warn("Trial extension request received but Discord webhook and support mailer are not configured")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"success": false,
			"message": "Trial request channel is not configured yet.",
		})
		return
	}

	if discordMisconfigured {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"success": false,
			"message": "Trial request channel is misconfigured.",
		})
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"success": false,
		"message": "Could not deliver the request.",
	})
}
