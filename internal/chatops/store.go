package chatops

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/database"
)

const (
	// DefaultInteractiveDailyCapUSD limits interactive slash/mention LLM usage per workspace/day.
	DefaultInteractiveDailyCapUSD = 25.0
	// DefaultAutomationDailyCapUSD limits automated bot digests/triggers per workspace/day.
	DefaultAutomationDailyCapUSD = 15.0
)

// PostgresStore manages ChatOps conversation references, public channel gates, split spend audits,
// and SHA-256 verified reusable SKILL.md artifacts under strict FORCE ROW LEVEL SECURITY.
type PostgresStore struct {
	db *database.Client
}

// NewPostgresStore binds ChatOps persistence to the database client.
func NewPostgresStore(db *database.Client) *PostgresStore {
	if db == nil || db.Pool == nil {
		return nil
	}
	return &PostgresStore{db: db}
}

// SaveConversationRef persists reply thread coordinates (including MS Teams ConversationReference).
func (s *PostgresStore) SaveConversationRef(ctx context.Context, env ChatEnvelope, linkedUserID *uuid.UUID) error {
	if s == nil || s.db == nil || env.WorkspaceID == uuid.Nil || strings.TrimSpace(env.ChannelID) == "" {
		return nil
	}
	refJSON := string(env.ConversationRef)
	if strings.TrimSpace(refJSON) == "" {
		refJSON = `{}`
	}
	return s.db.ExecWithTenant(ctx, env.WorkspaceID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO public.chat_conversation_refs (
				workspace_id, provider, team_or_guild_id, channel_id, thread_id,
				service_url, conversation_ref_json, external_user_id, linked_user_id, is_guest_external, updated_at
			) VALUES ($1,$2,$3,$4,$5,$6,$7::jsonb,$8,$9,$10,now())
			ON CONFLICT (workspace_id, provider, channel_id, thread_id) DO UPDATE SET
				service_url = COALESCE(NULLIF(EXCLUDED.service_url, ''), chat_conversation_refs.service_url),
				conversation_ref_json = EXCLUDED.conversation_ref_json,
				linked_user_id = COALESCE(EXCLUDED.linked_user_id, chat_conversation_refs.linked_user_id),
				is_guest_external = EXCLUDED.is_guest_external,
				updated_at = now()
		`, env.WorkspaceID, string(env.Provider), env.TeamOrGuildID, env.ChannelID, env.ThreadID,
			env.ServiceURL, refJSON, env.ExternalUserID, linkedUserID, env.IsExternalGuest)
		return err
	})
}

// IsChannelApproved checks whether an external/public channel has explicit maintainer opt-in.
func (s *PostgresStore) IsChannelApproved(ctx context.Context, wsID uuid.UUID, provider Provider, teamOrGuildID, channelID string) (bool, error) {
	if s == nil || s.db == nil {
		return false, nil
	}
	var allowed bool
	err := s.db.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT allow_public_channel
			FROM public.chat_channel_approvals
			WHERE workspace_id = $1 AND provider = $2 AND team_or_guild_id = $3 AND channel_id = $4
		`, wsID, string(provider), teamOrGuildID, channelID).Scan(&allowed)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return allowed, err
}

// UpsertChannelApproval grants or revokes public/shared channel bot access cleanly.
func (s *PostgresStore) UpsertChannelApproval(ctx context.Context, a ChannelApproval) (*ChannelApproval, error) {
	if a.ID == uuid.Nil {
		a.ID = uuid.New()
	}
	var out ChannelApproval
	err := s.db.ExecWithTenant(ctx, a.WorkspaceID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			INSERT INTO public.chat_channel_approvals (
				id, workspace_id, provider, team_or_guild_id, channel_id, allow_public_channel, approved_by_user_id, updated_at
			) VALUES ($1,$2,$3,$4,$5,$6,$7,now())
			ON CONFLICT (workspace_id, provider, team_or_guild_id, channel_id) DO UPDATE SET
				allow_public_channel = EXCLUDED.allow_public_channel,
				approved_by_user_id = EXCLUDED.approved_by_user_id,
				updated_at = now()
			RETURNING id, workspace_id, provider, team_or_guild_id, channel_id, allow_public_channel, approved_by_user_id, updated_at
		`, a.ID, a.WorkspaceID, string(a.Provider), a.TeamOrGuildID, a.ChannelID, a.AllowPublicChannel, a.ApprovedByUserID).
			Scan(&out.ID, &out.WorkspaceID, &out.Provider, &out.TeamOrGuildID, &out.ChannelID, &out.AllowPublicChannel, &out.ApprovedByUserID, &out.UpdatedAt)
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// ListChannelApprovals returns channel approval rules for a workspace.
func (s *PostgresStore) ListChannelApprovals(ctx context.Context, wsID uuid.UUID) ([]ChannelApproval, error) {
	var out []ChannelApproval
	err := s.db.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id, workspace_id, provider, team_or_guild_id, channel_id, allow_public_channel, approved_by_user_id, updated_at
			FROM public.chat_channel_approvals
			WHERE workspace_id = $1
			ORDER BY updated_at DESC
		`, wsID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var a ChannelApproval
			if err := rows.Scan(&a.ID, &a.WorkspaceID, &a.Provider, &a.TeamOrGuildID, &a.ChannelID, &a.AllowPublicChannel, &a.ApprovedByUserID, &a.UpdatedAt); err != nil {
				return err
			}
			out = append(out, a)
		}
		return rows.Err()
	})
	return out, err
}

// UpsertWorkspaceBinding maps a Slack team, Teams tenant, or Discord guild ID to a ScanDrix workspace.
func (s *PostgresStore) UpsertWorkspaceBinding(ctx context.Context, b WorkspaceBinding) (*WorkspaceBinding, error) {
	if b.ID == uuid.Nil {
		b.ID = uuid.New()
	}
	b.TeamOrGuildID = strings.TrimSpace(b.TeamOrGuildID)
	if b.TeamOrGuildID == "" {
		return nil, fmt.Errorf("team_or_guild_id is required")
	}
	var out WorkspaceBinding
	err := s.db.ExecWithTenant(ctx, b.WorkspaceID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			INSERT INTO public.chat_workspace_bindings (
				id, workspace_id, provider, team_or_guild_id, display_name, linked_by_user_id
			) VALUES ($1,$2,$3,$4,$5,$6)
			ON CONFLICT (provider, team_or_guild_id) DO UPDATE SET
				workspace_id = EXCLUDED.workspace_id,
				display_name = EXCLUDED.display_name,
				linked_by_user_id = EXCLUDED.linked_by_user_id,
				updated_at = now()
			RETURNING id, workspace_id, provider, team_or_guild_id, display_name, linked_by_user_id, created_at, updated_at
		`, b.ID, b.WorkspaceID, string(b.Provider), b.TeamOrGuildID, strings.TrimSpace(b.DisplayName), b.LinkedByUserID).
			Scan(&out.ID, &out.WorkspaceID, &out.Provider, &out.TeamOrGuildID, &out.DisplayName, &out.LinkedByUserID, &out.CreatedAt, &out.UpdatedAt)
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// ListWorkspaceBindings returns ChatOps provider bindings for a workspace.
func (s *PostgresStore) ListWorkspaceBindings(ctx context.Context, wsID uuid.UUID) ([]WorkspaceBinding, error) {
	var out []WorkspaceBinding
	err := s.db.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id, workspace_id, provider, team_or_guild_id, display_name, linked_by_user_id, created_at, updated_at
			FROM public.chat_workspace_bindings
			WHERE workspace_id = $1
			ORDER BY updated_at DESC
		`, wsID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var b WorkspaceBinding
			if err := rows.Scan(&b.ID, &b.WorkspaceID, &b.Provider, &b.TeamOrGuildID, &b.DisplayName, &b.LinkedByUserID, &b.CreatedAt, &b.UpdatedAt); err != nil {
				return err
			}
			out = append(out, b)
		}
		return rows.Err()
	})
	return out, err
}

// DeleteWorkspaceBinding unlinks a Slack/Teams/Discord tenant or guild binding inside wsID.
func (s *PostgresStore) DeleteWorkspaceBinding(ctx context.Context, wsID, bindingID uuid.UUID) error {
	return s.db.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `DELETE FROM public.chat_workspace_bindings WHERE workspace_id = $1 AND id = $2`, wsID, bindingID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return pgx.ErrNoRows
		}
		return nil
	})
}

// ResolveWorkspaceBinding resolves a Slack team, Teams tenant, or Discord guild ID via ExecAsSystem.
func (s *PostgresStore) ResolveWorkspaceBinding(ctx context.Context, provider Provider, teamOrGuildID string) (uuid.UUID, error) {
	if s == nil || s.db == nil || strings.TrimSpace(teamOrGuildID) == "" {
		return uuid.Nil, fmt.Errorf("provider team_or_guild_id required")
	}
	var wsID uuid.UUID
	err := s.db.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT workspace_id FROM public.chat_workspace_bindings
			WHERE provider = $1 AND team_or_guild_id = $2
			LIMIT 1
		`, string(provider), strings.TrimSpace(teamOrGuildID)).Scan(&wsID)
	})
	return wsID, err
}

// DeleteSkill removes a workspace SKILL.md artifact cleanly.
func (s *PostgresStore) DeleteSkill(ctx context.Context, wsID uuid.UUID, slug string) error {
	return s.db.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `DELETE FROM public.chat_skill_artifacts WHERE workspace_id = $1 AND slug = $2`, wsID, strings.ToLower(strings.TrimSpace(slug)))
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return pgx.ErrNoRows
		}
		return nil
	})
}

// DailySpendForScope computes today's accumulated chat command spend separated cleanly between
// `interactive` requests and `automation` triggers.
func (s *PostgresStore) DailySpendForScope(ctx context.Context, wsID uuid.UUID, scopeKind string) (float64, error) {
	var total float64
	err := s.db.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT COALESCE(SUM(cost_usd), 0)::float8
			FROM public.chat_command_audit
			WHERE workspace_id = $1 AND scope_kind = $2 AND created_at >= date_trunc('day', now())
		`, wsID, scopeKind).Scan(&total)
	})
	return total, err
}

// RecordCommandAudit logs every permitted or denied ChatOps invocation cleanly.
func (s *PostgresStore) RecordCommandAudit(ctx context.Context, audit CommandAudit) error {
	if s == nil || s.db == nil || audit.WorkspaceID == uuid.Nil {
		return nil
	}
	if audit.ID == uuid.Nil {
		audit.ID = uuid.New()
	}
	if audit.ScopeKind == "" {
		audit.ScopeKind = "interactive"
	}
	return s.db.ExecWithTenant(ctx, audit.WorkspaceID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO public.chat_command_audit (
				id, workspace_id, provider, external_user_id, linked_user_id, command,
				scope_kind, tokens_used, cost_usd, status, denial_reason
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)
		`, audit.ID, audit.WorkspaceID, string(audit.Provider), audit.ExternalUserID, audit.LinkedUserID,
			audit.Command, audit.ScopeKind, audit.TokensUsed, audit.CostUSD, audit.Status, audit.DenialReason)
		return err
	})
}

// ListCommandAudits lists recent ChatOps invocations.
func (s *PostgresStore) ListCommandAudits(ctx context.Context, wsID uuid.UUID, limit int) ([]CommandAudit, error) {
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	var out []CommandAudit
	err := s.db.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id, workspace_id, provider, external_user_id, linked_user_id, command,
			       scope_kind, tokens_used, cost_usd::float8, status, denial_reason, created_at
			FROM public.chat_command_audit
			WHERE workspace_id = $1
			ORDER BY created_at DESC
			LIMIT $2
		`, wsID, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var a CommandAudit
			if err := rows.Scan(&a.ID, &a.WorkspaceID, &a.Provider, &a.ExternalUserID, &a.LinkedUserID, &a.Command,
				&a.ScopeKind, &a.TokensUsed, &a.CostUSD, &a.Status, &a.DenialReason, &a.CreatedAt); err != nil {
				return err
			}
			out = append(out, a)
		}
		return rows.Err()
	})
	return out, err
}

// UpsertSkill saves a SHA-256 checksummed reusable SKILL.md artifact respecting visibility_scope.
func (s *PostgresStore) UpsertSkill(ctx context.Context, sk SkillArtifact) (*SkillArtifact, error) {
	if sk.ID == uuid.Nil {
		sk.ID = uuid.New()
	}
	sk.Slug = strings.ToLower(strings.TrimSpace(sk.Slug))
	if sk.VisibilityScope == "" {
		sk.VisibilityScope = "private"
	}
	sum := sha256.Sum256([]byte(sk.SkillMarkdown))
	sk.SHA256Digest = hex.EncodeToString(sum[:])

	var out SkillArtifact
	err := s.db.ExecWithTenant(ctx, sk.WorkspaceID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			INSERT INTO public.chat_skill_artifacts (
				id, workspace_id, slug, name, description, visibility_scope, skill_markdown, sha256_digest, author_user_id
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)
			ON CONFLICT (workspace_id, slug) DO UPDATE SET
				name = EXCLUDED.name,
				description = EXCLUDED.description,
				visibility_scope = EXCLUDED.visibility_scope,
				skill_markdown = EXCLUDED.skill_markdown,
				sha256_digest = EXCLUDED.sha256_digest,
				updated_at = now()
			RETURNING id, workspace_id, slug, name, description, visibility_scope, skill_markdown, sha256_digest, author_user_id, created_at, updated_at
		`, sk.ID, sk.WorkspaceID, sk.Slug, sk.Name, sk.Description, sk.VisibilityScope, sk.SkillMarkdown, sk.SHA256Digest, sk.AuthorUserID).
			Scan(&out.ID, &out.WorkspaceID, &out.Slug, &out.Name, &out.Description, &out.VisibilityScope, &out.SkillMarkdown, &out.SHA256Digest, &out.AuthorUserID, &out.CreatedAt, &out.UpdatedAt)
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// ListSkills returns reusable workspace skills filtered optionally by visibility_scope (`public` for public channels).
func (s *PostgresStore) ListSkills(ctx context.Context, wsID uuid.UUID, publicOnly bool) ([]SkillArtifact, error) {
	var out []SkillArtifact
	err := s.db.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id, workspace_id, slug, name, description, visibility_scope, skill_markdown, sha256_digest, author_user_id, created_at, updated_at
			FROM public.chat_skill_artifacts
			WHERE workspace_id = $1 AND ($2 = false OR visibility_scope = 'public')
			ORDER BY updated_at DESC
		`, wsID, publicOnly)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var sk SkillArtifact
			if err := rows.Scan(&sk.ID, &sk.WorkspaceID, &sk.Slug, &sk.Name, &sk.Description, &sk.VisibilityScope, &sk.SkillMarkdown, &sk.SHA256Digest, &sk.AuthorUserID, &sk.CreatedAt, &sk.UpdatedAt); err != nil {
				return err
			}
			out = append(out, sk)
		}
		return rows.Err()
	})
	return out, err
}

// GetSkillBySlug loads one verified SKILL.md artifact for `scandrix skills install`.
func (s *PostgresStore) GetSkillBySlug(ctx context.Context, wsID uuid.UUID, slug string) (*SkillArtifact, error) {
	var sk SkillArtifact
	err := s.db.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT id, workspace_id, slug, name, description, visibility_scope, skill_markdown, sha256_digest, author_user_id, created_at, updated_at
			FROM public.chat_skill_artifacts
			WHERE workspace_id = $1 AND slug = $2
		`, wsID, strings.ToLower(strings.TrimSpace(slug))).
			Scan(&sk.ID, &sk.WorkspaceID, &sk.Slug, &sk.Name, &sk.Description, &sk.VisibilityScope, &sk.SkillMarkdown, &sk.SHA256Digest, &sk.AuthorUserID, &sk.CreatedAt, &sk.UpdatedAt)
	})
	if err != nil {
		return nil, err
	}
	return &sk, nil
}

// ResolveWorkspaceForSlackTeam looks up which workspace is linked to an inbound Slack team/workspace ID.
func (s *PostgresStore) ResolveWorkspaceForSlackTeam(ctx context.Context, teamID string) (uuid.UUID, error) {
	if s == nil || s.db == nil || strings.TrimSpace(teamID) == "" {
		return uuid.Nil, fmt.Errorf("slack team id required")
	}
	var wsID uuid.UUID
	err := s.db.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT workspace_id FROM public.user_slack_links
			WHERE slack_team_id = $1 AND status = 'linked'
			ORDER BY updated_at DESC LIMIT 1
		`, strings.TrimSpace(teamID)).Scan(&wsID)
	})
	return wsID, err
}

// GetWorkspaceMemberRole verifies that userID actively belongs to wsID and returns their normalized RBAC role.
func (s *PostgresStore) GetWorkspaceMemberRole(ctx context.Context, wsID, userID uuid.UUID) (role string, active bool, err error) {
	if s == nil || s.db == nil || wsID == uuid.Nil || userID == uuid.Nil {
		return "", false, fmt.Errorf("workspace_id and user_id required")
	}
	var status string
	err = s.db.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT role::text, status::text
			FROM public.users
			WHERE organization_id = $1 AND uuid = $2
			LIMIT 1
		`, wsID, userID).Scan(&role, &status)
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", false, nil
		}
		return "", false, err
	}
	return strings.ToLower(strings.TrimSpace(role)), strings.EqualFold(strings.TrimSpace(status), "active"), nil
}

// CheckDigestHash verifies a downloaded SKILL.md's SHA-256 matches the expected digest.
func VerifySkillDigest(markdown, expectedHex string) bool {
	sum := sha256.Sum256([]byte(markdown))
	return strings.EqualFold(hex.EncodeToString(sum[:]), strings.TrimSpace(expectedHex))
}

var _ = json.Marshal
var _ = time.Now
