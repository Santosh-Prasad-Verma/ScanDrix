package surface

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/scan"
)

// Store persists 5-lane Attack Surface maps and isolated Security Learnings under PostgreSQL tenant RLS.
type Store struct {
	client *database.Client
}

// NewStore creates a Postgres-backed surface Store.
func NewStore(client *database.Client) *Store {
	if client == nil || client.Pool == nil {
		return nil
	}
	return &Store{client: client}
}

// UpsertGraph stores attack_surface_nodes and attack_surface_edges for a repository.
func (s *Store) UpsertGraph(
	ctx context.Context,
	wsID, repoID uuid.UUID,
	scanID *uuid.UUID,
	nodes []scan.AttackSurfaceNode,
	edges []scan.AttackSurfaceEdge,
) error {
	if s == nil || s.client == nil || s.client.Pool == nil {
		return nil
	}
	if wsID == uuid.Nil || repoID == uuid.Nil {
		return errors.New("workspace_id and repository_id are required")
	}
	return s.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		for _, n := range nodes {
			ctrlRaw, _ := json.Marshal(n.Controls)
			if len(ctrlRaw) == 0 || string(ctrlRaw) == "null" {
				ctrlRaw = []byte("[]")
			}
			missRaw, _ := json.Marshal(n.MissingControls)
			if len(missRaw) == 0 || string(missRaw) == "null" {
				missRaw = []byte("[]")
			}
			metaRaw, _ := json.Marshal(n.Metadata)
			if len(metaRaw) == 0 || string(metaRaw) == "null" {
				metaRaw = []byte("{}")
			}
			fresh := n.FreshnessStatus
			if fresh == "" {
				fresh = "verified"
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO public.attack_surface_nodes (
					workspace_id, repository_id, scan_id, node_key, lane, label,
					file_path, line_number, http_method, route_pattern,
					controls_json, missing_controls, outlier_reason, is_outlier,
					ast_hash, freshness_status, metadata_json
				)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11::jsonb, $12::jsonb, $13, $14, $15, $16, $17::jsonb)
				ON CONFLICT (workspace_id, repository_id, node_key)
				DO UPDATE SET
					scan_id = EXCLUDED.scan_id,
					lane = EXCLUDED.lane,
					label = EXCLUDED.label,
					file_path = EXCLUDED.file_path,
					line_number = EXCLUDED.line_number,
					http_method = EXCLUDED.http_method,
					route_pattern = EXCLUDED.route_pattern,
					controls_json = EXCLUDED.controls_json,
					missing_controls = EXCLUDED.missing_controls,
					outlier_reason = EXCLUDED.outlier_reason,
					is_outlier = EXCLUDED.is_outlier,
					ast_hash = EXCLUDED.ast_hash,
					freshness_status = EXCLUDED.freshness_status,
					metadata_json = EXCLUDED.metadata_json,
					updated_at = now()
			`, wsID, repoID, scanID, n.NodeKey, string(n.Lane), n.Label, n.FilePath, n.LineNumber, n.HTTPMethod, n.RoutePattern,
				string(ctrlRaw), string(missRaw), n.OutlierReason, n.IsOutlier, n.ASTHash, fresh, string(metaRaw),
			); err != nil {
				return err
			}
		}

		for _, e := range edges {
			if _, err := tx.Exec(ctx, `
				INSERT INTO public.attack_surface_edges (
					workspace_id, repository_id, scan_id, source_key, target_key, edge_kind, label, tainted
				)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
				ON CONFLICT (workspace_id, repository_id, source_key, target_key, edge_kind)
				DO UPDATE SET
					scan_id = EXCLUDED.scan_id,
					label = EXCLUDED.label,
					tainted = EXCLUDED.tainted
			`, wsID, repoID, scanID, e.SourceKey, e.TargetKey, e.EdgeKind, e.Label, e.Tainted); err != nil {
				return err
			}
		}
		return nil
	})
}

// GetGraph returns all persisted 5-lane nodes and edges for a repository.
func (s *Store) GetGraph(ctx context.Context, wsID, repoID uuid.UUID) ([]scan.AttackSurfaceNode, []scan.AttackSurfaceEdge, error) {
	if s == nil || s.client == nil || s.client.Pool == nil || wsID == uuid.Nil || repoID == uuid.Nil {
		return []scan.AttackSurfaceNode{}, []scan.AttackSurfaceEdge{}, nil
	}
	nodes := make([]scan.AttackSurfaceNode, 0)
	edges := make([]scan.AttackSurfaceEdge, 0)
	err := s.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		nRows, err := tx.Query(ctx, `
			SELECT node_key, lane, label, file_path, line_number, http_method, route_pattern,
			       controls_json, missing_controls, outlier_reason, is_outlier, ast_hash, freshness_status
			FROM public.attack_surface_nodes
			WHERE workspace_id = $1 AND repository_id = $2
			ORDER BY is_outlier DESC, lane ASC, file_path ASC, line_number ASC
		`, wsID, repoID)
		if err != nil {
			return err
		}
		defer nRows.Close()
		for nRows.Next() {
			var n scan.AttackSurfaceNode
			var lane string
			var cRaw, mRaw []byte
			if err := nRows.Scan(
				&n.NodeKey, &lane, &n.Label, &n.FilePath, &n.LineNumber, &n.HTTPMethod, &n.RoutePattern,
				&cRaw, &mRaw, &n.OutlierReason, &n.IsOutlier, &n.ASTHash, &n.FreshnessStatus,
			); err != nil {
				return err
			}
			n.Lane = scan.AttackSurfaceLane(lane)
			_ = json.Unmarshal(cRaw, &n.Controls)
			_ = json.Unmarshal(mRaw, &n.MissingControls)
			nodes = append(nodes, n)
		}
		if err := nRows.Err(); err != nil {
			return err
		}

		eRows, err := tx.Query(ctx, `
			SELECT source_key, target_key, edge_kind, label, tainted
			FROM public.attack_surface_edges
			WHERE workspace_id = $1 AND repository_id = $2
		`, wsID, repoID)
		if err != nil {
			return err
		}
		defer eRows.Close()
		for eRows.Next() {
			var e scan.AttackSurfaceEdge
			if err := eRows.Scan(&e.SourceKey, &e.TargetKey, &e.EdgeKind, &e.Label, &e.Tainted); err != nil {
				return err
			}
			edges = append(edges, e)
		}
		return eRows.Err()
	})
	return nodes, edges, err
}

// ReconcilePushDrift marks affected verified nodes stale, reopens drifted security_learnings,
// and returns automated DeltaTriggers for downstream incremental re-scanning.
func (s *Store) ReconcilePushDrift(
	ctx context.Context,
	wsID, repoID uuid.UUID,
	pushedFileASTHashes map[string]string,
) ([]scan.DeltaTrigger, int, error) {
	if s == nil || s.client == nil || s.client.Pool == nil || wsID == uuid.Nil || repoID == uuid.Nil || len(pushedFileASTHashes) == 0 {
		return nil, 0, nil
	}
	existingNodes, _, err := s.GetGraph(ctx, wsID, repoID)
	if err != nil {
		return nil, 0, err
	}
	existingLearnings, err := s.ListLearnings(ctx, wsID, repoID)
	if err != nil {
		return nil, 0, err
	}
	staleNodes, reopened, triggers := scan.EvaluateNodeAndLearningDrift(existingNodes, existingLearnings, pushedFileASTHashes)
	err = s.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		for _, sn := range staleNodes {
			if _, err := tx.Exec(ctx, `
				UPDATE public.attack_surface_nodes
				SET freshness_status = 'stale', ast_hash = $4, updated_at = now()
				WHERE workspace_id = $1 AND repository_id = $2 AND node_key = $3
			`, wsID, repoID, sn.NodeKey, sn.ASTHash); err != nil {
				return err
			}
		}
		for _, rl := range reopened {
			if _, err := tx.Exec(ctx, `
				UPDATE public.security_learnings
				SET status = 'reopened_stale', ast_hash = $4, reopened_reason = $5, reopened_at = now(), updated_at = now()
				WHERE workspace_id = $1 AND repository_id = $2 AND finding_fingerprint = $3
			`, wsID, repoID, rl.FindingFingerprint, rl.ASTHash, rl.ReopenedReason); err != nil {
				return err
			}
		}
		return nil
	})
	return triggers, len(reopened), err
}

// MarkPathsStaleOnPush transitions verified attack surface nodes on pushedPaths -> stale and reopens
// active security_learnings on those paths when push webhook payloads omit full file contents.
func (s *Store) MarkPathsStaleOnPush(ctx context.Context, wsID, repoID uuid.UUID, pushedPaths []string) (int64, int64, error) {
	if s == nil || s.client == nil || s.client.Pool == nil || wsID == uuid.Nil || repoID == uuid.Nil || len(pushedPaths) == 0 {
		return 0, 0, nil
	}
	var nodesUpdated, learningsReopened int64
	err := s.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		nTag, err := tx.Exec(ctx, `
			UPDATE public.attack_surface_nodes
			SET freshness_status = 'stale', updated_at = now()
			WHERE workspace_id = $1 AND repository_id = $2 AND file_path = ANY($3) AND freshness_status = 'verified'
		`, wsID, repoID, pushedPaths)
		if err != nil {
			return err
		}
		nodesUpdated = nTag.RowsAffected()

		lTag, err := tx.Exec(ctx, `
			UPDATE public.security_learnings
			SET status = 'reopened_stale', reopened_reason = 'Push touched suppressed file path', reopened_at = now(), updated_at = now()
			WHERE workspace_id = $1 AND repository_id = $2 AND file_path = ANY($3) AND status = 'active'
		`, wsID, repoID, pushedPaths)
		if err != nil {
			return err
		}
		learningsReopened = lTag.RowsAffected()
		return nil
	})
	return nodesUpdated, learningsReopened, err
}

// SaveLearning upserts an isolated security learning bound to the file's normalized ast_hash.
func (s *Store) SaveLearning(ctx context.Context, wsID, repoID uuid.UUID, l scan.SecurityLearning) (*scan.SecurityLearning, error) {
	if s == nil || s.client == nil || s.client.Pool == nil {
		return &l, nil
	}
	if wsID == uuid.Nil || repoID == uuid.Nil || strings.TrimSpace(l.FindingFingerprint) == "" {
		return nil, errors.New("workspace_id, repository_id, and findingFingerprint are required")
	}
	if l.Status == "" {
		l.Status = "active"
	}
	var out scan.SecurityLearning
	err := s.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			INSERT INTO public.security_learnings (
				workspace_id, repository_id, finding_fingerprint, rule_id, file_path,
				ast_hash, verdict, status, rationale, actor
			)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
			ON CONFLICT (workspace_id, repository_id, finding_fingerprint)
			DO UPDATE SET
				rule_id = EXCLUDED.rule_id,
				file_path = EXCLUDED.file_path,
				ast_hash = EXCLUDED.ast_hash,
				verdict = EXCLUDED.verdict,
				status = EXCLUDED.status,
				rationale = EXCLUDED.rationale,
				actor = EXCLUDED.actor,
				reopened_reason = '',
				reopened_at = NULL,
				updated_at = now()
			RETURNING id::text, repository_id::text, finding_fingerprint, rule_id, file_path,
			          ast_hash, verdict, status, rationale, actor, reopened_reason, reopened_at
		`, wsID, repoID, strings.TrimSpace(l.FindingFingerprint), strings.TrimSpace(l.RuleID), strings.TrimSpace(l.FilePath),
			strings.TrimSpace(l.ASTHash), strings.TrimSpace(l.Verdict), l.Status, strings.TrimSpace(l.Rationale), strings.TrimSpace(l.Actor),
		).Scan(
			&out.ID, &out.RepositoryID, &out.FindingFingerprint, &out.RuleID, &out.FilePath,
			&out.ASTHash, &out.Verdict, &out.Status, &out.Rationale, &out.Actor, &out.ReopenedReason, &out.ReopenedAt,
		)
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// ListLearnings returns all isolated security learnings for a repository.
func (s *Store) ListLearnings(ctx context.Context, wsID, repoID uuid.UUID) ([]scan.SecurityLearning, error) {
	if s == nil || s.client == nil || s.client.Pool == nil || wsID == uuid.Nil || repoID == uuid.Nil {
		return []scan.SecurityLearning{}, nil
	}
	out := make([]scan.SecurityLearning, 0)
	err := s.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		rows, qErr := tx.Query(ctx, `
			SELECT id::text, repository_id::text, finding_fingerprint, rule_id, file_path,
			       ast_hash, verdict, status, rationale, actor, reopened_reason, reopened_at
			FROM public.security_learnings
			WHERE workspace_id = $1 AND repository_id = $2
			ORDER BY updated_at DESC
		`, wsID, repoID)
		if qErr != nil {
			return qErr
		}
		defer rows.Close()
		for rows.Next() {
			var it scan.SecurityLearning
			var reopenedAt *time.Time
			if err := rows.Scan(
				&it.ID, &it.RepositoryID, &it.FindingFingerprint, &it.RuleID, &it.FilePath,
				&it.ASTHash, &it.Verdict, &it.Status, &it.Rationale, &it.Actor, &it.ReopenedReason, &reopenedAt,
			); err != nil {
				return err
			}
			it.ReopenedAt = reopenedAt
			out = append(out, it)
		}
		return rows.Err()
	})
	return out, err
}
