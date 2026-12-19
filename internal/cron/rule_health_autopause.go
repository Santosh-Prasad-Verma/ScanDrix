// ScanDrix AI - Daily Rule & Category Health Auto-Pause Cron (Kodus exact 30-day formula)
// Copyright (c) 2026 ScanDrix AI.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package cron

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/review/rulesengine"
)

// RuleHealthAutoPauseCron runs daily over a 30-day window and pauses noisy or ignored
// non-CRITICAL/HIGH, non-locked rules matching Kodus's exact formula:
//   triggers >= 5 AND (
//     (thumbsDown >= 3 && thumbsDown > thumbsUp && thumbsDown/triggers >= 0.10)  [noisy]
//     OR addressedRate <= 0.20                                                   [ignored]
//   )
type RuleHealthAutoPauseCron struct {
	repo     *database.Repository
	interval time.Duration
}

// NewRuleHealthAutoPauseCron creates the daily rule/category health auto-pause job.
func NewRuleHealthAutoPauseCron(repo *database.Repository, interval time.Duration) *RuleHealthAutoPauseCron {
	if interval <= 0 {
		interval = 24 * time.Hour
	}
	return &RuleHealthAutoPauseCron{repo: repo, interval: interval}
}

func (c *RuleHealthAutoPauseCron) Name() string            { return "RuleHealthAutoPauseCron" }
func (c *RuleHealthAutoPauseCron) Interval() time.Duration { return c.interval }

func (c *RuleHealthAutoPauseCron) Run(ctx context.Context) error {
	if c.repo == nil || c.repo.Client() == nil {
		return nil
	}
	workspaces, err := c.repo.ListWorkspaces(ctx)
	if err != nil {
		slog.Error("RuleHealthAutoPauseCron failed listing workspaces", "error", err)
		return err
	}

	since := time.Now().UTC().Add(-30 * 24 * time.Hour)
	totalPaused := 0

	for _, ws := range workspaces {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		paused, wsErr := c.evaluateWorkspace(ctx, ws.ID, since)
		if wsErr != nil {
			slog.Warn("RuleHealthAutoPauseCron workspace evaluation warning", "workspace_id", ws.ID, "error", wsErr)
			continue
		}
		totalPaused += paused
	}

	if totalPaused > 0 {
		slog.Info("RuleHealthAutoPauseCron paused noisy/ignored rules", "paused_count", totalPaused, "workspaces", len(workspaces))
	}
	return nil
}

func (c *RuleHealthAutoPauseCron) evaluateWorkspace(ctx context.Context, wsID uuid.UUID, since time.Time) (int, error) {
	pausedCount := 0
	err := c.repo.Client().ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		// 1. Evaluate category-level 30-day health across code_findings + finding_feedback (log-only advisory; never silently disables CRITICAL/HIGH security).
		catRows, err := tx.Query(ctx, `
			SELECT
				LOWER(cf.category) AS category,
				UPPER(MAX(cf.severity)) AS max_severity,
				COUNT(DISTINCT cf.id)::int AS triggers,
				COUNT(DISTINCT cf.id) FILTER (WHERE UPPER(ff.sentiment) IN ('THUMBS_UP','POSITIVE','ACCEPTED','RESOLVED','FIXED'))::int AS thumbs_up,
				COUNT(DISTINCT cf.id) FILTER (WHERE UPPER(ff.sentiment) IN ('THUMBS_DOWN','NEGATIVE','FALSE_POSITIVE','DISMISSED'))::int AS thumbs_down,
				COUNT(DISTINCT cf.id) FILTER (WHERE UPPER(ff.sentiment) IN ('ACCEPTED','RESOLVED','FIXED'))::int AS addressed
			FROM code_findings cf
			LEFT JOIN finding_feedback ff ON ff.workspace_id = cf.workspace_id AND ff.finding_id = cf.id
			WHERE cf.workspace_id = $1 AND cf.created_at >= $2
			GROUP BY LOWER(cf.category)
		`, wsID, since)
		if err == nil {
			for catRows.Next() {
				var category, maxSev string
				var triggers, up, down, addressed int
				if scanErr := catRows.Scan(&category, &maxSev, &triggers, &up, &down, &addressed); scanErr == nil {
					dec := rulesengine.EvaluateKodusAutoPause(rulesengine.AutoPauseInput{
						Triggers:       triggers,
						ThumbsUp:       up,
						ThumbsDown:     down,
						AddressedCount: addressed,
						Severity:       maxSev,
					})
					if dec.ShouldPause {
						slog.Warn("Category crossed 30-day auto-pause threshold",
							"workspace_id", wsID, "category", category, "reason", dec.Reason,
							"triggers", triggers, "down_rate", dec.DownRate, "addressed_rate", dec.AddressedRate)
					}
				}
			}
			catRows.Close()
		}

		// 2. Evaluate custom JSONB drixy_rules paired with 30-day drixy_rule_likes + title-matched code_findings triggers.
		type ruleDoc struct {
			id    string
			rules []map[string]any
		}
		var docs []ruleDoc
		rows, err := tx.Query(ctx, `SELECT id, rules FROM drixy_rules WHERE organization_id = $1`, wsID.String())
		if err != nil {
			return err
		}
		for rows.Next() {
			var docID string
			var raw []byte
			if scanErr := rows.Scan(&docID, &raw); scanErr != nil {
				continue
			}
			var entries []map[string]any
			if json.Unmarshal(raw, &entries) == nil && len(entries) > 0 {
				docs = append(docs, ruleDoc{id: docID, rules: entries})
			}
		}
		rows.Close()

		for _, doc := range docs {
			modified := false
			for i, entry := range doc.rules {
				status := strings.ToLower(stringField(entry, "status"))
				if status == "inactive" || status == "paused" || status == "draft" {
					continue
				}
				rid := stringField(entry, "uuid")
				if rid == "" {
					rid = stringField(entry, "id")
				}
				title := stringField(entry, "title")
				if rid == "" {
					continue
				}
				sev := stringField(entry, "severity")
				isLocked := boolField(entry, "isLocked") || boolField(entry, "is_locked") ||
					strings.EqualFold(stringField(entry, "origin"), "repo_file_sync")

				var up, down int
				_ = tx.QueryRow(ctx, `
					SELECT
						COUNT(*) FILTER (WHERE LOWER(feedback) IN ('like','positive','up'))::int,
						COUNT(*) FILTER (WHERE LOWER(feedback) IN ('dislike','negative','down'))::int
					FROM drixy_rule_likes
					WHERE rule_id = $1 AND updated_at >= $2
				`, rid, since).Scan(&up, &down)

				var triggers, addressed int
				if title != "" {
					_ = tx.QueryRow(ctx, `
						SELECT
							COUNT(DISTINCT cf.id)::int,
							COUNT(DISTINCT cf.id) FILTER (WHERE UPPER(ff.sentiment) IN ('ACCEPTED','RESOLVED','FIXED'))::int
						FROM code_findings cf
						LEFT JOIN finding_feedback ff ON ff.workspace_id = cf.workspace_id AND ff.finding_id = cf.id
						WHERE cf.workspace_id = $1
						  AND cf.created_at >= $2
						  AND (cf.title = $3 OR cf.title = $4)
					`, wsID, since, title, "Rule Violation: "+title).Scan(&triggers, &addressed)
				}

				dec := rulesengine.EvaluateKodusAutoPause(rulesengine.AutoPauseInput{
					Triggers:           triggers,
					ThumbsUp:           up,
					ThumbsDown:         down,
					AddressedCount:     addressed,
					Severity:           sev,
					IsLockedConfigRule: isLocked,
				})
				if !dec.ShouldPause {
					continue
				}
				doc.rules[i]["status"] = "inactive"
				doc.rules[i]["autoPausedReason"] = dec.Reason
				doc.rules[i]["autoPausedAt"] = time.Now().UTC().Format(time.RFC3339)
				modified = true
				pausedCount++
				slog.Info("Auto-paused custom Drixy rule",
					"workspace_id", wsID, "rule_id", rid, "title", title, "reason", dec.Reason,
					"triggers", triggers, "thumbs_down", down, "addressed_rate", dec.AddressedRate)
			}
			if modified {
				updated, mErr := json.Marshal(doc.rules)
				if mErr == nil {
					_, _ = tx.Exec(ctx, `UPDATE drixy_rules SET rules = $2::jsonb, updated_at = NOW() WHERE id = $1 AND organization_id = $3`,
						doc.id, string(updated), wsID.String())
				}
			}
		}
		return nil
	})
	return pausedCount, err
}

func stringField(m map[string]any, key string) string {
	v, _ := m[key].(string)
	return strings.TrimSpace(v)
}

func boolField(m map[string]any, key string) bool {
	v, _ := m[key].(bool)
	return v
}
