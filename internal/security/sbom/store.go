package sbom

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/provenance/intoto"
)

// Store persists signed SBOM snapshots and mutable VEX dependency advisories under PostgreSQL tenant RLS.
type Store struct {
	client *database.Client
}

// NewStore constructs a Postgres-backed SBOM Store.
func NewStore(client *database.Client) *Store {
	if client == nil || client.Pool == nil {
		return nil
	}
	return &Store{client: client}
}

// SaveSnapshot stores a signed SBOMSnapshot under workspace RLS.
func (s *Store) SaveSnapshot(ctx context.Context, snap SBOMSnapshot) (*SBOMSnapshot, error) {
	if s == nil || s.client == nil || s.client.Pool == nil {
		return &snap, nil
	}
	if snap.WorkspaceID == uuid.Nil || snap.RepositoryID == uuid.Nil {
		return nil, errors.New("workspace_id and repository_id are required")
	}
	compRaw, _ := json.Marshal(snap.Components)
	if len(compRaw) == 0 || string(compRaw) == "null" {
		compRaw = []byte("[]")
	}
	driftRaw, _ := json.Marshal(snap.Drift)
	if len(driftRaw) == 0 || string(driftRaw) == "null" {
		driftRaw = []byte("{}")
	}
	docRaw, _ := json.Marshal(snap.Document)
	if len(docRaw) == 0 || string(docRaw) == "null" {
		docRaw = []byte("{}")
	}
	dsseRaw := []byte("{}")
	if snap.DSSEEnvelope != nil {
		if b, err := json.Marshal(snap.DSSEEnvelope); err == nil {
			dsseRaw = b
		}
	}

	var out SBOMSnapshot
	err := s.client.ExecWithTenant(ctx, snap.WorkspaceID, func(tx pgx.Tx) error {
		var fmtStr string
		var cB, drB, dcB, envB []byte
		err := tx.QueryRow(ctx, `
			INSERT INTO public.sbom_snapshots (
				workspace_id, repository_id, scan_id, pull_number, commit_sha, format,
				source_tool, missing_lockfile, warning_message, component_count,
				components_json, drift_json, document_json, dsse_envelope, signature_key_id
			)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11::jsonb, $12::jsonb, $13::jsonb, $14::jsonb, $15)
			RETURNING id, workspace_id, repository_id, scan_id, pull_number, commit_sha, format,
			          source_tool, missing_lockfile, warning_message, component_count,
			          components_json, drift_json, document_json, dsse_envelope, signature_key_id, created_at
		`,
			snap.WorkspaceID, snap.RepositoryID, snap.ScanID, snap.PullNumber, snap.CommitSHA, string(snap.Format),
			snap.SourceTool, snap.MissingLockfile, snap.WarningMessage, snap.ComponentCount,
			string(compRaw), string(driftRaw), string(docRaw), string(dsseRaw), snap.SignatureKeyID,
		).Scan(
			&out.ID, &out.WorkspaceID, &out.RepositoryID, &out.ScanID, &out.PullNumber, &out.CommitSHA, &fmtStr,
			&out.SourceTool, &out.MissingLockfile, &out.WarningMessage, &out.ComponentCount,
			&cB, &drB, &dcB, &envB, &out.SignatureKeyID, &out.CreatedAt,
		)
		if err != nil {
			return err
		}
		out.Format = SBOMFormat(fmtStr)
		_ = json.Unmarshal(cB, &out.Components)
		_ = json.Unmarshal(drB, &out.Drift)
		_ = json.Unmarshal(dcB, &out.Document)
		if len(envB) > 2 {
			var env intoto.DSSEEnvelope
			if json.Unmarshal(envB, &env) == nil && env.Payload != "" {
				out.DSSEEnvelope = &env
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// GetLatestSnapshot fetches the most recent SBOM snapshot for a repository.
func (s *Store) GetLatestSnapshot(ctx context.Context, wsID, repoID uuid.UUID, format SBOMFormat) (*SBOMSnapshot, error) {
	if s == nil || s.client == nil || s.client.Pool == nil || wsID == uuid.Nil || repoID == uuid.Nil {
		return nil, nil
	}
	var out SBOMSnapshot
	var found bool
	err := s.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		var fmtStr string
		var cB, drB, dcB, envB []byte
		qErr := tx.QueryRow(ctx, `
			SELECT id, workspace_id, repository_id, scan_id, pull_number, commit_sha, format,
			       source_tool, missing_lockfile, warning_message, component_count,
			       components_json, drift_json, document_json, dsse_envelope, signature_key_id, created_at
			FROM public.sbom_snapshots
			WHERE workspace_id = $1 AND repository_id = $2 AND ($3::text = '' OR format = $3)
			ORDER BY created_at DESC
			LIMIT 1
		`, wsID, repoID, string(format)).Scan(
			&out.ID, &out.WorkspaceID, &out.RepositoryID, &out.ScanID, &out.PullNumber, &out.CommitSHA, &fmtStr,
			&out.SourceTool, &out.MissingLockfile, &out.WarningMessage, &out.ComponentCount,
			&cB, &drB, &dcB, &envB, &out.SignatureKeyID, &out.CreatedAt,
		)
		if errors.Is(qErr, pgx.ErrNoRows) {
			return nil
		}
		if qErr != nil {
			return qErr
		}
		found = true
		out.Format = SBOMFormat(fmtStr)
		_ = json.Unmarshal(cB, &out.Components)
		_ = json.Unmarshal(drB, &out.Drift)
		_ = json.Unmarshal(dcB, &out.Document)
		if len(envB) > 2 {
			var env intoto.DSSEEnvelope
			if json.Unmarshal(envB, &env) == nil && env.Payload != "" {
				out.DSSEEnvelope = &env
			}
		}
		return nil
	})
	if err != nil || !found {
		return nil, err
	}
	return &out, nil
}

// UpsertAdvisories saves enriched OSV / MAL-* / distro / reachability advisories.
func (s *Store) UpsertAdvisories(ctx context.Context, advisories []DependencyAdvisory) error {
	if s == nil || s.client == nil || s.client.Pool == nil || len(advisories) == 0 {
		return nil
	}
	wsID := advisories[0].WorkspaceID
	if wsID == uuid.Nil {
		return errors.New("workspace_id is required")
	}
	return s.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		for _, a := range advisories {
			rpRaw, _ := json.Marshal(a.ReachabilityPath)
			if len(rpRaw) == 0 || string(rpRaw) == "null" {
				rpRaw = []byte("[]")
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO public.dependency_advisories (
					workspace_id, repository_id, sbom_snapshot_id, package_purl, package_name,
					installed_version, advisory_id, source_feed, severity, is_malware,
					distro_backport_fixed, code_graph_reachable, reachability_path,
					vex_status, vex_justification, fixed_version, bump_pr_url, summary
				)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13::jsonb, $14, $15, $16, $17, $18)
				ON CONFLICT (workspace_id, repository_id, package_purl, advisory_id)
				DO UPDATE SET
					sbom_snapshot_id = EXCLUDED.sbom_snapshot_id,
					source_feed = EXCLUDED.source_feed,
					severity = EXCLUDED.severity,
					is_malware = EXCLUDED.is_malware,
					distro_backport_fixed = EXCLUDED.distro_backport_fixed,
					code_graph_reachable = EXCLUDED.code_graph_reachable,
					reachability_path = EXCLUDED.reachability_path,
					fixed_version = EXCLUDED.fixed_version,
					summary = EXCLUDED.summary,
					updated_at = now()
			`,
				a.WorkspaceID, a.RepositoryID, a.SBOMSnapshotID, a.PackagePURL, a.PackageName,
				a.InstalledVersion, a.AdvisoryID, a.SourceFeed, a.Severity, a.IsMalware,
				a.DistroBackportFixed, a.CodeGraphReachable, string(rpRaw),
				a.VEXStatus, a.VEXJustification, a.FixedVersion, a.BumpPRURL, a.Summary,
			); err != nil {
				return err
			}
		}
		return nil
	})
}

// ListAdvisories queries persisted dependency advisories and mutable VEX states.
func (s *Store) ListAdvisories(ctx context.Context, wsID, repoID uuid.UUID) ([]DependencyAdvisory, error) {
	if s == nil || s.client == nil || s.client.Pool == nil || wsID == uuid.Nil || repoID == uuid.Nil {
		return []DependencyAdvisory{}, nil
	}
	out := make([]DependencyAdvisory, 0)
	err := s.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		rows, qErr := tx.Query(ctx, `
			SELECT id, workspace_id, repository_id, sbom_snapshot_id, package_purl, package_name,
			       installed_version, advisory_id, source_feed, severity, is_malware,
			       distro_backport_fixed, code_graph_reachable, reachability_path,
			       vex_status, vex_justification, fixed_version, bump_pr_url, summary, created_at, updated_at
			FROM public.dependency_advisories
			WHERE workspace_id = $1 AND repository_id = $2
			ORDER BY is_malware DESC, CASE severity WHEN 'critical' THEN 4 WHEN 'high' THEN 3 WHEN 'medium' THEN 2 ELSE 1 END DESC, updated_at DESC
		`, wsID, repoID)
		if qErr != nil {
			return qErr
		}
		defer rows.Close()
		for rows.Next() {
			var a DependencyAdvisory
			var rpRaw []byte
			if err := rows.Scan(
				&a.ID, &a.WorkspaceID, &a.RepositoryID, &a.SBOMSnapshotID, &a.PackagePURL, &a.PackageName,
				&a.InstalledVersion, &a.AdvisoryID, &a.SourceFeed, &a.Severity, &a.IsMalware,
				&a.DistroBackportFixed, &a.CodeGraphReachable, &rpRaw,
				&a.VEXStatus, &a.VEXJustification, &a.FixedVersion, &a.BumpPRURL, &a.Summary, &a.CreatedAt, &a.UpdatedAt,
			); err != nil {
				return err
			}
			_ = json.Unmarshal(rpRaw, &a.ReachabilityPath)
			out = append(out, a)
		}
		return rows.Err()
	})
	return out, err
}

// UpdateVEX mutates VEX status and justification on a dependency advisory.
func (s *Store) UpdateVEX(
	ctx context.Context,
	wsID, advisoryUUID uuid.UUID,
	vexStatus string,
	justification string,
) (*DependencyAdvisory, error) {
	if s == nil || s.client == nil || s.client.Pool == nil || wsID == uuid.Nil {
		return nil, errors.New("store and workspace_id are required")
	}
	norm := strings.ToLower(strings.TrimSpace(vexStatus))
	switch norm {
	case "affected", "not_affected", "fixed", "under_investigation":
	default:
		return nil, errors.New("invalid vex_status; must be affected, not_affected, fixed, or under_investigation")
	}
	var a DependencyAdvisory
	err := s.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		var rpRaw []byte
		return tx.QueryRow(ctx, `
			UPDATE public.dependency_advisories
			SET vex_status = $3, vex_justification = $4, updated_at = now()
			WHERE workspace_id = $1 AND id = $2
			RETURNING id, workspace_id, repository_id, sbom_snapshot_id, package_purl, package_name,
			          installed_version, advisory_id, source_feed, severity, is_malware,
			          distro_backport_fixed, code_graph_reachable, reachability_path,
			          vex_status, vex_justification, fixed_version, bump_pr_url, summary, created_at, updated_at
		`, wsID, advisoryUUID, norm, strings.TrimSpace(justification)).Scan(
			&a.ID, &a.WorkspaceID, &a.RepositoryID, &a.SBOMSnapshotID, &a.PackagePURL, &a.PackageName,
			&a.InstalledVersion, &a.AdvisoryID, &a.SourceFeed, &a.Severity, &a.IsMalware,
			&a.DistroBackportFixed, &a.CodeGraphReachable, &rpRaw,
			&a.VEXStatus, &a.VEXJustification, &a.FixedVersion, &a.BumpPRURL, &a.Summary, &a.CreatedAt, &a.UpdatedAt,
		)
	})
	if err != nil {
		return nil, err
	}
	return &a, nil
}
