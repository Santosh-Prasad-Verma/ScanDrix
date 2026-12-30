package controllers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/llm/byok"
	"github.com/scandrix/backend/internal/llm/validation"
	orgparamusecases "github.com/scandrix/backend/internal/organization/application/usecases/organizationparameters"
	"github.com/scandrix/backend/internal/security/kms"
	"github.com/scandrix/backend/pkg/models"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

// writableOrgParamKeys is the allow-list of configuration keys that
// handleCreateOrUpdate may write.
//
// The handler previously accepted any caller-supplied key, which meant a caller
// with workspace update authority could also write rows they had no legitimate
// route to: licensing state, the first-review timestamp, or the code-review
// preset. Restricting writes to the keys this endpoint actually owns keeps the
// blast radius of a single credential write confined to provider configuration.
//
// Keys that are deliberately absent are managed elsewhere or by the system:
// license_key / license_assigned_users / license_key issuance,
// spend_limit_config (owned by the spend-limit routes), first_review_at (set by the
// review pipeline), and global_rules_source_repositories (owned by repository rules).
var writableOrgParamKeys = map[string]bool{
	models.OrgParamKeyBYOKConfig:                 true,
	models.OrgParamKeyCockpitMetricsVisibility:   true,
	models.OrgParamKeyAutoLicenseAssignment:      true,
	models.OrgParamKeyAutoLicenseAllowedUsers:    true,
	models.OrgParamKeyModelOverrides:             true,
	models.OrgParamKeyTimezoneConfig:             true,
	models.OrgParamKeyAutoJoinConfig:             true,
	string(models.OrgParamReviewModeConfig):      true,
	string(models.OrgParamDrixyFineTuningConfig): true,
	string(models.OrgParamCategoryWorkitemTypes): true,
}

const maxOrgParamEnvelopeBytes = 128 * 1024

func writeOrgParamPayloadTooLarge(w http.ResponseWriter, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusRequestEntityTooLarge)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"statusCode": http.StatusRequestEntityTooLarge,
		"error":      msg,
	})
}

func decodeBoundedOrgJSON(w http.ResponseWriter, r *http.Request, maxBytes int64, dst any, invalidMsg string) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
	if err := json.NewDecoder(r.Body).Decode(dst); err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			writeOrgParamPayloadTooLarge(w, "parameters payload exceeds maximum allowed size")
			return false
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"statusCode": http.StatusBadRequest,
			"error":      invalidMsg,
		})
		return false
	}
	return true
}

func (c *OrganizationParametersController) handleCreateOrUpdate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Key         string `json:"key"`
		ConfigValue any    `json:"configValue"`
		Description string `json:"description"`
	}
	if !decodeBoundedOrgJSON(w, r, maxOrgParamEnvelopeBytes, &req, "invalid parameters payload") {
		return
	}

	key := strings.TrimSpace(req.Key)
	if key == "" {
		writeJSONError(w, r, http.StatusBadRequest, "key is required", nil)
		return
	}
	if !writableOrgParamKeys[key] {
		writeJSONError(w, r, http.StatusBadRequest, "key is not writable through this endpoint", nil)
		return
	}

	wsID, err := c.resolveWorkspaceID(r)
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "organization not found", nil)
		return
	}

	valBytes, err := json.Marshal(req.ConfigValue)
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "failed encoding configValue", nil)
		return
	}
	if len(valBytes) > models.MaxOrganizationParameterPayloadBytes {
		writeOrgParamPayloadTooLarge(w, "configValue exceeds maximum 64 KB size limit")
		return
	}
	if key == models.OrgParamKeyCockpitMetricsVisibility {
		if _, pErr := models.ParseOrganizationCockpitConfig(valBytes); pErr != nil {
			writeJSONError(w, r, http.StatusBadRequest, "invalid cockpit_metrics_visibility configValue", nil)
			return
		}
	}
	if key == models.OrgParamKeyTimezoneConfig {
		if tzErr := validateTimezoneConfig(valBytes); tzErr != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"statusCode": http.StatusBadRequest,
				"error":      tzErr.Error(),
			})
			return
		}
	}
	if key == models.OrgParamKeyAutoLicenseAssignment {
		sanitizedBytes, alErr := validateAndNormalizeAutoLicenseAssignment(valBytes)
		if alErr != nil {
			writeJSONError(w, r, http.StatusBadRequest, alErr.Error(), nil)
			return
		}
		valBytes = sanitizedBytes
	}

	// Referential integrity validation and secret encryption for BYOK
	if key == models.OrgParamKeyBYOKConfig {
		var cfg byok.BYOKConfig
		if err := json.Unmarshal(valBytes, &cfg); err != nil {
			writeJSONError(w, r, http.StatusBadRequest, "invalid BYOK config JSON", nil)
			return
		}

		refRes := validation.ValidateByokConfigRefs(&cfg)
		if !refRes.Valid {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"statusCode": http.StatusBadRequest,
				"error":      "Invalid BYOK configuration: unresolved model/routing references",
				"details":    refRes.Errors,
			})
			return
		}

		// Load existing credentials to retain unchanged masked secrets
		var existingCreds = make(map[string]byok.BYOKCredential)
		if c.repo != nil {
			if existingParam, _ := c.repo.GetOrganizationParameter(r.Context(), wsID, key); existingParam != nil {
				var existingCfg byok.BYOKConfig
				if json.Unmarshal(existingParam.ConfigValue, &existingCfg) == nil {
					for _, cr := range existingCfg.Credentials {
						existingCreds[cr.ID] = cr
					}
				}
			}
		}

		for i := range cfg.Credentials {
			cred := &cfg.Credentials[i]

			// Managed credentials never hold customer-supplied secrets.
			if cred.IsManaged {
				cred.APIKey = ""
				if cred.Settings != nil {
					for _, k := range byokSecretSettingKeys {
						delete(cred.Settings, k)
					}
				}
				continue
			}

			// Validate endpoint SSRF & cloud location hygiene on save (not only probe).
			newBaseURL := extractCredBaseURL(cred.Settings)
			if newBaseURL != "" {
				if ssrfErr := orgparamusecases.AssertSafeURL(newBaseURL); ssrfErr != nil {
					writeByokTestError(w, http.StatusBadRequest, fmt.Sprintf("Insecure baseURL for provider %s: %v", cred.Provider, ssrfErr))
					return
				}
			}
			if cred.Settings != nil {
				for sk := range cred.Settings {
					if !allowedBYOKSettingKeys[sk] {
						writeByokTestError(w, http.StatusBadRequest, fmt.Sprintf("Unsupported setting key %q for provider %s", sk, cred.Provider))
						return
					}
				}
				for _, rk := range []string{"awsRegion", "vertexLocation"} {
					if rv, ok := cred.Settings[rk].(string); ok && strings.TrimSpace(rv) != "" {
						cleanRegion := strings.TrimSpace(rv)
						if cleanRegion != "global" && !byokCloudRegionRegex.MatchString(cleanRegion) {
							writeByokTestError(w, http.StatusBadRequest, fmt.Sprintf("Invalid %s %q for provider %s", rk, cleanRegion, cred.Provider))
							return
						}
					}
				}
				if sa, ok := cred.Settings["serviceAccountJson"].(string); ok && strings.HasPrefix(strings.TrimSpace(sa), "{") {
					var parsedSA map[string]any
					if json.Unmarshal([]byte(sa), &parsedSA) != nil || parsedSA["type"] != "service_account" {
						writeByokTestError(w, http.StatusBadRequest, "Invalid GCP Vertex serviceAccountJson: expected JSON with type \"service_account\"")
						return
					}
				}
			}

			old, hadOld := existingCreds[cred.ID]
			oldBaseURL := extractCredBaseURL(old.Settings)
			sameEndpoint := !hadOld || normalizeBYOKEndpoint(oldBaseURL) == normalizeBYOKEndpoint(newBaseURL)

			resolveSecret := func(incoming string, oldCipher string) (string, int, string) {
				trimmedIn := strings.TrimSpace(incoming)
				// Support Kodus keep-on-blank (`""`) AND legacy masked placeholder on edits
				// ONLY when bound to the exact same endpoint (prevents secret exfiltration).
				if hadOld && strings.TrimSpace(oldCipher) != "" && (trimmedIn == "" || isMasked(trimmedIn)) {
					if !sameEndpoint {
						return "", http.StatusBadRequest, "Endpoint baseURL changed; re-enter API credentials to bind them to the new endpoint"
					}
					if !kms.IsTenantKMSEnvelope(oldCipher) && c.kmsRouter != nil {
						if plainOld, decErr := decryptBYOKStoredValueForWorkspace(r.Context(), c.kmsRouter, wsID, oldCipher); decErr == nil && plainOld != "" {
							if upgraded, encErr := byok.EncryptKeyForWorkspace(r.Context(), c.kmsRouter, wsID, plainOld); encErr == nil {
								return upgraded, 0, ""
							}
						}
					}
					return oldCipher, 0, ""
				}
				if trimmedIn == "" {
					return "", 0, ""
				}
				if !hadOld && trimmedIn == "••••" {
					return "", http.StatusBadRequest, "Cannot persist masked placeholder without an existing credential"
				}
				enc, encErr := byok.EncryptKeyForWorkspace(r.Context(), c.kmsRouter, wsID, incoming)
				if encErr != nil {
					slog.Error("byok.encrypt_secret_failed", "workspace_id", wsID, "credential_id", cred.ID, "error", encErr)
					return "", http.StatusServiceUnavailable, "encryption service unavailable: cannot persist credentials"
				}
				return enc, 0, ""
			}

			if cred.APIKey != "" || hadOld {
				resolvedKey, errCode, errMsg := resolveSecret(cred.APIKey, old.APIKey)
				if errCode != 0 {
					writeByokTestError(w, errCode, errMsg)
					return
				}
				cred.APIKey = resolvedKey
			}

			if cred.Settings != nil {
				for _, k := range byokSecretSettingKeys {
					v, exists := cred.Settings[k]
					if !exists {
						if hadOld && old.Settings != nil {
							if oldStr, ok := old.Settings[k].(string); ok && oldStr != "" {
								if !sameEndpoint {
									writeByokTestError(w, http.StatusBadRequest, "Endpoint baseURL changed; re-enter API credentials to bind them to the new endpoint")
									return
								}
								cred.Settings[k] = oldStr
							}
						}
						continue
					}
					if strV, ok := v.(string); ok {
						oldStr := ""
						if hadOld && old.Settings != nil {
							if osV, ok := old.Settings[k].(string); ok {
								oldStr = osV
							}
						}
						resolvedVal, errCode, errMsg := resolveSecret(strV, oldStr)
						if errCode != 0 {
							writeByokTestError(w, errCode, errMsg)
							return
						}
						cred.Settings[k] = resolvedVal
					}
				}
			}
		}

		valBytes, _ = json.Marshal(cfg)
	}

	if c.repo != nil {
		if err := c.repo.SetOrganizationParameter(r.Context(), wsID, key, valBytes, req.Description); err != nil {
			writeJSONError(w, r, http.StatusInternalServerError, "Failed to save organization parameter", err)
			return
		}
		if c.cache != nil && wsID != uuid.Nil {
			_ = c.cache.Delete(r.Context(), "scandrix:v1:ws:"+wsID.String()+":llm_config_status", "scandrix:v1:ws:"+wsID.String()+":llm_config_status:v2")
			_ = c.cache.Delete(r.Context(), "scandrix:v1:ws:"+wsID.String()+":org_param:"+key)
		}
		if key == models.OrgParamKeyBYOKConfig {
			c.syncWorkspaceTrialBYOK(r.Context(), wsID)
		}
		if key == "data_sovereignty_config" {
			var sovCfg struct {
				ZeroDiffRetention bool `json:"zeroDiffRetention"`
			}
			if json.Unmarshal(valBytes, &sovCfg) == nil {
				if zdrUpdater, ok := c.repo.(interface {
					SetWorkspaceZeroRetention(ctx context.Context, wsID uuid.UUID, enabled bool) error
				}); ok {
					if zErr := zdrUpdater.SetWorkspaceZeroRetention(r.Context(), wsID, sovCfg.ZeroDiffRetention); zErr != nil {
						writeJSONError(w, r, http.StatusInternalServerError, "Failed updating workspace zero retention flag", zErr)
						return
					}
				}
			}
		}

		if auditLogger, ok := c.repo.(interface {
			InsertAuditLog(ctx context.Context, wsID uuid.UUID, actorID, actorEmail, ipAddress, action, targetType, targetID string, metadata []byte) error
		}); ok {
			var actorID, actorEmail string
			if profile, ok := auth.AccountProfileFromContext(r.Context()); ok && profile != nil {
				actorID = profile.ID.String()
				actorEmail = profile.Email
			}
			if actorEmail == "" {
				actorEmail, _ = auth.CallerEmail(r.Context())
			}
			_ = auditLogger.InsertAuditLog(r.Context(), wsID, actorID, actorEmail, r.RemoteAddr, "organization_parameter.updated", "organization_parameter", key, []byte(fmt.Sprintf(`{"key":%q}`, key)))
		}
	}

	var respConfigValue any = req.ConfigValue
	if key == models.OrgParamKeyBYOKConfig {
		var respCfg byok.BYOKConfig
		if json.Unmarshal(valBytes, &respCfg) == nil {
			stripAndMaskBYOKConfigForWorkspace(r.Context(), c.kmsRouter, wsID, &respCfg)
			respConfigValue = respCfg
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"statusCode": http.StatusOK,
		"data": map[string]any{
			"key":         req.Key,
			"configValue": respConfigValue,
			"success":     true,
		},
	})
}

func (c *OrganizationParametersController) handleDeleteBYOK(w http.ResponseWriter, r *http.Request) {
	modelID := strings.TrimSpace(r.URL.Query().Get("modelId"))
	if modelID == "" {
		var req struct {
			ModelID string `json:"modelId"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		modelID = strings.TrimSpace(req.ModelID)
	}

	wsID, err := c.resolveWorkspaceID(r)
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "organization not found", nil)
		return
	}

	if c.repo == nil {
		// This reported {"success":true} without deleting anything, so an
		// operator could believe a BYOK API credential was revoked while it
		// remained live in the database (AUDIT_REMEDIATION.md F-10).
		writeJSONError(w, r, http.StatusServiceUnavailable, "cannot delete: no data source", nil)
		return
	}

	param, err := c.repo.GetOrganizationParameter(r.Context(), wsID, models.OrgParamKeyBYOKConfig)
	if err != nil || param == nil {
		writeJSONError(w, r, http.StatusBadRequest, "BYOK configuration not found", nil)
		return
	}

	var cfg byok.BYOKConfig
	migrated, err := byok.MigrateLegacyToV2(param.ConfigValue)
	if err != nil || migrated == nil {
		writeJSONError(w, r, http.StatusInternalServerError, "corrupted BYOK configuration", nil)
		return
	}
	cfg = *migrated

	if modelID != "" {
		found := false
		for _, m := range cfg.Models {
			if m.ID == modelID {
				found = true
				break
			}
		}
		if !found {
			writeJSONError(w, r, http.StatusBadRequest, fmt.Sprintf("model %s not found in BYOK config", modelID), nil)
			return
		}

		remainingCount := 0
		for _, m := range cfg.Models {
			if m.ID != modelID {
				remainingCount++
			}
		}

		// Multi-model referential integrity guard
		if remainingCount > 0 {
			refs := validation.FindModelReferences(&cfg, modelID)
			if len(refs) > 0 {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"statusCode": http.StatusBadRequest,
					"error":      fmt.Sprintf("Cannot delete model %s because it is referenced in routing: %v", modelID, refs),
				})
				return
			}

			var updatedModels []byok.BYOKModelConfig
			for _, m := range cfg.Models {
				if m.ID != modelID {
					updatedModels = append(updatedModels, m)
				}
			}
			cfg.Models = updatedModels
			valBytes, _ := json.Marshal(cfg)
			if err := c.repo.SetOrganizationParameter(r.Context(), wsID, models.OrgParamKeyBYOKConfig, valBytes, param.Description); err != nil {
				slog.Error("byok.delete_model_persist_failed", "workspace_id", wsID, "model_id", modelID, "error", err)
				writeJSONError(w, r, http.StatusInternalServerError, "Failed to update BYOK configuration", err)
				return
			}
			c.syncWorkspaceTrialBYOK(r.Context(), wsID)
			if c.cache != nil && wsID != uuid.Nil {
				_ = c.cache.Delete(r.Context(), "scandrix:v1:ws:"+wsID.String()+":llm_config_status", "scandrix:v1:ws:"+wsID.String()+":llm_config_status:v2")
			}

			if auditLogger, ok := c.repo.(interface {
				InsertAuditLog(ctx context.Context, wsID uuid.UUID, actorID, actorEmail, ipAddress, action, targetType, targetID string, metadata []byte) error
			}); ok {
				var actorID, actorEmail string
				if profile, ok := auth.AccountProfileFromContext(r.Context()); ok && profile != nil {
					actorID = profile.ID.String()
					actorEmail = profile.Email
				}
				if actorEmail == "" {
					actorEmail, _ = auth.CallerEmail(r.Context())
				}
				_ = auditLogger.InsertAuditLog(r.Context(), wsID, actorID, actorEmail, r.RemoteAddr, "byok_model.deleted", "byok_model", modelID, []byte(fmt.Sprintf(`{"modelId":%q}`, modelID)))
			}

			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"statusCode": http.StatusOK,
				"data":       map[string]any{"success": true},
			})
			return
		}
	}

	// Last model or full teardown: delete entire BYOK config
	if err := c.repo.DeleteOrganizationParameter(r.Context(), wsID, models.OrgParamKeyBYOKConfig); err != nil {
		slog.Error("byok.delete_config_failed", "workspace_id", wsID, "error", err)
		writeJSONError(w, r, http.StatusInternalServerError, "Failed to delete BYOK configuration", err)
		return
	}
	c.syncWorkspaceTrialBYOK(r.Context(), wsID)
	if c.cache != nil && wsID != uuid.Nil {
		_ = c.cache.Delete(r.Context(), "scandrix:v1:ws:"+wsID.String()+":llm_config_status", "scandrix:v1:ws:"+wsID.String()+":llm_config_status:v2")
	}
	if auditLogger, ok := c.repo.(interface {
		InsertAuditLog(ctx context.Context, wsID uuid.UUID, actorID, actorEmail, ipAddress, action, targetType, targetID string, metadata []byte) error
	}); ok {
		var actorID, actorEmail string
		if profile, ok := auth.AccountProfileFromContext(r.Context()); ok && profile != nil {
			actorID = profile.ID.String()
			actorEmail = profile.Email
		}
		if actorEmail == "" {
			actorEmail, _ = auth.CallerEmail(r.Context())
		}
		_ = auditLogger.InsertAuditLog(r.Context(), wsID, actorID, actorEmail, r.RemoteAddr, "byok_config.deleted", "organization_parameter", models.OrgParamKeyBYOKConfig, []byte(`{"key":"byok_config"}`))
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"statusCode": http.StatusOK,
		"data": map[string]any{
			"success": true,
		},
	})
}

type autoLicenseConnectionLists struct {
	IgnoredUsers []string `json:"ignoredUsers,omitempty"`
	AllowedUsers []string `json:"allowedUsers,omitempty"`
	SeededBotIDs []string `json:"seededBotIds,omitempty"`
}

type autoLicenseAssignmentPayload struct {
	Enabled                bool                                  `json:"enabled"`
	IgnoredUsers           []string                              `json:"ignoredUsers"`
	AllowedUsers           []string                              `json:"allowedUsers,omitempty"`
	AutoRevokeRemovedUsers bool                                  `json:"autoRevokeRemovedUsers,omitempty"`
	RevokeGraceDays        int                                   `json:"revokeGraceDays,omitempty"`
	PendingRevocations     map[string]string                     `json:"pendingRevocations,omitempty"`
	SeededBotIDs           []string                              `json:"seededBotIds,omitempty"`
	ManuallyAssignedIDs    []string                              `json:"manuallyAssignedIds,omitempty"`
	Connections            map[string]autoLicenseConnectionLists `json:"connections,omitempty"`
}

func validateIDList(field string, items []string) ([]string, error) {
	if len(items) > 500 {
		return nil, fmt.Errorf("%s exceeds maximum 500 entries", field)
	}
	if items == nil {
		return nil, nil
	}
	cleaned := make([]string, 0, len(items))
	seen := make(map[string]bool, len(items))
	for _, raw := range items {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if len(id) > 128 {
			return nil, fmt.Errorf("%s entry exceeds 128 characters", field)
		}
		if !seen[id] {
			seen[id] = true
			cleaned = append(cleaned, id)
		}
	}
	return cleaned, nil
}

// validateAndNormalizeAutoLicenseAssignment validates auto-license configuration bounds
// and normalizes persisted fields so malformed values are rejected fail-closed.
func validateAndNormalizeAutoLicenseAssignment(raw []byte) ([]byte, error) {
	trimmed := strings.TrimSpace(string(raw))
	if !strings.HasPrefix(trimmed, "{") {
		return nil, errors.New("invalid auto_license_assignment configValue: expected JSON object")
	}
	var cfg autoLicenseAssignmentPayload
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, errors.New("invalid auto_license_assignment configValue")
	}
	if cfg.RevokeGraceDays < 0 || cfg.RevokeGraceDays > 365 {
		return nil, errors.New("revokeGraceDays must be between 0 and 365")
	}
	var err error
	if cfg.IgnoredUsers, err = validateIDList("ignoredUsers", cfg.IgnoredUsers); err != nil {
		return nil, err
	}
	if cfg.IgnoredUsers == nil {
		cfg.IgnoredUsers = []string{}
	}
	if cfg.AllowedUsers, err = validateIDList("allowedUsers", cfg.AllowedUsers); err != nil {
		return nil, err
	}
	if cfg.SeededBotIDs, err = validateIDList("seededBotIds", cfg.SeededBotIDs); err != nil {
		return nil, err
	}
	if cfg.ManuallyAssignedIDs, err = validateIDList("manuallyAssignedIds", cfg.ManuallyAssignedIDs); err != nil {
		return nil, err
	}
	if len(cfg.PendingRevocations) > 500 {
		return nil, errors.New("pendingRevocations exceeds maximum 500 entries")
	}
	for k, v := range cfg.PendingRevocations {
		if strings.TrimSpace(k) == "" || len(k) > 128 {
			return nil, errors.New("invalid key in pendingRevocations map")
		}
		if _, pErr := time.Parse(time.RFC3339Nano, strings.TrimSpace(v)); pErr != nil {
			return nil, errors.New("pendingRevocations values must be RFC3339 timestamps")
		}
	}
	if len(cfg.Connections) > 50 {
		return nil, errors.New("connections exceeds maximum 50 entries")
	}
	for connID, cl := range cfg.Connections {
		if strings.TrimSpace(connID) == "" || len(connID) > 128 {
			return nil, errors.New("invalid connection id in connections map")
		}
		if cl.IgnoredUsers, err = validateIDList("connections.ignoredUsers", cl.IgnoredUsers); err != nil {
			return nil, err
		}
		if cl.AllowedUsers, err = validateIDList("connections.allowedUsers", cl.AllowedUsers); err != nil {
			return nil, err
		}
		if cl.SeededBotIDs, err = validateIDList("connections.seededBotIds", cl.SeededBotIDs); err != nil {
			return nil, err
		}
		cfg.Connections[connID] = cl
	}
	return json.Marshal(cfg)
}
