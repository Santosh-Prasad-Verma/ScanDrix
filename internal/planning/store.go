package planning

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/database"
)

// ErrVersionConflict indicates a refinement comment targeted a superseded plan version.
var ErrVersionConflict = errors.New("plan active version has changed; switch to latest version before refining")

// PostgresStore persists Coding Plans, immutable versions, version-locked messages,
// phase-selectable handoffs, and auto-planning rulesets under tenant FORCE RLS.
type PostgresStore struct {
	db *database.Client
}

// NewPostgresStore constructs a planning PostgresStore.
func NewPostgresStore(db *database.Client) *PostgresStore {
	if db == nil || db.Pool == nil {
		return nil
	}
	return &PostgresStore{db: db}
}

// CreatePlanWithVersion inserts a new coding_plans header and optional initial coding_plan_versions atomically.
func (s *PostgresStore) CreatePlanWithVersion(ctx context.Context, plan *CodingPlan, ver *CodingPlanVersion) (*CodingPlan, *CodingPlanVersion, error) {
	if plan.ID == uuid.Nil {
		plan.ID = uuid.New()
	}
	now := time.Now().UTC()
	if plan.CreatedAt.IsZero() {
		plan.CreatedAt = now
	}
	plan.UpdatedAt = now
	if plan.Attachments == nil {
		plan.Attachments = []AttachmentSpec{}
	}
	attJ, _ := json.Marshal(plan.Attachments)
	resJ, _ := json.Marshal(plan.RepoResolution)

	if ver != nil {
		if ver.ID == uuid.Nil {
			ver.ID = uuid.New()
		}
		ver.WorkspaceID = plan.WorkspaceID
		ver.PlanID = plan.ID
		if ver.VersionNum <= 0 {
			ver.VersionNum = 1
		}
		plan.ActiveVersionID = &ver.ID
	}

	err := s.db.ExecWithTenant(ctx, plan.WorkspaceID, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.coding_plans (
				id, workspace_id, repository_id, source_kind, indexed_issue_id,
				source_pull_number, title, input_prompt, attachments_json,
				repo_resolution_json, status, active_version_id, issue_comment_id,
				created_by_user_id, created_at, updated_at
			) VALUES (
				$1, $2, $3, $4, $5,
				$6, $7, $8, $9::jsonb,
				$10::jsonb, $11, $12, $13,
				$14, $15, $16
			)
		`, plan.ID, plan.WorkspaceID, plan.RepositoryID, plan.SourceKind, plan.IndexedIssueID,
			plan.SourcePullNumber, plan.Title, plan.InputPrompt, string(attJ),
			string(resJ), string(plan.Status), plan.ActiveVersionID, plan.IssueCommentID,
			plan.CreatedByUserID, plan.CreatedAt, plan.UpdatedAt); err != nil {
			return err
		}
		if ver != nil {
			return insertVersionTx(ctx, tx, ver)
		}
		return nil
	})
	return plan, ver, err
}

// AppendVersion atomically writes a new immutable version (v2, v3...) and updates active_version_id.
func (s *PostgresStore) AppendVersion(ctx context.Context, planID, wsID uuid.UUID, repoID *uuid.UUID, status PlanStatus, res *RepoResolutionResult, ver *CodingPlanVersion) (*CodingPlanVersion, error) {
	if ver.ID == uuid.Nil {
		ver.ID = uuid.New()
	}
	ver.WorkspaceID = wsID
	ver.PlanID = planID
	err := s.db.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		var maxVer int
		if err := tx.QueryRow(ctx, `
			SELECT COALESCE(MAX(version_num), 0) FROM public.coding_plan_versions
			WHERE workspace_id = $1 AND plan_id = $2
		`, wsID, planID).Scan(&maxVer); err != nil {
			return err
		}
		ver.VersionNum = maxVer + 1
		if err := insertVersionTx(ctx, tx, ver); err != nil {
			return err
		}
		var resJSON *string
		if res != nil {
			b, _ := json.Marshal(res)
			str := string(b)
			resJSON = &str
		}
		_, err := tx.Exec(ctx, `
			UPDATE public.coding_plans
			SET active_version_id = $3,
			    status = $4,
			    repository_id = COALESCE($5, repository_id),
			    repo_resolution_json = COALESCE($6::jsonb, repo_resolution_json),
			    updated_at = now()
			WHERE workspace_id = $1 AND id = $2
		`, wsID, planID, ver.ID, string(status), repoID, resJSON)
		return err
	})
	return ver, err
}

func insertVersionTx(ctx context.Context, tx pgx.Tx, ver *CodingPlanVersion) error {
	if ver.CreatedAt.IsZero() {
		ver.CreatedAt = time.Now().UTC()
	}
	resJ, _ := json.Marshal(ver.Research)
	dcJ, _ := json.Marshal(ver.DesignChoices)
	phJ, _ := json.Marshal(ver.Phases)
	tkJ, _ := json.Marshal(ver.Tasks)
	swJ, _ := json.Marshal(ver.SanitizerWarnings)
	csJ, _ := json.Marshal(ver.ContextSources)
	_, err := tx.Exec(ctx, `
		INSERT INTO public.coding_plan_versions (
			id, workspace_id, plan_id, version_num, base_commit_sha,
			summary_md, research_json, design_choices_json, phases_json,
			tasks_json, combined_agent_prompt, sanitizer_warnings_json,
			context_sources_json, trigger_reason, created_by_user_id, created_at
		) VALUES (
			$1, $2, $3, $4, $5,
			$6, $7::jsonb, $8::jsonb, $9::jsonb,
			$10::jsonb, $11, $12::jsonb,
			$13::jsonb, $14, $15, $16
		)
	`, ver.ID, ver.WorkspaceID, ver.PlanID, ver.VersionNum, ver.BaseCommitSHA,
		ver.SummaryMD, string(resJ), string(dcJ), string(phJ),
		string(tkJ), ver.CombinedAgentPrompt, string(swJ),
		string(csJ), ver.TriggerReason, ver.CreatedByUserID, ver.CreatedAt)
	return err
}

// ListPlans lists coding plans in a workspace.
func (s *PostgresStore) ListPlans(ctx context.Context, wsID uuid.UUID, limit int) ([]CodingPlan, error) {
	if s == nil || s.db == nil {
		return []CodingPlan{}, nil
	}
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	var out []CodingPlan
	err := s.db.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id, workspace_id, repository_id, source_kind, indexed_issue_id,
			       source_pull_number, title, input_prompt, attachments_json,
			       repo_resolution_json, status, active_version_id, issue_comment_id,
			       created_by_user_id, created_at, updated_at
			FROM public.coding_plans
			WHERE workspace_id = $1
			ORDER BY updated_at DESC
			LIMIT $2
		`, wsID, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			p, scanErr := scanPlanRow(rows)
			if scanErr != nil {
				return scanErr
			}
			out = append(out, p)
		}
		return rows.Err()
	})
	if out == nil {
		out = []CodingPlan{}
	}
	return out, err
}

// GetPlanBundle loads a plan, all its immutable versions, and all refinement messages.
func (s *PostgresStore) GetPlanBundle(ctx context.Context, wsID, planID uuid.UUID) (*CodingPlan, []CodingPlanVersion, []CodingPlanMessage, error) {
	var plan CodingPlan
	var found bool
	var versions []CodingPlanVersion
	var messages []CodingPlanMessage

	err := s.db.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `
			SELECT id, workspace_id, repository_id, source_kind, indexed_issue_id,
			       source_pull_number, title, input_prompt, attachments_json,
			       repo_resolution_json, status, active_version_id, issue_comment_id,
			       created_by_user_id, created_at, updated_at
			FROM public.coding_plans
			WHERE workspace_id = $1 AND id = $2
		`, wsID, planID)
		p, err := scanPlanRow(row)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		plan = p
		found = true

		vRows, err := tx.Query(ctx, `
			SELECT id, workspace_id, plan_id, version_num, base_commit_sha,
			       summary_md, research_json, design_choices_json, phases_json,
			       tasks_json, combined_agent_prompt, sanitizer_warnings_json,
			       context_sources_json, trigger_reason, created_by_user_id, created_at
			FROM public.coding_plan_versions
			WHERE workspace_id = $1 AND plan_id = $2
			ORDER BY version_num ASC
		`, wsID, planID)
		if err != nil {
			return err
		}
		defer vRows.Close()
		for vRows.Next() {
			var v CodingPlanVersion
			var rRaw, dcRaw, phRaw, tkRaw, swRaw, csRaw []byte
			if err := vRows.Scan(
				&v.ID, &v.WorkspaceID, &v.PlanID, &v.VersionNum, &v.BaseCommitSHA,
				&v.SummaryMD, &rRaw, &dcRaw, &phRaw,
				&tkRaw, &v.CombinedAgentPrompt, &swRaw,
				&csRaw, &v.TriggerReason, &v.CreatedByUserID, &v.CreatedAt,
			); err != nil {
				return err
			}
			_ = json.Unmarshal(rRaw, &v.Research)
			_ = json.Unmarshal(dcRaw, &v.DesignChoices)
			_ = json.Unmarshal(phRaw, &v.Phases)
			_ = json.Unmarshal(tkRaw, &v.Tasks)
			_ = json.Unmarshal(swRaw, &v.SanitizerWarnings)
			_ = json.Unmarshal(csRaw, &v.ContextSources)
			versions = append(versions, v)
		}
		if err := vRows.Err(); err != nil {
			return err
		}

		mRows, err := tx.Query(ctx, `
			SELECT id, workspace_id, plan_id, plan_version_id, role,
			       author_user_id, external_comment_id, body_md, applied_in_version_id, created_at
			FROM public.coding_plan_messages
			WHERE workspace_id = $1 AND plan_id = $2
			ORDER BY created_at ASC
		`, wsID, planID)
		if err != nil {
			return err
		}
		defer mRows.Close()
		for mRows.Next() {
			var m CodingPlanMessage
			if err := mRows.Scan(
				&m.ID, &m.WorkspaceID, &m.PlanID, &m.PlanVersionID, &m.Role,
				&m.AuthorUserID, &m.ExternalCommentID, &m.BodyMD, &m.AppliedInVersionID, &m.CreatedAt,
			); err != nil {
				return err
			}
			messages = append(messages, m)
		}
		return mRows.Err()
	})
	if err != nil || !found {
		return nil, nil, nil, err
	}
	if versions == nil {
		versions = []CodingPlanVersion{}
	}
	if messages == nil {
		messages = []CodingPlanMessage{}
	}
	return &plan, versions, messages, nil
}

// AddRefinementMessage enforces optimistic active-version locking (`expectedActiveVersionID`)
// so comments never attach to a superseded plan version.
func (s *PostgresStore) AddRefinementMessage(
	ctx context.Context,
	wsID, planID, expectedActiveVersionID uuid.UUID,
	msg CodingPlanMessage,
) (*CodingPlanMessage, error) {
	if msg.ID == uuid.Nil {
		msg.ID = uuid.New()
	}
	if msg.CreatedAt.IsZero() {
		msg.CreatedAt = time.Now().UTC()
	}
	msg.WorkspaceID = wsID
	msg.PlanID = planID
	msg.PlanVersionID = expectedActiveVersionID

	err := s.db.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		var activeID *uuid.UUID
		if err := tx.QueryRow(ctx, `
			SELECT active_version_id FROM public.coding_plans
			WHERE workspace_id = $1 AND id = $2
		`, wsID, planID).Scan(&activeID); err != nil {
			return err
		}
		if activeID == nil || *activeID != expectedActiveVersionID {
			return ErrVersionConflict
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO public.coding_plan_messages (
				id, workspace_id, plan_id, plan_version_id, role,
				author_user_id, external_comment_id, body_md, applied_in_version_id, created_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		`, msg.ID, wsID, planID, msg.PlanVersionID, msg.Role,
			msg.AuthorUserID, msg.ExternalCommentID, msg.BodyMD, msg.AppliedInVersionID, msg.CreatedAt)
		return err
	})
	return &msg, err
}

// MarkMessagesAppliedInVersion marks refinement messages as consumed in a newly synthesized version.
func (s *PostgresStore) MarkMessagesAppliedInVersion(ctx context.Context, wsID, planID, appliedVersionID uuid.UUID, msgIDs []uuid.UUID) error {
	if s == nil || s.db == nil || len(msgIDs) == 0 {
		return nil
	}
	idStrs := make([]string, len(msgIDs))
	for i, id := range msgIDs {
		idStrs[i] = id.String()
	}
	return s.db.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			UPDATE public.coding_plan_messages
			SET applied_in_version_id = $3
			WHERE workspace_id = $1 AND plan_id = $2 AND id = ANY($4::uuid[])
		`, wsID, planID, appliedVersionID, idStrs)
		return err
	})
}

// ActivateVersion switches the active plan version (for rollback or version inspection).
func (s *PostgresStore) ActivateVersion(ctx context.Context, wsID, planID, versionID uuid.UUID) error {
	return s.db.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE public.coding_plans p
			SET active_version_id = $3, updated_at = now()
			FROM public.coding_plan_versions v
			WHERE p.workspace_id = $1 AND p.id = $2
			  AND v.workspace_id = $1 AND v.plan_id = $2 AND v.id = $3
		`, wsID, planID, versionID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return pgx.ErrNoRows
		}
		return nil
	})
}

// RecordHandoff persists a phase-selectable agent handoff audit row.
func (s *PostgresStore) RecordHandoff(ctx context.Context, h CodingPlanHandoff) (*CodingPlanHandoff, error) {
	if h.ID == uuid.Nil {
		h.ID = uuid.New()
	}
	if h.CreatedAt.IsZero() {
		h.CreatedAt = time.Now().UTC()
	}
	if h.SelectedPhaseIDs == nil {
		h.SelectedPhaseIDs = []string{}
	}
	err := s.db.ExecWithTenant(ctx, h.WorkspaceID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO public.coding_plan_handoffs (
				id, workspace_id, plan_version_id, selected_phase_ids,
				handoff_kind, coding_agent_session_id, actor_user_id, created_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		`, h.ID, h.WorkspaceID, h.PlanVersionID, h.SelectedPhaseIDs,
			h.HandoffKind, h.CodingAgentSessionID, h.ActorUserID, h.CreatedAt)
		return err
	})
	return &h, err
}

// UpsertAutoPlanningRuleset stores auto-planning include/!exclude rules.
func (s *PostgresStore) UpsertAutoPlanningRuleset(ctx context.Context, r AutoPlanningRuleset) (*AutoPlanningRuleset, error) {
	if r.ID == uuid.Nil {
		r.ID = uuid.New()
	}
	r.UpdatedAt = time.Now().UTC()
	if r.IncludeLabels == nil {
		r.IncludeLabels = []string{}
	}
	if r.ExcludeLabels == nil {
		r.ExcludeLabels = []string{}
	}
	tfJ, _ := json.Marshal(r.TrackerFilter)
	err := s.db.ExecWithTenant(ctx, r.WorkspaceID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO public.auto_planning_rulesets (
				id, workspace_id, repository_id, provider, enabled,
				include_labels, exclude_labels, allow_bot_labels, tracker_filter_json,
				updated_by, updated_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9::jsonb, $10, $11)
			ON CONFLICT (id) DO UPDATE SET
				enabled = EXCLUDED.enabled,
				include_labels = EXCLUDED.include_labels,
				exclude_labels = EXCLUDED.exclude_labels,
				allow_bot_labels = EXCLUDED.allow_bot_labels,
				tracker_filter_json = EXCLUDED.tracker_filter_json,
				updated_by = EXCLUDED.updated_by,
				updated_at = EXCLUDED.updated_at
		`, r.ID, r.WorkspaceID, r.RepositoryID, r.Provider, r.Enabled,
			r.IncludeLabels, r.ExcludeLabels, r.AllowBotLabels, string(tfJ),
			r.UpdatedBy, r.UpdatedAt)
		return err
	})
	return &r, err
}

// ListAutoPlanningRulesets returns auto-planning rulesets for a workspace.
func (s *PostgresStore) ListAutoPlanningRulesets(ctx context.Context, wsID uuid.UUID) ([]AutoPlanningRuleset, error) {
	if s == nil || s.db == nil {
		return []AutoPlanningRuleset{}, nil
	}
	var out []AutoPlanningRuleset
	err := s.db.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id, workspace_id, repository_id, provider, enabled,
			       include_labels, exclude_labels, allow_bot_labels, tracker_filter_json,
			       updated_by, updated_at
			FROM public.auto_planning_rulesets
			WHERE workspace_id = $1
			ORDER BY updated_at DESC
		`, wsID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var r AutoPlanningRuleset
			var tfRaw []byte
			if err := rows.Scan(
				&r.ID, &r.WorkspaceID, &r.RepositoryID, &r.Provider, &r.Enabled,
				&r.IncludeLabels, &r.ExcludeLabels, &r.AllowBotLabels, &tfRaw,
				&r.UpdatedBy, &r.UpdatedAt,
			); err != nil {
				return err
			}
			_ = json.Unmarshal(tfRaw, &r.TrackerFilter)
			out = append(out, r)
		}
		return rows.Err()
	})
	if out == nil {
		out = []AutoPlanningRuleset{}
	}
	return out, err
}

type scannable interface {
	Scan(dest ...any) error
}

func scanPlanRow(row scannable) (CodingPlan, error) {
	var p CodingPlan
	var status string
	var attRaw, resRaw []byte
	if err := row.Scan(
		&p.ID, &p.WorkspaceID, &p.RepositoryID, &p.SourceKind, &p.IndexedIssueID,
		&p.SourcePullNumber, &p.Title, &p.InputPrompt, &attRaw,
		&resRaw, &status, &p.ActiveVersionID, &p.IssueCommentID,
		&p.CreatedByUserID, &p.CreatedAt, &p.UpdatedAt,
	); err != nil {
		return p, err
	}
	p.Status = PlanStatus(status)
	_ = json.Unmarshal(attRaw, &p.Attachments)
	_ = json.Unmarshal(resRaw, &p.RepoResolution)
	return p, nil
}
