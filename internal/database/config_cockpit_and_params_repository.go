package database

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/cache"
	"github.com/scandrix/backend/pkg/models"
	"time"
)

// GetOrganizationCockpitConfigTx loads normalized cockpit preferences from organization_configs inside an existing tx.
func GetOrganizationCockpitConfigTx(ctx context.Context, tx pgx.Tx, wsID uuid.UUID) (*models.OrganizationCockpitConfig, uuid.UUID, time.Time, time.Time, error) {
	const query = `
		SELECT id, show_metrics, overall_dora_metrics, deployment_frequency, lead_time_for_changes,
		       change_failure_rate, time_to_restore, pr_velocity, pr_size_metrics, drixy_impact_metrics,
		       bot_patterns, excluded_authors, target_cycle_time_hours, created_at, updated_at
		FROM organization_configs
		WHERE workspace_id = $1
		LIMIT 1;
	`
	var id uuid.UUID
	var cfg models.OrganizationCockpitConfig
	var createdAt, updatedAt time.Time
	err := tx.QueryRow(ctx, query, wsID).Scan(
		&id, &cfg.ShowMetrics, &cfg.OverallDORAMetrics, &cfg.DeploymentFrequency, &cfg.LeadTimeForChanges,
		&cfg.ChangeFailureRate, &cfg.TimeToRestore, &cfg.PRVelocity, &cfg.PRSizeMetrics, &cfg.DrixyImpactMetrics,
		&cfg.BotPatterns, &cfg.ExcludedAuthors, &cfg.TargetCycleTimeHours, &createdAt, &updatedAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, uuid.Nil, time.Time{}, time.Time{}, nil
		}
		return nil, uuid.Nil, time.Time{}, time.Time{}, fmt.Errorf("failed fetching normalized organization config: %w", err)
	}
	if cfg.BotPatterns == nil {
		cfg.BotPatterns = []string{}
	}
	if cfg.ExcludedAuthors == nil {
		cfg.ExcludedAuthors = []string{}
	}
	return &cfg, id, createdAt, updatedAt, nil
}

// UpsertOrganizationCockpitConfigTx writes normalized cockpit preferences into organization_configs inside an existing tx.
func UpsertOrganizationCockpitConfigTx(ctx context.Context, tx pgx.Tx, wsID uuid.UUID, cfg models.OrganizationCockpitConfig, createdAt, updatedAt time.Time) error {
	if cfg.BotPatterns == nil {
		cfg.BotPatterns = []string{}
	}
	if cfg.ExcludedAuthors == nil {
		cfg.ExcludedAuthors = []string{}
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO organization_configs (
			workspace_id, show_metrics, overall_dora_metrics, deployment_frequency,
			lead_time_for_changes, change_failure_rate, time_to_restore, pr_velocity,
			pr_size_metrics, drixy_impact_metrics, bot_patterns, excluded_authors,
			target_cycle_time_hours, created_at, updated_at
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)
		ON CONFLICT (workspace_id) DO UPDATE SET
			show_metrics = EXCLUDED.show_metrics,
			overall_dora_metrics = EXCLUDED.overall_dora_metrics,
			deployment_frequency = EXCLUDED.deployment_frequency,
			lead_time_for_changes = EXCLUDED.lead_time_for_changes,
			change_failure_rate = EXCLUDED.change_failure_rate,
			time_to_restore = EXCLUDED.time_to_restore,
			pr_velocity = EXCLUDED.pr_velocity,
			pr_size_metrics = EXCLUDED.pr_size_metrics,
			drixy_impact_metrics = EXCLUDED.drixy_impact_metrics,
			bot_patterns = EXCLUDED.bot_patterns,
			excluded_authors = EXCLUDED.excluded_authors,
			target_cycle_time_hours = EXCLUDED.target_cycle_time_hours,
			updated_at = EXCLUDED.updated_at;
	`, wsID, cfg.ShowMetrics, cfg.OverallDORAMetrics, cfg.DeploymentFrequency,
		cfg.LeadTimeForChanges, cfg.ChangeFailureRate, cfg.TimeToRestore, cfg.PRVelocity,
		cfg.PRSizeMetrics, cfg.DrixyImpactMetrics, cfg.BotPatterns, cfg.ExcludedAuthors,
		cfg.TargetCycleTimeHours, createdAt, updatedAt,
	)
	return err
}

type cachedOrganizationCockpitConfig struct {
	Found  bool                              `json:"found"`
	Config *models.OrganizationCockpitConfig `json:"config,omitempty"`
}

// GetOrganizationCockpitConfig loads normalized cockpit preferences from organization_configs.
func (r *Repository) GetOrganizationCockpitConfig(ctx context.Context, wsID uuid.UUID) (*models.OrganizationCockpitConfig, error) {
	if r == nil || r.client == nil {
		return nil, nil
	}

	cKey := ""
	if r.cache != nil && wsID != uuid.Nil {
		cKey = wsCacheKey(wsID, "org_cockpit_cfg")
		if cached, ok := cache.GetJSON[cachedOrganizationCockpitConfig](ctx, r.cache, cKey); ok {
			if !cached.Found {
				return nil, nil
			}
			return cached.Config, nil
		}
	}

	var out *models.OrganizationCockpitConfig
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		cfg, _, _, _, gErr := GetOrganizationCockpitConfigTx(ctx, tx, wsID)
		if gErr != nil {
			return gErr
		}
		out = cfg
		return nil
	})
	if err != nil {
		return nil, err
	}
	if cKey != "" {
		cache.SetJSON(ctx, r.cache, cKey, cachedOrganizationCockpitConfig{
			Found:  out != nil,
			Config: out,
		}, 60*time.Second)
	}
	return out, nil
}

// UpsertOrganizationCockpitConfig persists normalized cockpit preferences to organization_configs.
func (r *Repository) UpsertOrganizationCockpitConfig(ctx context.Context, wsID uuid.UUID, cfg models.OrganizationCockpitConfig) error {
	if r == nil || r.client == nil {
		return fmt.Errorf("database unavailable")
	}
	now := time.Now().UTC()
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		return UpsertOrganizationCockpitConfigTx(ctx, tx, wsID, cfg, now, now)
	})
	if err == nil {
		r.InvalidateWorkspaceCache(ctx, wsID, "checklist", "org_param:"+models.OrgParamKeyCockpitMetricsVisibility, "org_cockpit_cfg", "org_cockpit_cfg:missing", "cockpit_visibility")
	}
	return err
}

// GetOrganizationParameter loads a single organization parameter by key for a workspace.
func (r *Repository) GetOrganizationParameter(ctx context.Context, wsID uuid.UUID, key string) (*models.OrganizationParameter, error) {
	if r == nil || r.client == nil {
		return nil, nil
	}

	canCache := r.cache != nil && wsID != uuid.Nil && key != models.OrgParamKeyBYOKConfig
	cKey := wsCacheKey(wsID, "org_param:"+key)
	if canCache && cKey != "" {
		if cached, ok := cache.GetJSON[models.OrganizationParameter](ctx, r.cache, cKey); ok {
			if cached.ConfigKey == "" {
				return nil, nil
			}
			return &cached, nil
		}
	}

	if key == models.OrgParamKeyCockpitMetricsVisibility {
		if normalized, err := r.GetOrganizationCockpitConfig(ctx, wsID); err != nil {
			return nil, err
		} else if normalized != nil {
			raw, mErr := json.Marshal(normalized)
			if mErr != nil {
				return nil, fmt.Errorf("failed marshaling normalized cockpit config: %w", mErr)
			}
			out := &models.OrganizationParameter{
				WorkspaceID: wsID,
				ConfigKey:   key,
				ConfigValue: raw,
				Description: "Cockpit metrics visibility",
				IsActive:    true,
			}
			if canCache && cKey != "" {
				cache.SetJSON(ctx, r.cache, cKey, out, 60*time.Second)
			}
			return out, nil
		}
	}

	query := `
		SELECT id, workspace_id, config_key, config_value, description, is_active, created_at, updated_at
		FROM organization_parameters
		WHERE workspace_id = $1 AND config_key = $2 AND is_active = true;
	`
	var param models.OrganizationParameter
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, query, wsID, key)
		return row.Scan(
			&param.ID, &param.WorkspaceID, &param.ConfigKey,
			&param.ConfigValue, &param.Description, &param.IsActive,
			&param.CreatedAt, &param.UpdatedAt,
		)
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			if canCache && cKey != "" {
				cache.SetJSON(ctx, r.cache, cKey, models.OrganizationParameter{}, 30*time.Second)
			}
			return nil, nil
		}
		return nil, fmt.Errorf("failed fetching organization parameter %s: %w", key, err)
	}
	if canCache && cKey != "" {
		cache.SetJSON(ctx, r.cache, cKey, param, 60*time.Second)
	}
	return &param, nil
}

// SetOrganizationParameter creates or updates an organization parameter for a workspace.
func (r *Repository) SetOrganizationParameter(ctx context.Context, wsID uuid.UUID, key string, val []byte, desc string) error {
	if r == nil || r.client == nil {
		return fmt.Errorf("database unavailable")
	}

	if len(val) == 0 {
		val = []byte("{}")
	}
	if len(val) > models.MaxOrganizationParameterPayloadBytes {
		return fmt.Errorf("organization parameter %s payload exceeds %d bytes", key, models.MaxOrganizationParameterPayloadBytes)
	}

	var cockpitCfg *models.OrganizationCockpitConfig
	if key == models.OrgParamKeyCockpitMetricsVisibility {
		base := models.DefaultOrganizationCockpitConfig()
		if existing, err := r.GetOrganizationCockpitConfig(ctx, wsID); err != nil {
			return err
		} else if existing != nil {
			base = *existing
		} else if legacyParam, _ := r.getRawOrganizationParameter(ctx, wsID, key); legacyParam != nil && len(legacyParam.ConfigValue) > 0 {
			if parsed, pErr := models.ParseOrganizationCockpitConfig(legacyParam.ConfigValue); pErr == nil {
				base = parsed
			}
		}
		merged, err := models.MergeOrganizationCockpitConfig(base, val)
		if err != nil {
			return err
		}
		cockpitCfg = &merged
		if normalizedBytes, mErr := json.Marshal(merged); mErr == nil {
			val = normalizedBytes
		}
	}

	query := `
		INSERT INTO organization_parameters (id, workspace_id, config_key, config_value, description, is_active, created_at, updated_at)
		VALUES ($1, $2, $3, $4::jsonb, $5, true, now(), now())
		ON CONFLICT (workspace_id, config_key) DO UPDATE
		SET config_value = EXCLUDED.config_value,
		    description = CASE WHEN EXCLUDED.description <> '' THEN EXCLUDED.description ELSE organization_parameters.description END,
		    is_active = true,
		    updated_at = now();
	`
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, query, uuid.New(), wsID, key, string(val), desc); err != nil {
			return err
		}
		if cockpitCfg != nil {
			now := time.Now().UTC()
			if err := UpsertOrganizationCockpitConfigTx(ctx, tx, wsID, *cockpitCfg, now, now); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil {
		r.InvalidateWorkspaceCache(ctx, wsID, "checklist", "org_param:"+key, "licensed_users", "llm_config_status", "llm_config_status:v2", "org_cockpit_cfg", "org_cockpit_cfg:missing", "cockpit_visibility")
	}
	return err
}

func (r *Repository) getRawOrganizationParameter(ctx context.Context, wsID uuid.UUID, key string) (*models.OrganizationParameter, error) {
	query := `
		SELECT id, workspace_id, config_key, config_value, description, is_active, created_at, updated_at
		FROM organization_parameters
		WHERE workspace_id = $1 AND config_key = $2 AND is_active = true;
	`
	var param models.OrganizationParameter
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, query, wsID, key).Scan(
			&param.ID, &param.WorkspaceID, &param.ConfigKey,
			&param.ConfigValue, &param.Description, &param.IsActive,
			&param.CreatedAt, &param.UpdatedAt,
		)
	})
	if err != nil {
		return nil, err
	}
	return &param, nil
}

// DeleteOrganizationParameter soft or hard deletes an organization parameter for a workspace.
func (r *Repository) DeleteOrganizationParameter(ctx context.Context, wsID uuid.UUID, key string) error {
	if r == nil || r.client == nil {
		return fmt.Errorf("database unavailable")
	}

	query := `DELETE FROM organization_parameters WHERE workspace_id = $1 AND config_key = $2;`
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, query, wsID, key); err != nil {
			return err
		}
		if key == models.OrgParamKeyCockpitMetricsVisibility {
			if _, err := tx.Exec(ctx, `DELETE FROM organization_configs WHERE workspace_id = $1;`, wsID); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil {
		r.InvalidateWorkspaceCache(ctx, wsID, "checklist", "org_param:"+key, "licensed_users", "llm_config_status", "llm_config_status:v2", "org_cockpit_cfg", "org_cockpit_cfg:missing", "cockpit_visibility")
	}
	return err
}

// ListOrganizationParameters retrieves all active organization parameters for a workspace.
func (r *Repository) ListOrganizationParameters(ctx context.Context, wsID uuid.UUID) ([]models.OrganizationParameter, error) {
	if r == nil || r.client == nil {
		return []models.OrganizationParameter{}, nil
	}

	query := `
		SELECT id, workspace_id, config_key, config_value, description, is_active, created_at, updated_at
		FROM organization_parameters
		WHERE workspace_id = $1 AND is_active = true
		ORDER BY config_key ASC;
	`
	var params []models.OrganizationParameter
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, query, wsID)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			var p models.OrganizationParameter
			if err := rows.Scan(
				&p.ID, &p.WorkspaceID, &p.ConfigKey,
				&p.ConfigValue, &p.Description, &p.IsActive,
				&p.CreatedAt, &p.UpdatedAt,
			); err != nil {
				return err
			}
			params = append(params, p)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("failed listing organization parameters: %w", err)
	}
	return params, nil
}

// ChecklistSummary summarizes workspace setup progress using a single cached database read.
type ChecklistSummary struct {
	WorkspaceCreated     bool     `json:"workspaceCreated"`
	VcsConnected         bool     `json:"vcsConnected"`
	VcsProviders         []string `json:"vcsProviders"`
	TrackedRepoCount     int      `json:"trackedRepoCount"`
	RepositoriesSelected bool     `json:"repositoriesSelected"`
	ReviewModeConfigured bool     `json:"reviewModeConfigured"`
	FirstReviewTriggered bool     `json:"firstReviewTriggered"`
	TeamInvited          bool     `json:"teamInvited"`
	CliInstalled         bool     `json:"cliInstalled"`
	IsDismissed          bool     `json:"isDismissed"`
}

// GetChecklistSummary loads all onboarding progress indicators for the workspace with Redis caching.
func (r *Repository) GetChecklistSummary(ctx context.Context, wsID uuid.UUID) (*ChecklistSummary, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("database unavailable")
	}
	cKey := wsCacheKey(wsID, "checklist")
	if cached, ok := cache.GetJSON[ChecklistSummary](ctx, r.cache, cKey); ok {
		return &cached, nil
	}

	out := &ChecklistSummary{
		WorkspaceCreated: true,
		VcsProviders:     []string{},
	}

	var teamMembersCount int
	var referralInvitesCount int
	var hasCLIKeys bool
	var hasReviewMode bool
	var firstReviewTriggered bool
	var isDismissed bool
	var providers []string

	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT
				COALESCE((SELECT ARRAY_AGG(provider) FROM integration_connections WHERE workspace_id = $1 AND is_connected = true), ARRAY[]::text[]),
				COALESCE((SELECT COUNT(*) FROM tracked_repositories WHERE workspace_id = $1 AND is_active = true), 0)::int,
				COALESCE((SELECT COUNT(*) FROM team_members tm JOIN teams t ON t.id = tm.team_id WHERE t.workspace_id = $1), 0)::int,
				COALESCE((SELECT COUNT(*) FROM user_referrals WHERE workspace_id = $1), 0)::int,
				(
					EXISTS(SELECT 1 FROM team_cli_key WHERE workspace_id = $1 AND active = true) OR
					EXISTS(SELECT 1 FROM cli_devices WHERE workspace_id = $1) OR
					EXISTS(SELECT 1 FROM cli_auth_sessions WHERE workspace_id = $1 AND status IN ('completed', 'authorized', 'active'))
				),
				(
					EXISTS(SELECT 1 FROM parameters WHERE workspace_id = $1 AND config_key IN ('code_review_config', 'review_mode') AND active = true) OR
					EXISTS(SELECT 1 FROM organization_parameters WHERE workspace_id = $1 AND config_key IN ('code_review_config', 'platform_configs', 'review_mode') AND is_active = true) OR
					EXISTS(SELECT 1 FROM workspace_parameters WHERE workspace_id = $1) OR
					EXISTS(
						SELECT 1 FROM tracked_repositories
						WHERE workspace_id = $1
						  AND is_tracked = true
						  AND (
							(review_settings IS NOT NULL AND review_settings::text NOT IN ('{}', 'null', '')) OR
							(code_review_config IS NOT NULL AND code_review_config::text NOT IN ('{}', 'null', ''))
						  )
					) OR
					EXISTS(SELECT 1 FROM drixy_rules WHERE organization_id = $1)
				),
				(
					EXISTS(SELECT 1 FROM pull_request_reviews WHERE workspace_id = $1) OR
					EXISTS(SELECT 1 FROM code_findings WHERE workspace_id = $1) OR
					EXISTS(SELECT 1 FROM parameters WHERE workspace_id = $1 AND config_key = 'platform_configs' AND active = true AND COALESCE((config_value->>'finishOnboard')::boolean, false)) OR
					EXISTS(SELECT 1 FROM organization_parameters WHERE workspace_id = $1 AND config_key = 'platform_configs' AND is_active = true AND COALESCE((config_value->>'finishOnboard')::boolean, false))
				),
				COALESCE((SELECT (config_value->>'dismissed')::boolean FROM organization_parameters WHERE workspace_id = $1 AND config_key = 'checklist_dismissed' AND is_active = true LIMIT 1), false)
		`, wsID).Scan(
			&providers,
			&out.TrackedRepoCount,
			&teamMembersCount,
			&referralInvitesCount,
			&hasCLIKeys,
			&hasReviewMode,
			&firstReviewTriggered,
			&isDismissed,
		)
	})
	if err != nil {
		return nil, fmt.Errorf("failed loading checklist summary: %w", err)
	}

	out.IsDismissed = isDismissed

	for _, p := range providers {
		if trimmed := string(p); trimmed != "" {
			out.VcsProviders = append(out.VcsProviders, trimmed)
		}
	}
	out.VcsConnected = len(out.VcsProviders) > 0 || out.TrackedRepoCount > 0
	out.RepositoriesSelected = out.TrackedRepoCount > 0
	out.TeamInvited = teamMembersCount >= 1 || referralInvitesCount >= 1
	out.CliInstalled = hasCLIKeys
	out.ReviewModeConfigured = hasReviewMode
	out.FirstReviewTriggered = firstReviewTriggered

	cache.SetJSON(ctx, r.cache, cKey, out, 20*time.Second)
	return out, nil
}

// GetGlobalParameter loads a system-wide parameter JSON payload by key.
func (r *Repository) GetGlobalParameter(ctx context.Context, key string) ([]byte, error) {
	if r == nil || r.client == nil {
		return nil, nil
	}

	query := `SELECT config_value FROM global_parameters WHERE config_key = $1;`
	var raw []byte
	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, query, key)
		return row.Scan(&raw)
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed fetching global parameter %s: %w", key, err)
	}
	return raw, nil
}

// SetGlobalParameter creates or updates a system-wide parameter.
func (r *Repository) SetGlobalParameter(ctx context.Context, key string, val []byte, desc string) error {
	if r == nil || r.client == nil {
		return fmt.Errorf("database unavailable")
	}

	if len(val) == 0 {
		val = []byte("{}")
	}

	query := `
		INSERT INTO global_parameters (id, config_key, config_value, description, created_at, updated_at)
		VALUES ($1, $2, $3::jsonb, $4, now(), now())
		ON CONFLICT (config_key) DO UPDATE
		SET config_value = EXCLUDED.config_value,
		    description = CASE WHEN EXCLUDED.description <> '' THEN EXCLUDED.description ELSE global_parameters.description END,
		    updated_at = now();
	`
	return r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, query, uuid.New(), key, string(val), desc)
		return err
	})
}
