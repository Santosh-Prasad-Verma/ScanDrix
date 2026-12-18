package database

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// ReviewConfigSnapshotSummary models a persisted review run configuration snapshot row.
type ReviewConfigSnapshotSummary struct {
	ID               uuid.UUID `json:"id"`
	ConfigHash       string    `json:"configHash"`
	SubdirRulesCount int       `json:"subdirRulesCount"`
	SourceBranch     string    `json:"sourceBranch"`
	ProtectedBranch  string    `json:"protectedBranch"`
	CreatedAt        time.Time `json:"createdAt"`
}

// CodingEnvironmentPort models a port probe stored in coding_environments.ports JSONB.
type CodingEnvironmentPort struct {
	Name     string `json:"name"`
	Host     string `json:"host"`
	Port     int    `json:"port"`
	HTTPPath string `json:"http_path,omitempty"`
}

// CodingEnvironmentRow models a workspace coding environment row queried by platform controllers.
type CodingEnvironmentRow struct {
	ID                  uuid.UUID               `json:"id"`
	WorkspaceID         uuid.UUID               `json:"workspaceId"`
	RepositoryID        *uuid.UUID              `json:"repositoryId,omitempty"`
	Name                string                  `json:"name"`
	Provider            string                  `json:"provider"`
	BaseBranch          string                  `json:"baseBranch"`
	SetupCommands       []string                `json:"setupCommands,omitempty"`
	StartupCommands     []string                `json:"startupCommands,omitempty"`
	SnapshotID          string                  `json:"snapshotId,omitempty"`
	SnapshotHash        string                  `json:"snapshotHash,omitempty"`
	SnapshotStatus      string                  `json:"snapshotStatus"`
	Ports               []CodingEnvironmentPort `json:"ports,omitempty"`
	ReadinessTimeoutSec int                     `json:"readinessTimeoutSec"`
}

// FormalTriggerSignalRow mirrors formal_verification_runs.trigger_signals JSONB items.
type FormalTriggerSignalRow struct {
	Category string `json:"category"`
	Pattern  string `json:"pattern"`
	FilePath string `json:"filePath"`
	Line     int    `json:"line"`
}

// FormalVerificationRow mirrors public.formal_verification_runs rows.
type FormalVerificationRow struct {
	ID             uuid.UUID                `json:"id"`
	WorkspaceID    uuid.UUID                `json:"workspaceId"`
	ReviewID       *uuid.UUID               `json:"reviewId,omitempty"`
	RepoNamespace  string                   `json:"repoNamespace"`
	PullNumber     int                      `json:"pullNumber"`
	HeadSHA        string                   `json:"headSha"`
	FilePath       string                   `json:"filePath"`
	VerifierEngine string                   `json:"verifierEngine"`
	TriggerSignals []FormalTriggerSignalRow `json:"triggerSignals,omitempty"`
	SpecSnippet    string                   `json:"specSnippet,omitempty"`
	Status         string                   `json:"status"`
	Reason         string                   `json:"reason,omitempty"`
	TimeoutMS      int                      `json:"timeoutMs"`
	DurationMS     int                      `json:"durationMs"`
	CreatedAt      time.Time                `json:"createdAt"`
}

// ResolveTrackedRepositoryIDByIdentifier resolves a UUID or external_id/namespace_path within wsID.
func (r *Repository) ResolveTrackedRepositoryIDByIdentifier(ctx context.Context, wsID uuid.UUID, identifier string) (uuid.UUID, bool) {
	trimmed := strings.TrimSpace(identifier)
	if id, err := uuid.Parse(trimmed); err == nil && id != uuid.Nil {
		return id, true
	}
	if trimmed == "" || r == nil || r.client == nil {
		return uuid.Nil, false
	}
	var resolved uuid.UUID
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT id FROM tracked_repositories
			WHERE workspace_id = $1 AND (external_id = $2 OR namespace_path = $2)
			LIMIT 1
		`, wsID, trimmed).Scan(&resolved)
	})
	if err != nil || resolved == uuid.Nil {
		return uuid.Nil, false
	}
	return resolved, true
}

// GetVerifyEnvironmentStatus returns coding environment count and whether VERIFY_TARGET_URL is configured for wsID.
func (r *Repository) GetVerifyEnvironmentStatus(ctx context.Context, wsID uuid.UUID) (envCount int, hasTargetURL bool, err error) {
	if r == nil || r.client == nil {
		return 0, false, nil
	}
	err = r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT COUNT(*)::int,
			       COALESCE(BOOL_OR(NULLIF(env_vars_plain_json->>'VERIFY_TARGET_URL', '') IS NOT NULL), false)
			FROM public.coding_environments
			WHERE workspace_id = $1
		`, wsID).Scan(&envCount, &hasTargetURL)
	})
	return envCount, hasTargetURL, err
}

// UpsertVerifyTargetEnvironment creates or updates an e2b verify environment holding VERIFY_TARGET_URL.
func (r *Repository) UpsertVerifyTargetEnvironment(ctx context.Context, wsID uuid.UUID, repoID *uuid.UUID, name, targetURL string, userID uuid.UUID) (uuid.UUID, error) {
	if r == nil || r.client == nil {
		return uuid.Nil, errors.New("database unavailable")
	}
	envJSON, _ := json.Marshal(map[string]string{"VERIFY_TARGET_URL": targetURL})
	var envID uuid.UUID
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			INSERT INTO public.coding_environments (
				workspace_id, repository_id, name, provider, env_vars_plain_json, updated_by
			) VALUES ($1, $2, $3, 'e2b', $4, $5)
			ON CONFLICT (workspace_id, COALESCE(repository_id, '00000000-0000-0000-0000-000000000000'::uuid), name)
			DO UPDATE SET env_vars_plain_json = public.coding_environments.env_vars_plain_json || EXCLUDED.env_vars_plain_json,
			              updated_by = EXCLUDED.updated_by,
			              updated_at = now()
			RETURNING id
		`, wsID, repoID, name, envJSON, userID).Scan(&envID)
	})
	return envID, err
}

// SaveWorkspaceConfigLock upserts the workspace-level config lock policy under tenant RLS.
func (c *Client) SaveWorkspaceConfigLock(ctx context.Context, wsID, actorID uuid.UUID, cfgJSON, keysJSON []byte, enforceProtected bool, protectedBranch string) error {
	if c == nil {
		return errors.New("database unavailable")
	}
	return c.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO public.workspace_config_policies (
				workspace_id, scope, repository_id, sparse_patch, locked_keys, enforce_protected_branch, protected_branch, updated_by, updated_at
			) VALUES ($1, 'WORKSPACE_LOCK', NULL, $2::jsonb, $3::jsonb, $4, $5, $6, now())
			ON CONFLICT (workspace_id, scope, COALESCE(repository_id, '00000000-0000-0000-0000-000000000000'::uuid))
			DO UPDATE SET
				sparse_patch = EXCLUDED.sparse_patch,
				locked_keys = EXCLUDED.locked_keys,
				enforce_protected_branch = EXCLUDED.enforce_protected_branch,
				protected_branch = EXCLUDED.protected_branch,
				updated_by = EXCLUDED.updated_by,
				updated_at = now()
		`, wsID, string(cfgJSON), string(keysJSON), enforceProtected, protectedBranch, actorID)
		return err
	})
}

// ListReviewConfigSnapshots fetches the newest review configuration snapshots for wsID.
func (c *Client) ListReviewConfigSnapshots(ctx context.Context, wsID uuid.UUID, limit int) ([]ReviewConfigSnapshotSummary, error) {
	if c == nil {
		return nil, errors.New("database unavailable")
	}
	var items []ReviewConfigSnapshotSummary
	err := c.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id, config_hash, subdir_rules_count, source_branch, protected_branch, created_at
			FROM public.review_run_config_snapshots
			WHERE workspace_id = $1
			ORDER BY created_at DESC
			LIMIT $2
		`, wsID, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var it ReviewConfigSnapshotSummary
			if scanErr := rows.Scan(&it.ID, &it.ConfigHash, &it.SubdirRulesCount, &it.SourceBranch, &it.ProtectedBranch, &it.CreatedAt); scanErr != nil {
				return scanErr
			}
			items = append(items, it)
		}
		return rows.Err()
	})
	return items, err
}

// ResolveWorkspaceStripeCustomerID returns the most recent Stripe customer ID for wsID if any.
func (c *Client) ResolveWorkspaceStripeCustomerID(ctx context.Context, wsID uuid.UUID) (string, error) {
	if c == nil {
		return "", nil
	}
	var customerID string
	err := c.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT stripe_customer_id
			FROM public.billing_subscriptions
			WHERE workspace_id = $1 AND stripe_customer_id <> ''
			ORDER BY updated_at DESC
			LIMIT 1
		`, wsID).Scan(&customerID)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return strings.TrimSpace(customerID), err
}

// TryRecordStripeWebhookEvent inserts a Stripe webhook delivery ID under system-worker RLS; returns inserted=false if already recorded.
func (c *Client) TryRecordStripeWebhookEvent(ctx context.Context, eventID, eventType string, wsID uuid.UUID) (inserted bool, err error) {
	if c == nil {
		return true, nil
	}
	nullableWS := ""
	if wsID != uuid.Nil {
		nullableWS = wsID.String()
	}
	var outID string
	err = c.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			INSERT INTO public.stripe_webhook_events (event_id, event_type, workspace_id)
			VALUES ($1, $2, NULLIF($3, '')::uuid)
			ON CONFLICT (event_id) DO NOTHING
			RETURNING event_id
		`, eventID, eventType, nullableWS).Scan(&outID)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// DeleteStripeWebhookEvent removes a Stripe webhook delivery record (used for compensating rollback on downstream failure).
func (c *Client) DeleteStripeWebhookEvent(ctx context.Context, eventID string) error {
	if c == nil {
		return nil
	}
	return c.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `DELETE FROM public.stripe_webhook_events WHERE event_id = $1`, eventID)
		return err
	})
}

// GetWorkspaceCreditBalanceSnapshot queries workspace_credit_balances for wsID.
func (c *Client) GetWorkspaceCreditBalanceSnapshot(ctx context.Context, wsID uuid.UUID) (available, reserved, monthlyAllowance int64, alert75, alert90 string, err error) {
	if c == nil {
		return 0, 0, 0, "", "", errors.New("database unavailable")
	}
	err = c.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT available_credits, reserved_credits, monthly_allowance, alert_75_sent_period, alert_90_sent_period
			FROM public.workspace_credit_balances
			WHERE workspace_id = $1
		`, wsID).Scan(&available, &reserved, &monthlyAllowance, &alert75, &alert90)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, 0, 0, "", "", nil
	}
	return available, reserved, monthlyAllowance, alert75, alert90, err
}

// TryRecordStripeWebhookAndRun atomically deduplicates a Stripe event and executes onInserted within the same system transaction.
func (c *Client) TryRecordStripeWebhookAndRun(ctx context.Context, eventID, eventType string, wsID uuid.UUID, onInserted func(tx pgx.Tx) error) (deduped bool, err error) {
	if c == nil {
		return false, nil
	}
	nullableWS := ""
	if wsID != uuid.Nil {
		nullableWS = wsID.String()
	}
	err = c.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		var insertedID string
		insErr := tx.QueryRow(ctx, `
			INSERT INTO public.stripe_webhook_events (event_id, event_type, workspace_id)
			VALUES ($1, $2, NULLIF($3, '')::uuid)
			ON CONFLICT (event_id) DO NOTHING
			RETURNING event_id
		`, eventID, eventType, nullableWS).Scan(&insertedID)
		if errors.Is(insErr, pgx.ErrNoRows) {
			deduped = true
			return nil
		}
		if insErr != nil {
			return insErr
		}
		if onInserted != nil {
			return onInserted(tx)
		}
		return nil
	})
	return deduped, err
}

// ListWorkspaceCodingEnvironments lists coding environments scoped to wsID.
func (c *Client) ListWorkspaceCodingEnvironments(ctx context.Context, wsID uuid.UUID) ([]CodingEnvironmentRow, error) {
	if c == nil {
		return nil, errors.New("database unavailable")
	}
	var envs []CodingEnvironmentRow
	err := c.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id, workspace_id, repository_id, name, provider, base_branch, setup_commands, startup_commands,
			       COALESCE(snapshot_id, ''), COALESCE(snapshot_hash, ''), snapshot_status, ports, readiness_timeout_sec
			FROM public.coding_environments
			WHERE workspace_id = $1
			ORDER BY updated_at DESC
		`, wsID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var e CodingEnvironmentRow
			var setupRaw, startupRaw, portsRaw []byte
			if scanErr := rows.Scan(&e.ID, &e.WorkspaceID, &e.RepositoryID, &e.Name, &e.Provider, &e.BaseBranch, &setupRaw, &startupRaw, &e.SnapshotID, &e.SnapshotHash, &e.SnapshotStatus, &portsRaw, &e.ReadinessTimeoutSec); scanErr != nil {
				return scanErr
			}
			_ = json.Unmarshal(setupRaw, &e.SetupCommands)
			_ = json.Unmarshal(startupRaw, &e.StartupCommands)
			_ = json.Unmarshal(portsRaw, &e.Ports)
			envs = append(envs, e)
		}
		return rows.Err()
	})
	return envs, err
}

// ListFormalVerificationRows lists formal verification runs for wsID, repoNS, prNum.
func (c *Client) ListFormalVerificationRows(ctx context.Context, wsID uuid.UUID, repoNS string, prNum int) ([]FormalVerificationRow, error) {
	if c == nil {
		return nil, errors.New("database unavailable")
	}
	var out []FormalVerificationRow
	err := c.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		rows, qErr := tx.Query(ctx, `
			SELECT id, workspace_id, review_id, repo_namespace, pull_number, head_sha,
			       file_path, verifier_engine, trigger_signals, spec_snippet,
			       status, reason, timeout_ms, duration_ms, created_at
			FROM public.formal_verification_runs
			WHERE workspace_id = $1 AND repo_namespace = $2 AND pull_number = $3
			ORDER BY created_at DESC LIMIT 50
		`, wsID, repoNS, prNum)
		if qErr != nil {
			return qErr
		}
		defer rows.Close()
		for rows.Next() {
			var run FormalVerificationRow
			var sigRaw []byte
			if scanErr := rows.Scan(
				&run.ID, &run.WorkspaceID, &run.ReviewID, &run.RepoNamespace, &run.PullNumber, &run.HeadSHA,
				&run.FilePath, &run.VerifierEngine, &sigRaw, &run.SpecSnippet,
				&run.Status, &run.Reason, &run.TimeoutMS, &run.DurationMS, &run.CreatedAt,
			); scanErr != nil {
				return scanErr
			}
			_ = json.Unmarshal(sigRaw, &run.TriggerSignals)
			out = append(out, run)
		}
		return rows.Err()
	})
	return out, err
}
