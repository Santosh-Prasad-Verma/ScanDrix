package archreview

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/database"
)

// Store persists PR Security Architecture Triad reviews and Blast Radius Graphs inside tenant RLS.
type Store struct {
	client *database.Client
}

// NewStore creates a Postgres-backed archreview Store.
func NewStore(client *database.Client) *Store {
	if client == nil || client.Pool == nil {
		return nil
	}
	return &Store{client: client}
}

func jsonArrayParam(v any) string {
	b, err := json.Marshal(v)
	if err != nil || len(b) == 0 || string(b) == "null" {
		return "[]"
	}
	return string(b)
}

// SaveArchReview persists pr_security_arch_reviews under workspace RLS.
func (s *Store) SaveArchReview(ctx context.Context, r ArchReviewReport) (*ArchReviewReport, error) {
	if s == nil || s.client == nil || s.client.Pool == nil {
		return &r, nil
	}
	if r.WorkspaceID == uuid.Nil {
		return nil, errors.New("workspace_id is required for security arch review")
	}
	sigJSON := jsonArrayParam(r.Stage1Signals)
	tbJSON := jsonArrayParam(r.TrustBoundaries)
	dfJSON := jsonArrayParam(r.DataFlowsAssets)
	avJSON := jsonArrayParam(r.AttackVectorsControls)

	var out ArchReviewReport
	err := s.client.ExecWithTenant(ctx, r.WorkspaceID, func(tx pgx.Tx) error {
		var sRaw, tRaw, dRaw, aRaw []byte
		var maxRisk string
		err := tx.QueryRow(ctx, `
			INSERT INTO public.pr_security_arch_reviews (
				workspace_id, review_id, repository_id, repo_namespace, pull_number, head_sha, snapshot_hash,
				stage1_triggered, stage1_signals, skip_reason, instructions_text, max_security_risk,
				trust_boundaries, data_flows_assets, attack_vectors_controls, walkthrough_markdown, status
			)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9::jsonb, $10, $11, $12, $13::jsonb, $14::jsonb, $15::jsonb, $16, $17)
			ON CONFLICT (workspace_id, repo_namespace, pull_number, head_sha)
			DO UPDATE SET
				review_id = EXCLUDED.review_id,
				repository_id = EXCLUDED.repository_id,
				snapshot_hash = EXCLUDED.snapshot_hash,
				stage1_triggered = EXCLUDED.stage1_triggered,
				stage1_signals = EXCLUDED.stage1_signals,
				skip_reason = EXCLUDED.skip_reason,
				instructions_text = EXCLUDED.instructions_text,
				max_security_risk = EXCLUDED.max_security_risk,
				trust_boundaries = EXCLUDED.trust_boundaries,
				data_flows_assets = EXCLUDED.data_flows_assets,
				attack_vectors_controls = EXCLUDED.attack_vectors_controls,
				walkthrough_markdown = EXCLUDED.walkthrough_markdown,
				status = EXCLUDED.status,
				updated_at = now()
			RETURNING id, workspace_id, review_id, repository_id, repo_namespace, pull_number, head_sha, snapshot_hash,
			          stage1_triggered, stage1_signals, skip_reason, instructions_text, max_security_risk,
			          trust_boundaries, data_flows_assets, attack_vectors_controls, walkthrough_markdown, status, created_at, updated_at
		`,
			r.WorkspaceID, r.ReviewID, r.RepositoryID, strings.TrimSpace(r.RepoNamespace), r.PullNumber, strings.TrimSpace(r.HeadSHA), r.SnapshotHash,
			r.Stage1Triggered, sigJSON, r.SkipReason, r.InstructionsText, string(r.MaxSecurityRisk),
			tbJSON, dfJSON, avJSON, r.WalkthroughMarkdown, r.Status,
		).Scan(
			&out.ID, &out.WorkspaceID, &out.ReviewID, &out.RepositoryID, &out.RepoNamespace, &out.PullNumber, &out.HeadSHA, &out.SnapshotHash,
			&out.Stage1Triggered, &sRaw, &out.SkipReason, &out.InstructionsText, &maxRisk,
			&tRaw, &dRaw, &aRaw, &out.WalkthroughMarkdown, &out.Status, &out.CreatedAt, &out.UpdatedAt,
		)
		if err != nil {
			return err
		}
		out.MaxSecurityRisk = RiskLevel(maxRisk)
		_ = json.Unmarshal(sRaw, &out.Stage1Signals)
		_ = json.Unmarshal(tRaw, &out.TrustBoundaries)
		_ = json.Unmarshal(dRaw, &out.DataFlowsAssets)
		_ = json.Unmarshal(aRaw, &out.AttackVectorsControls)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// GetArchReview returns a snapshot-pinned PR security arch review by optional headSha/snapshotHash, or latest when omitted.
func (s *Store) GetArchReview(ctx context.Context, wsID uuid.UUID, repoNS string, pullNumber int, headSHA, snapshotHash string) (*ArchReviewReport, error) {
	if s == nil || s.client == nil || s.client.Pool == nil || wsID == uuid.Nil {
		return nil, nil
	}
	var out ArchReviewReport
	var found bool
	err := s.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		var sRaw, tRaw, dRaw, aRaw []byte
		var maxRisk string
		err := tx.QueryRow(ctx, `
			SELECT id, workspace_id, review_id, repository_id, repo_namespace, pull_number, head_sha, snapshot_hash,
			       stage1_triggered, stage1_signals, skip_reason, instructions_text, max_security_risk,
			       trust_boundaries, data_flows_assets, attack_vectors_controls, walkthrough_markdown, status, created_at, updated_at
			FROM public.pr_security_arch_reviews
			WHERE workspace_id = $1
			  AND repo_namespace = $2
			  AND pull_number = $3
			  AND ($4::text = '' OR head_sha = $4)
			  AND ($5::text = '' OR snapshot_hash = $5)
			ORDER BY updated_at DESC
			LIMIT 1
		`, wsID, strings.TrimSpace(repoNS), pullNumber, strings.TrimSpace(headSHA), strings.TrimSpace(snapshotHash)).Scan(
			&out.ID, &out.WorkspaceID, &out.ReviewID, &out.RepositoryID, &out.RepoNamespace, &out.PullNumber, &out.HeadSHA, &out.SnapshotHash,
			&out.Stage1Triggered, &sRaw, &out.SkipReason, &out.InstructionsText, &maxRisk,
			&tRaw, &dRaw, &aRaw, &out.WalkthroughMarkdown, &out.Status, &out.CreatedAt, &out.UpdatedAt,
		)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		found = true
		out.MaxSecurityRisk = RiskLevel(maxRisk)
		_ = json.Unmarshal(sRaw, &out.Stage1Signals)
		_ = json.Unmarshal(tRaw, &out.TrustBoundaries)
		_ = json.Unmarshal(dRaw, &out.DataFlowsAssets)
		_ = json.Unmarshal(aRaw, &out.AttackVectorsControls)
		return nil
	})
	if err != nil || !found {
		return nil, err
	}
	return &out, nil
}

// GetLatestArchReview returns the most recent snapshot-pinned PR security arch review.
func (s *Store) GetLatestArchReview(ctx context.Context, wsID uuid.UUID, repoNS string, pullNumber int) (*ArchReviewReport, error) {
	return s.GetArchReview(ctx, wsID, repoNS, pullNumber, "", "")
}

// SaveBlastRadius persists pr_blast_radius_graphs under workspace RLS.
func (s *Store) SaveBlastRadius(ctx context.Context, g BlastRadiusGraph) (*BlastRadiusGraph, error) {
	if s == nil || s.client == nil || s.client.Pool == nil {
		return &g, nil
	}
	if g.WorkspaceID == uuid.Nil {
		return nil, errors.New("workspace_id is required for blast radius graph")
	}
	nJSON := jsonArrayParam(g.Nodes)
	eJSON := jsonArrayParam(g.Edges)
	var out BlastRadiusGraph
	err := s.client.ExecWithTenant(ctx, g.WorkspaceID, func(tx pgx.Tx) error {
		var outN, outE []byte
		err := tx.QueryRow(ctx, `
			INSERT INTO public.pr_blast_radius_graphs (
				workspace_id, review_id, repository_id, repo_namespace, pull_number, head_sha, snapshot_hash,
				direct_impact_count, tier1_downstream_count, tier2_downstream_count, risk_score,
				nodes_json, edges_json, impact_summary
			)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12::jsonb, $13::jsonb, $14)
			ON CONFLICT (workspace_id, repo_namespace, pull_number, head_sha)
			DO UPDATE SET
				review_id = EXCLUDED.review_id,
				repository_id = EXCLUDED.repository_id,
				snapshot_hash = EXCLUDED.snapshot_hash,
				direct_impact_count = EXCLUDED.direct_impact_count,
				tier1_downstream_count = EXCLUDED.tier1_downstream_count,
				tier2_downstream_count = EXCLUDED.tier2_downstream_count,
				risk_score = EXCLUDED.risk_score,
				nodes_json = EXCLUDED.nodes_json,
				edges_json = EXCLUDED.edges_json,
				impact_summary = EXCLUDED.impact_summary,
				updated_at = now()
			RETURNING id, workspace_id, review_id, repository_id, repo_namespace, pull_number, head_sha, snapshot_hash,
			          direct_impact_count, tier1_downstream_count, tier2_downstream_count, risk_score,
			          nodes_json, edges_json, impact_summary, created_at, updated_at
		`,
			g.WorkspaceID, g.ReviewID, g.RepositoryID, strings.TrimSpace(g.RepoNamespace), g.PullNumber, strings.TrimSpace(g.HeadSHA), g.SnapshotHash,
			g.DirectImpactCount, g.Tier1DownstreamCount, g.Tier2DownstreamCount, g.RiskScore,
			nJSON, eJSON, g.ImpactSummary,
		).Scan(
			&out.ID, &out.WorkspaceID, &out.ReviewID, &out.RepositoryID, &out.RepoNamespace, &out.PullNumber, &out.HeadSHA, &out.SnapshotHash,
			&out.DirectImpactCount, &out.Tier1DownstreamCount, &out.Tier2DownstreamCount, &out.RiskScore,
			&outN, &outE, &out.ImpactSummary, &out.CreatedAt, &out.UpdatedAt,
		)
		if err != nil {
			return err
		}
		_ = json.Unmarshal(outN, &out.Nodes)
		_ = json.Unmarshal(outE, &out.Edges)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// GetBlastRadius returns a snapshot-pinned blast radius graph by optional headSha/snapshotHash, or latest when omitted.
func (s *Store) GetBlastRadius(ctx context.Context, wsID uuid.UUID, repoNS string, pullNumber int, headSHA, snapshotHash string) (*BlastRadiusGraph, error) {
	if s == nil || s.client == nil || s.client.Pool == nil || wsID == uuid.Nil {
		return nil, nil
	}
	var out BlastRadiusGraph
	var found bool
	err := s.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		var outN, outE []byte
		err := tx.QueryRow(ctx, `
			SELECT id, workspace_id, review_id, repository_id, repo_namespace, pull_number, head_sha, snapshot_hash,
			       direct_impact_count, tier1_downstream_count, tier2_downstream_count, risk_score,
			       nodes_json, edges_json, impact_summary, created_at, updated_at
			FROM public.pr_blast_radius_graphs
			WHERE workspace_id = $1
			  AND repo_namespace = $2
			  AND pull_number = $3
			  AND ($4::text = '' OR head_sha = $4)
			  AND ($5::text = '' OR snapshot_hash = $5)
			ORDER BY updated_at DESC
			LIMIT 1
		`, wsID, strings.TrimSpace(repoNS), pullNumber, strings.TrimSpace(headSHA), strings.TrimSpace(snapshotHash)).Scan(
			&out.ID, &out.WorkspaceID, &out.ReviewID, &out.RepositoryID, &out.RepoNamespace, &out.PullNumber, &out.HeadSHA, &out.SnapshotHash,
			&out.DirectImpactCount, &out.Tier1DownstreamCount, &out.Tier2DownstreamCount, &out.RiskScore,
			&outN, &outE, &out.ImpactSummary, &out.CreatedAt, &out.UpdatedAt,
		)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		found = true
		_ = json.Unmarshal(outN, &out.Nodes)
		_ = json.Unmarshal(outE, &out.Edges)
		return nil
	})
	if err != nil || !found {
		return nil, err
	}
	return &out, nil
}

// GetLatestBlastRadius returns the most recent snapshot-pinned blast radius graph.
func (s *Store) GetLatestBlastRadius(ctx context.Context, wsID uuid.UUID, repoNS string, pullNumber int) (*BlastRadiusGraph, error) {
	return s.GetBlastRadius(ctx, wsID, repoNS, pullNumber, "", "")
}
