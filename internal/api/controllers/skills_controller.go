// ═══════════════════════════════════════════════════════════════
// ScanDrix AI - Skills REST API Controller
// Copyright (c) 2026 ScanDrix AI.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).
// ═══════════════════════════════════════════════════════════════

package controllers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	agentSkills "github.com/scandrix/backend/internal/agents/skills"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/cache/limiter"
	"github.com/scandrix/backend/internal/enterprise/rbac"
	"github.com/scandrix/backend/internal/pathguard"
)

// ValidateSkillManifestSafety audits a parsed skill manifest before serving or enabling it,
// rejecting prompt/HTML injections, command-substitution payloads, or unpermitted host tools.
func ValidateSkillManifestSafety(m *agentSkills.SkillManifest) error {
	return agentSkills.ValidateSkillManifestSafety(m)
}

// WorkspacePersonaConfig defines workspace-level enabled review personas (E14).
type WorkspacePersonaConfig struct {
	WorkspaceID uuid.UUID       `json:"workspaceId"`
	Personas    map[string]bool `json:"personas"`
}

// WorkspacePersonaStore persists workspace-level review persona toggles inside workspace_parameters.
type WorkspacePersonaStore interface {
	GetWorkspaceParameters(ctx context.Context, wsID uuid.UUID) (reviewParams, orgParams []byte, err error)
	UpdateWorkspaceReviewParameters(ctx context.Context, wsID uuid.UUID, reviewParams []byte) error
}

// SkillsController provides REST access to agent skill metadata, instructions, security audit, and persona toggles.
type SkillsController struct {
	baseDir      string
	mu           sync.Mutex
	store        WorkspacePersonaStore
	personaCache *limiter.BoundedCache
}

// NewSkillsController constructs a new skills controller.
func NewSkillsController(baseDir ...string) *SkillsController {
	dir := "skills"
	if len(baseDir) > 0 && strings.TrimSpace(baseDir[0]) != "" {
		dir = baseDir[0]
	} else if envDir := os.Getenv("SCANDRIX_SKILLS_DIR"); envDir != "" {
		dir = envDir
	}
	return &SkillsController{
		baseDir:      dir,
		personaCache: limiter.NewBoundedCache(limiter.BoundedCacheConfig{MaxEntries: 2048}),
	}
}

// WithPersonaStore wires PostgreSQL-backed persistence for workspace persona configurations.
func (c *SkillsController) WithPersonaStore(store WorkspacePersonaStore) *SkillsController {
	if c != nil && !isNilInterface(store) {
		c.store = store
	}
	return c
}

// PersonaRoutes mounts authenticated RBAC-guarded persona toggle and skill-audit endpoints.
func (c *SkillsController) PersonaRoutes() chi.Router {
	r := chi.NewRouter()
	r.Get("/", c.handleGetPersonas)
	r.Put("/", c.handleUpdatePersonas)
	r.Post("/audit", c.handleAuditSkill)
	return r
}

// Routes mounts the /skills endpoints.
func (c *SkillsController) Routes() chi.Router {
	r := chi.NewRouter()

	r.Get("/{skillName}/meta", c.handleGetSkillMeta)
	r.Get("/{skillName}/instructions", c.handleGetSkillInstructions)
	r.Get("/", c.handleListSkills)

	return r
}

// SkillMetaResponse represents metadata for a review skill.
type SkillMetaResponse struct {
	Name         string                    `json:"name"`
	Description  string                    `json:"description"`
	Capabilities []string                  `json:"capabilities"`
	AllowedTools []string                  `json:"allowedTools"`
	RequiredMcps []agentSkills.RequiredMcp `json:"requiredMcps"`
}

// SkillInstructionsResponse represents compiled instructions for an agent skill.
type SkillInstructionsResponse struct {
	Instructions string `json:"instructions"`
}

func (c *SkillsController) resolveSkillManifest(skillName string) (*agentSkills.SkillManifest, error) {
	cleanName := filepath.Clean(skillName)
	if cleanName == "." || cleanName == "/" || strings.Contains(cleanName, "..") {
		return nil, fmt.Errorf("invalid skill name")
	}

	// skillName arrives in a request, and each candidate below is turned into a
	// path that is then opened. A name is only usable if it resolves inside the
	// directory it is looked up in, which is checked rather than inferred from a
	// substring test.
	for _, base := range []string{c.baseDir, ".agents/skills", "internal/agents/skills"} {
		dir, err := pathguard.Resolve(base, cleanName)
		if err != nil {
			continue
		}
		skillFile := filepath.Join(dir, "SKILL.md")
		if _, err := os.Stat(skillFile); err == nil { // #nosec G703 -- skillFile is built from a directory returned by pathguard.Resolve, so it cannot leave the search base
			return agentSkills.LoadSkillFromFile(skillFile)
		}
	}

	// Check bundled catalog
	for _, b := range agentSkills.BundledSkillsCatalog() {
		if strings.EqualFold(b.Name, cleanName) {
			return &agentSkills.SkillManifest{
				Name:         b.Name,
				Description:  b.Description,
				Instructions: b.Content,
				Capabilities: []string{"code-review", "business-rules"},
				AllowedTools: []string{"read_file", "git_diff", "ast_search"},
			}, nil
		}
	}

	return nil, fmt.Errorf("skill not found: %s", cleanName)
}

func (c *SkillsController) handleGetSkillMeta(w http.ResponseWriter, r *http.Request) {
	skillName := chi.URLParam(r, "skillName")
	if strings.TrimSpace(skillName) == "" {
		http.Error(w, `{"error":"skillName is required"}`, http.StatusBadRequest)
		return
	}

	manifest, err := c.resolveSkillManifest(skillName)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	if auditErr := ValidateSkillManifestSafety(manifest); auditErr != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnprocessableEntity)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": auditErr.Error()})
		return
	}

	tools := manifest.AllowedTools
	if tools == nil {
		tools = []string{}
	}
	caps := manifest.Capabilities
	if caps == nil {
		caps = []string{}
	}
	mcps := manifest.RequiredMcps
	if mcps == nil {
		mcps = []agentSkills.RequiredMcp{}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(SkillMetaResponse{
		Name:         manifest.Name,
		Description:  manifest.Description,
		Capabilities: caps,
		AllowedTools: tools,
		RequiredMcps: mcps,
	})
}

func (c *SkillsController) handleGetSkillInstructions(w http.ResponseWriter, r *http.Request) {
	skillName := chi.URLParam(r, "skillName")
	if strings.TrimSpace(skillName) == "" {
		http.Error(w, `{"error":"skillName is required"}`, http.StatusBadRequest)
		return
	}

	manifest, err := c.resolveSkillManifest(skillName)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	if auditErr := ValidateSkillManifestSafety(manifest); auditErr != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnprocessableEntity)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": auditErr.Error()})
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(SkillInstructionsResponse{
		Instructions: manifest.Instructions,
	})
}

func (c *SkillsController) handleListSkills(w http.ResponseWriter, r *http.Request) {
	type skillItem struct {
		Name        string `json:"name"`
		Description string `json:"description"`
	}

	var skillsList []skillItem
	seen := make(map[string]bool)

	// Scan disk
	if entries, err := os.ReadDir(c.baseDir); err == nil {
		for _, e := range entries {
			if e.IsDir() {
				skillPath := filepath.Join(c.baseDir, e.Name(), "SKILL.md")
				if m, err := agentSkills.LoadSkillFromFile(skillPath); err == nil && m != nil {
					skillsList = append(skillsList, skillItem{
						Name:        m.Name,
						Description: m.Description,
					})
					seen[m.Name] = true
				}
			}
		}
	}

	// Add bundled
	for _, b := range agentSkills.BundledSkillsCatalog() {
		if !seen[b.Name] {
			skillsList = append(skillsList, skillItem{
				Name:        b.Name,
				Description: b.Description,
			})
			seen[b.Name] = true
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(skillsList)
}

func defaultPersonasMap() map[string]bool {
	return map[string]bool{
		"security":     true,
		"correctness":  true,
		"performance":  true,
		"architecture": true,
	}
}

func clonePersonasMap(src map[string]bool) map[string]bool {
	out := make(map[string]bool, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}

func (c *SkillsController) handleGetPersonas(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || wsID == uuid.Nil {
		writeJSONError(w, r, http.StatusUnauthorized, "Organization context required", err)
		return
	}

	merged := defaultPersonasMap()
	if c.personaCache != nil {
		if cached, ok := c.personaCache.Get(r.Context(), wsID.String()); ok {
			if stored, valid := cached.(map[string]bool); valid {
				for k, v := range stored {
					merged[k] = v
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(WorkspacePersonaConfig{
					WorkspaceID: wsID,
					Personas:    merged,
				})
				return
			}
		}
	}

	if c.store != nil {
		revBytes, _, storeErr := c.store.GetWorkspaceParameters(r.Context(), wsID)
		if storeErr != nil {
			writeJSONError(w, r, http.StatusInternalServerError, "Failed loading workspace persona settings", storeErr)
			return
		}
		var doc map[string]json.RawMessage
		if len(revBytes) > 0 && json.Unmarshal(revBytes, &doc) == nil {
			if rawPersonas, exists := doc["personas"]; exists {
				var stored map[string]bool
				if json.Unmarshal(rawPersonas, &stored) == nil {
					for k, v := range stored {
						clean := strings.ToLower(strings.TrimSpace(k))
						if clean != "" {
							merged[clean] = v
						}
					}
				}
			}
		}
		if c.personaCache != nil {
			c.personaCache.Set(r.Context(), wsID.String(), clonePersonasMap(merged), 10*time.Minute)
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(WorkspacePersonaConfig{
		WorkspaceID: wsID,
		Personas:    merged,
	})
}

func (c *SkillsController) handleUpdatePersonas(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || wsID == uuid.Nil {
		writeJSONError(w, r, http.StatusUnauthorized, "Organization context required", err)
		return
	}
	if profile, ok := auth.AccountProfileFromContext(r.Context()); ok && profile != nil {
		if !rbac.NewPolicyEngine().Can(profile.Role, rbac.ActionManage, rbac.ResourceRules) {
			writeJSONError(w, r, http.StatusForbidden, "Admin or Owner role required to modify review personas", nil)
			return
		}
	}

	var req struct {
		Personas map[string]bool            `json:"personas"`
		Manifest *agentSkills.SkillManifest `json:"manifest,omitempty"`
	}
	if decErr := json.NewDecoder(http.MaxBytesReader(w, r.Body, 128*1024)).Decode(&req); decErr != nil {
		writeJSONError(w, r, http.StatusBadRequest, "Invalid persona configuration payload", decErr)
		return
	}
	if req.Manifest != nil {
		if auditErr := ValidateSkillManifestSafety(req.Manifest); auditErr != nil {
			writeJSONError(w, r, http.StatusUnprocessableEntity, auditErr.Error(), auditErr)
			return
		}
	}

	merged := defaultPersonasMap()
	for k, v := range req.Personas {
		clean := strings.ToLower(strings.TrimSpace(k))
		if clean != "" {
			merged[clean] = v
		}
	}

	if c.store != nil {
		c.mu.Lock()
		revBytes, _, loadErr := c.store.GetWorkspaceParameters(r.Context(), wsID)
		if loadErr != nil {
			c.mu.Unlock()
			writeJSONError(w, r, http.StatusInternalServerError, "Failed loading workspace parameters for persona update", loadErr)
			return
		}
		doc := make(map[string]any)
		if len(revBytes) > 0 {
			_ = json.Unmarshal(revBytes, &doc)
		}
		doc["personas"] = merged
		encoded, marErr := json.Marshal(doc)
		if marErr != nil {
			c.mu.Unlock()
			writeJSONError(w, r, http.StatusInternalServerError, "Failed encoding persona configuration", marErr)
			return
		}
		if saveErr := c.store.UpdateWorkspaceReviewParameters(r.Context(), wsID, encoded); saveErr != nil {
			c.mu.Unlock()
			writeJSONError(w, r, http.StatusInternalServerError, "Failed saving workspace persona configuration", saveErr)
			return
		}
		c.mu.Unlock()
	}

	if c.personaCache != nil {
		c.personaCache.Set(r.Context(), wsID.String(), clonePersonasMap(merged), 10*time.Minute)
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(WorkspacePersonaConfig{
		WorkspaceID: wsID,
		Personas:    merged,
	})
}

func (c *SkillsController) handleAuditSkill(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || wsID == uuid.Nil {
		writeJSONError(w, r, http.StatusUnauthorized, "Organization context required", err)
		return
	}
	if profile, ok := auth.AccountProfileFromContext(r.Context()); ok && profile != nil {
		if !rbac.NewPolicyEngine().Can(profile.Role, rbac.ActionManage, rbac.ResourceRules) {
			writeJSONError(w, r, http.StatusForbidden, "Admin or Owner role required to audit custom skills", nil)
			return
		}
	}
	var m agentSkills.SkillManifest
	if decErr := json.NewDecoder(http.MaxBytesReader(w, r.Body, 128*1024)).Decode(&m); decErr != nil {
		writeJSONError(w, r, http.StatusBadRequest, "Invalid skill manifest payload", decErr)
		return
	}
	if auditErr := ValidateSkillManifestSafety(&m); auditErr != nil {
		writeJSONError(w, r, http.StatusUnprocessableEntity, auditErr.Error(), auditErr)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"safe":  true,
		"skill": m.Name,
	})
}
