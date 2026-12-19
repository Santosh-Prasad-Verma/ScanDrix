// ScanDrix AI - PR Review History & Burst Queries
// Copyright (c) 2026 ScanDrix AI.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package database

import (
	"context"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// PriorPRFindingDecision captures a previous finding outcome on the same pull request
// so subsequent push rounds do not re-flag dismissed, resolved, or already-posted items.
type PriorPRFindingDecision struct {
	FilePath string
	Line     int
	Title    string
	Status   string // "dismissed" | "accepted" | "already_posted"
	Reason   string
}

// ListPriorPRFindingDecisions returns recent findings (plus latest developer feedback sentiment)
// from earlier reviews on the same (workspace, repository, pull_number), excluding excludeReviewID.
func (r *Repository) ListPriorPRFindingDecisions(
	ctx context.Context,
	wsID, repoID uuid.UUID,
	pullNumber int,
	excludeReviewID uuid.UUID,
	limit int,
) ([]PriorPRFindingDecision, error) {
	if r == nil || r.client == nil || wsID == uuid.Nil || repoID == uuid.Nil || pullNumber <= 0 {
		return nil, nil
	}
	if limit <= 0 {
		limit = 50
	}

	const q = `
		SELECT
			cf.file_path,
			cf.start_line,
			cf.title,
			COALESCE(ff.sentiment, '') AS sentiment,
			COALESCE(ff.comment, '') AS comment
		FROM code_findings cf
		INNER JOIN pull_request_reviews pr ON pr.id = cf.review_id AND pr.workspace_id = cf.workspace_id
		LEFT JOIN LATERAL (
			SELECT f.sentiment, f.comment
			FROM finding_feedback f
			WHERE f.workspace_id = cf.workspace_id AND f.finding_id = cf.id
			ORDER BY f.created_at DESC
			LIMIT 1
		) ff ON true
		WHERE cf.workspace_id = $1
		  AND pr.repository_id = $2
		  AND pr.pull_number = $3
		  AND cf.review_id <> $4
		ORDER BY cf.created_at DESC
		LIMIT $5
	`

	var out []PriorPRFindingDecision
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, q, wsID, repoID, pullNumber, excludeReviewID, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var fp, title, sentiment, comment string
			var startLine int
			if scanErr := rows.Scan(&fp, &startLine, &title, &sentiment, &comment); scanErr != nil {
				return scanErr
			}
			status := "already_posted"
			switch strings.ToUpper(strings.TrimSpace(sentiment)) {
			case "FALSE_POSITIVE", "DISMISSED", "THUMBS_DOWN", "NEGATIVE":
				status = "dismissed"
			case "ACCEPTED", "THUMBS_UP", "POSITIVE", "RESOLVED", "FIXED":
				status = "accepted"
			}
			out = append(out, PriorPRFindingDecision{
				FilePath: fp,
				Line:     startLine,
				Title:    title,
				Status:   status,
				Reason:   strings.TrimSpace(comment),
			})
		}
		return rows.Err()
	})
	return out, err
}

// CountRecentPRReviews returns how many non-skipped reviews were started on the same PR
// since the given cutoff timestamp (excluding excludeReviewID). Used for burst auto-pause.
func (r *Repository) CountRecentPRReviews(
	ctx context.Context,
	wsID, repoID uuid.UUID,
	pullNumber int,
	since time.Time,
	excludeReviewID uuid.UUID,
) (int, error) {
	if r == nil || r.client == nil || wsID == uuid.Nil || repoID == uuid.Nil || pullNumber <= 0 {
		return 0, nil
	}

	const q = `
		SELECT COUNT(*)
		FROM pull_request_reviews
		WHERE workspace_id = $1
		  AND repository_id = $2
		  AND pull_number = $3
		  AND id <> $4
		  AND state NOT IN ('SKIPPED', 'FAILED')
		  AND created_at >= $5
	`
	var count int
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, q, wsID, repoID, pullNumber, excludeReviewID, since.UTC()).Scan(&count)
	})
	return count, err
}
