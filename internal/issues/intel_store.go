package issues

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// TenantDB executes tenant-scoped queries inside an RLS-bound PostgreSQL transaction.
type TenantDB interface {
	ExecWithTenant(ctx context.Context, tenantID uuid.UUID, fn func(pgx.Tx) error) error
}

// PostgresIntelStore persists issue_tracker_connections, indexed_issues (hybrid vector+BM25),
// issue_enrichments, and pr_linked_issue_assessments under tenant FORCE RLS.
type PostgresIntelStore struct {
	db TenantDB
}

// NewPostgresIntelStore constructs a PostgresIntelStore.
func NewPostgresIntelStore(db TenantDB) *PostgresIntelStore {
	if db == nil {
		return nil
	}
	return &PostgresIntelStore{db: db}
}

// UpsertTrackerConnection creates or updates an issue tracker connection config.
func (s *PostgresIntelStore) UpsertTrackerConnection(ctx context.Context, conn IssueTrackerConnection, credentialsEnc string) (*IssueTrackerConnection, error) {
	if conn.ID == uuid.Nil {
		conn.ID = uuid.New()
	}
	if conn.Status == "" {
		conn.Status = "active"
	}
	if conn.JiraCustomFields == nil {
		conn.JiraCustomFields = []string{}
	}
	if conn.ProjectKeyAllowlist == nil {
		conn.ProjectKeyAllowlist = []string{}
	}
	conn.UpdatedAt = time.Now().UTC()
	err := s.db.ExecWithTenant(ctx, conn.WorkspaceID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			INSERT INTO public.issue_tracker_connections (
				id, workspace_id, provider, external_workspace_id, credentials_enc,
				allow_on_public_repos, jira_custom_fields, jira_issue_template,
				project_key_allowlist, status, created_at, updated_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, now(), $11)
			ON CONFLICT (workspace_id, provider, external_workspace_id)
			DO UPDATE SET
				credentials_enc = CASE WHEN EXCLUDED.credentials_enc <> '' THEN EXCLUDED.credentials_enc ELSE issue_tracker_connections.credentials_enc END,
				allow_on_public_repos = EXCLUDED.allow_on_public_repos,
				jira_custom_fields = EXCLUDED.jira_custom_fields,
				jira_issue_template = EXCLUDED.jira_issue_template,
				project_key_allowlist = EXCLUDED.project_key_allowlist,
				status = EXCLUDED.status,
				updated_at = EXCLUDED.updated_at
			RETURNING id
		`, conn.ID, conn.WorkspaceID, conn.Provider, conn.ExternalWorkspaceID, credentialsEnc,
			conn.AllowOnPublicRepos, conn.JiraCustomFields, conn.JiraIssueTemplate,
			conn.ProjectKeyAllowlist, conn.Status, conn.UpdatedAt).Scan(&conn.ID)
	})
	return &conn, err
}

// ListTrackerConnections returns all configured issue tracker connections for a workspace.
func (s *PostgresIntelStore) ListTrackerConnections(ctx context.Context, wsID uuid.UUID) ([]IssueTrackerConnection, error) {
	if s == nil || s.db == nil {
		return []IssueTrackerConnection{}, nil
	}
	var out []IssueTrackerConnection
	err := s.db.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id, workspace_id, provider, external_workspace_id, allow_on_public_repos,
			       jira_custom_fields, jira_issue_template, project_key_allowlist, status, updated_at
			FROM public.issue_tracker_connections
			WHERE workspace_id = $1
			ORDER BY provider ASC
		`, wsID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var c IssueTrackerConnection
			if err := rows.Scan(
				&c.ID, &c.WorkspaceID, &c.Provider, &c.ExternalWorkspaceID, &c.AllowOnPublicRepos,
				&c.JiraCustomFields, &c.JiraIssueTemplate, &c.ProjectKeyAllowlist, &c.Status, &c.UpdatedAt,
			); err != nil {
				return err
			}
			out = append(out, c)
		}
		return rows.Err()
	})
	if out == nil {
		out = []IssueTrackerConnection{}
	}
	return out, err
}

// UpsertIndexedIssue indexes an issue with its 1536-dim embedding and content_sha256.
func (s *PostgresIntelStore) UpsertIndexedIssue(ctx context.Context, iss IndexedIssue, embedding []float32) (*IndexedIssue, error) {
	if iss.ID == uuid.Nil {
		iss.ID = uuid.New()
	}
	if iss.RepoVisibility == "" {
		iss.RepoVisibility = "private"
	}
	if iss.ContentSHA256 == "" {
		iss.ContentSHA256 = ComputeIssueContentSHA256(iss.Title, iss.BodyText)
	}
	if iss.Labels == nil {
		iss.Labels = []string{}
	}
	if iss.CustomFields == nil {
		iss.CustomFields = map[string]string{}
	}
	if len(embedding) == 0 {
		slog.Warn("Using deterministic feature-hash embedding fallback for indexed issue; neural embeddings are unavailable or unconfigured",
			"workspace_id", iss.WorkspaceID, "issue_key", iss.ExternalIssueKey)
		embedding = DeterministicEmbedding1536(iss.Title + "\n" + iss.BodyText)
	}
	vecStr := formatHalfvec(embedding)
	cfJSON, _ := json.Marshal(iss.CustomFields)
	iss.UpdatedAt = time.Now().UTC()

	err := s.db.ExecWithTenant(ctx, iss.WorkspaceID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			INSERT INTO public.indexed_issues (
				id, workspace_id, repository_id, repo_visibility, provider,
				external_issue_key, external_issue_id, title, body_text,
				custom_fields_json, state, priority, labels, author_handle,
				embedding, content_sha256, updated_at
			) VALUES (
				$1, $2, $3, $4, $5,
				$6, $7, $8, $9,
				$10::jsonb, $11, $12, $13, $14,
				$15::halfvec(1536), $16, $17
			)
			ON CONFLICT (workspace_id, provider, external_issue_id)
			DO UPDATE SET
				repository_id = COALESCE(EXCLUDED.repository_id, indexed_issues.repository_id),
				repo_visibility = EXCLUDED.repo_visibility,
				external_issue_key = EXCLUDED.external_issue_key,
				title = EXCLUDED.title,
				body_text = EXCLUDED.body_text,
				custom_fields_json = EXCLUDED.custom_fields_json,
				state = EXCLUDED.state,
				priority = EXCLUDED.priority,
				labels = EXCLUDED.labels,
				author_handle = EXCLUDED.author_handle,
				embedding = EXCLUDED.embedding,
				content_sha256 = EXCLUDED.content_sha256,
				updated_at = EXCLUDED.updated_at
			RETURNING id
		`, iss.ID, iss.WorkspaceID, iss.RepositoryID, iss.RepoVisibility, iss.Provider,
			iss.ExternalIssueKey, iss.ExternalIssueID, iss.Title, iss.BodyText,
			string(cfJSON), iss.State, iss.Priority, iss.Labels, iss.AuthorHandle,
			vecStr, iss.ContentSHA256, iss.UpdatedAt).Scan(&iss.ID)
	})
	return &iss, err
}

// GetIndexedIssue loads one indexed issue by UUID.
func (s *PostgresIntelStore) GetIndexedIssue(ctx context.Context, wsID, id uuid.UUID) (*IndexedIssue, error) {
	var iss IndexedIssue
	var found bool
	err := s.db.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		var cfRaw []byte
		err := tx.QueryRow(ctx, `
			SELECT id, workspace_id, repository_id, repo_visibility, provider,
			       external_issue_key, external_issue_id, title, body_text,
			       custom_fields_json, state, priority, labels, author_handle,
			       content_sha256, updated_at
			FROM public.indexed_issues
			WHERE workspace_id = $1 AND id = $2
		`, wsID, id).Scan(
			&iss.ID, &iss.WorkspaceID, &iss.RepositoryID, &iss.RepoVisibility, &iss.Provider,
			&iss.ExternalIssueKey, &iss.ExternalIssueID, &iss.Title, &iss.BodyText,
			&cfRaw, &iss.State, &iss.Priority, &iss.Labels, &iss.AuthorHandle,
			&iss.ContentSHA256, &iss.UpdatedAt,
		)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		found = true
		_ = json.Unmarshal(cfRaw, &iss.CustomFields)
		return nil
	})
	if err != nil || !found {
		return nil, err
	}
	return &iss, nil
}

// FindIndexedIssueByKey looks up an indexed issue by provider key (e.g. "#42" or "PROJ-123").
func (s *PostgresIntelStore) FindIndexedIssueByKey(ctx context.Context, wsID uuid.UUID, repoVisibility, key string) (*IndexedIssue, error) {
	var iss IndexedIssue
	var found bool
	err := s.db.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		var cfRaw []byte
		err := tx.QueryRow(ctx, `
			SELECT id, workspace_id, repository_id, repo_visibility, provider,
			       external_issue_key, external_issue_id, title, body_text,
			       custom_fields_json, state, priority, labels, author_handle,
			       content_sha256, updated_at
			FROM public.indexed_issues
			WHERE workspace_id = $1
			  AND LOWER(external_issue_key) = LOWER($2)
			  AND ($3 <> 'public' OR repo_visibility = 'public')
			ORDER BY updated_at DESC
			LIMIT 1
		`, wsID, strings.TrimSpace(key), repoVisibility).Scan(
			&iss.ID, &iss.WorkspaceID, &iss.RepositoryID, &iss.RepoVisibility, &iss.Provider,
			&iss.ExternalIssueKey, &iss.ExternalIssueID, &iss.Title, &iss.BodyText,
			&cfRaw, &iss.State, &iss.Priority, &iss.Labels, &iss.AuthorHandle,
			&iss.ContentSHA256, &iss.UpdatedAt,
		)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		found = true
		_ = json.Unmarshal(cfRaw, &iss.CustomFields)
		return nil
	})
	if err != nil || !found {
		return nil, err
	}
	return &iss, nil
}

// ListIndexedIssues lists indexed issues for a workspace (respecting public visibility boundary and optional search query).
func (s *PostgresIntelStore) ListIndexedIssues(ctx context.Context, wsID uuid.UUID, repoID *uuid.UUID, visibility, query string, limit int) ([]IndexedIssue, error) {
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	qPattern := ""
	if trimmed := strings.TrimSpace(query); trimmed != "" {
		qPattern = "%" + trimmed + "%"
	}
	var out []IndexedIssue
	err := s.db.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id, workspace_id, repository_id, repo_visibility, provider,
			       external_issue_key, external_issue_id, title, body_text,
			       custom_fields_json, state, priority, labels, author_handle,
			       content_sha256, updated_at
			FROM public.indexed_issues
			WHERE workspace_id = $1
			  AND ($2::uuid IS NULL OR repository_id = $2)
			  AND ($3 = '' OR repo_visibility = $3)
			  AND ($4 = '' OR title ILIKE $4 OR external_issue_key ILIKE $4 OR body_text ILIKE $4)
			ORDER BY updated_at DESC
			LIMIT $5
		`, wsID, repoID, visibility, qPattern, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var iss IndexedIssue
			var cfRaw []byte
			if err := rows.Scan(
				&iss.ID, &iss.WorkspaceID, &iss.RepositoryID, &iss.RepoVisibility, &iss.Provider,
				&iss.ExternalIssueKey, &iss.ExternalIssueID, &iss.Title, &iss.BodyText,
				&cfRaw, &iss.State, &iss.Priority, &iss.Labels, &iss.AuthorHandle,
				&iss.ContentSHA256, &iss.UpdatedAt,
			); err != nil {
				return err
			}
			_ = json.Unmarshal(cfRaw, &iss.CustomFields)
			out = append(out, iss)
		}
		return rows.Err()
	})
	if out == nil {
		out = []IndexedIssue{}
	}
	return out, err
}

// SearchHybridIssues runs dense vector cosine similarity + BM25 tsvector full-text search
// partitioned strictly by (workspace_id, repo_visibility, repository_id) and fused via RRF.
func (s *PostgresIntelStore) SearchHybridIssues(
	ctx context.Context,
	wsID uuid.UUID,
	repoID *uuid.UUID,
	repoVisibility string,
	excludeIssueID uuid.UUID,
	queryText string,
	queryEmbedding []float32,
	limit int,
) ([]HybridIssueMatch, map[uuid.UUID]string, error) {
	if s == nil || s.db == nil {
		return []HybridIssueMatch{}, map[uuid.UUID]string{}, nil
	}
	if limit <= 0 || limit > 30 {
		limit = 10
	}
	if len(queryEmbedding) == 0 {
		slog.Warn("Using deterministic feature-hash query embedding fallback; neural semantic search quality will be degraded",
			"workspace_id", wsID)
		queryEmbedding = DeterministicEmbedding1536(queryText)
	}
	vecStr := formatHalfvec(queryEmbedding)
	if repoVisibility == "" {
		repoVisibility = "private"
	}

	type cand struct {
		match  HybridIssueMatch
		author string
		vecR   int
		bm25R  int
	}
	cands := make(map[uuid.UUID]*cand)

	err := s.db.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		// 1. Dense vector branch (strictly partitioned by repo_visibility!)
		vRows, err := tx.Query(ctx, `
			SELECT id, external_issue_key, title, state, author_handle,
			       GREATEST(0.0, 1.0 - (embedding <=> $4::halfvec(1536))) AS sim
			FROM public.indexed_issues
			WHERE workspace_id = $1
			  AND id <> $2
			  AND repo_visibility = $3
			  AND ($5::uuid IS NULL OR repository_id = $5)
			  AND embedding IS NOT NULL
			ORDER BY embedding <=> $4::halfvec(1536) ASC
			LIMIT $6
		`, wsID, excludeIssueID, repoVisibility, vecStr, repoID, limit*2)
		if err != nil {
			return err
		}
		rank := 0
		for vRows.Next() {
			rank++
			var id uuid.UUID
			var key, title, state, author string
			var sim float64
			if err := vRows.Scan(&id, &key, &title, &state, &author, &sim); err != nil {
				vRows.Close()
				return err
			}
			cands[id] = &cand{
				match: HybridIssueMatch{
					IndexedIssueID:   id,
					ExternalIssueKey: key,
					Title:            title,
					State:            state,
					VectorScore:      sim,
				},
				author: author,
				vecR:   rank,
			}
		}
		if err := vRows.Err(); err != nil {
			vRows.Close()
			return err
		}
		vRows.Close()

		// 2. BM25-style tsvector lexical branch (captures exact error messages, stack traces, file paths)
		bRows, err := tx.Query(ctx, `
			SELECT id, external_issue_key, title, state, author_handle,
			       ts_rank_cd(tsv, plainto_tsquery('english', $4)) AS lex_score
			FROM public.indexed_issues
			WHERE workspace_id = $1
			  AND id <> $2
			  AND repo_visibility = $3
			  AND ($5::uuid IS NULL OR repository_id = $5)
			  AND tsv @@ plainto_tsquery('english', $4)
			ORDER BY lex_score DESC
			LIMIT $6
		`, wsID, excludeIssueID, repoVisibility, queryText, repoID, limit*2)
		if err != nil {
			return err
		}
		bRank := 0
		for bRows.Next() {
			bRank++
			var id uuid.UUID
			var key, title, state, author string
			var lex float64
			if err := bRows.Scan(&id, &key, &title, &state, &author, &lex); err != nil {
				bRows.Close()
				return err
			}
			c, ok := cands[id]
			if !ok {
				c = &cand{
					match: HybridIssueMatch{
						IndexedIssueID:   id,
						ExternalIssueKey: key,
						Title:            title,
						State:            state,
					},
					author: author,
				}
				cands[id] = c
			}
			c.match.BM25Score = lex
			c.bm25R = bRank
		}
		err = bRows.Err()
		bRows.Close()
		return err
	})
	if err != nil {
		return nil, nil, err
	}

	const kRRF = 60.0
	authors := make(map[uuid.UUID]string, len(cands))
	results := make([]HybridIssueMatch, 0, len(cands))
	for id, c := range cands {
		rrf := 0.0
		if c.vecR > 0 {
			rrf += 1.0 / (kRRF + float64(c.vecR))
		}
		if c.bm25R > 0 {
			rrf += 1.0 / (kRRF + float64(c.bm25R))
		}
		// Normalize RRF onto 0..1 scale relative to perfect rank-1 in both branches (2/61)
		norm := rrf / (2.0 / (kRRF + 1.0))
		c.match.RRFScore = norm
		c.match.IsDuplicate = c.match.VectorScore >= 0.82 || (norm >= 0.72 && c.match.BM25Score > 0.1)
		if c.match.IsDuplicate {
			c.match.Reason = "High hybrid vector + lexical overlap"
		} else {
			c.match.Reason = "Related subsystem / error terminology"
		}
		authors[id] = c.author
		results = append(results, c.match)
	}
	sort.Slice(results, func(i, j int) bool {
		if results[i].RRFScore != results[j].RRFScore {
			return results[i].RRFScore > results[j].RRFScore
		}
		return results[i].ExternalIssueKey < results[j].ExternalIssueKey
	})
	if len(results) > limit {
		results = results[:limit]
	}
	return results, authors, nil
}

// FindRelatedPRs queries platform_pull_requests in the same workspace & repository for overlapping terms.
func (s *PostgresIntelStore) FindRelatedPRs(ctx context.Context, wsID uuid.UUID, repoID *uuid.UUID, queryText string, limit int) ([]RelatedPRMatch, error) {
	if s == nil || s.db == nil {
		return []RelatedPRMatch{}, nil
	}
	if limit <= 0 || limit > 10 {
		limit = 5
	}
	terms := extractSignificantTerms(queryText)
	if len(terms) == 0 {
		return []RelatedPRMatch{}, nil
	}
	pattern := "%" + terms[0] + "%"
	var out []RelatedPRMatch
	err := s.db.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT repository_id, pull_number, title, author_login, state
			FROM public.platform_pull_requests
			WHERE workspace_id = $1
			  AND ($2::uuid IS NULL OR repository_id = $2)
			  AND LOWER(title) LIKE LOWER($3)
			ORDER BY updated_at DESC
			LIMIT $4
		`, wsID, repoID, pattern, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var m RelatedPRMatch
			if err := rows.Scan(&m.RepositoryID, &m.PullNumber, &m.Title, &m.Author, &m.State); err != nil {
				return err
			}
			m.RelevanceNote = fmt.Sprintf("Matched term %q", terms[0])
			out = append(out, m)
		}
		return rows.Err()
	})
	if out == nil {
		out = []RelatedPRMatch{}
	}
	return out, err
}

// SaveIssueEnrichment persists the debounced living enrichment state.
func (s *PostgresIntelStore) SaveIssueEnrichment(ctx context.Context, enr IssueEnrichment) (*IssueEnrichment, error) {
	if enr.ID == uuid.Nil {
		enr.ID = uuid.New()
	}
	enr.UpdatedAt = time.Now().UTC()
	dupJ, _ := json.Marshal(enr.Duplicates)
	simJ, _ := json.Marshal(enr.SimilarIssues)
	prJ, _ := json.Marshal(enr.RelatedPRs)
	asgJ, _ := json.Marshal(enr.SuggestedAssignees)
	if enr.AppliedLabels == nil {
		enr.AppliedLabels = []string{}
	}
	err := s.db.ExecWithTenant(ctx, enr.WorkspaceID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			INSERT INTO public.issue_enrichments (
				id, workspace_id, indexed_issue_id, enrichment_comment_id,
				duplicates_json, similar_issues_json, related_prs_json,
				suggested_assignees, applied_labels, create_plan_checked,
				last_content_sha256, debounce_until, updated_at
			) VALUES (
				$1, $2, $3, $4,
				$5::jsonb, $6::jsonb, $7::jsonb,
				$8::jsonb, $9, $10,
				$11, $12, $13
			)
			ON CONFLICT (indexed_issue_id)
			DO UPDATE SET
				enrichment_comment_id = CASE WHEN EXCLUDED.enrichment_comment_id <> '' THEN EXCLUDED.enrichment_comment_id ELSE issue_enrichments.enrichment_comment_id END,
				duplicates_json = EXCLUDED.duplicates_json,
				similar_issues_json = EXCLUDED.similar_issues_json,
				related_prs_json = EXCLUDED.related_prs_json,
				suggested_assignees = EXCLUDED.suggested_assignees,
				applied_labels = EXCLUDED.applied_labels,
				create_plan_checked = EXCLUDED.create_plan_checked,
				last_content_sha256 = EXCLUDED.last_content_sha256,
				debounce_until = EXCLUDED.debounce_until,
				updated_at = EXCLUDED.updated_at
			RETURNING id
		`, enr.ID, enr.WorkspaceID, enr.IndexedIssueID, enr.EnrichmentCommentID,
			string(dupJ), string(simJ), string(prJ),
			string(asgJ), enr.AppliedLabels, enr.CreatePlanChecked,
			enr.LastContentSHA256, enr.DebounceUntil, enr.UpdatedAt).Scan(&enr.ID)
	})
	enr.LivingCommentMD = RenderEnrichmentLivingComment(&enr)
	return &enr, err
}

// GetIssueEnrichment loads the living enrichment state for an indexed issue.
func (s *PostgresIntelStore) GetIssueEnrichment(ctx context.Context, wsID, indexedIssueID uuid.UUID) (*IssueEnrichment, error) {
	var enr IssueEnrichment
	var found bool
	err := s.db.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		var dupRaw, simRaw, prRaw, asgRaw []byte
		err := tx.QueryRow(ctx, `
			SELECT id, workspace_id, indexed_issue_id, enrichment_comment_id,
			       duplicates_json, similar_issues_json, related_prs_json,
			       suggested_assignees, applied_labels, create_plan_checked,
			       last_content_sha256, debounce_until, updated_at
			FROM public.issue_enrichments
			WHERE workspace_id = $1 AND indexed_issue_id = $2
		`, wsID, indexedIssueID).Scan(
			&enr.ID, &enr.WorkspaceID, &enr.IndexedIssueID, &enr.EnrichmentCommentID,
			&dupRaw, &simRaw, &prRaw, &asgRaw, &enr.AppliedLabels, &enr.CreatePlanChecked,
			&enr.LastContentSHA256, &enr.DebounceUntil, &enr.UpdatedAt,
		)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		found = true
		_ = json.Unmarshal(dupRaw, &enr.Duplicates)
		_ = json.Unmarshal(simRaw, &enr.SimilarIssues)
		_ = json.Unmarshal(prRaw, &enr.RelatedPRs)
		_ = json.Unmarshal(asgRaw, &enr.SuggestedAssignees)
		return nil
	})
	if err != nil || !found {
		return nil, err
	}
	enr.LivingCommentMD = RenderEnrichmentLivingComment(&enr)
	return &enr, nil
}

// SaveLinkedIssueAssessments upserts commit-bound PR-to-Issue assessments.
func (s *PostgresIntelStore) SaveLinkedIssueAssessments(ctx context.Context, list []PRLinkedIssueAssessment) error {
	if s == nil || s.db == nil || len(list) == 0 {
		return nil
	}
	wsID := list[0].WorkspaceID
	return s.db.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		for _, a := range list {
			if a.ID == uuid.Nil {
				a.ID = uuid.New()
			}
			objJ, _ := json.Marshal(a.Objectives)
			if _, err := tx.Exec(ctx, `
				INSERT INTO public.pr_linked_issue_assessments (
					id, workspace_id, repository_id, pull_number, commit_sha,
					indexed_issue_id, external_issue_key, provider, link_role, link_source,
					gate_blocked, gate_reason, objectives_json, overall_status, evaluated_at
				) VALUES (
					$1, $2, $3, $4, $5,
					$6, $7, $8, $9, $10,
					$11, $12, $13::jsonb, $14, $15
				)
				ON CONFLICT (workspace_id, repository_id, pull_number, commit_sha, provider, external_issue_key)
				DO UPDATE SET
					indexed_issue_id = EXCLUDED.indexed_issue_id,
					link_role = EXCLUDED.link_role,
					link_source = EXCLUDED.link_source,
					gate_blocked = EXCLUDED.gate_blocked,
					gate_reason = EXCLUDED.gate_reason,
					objectives_json = EXCLUDED.objectives_json,
					overall_status = EXCLUDED.overall_status,
					evaluated_at = EXCLUDED.evaluated_at
			`, a.ID, a.WorkspaceID, a.RepositoryID, a.PullNumber, a.CommitSHA,
				a.IndexedIssueID, a.ExternalIssueKey, a.Provider, string(a.LinkRole), string(a.LinkSource),
				a.GateBlocked, a.GateReason, string(objJ), a.OverallStatus, a.EvaluatedAt); err != nil {
				return err
			}
		}
		return nil
	})
}

// ListLinkedIssueAssessments returns the latest commit-bound assessments for a PR.
func (s *PostgresIntelStore) ListLinkedIssueAssessments(ctx context.Context, wsID, repoID uuid.UUID, pullNumber int, commitSHA string) ([]PRLinkedIssueAssessment, error) {
	if s == nil || s.db == nil {
		return []PRLinkedIssueAssessment{}, nil
	}
	var out []PRLinkedIssueAssessment
	err := s.db.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id, workspace_id, repository_id, pull_number, commit_sha,
			       indexed_issue_id, external_issue_key, provider, link_role, link_source,
			       gate_blocked, gate_reason, objectives_json, overall_status, evaluated_at
			FROM public.pr_linked_issue_assessments
			WHERE workspace_id = $1 AND repository_id = $2 AND pull_number = $3
			  AND ($4 = '' OR commit_sha = $4)
			ORDER BY evaluated_at DESC
			LIMIT 50
		`, wsID, repoID, pullNumber, strings.TrimSpace(commitSHA))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var a PRLinkedIssueAssessment
			var role, src string
			var objRaw []byte
			if err := rows.Scan(
				&a.ID, &a.WorkspaceID, &a.RepositoryID, &a.PullNumber, &a.CommitSHA,
				&a.IndexedIssueID, &a.ExternalIssueKey, &a.Provider, &role, &src,
				&a.GateBlocked, &a.GateReason, &objRaw, &a.OverallStatus, &a.EvaluatedAt,
			); err != nil {
				return err
			}
			a.LinkRole = LinkRole(role)
			a.LinkSource = LinkSource(src)
			_ = json.Unmarshal(objRaw, &a.Objectives)
			out = append(out, a)
		}
		return rows.Err()
	})
	if out == nil {
		out = []PRLinkedIssueAssessment{}
	}
	return out, err
}

func formatHalfvec(vec []float32) string {
	if len(vec) == 0 {
		return "[" + strings.Repeat("0,", 1535) + "0]"
	}
	var sb strings.Builder
	sb.Grow(len(vec) * 8)
	sb.WriteByte('[')
	for i, v := range vec {
		if i > 0 {
			sb.WriteByte(',')
		}
		sb.WriteString(strconv.FormatFloat(float64(v), 'f', 6, 32))
	}
	sb.WriteByte(']')
	return sb.String()
}

var _ = fmt.Sprint
