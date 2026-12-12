package database

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// ═══════════════════════════════════════════════════════════════
// 1. CODE REVIEW SCOPES & DIRECTORY CONFIGURATIONS
// ═══════════════════════════════════════════════════════════════

// CodeReviewDirectoryScope models a directory-level code review configuration scope.
type CodeReviewDirectoryScope struct {
	ID    string   `json:"id"`
	Paths []string `json:"paths"`
}

// CodeReviewRepoScope models a repository and its directory scopes for the sidebar picker.
type CodeReviewRepoScope struct {
	ID          string                     `json:"id"`
	Name        string                     `json:"name"`
	FullName    string                     `json:"fullName"`
	IsSelected  bool                       `json:"isSelected"`
	Directories []CodeReviewDirectoryScope `json:"directories"`
}

// ListCodeReviewScopes returns all workspace repositories and their configured directory scopes.
func (r *Repository) ListCodeReviewScopes(ctx context.Context, wsID uuid.UUID) ([]CodeReviewRepoScope, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("database client unavailable")
	}
	scopes := make([]CodeReviewRepoScope, 0)
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id, namespace_path, is_active, is_tracked, code_review_config, directory_scopes
			FROM tracked_repositories
			WHERE workspace_id = $1
			ORDER BY namespace_path ASC
		`, wsID)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			var (
				id                             uuid.UUID
				nsPath                         string
				isActive, isTracked            bool
				cfgRaw, dirScopesRaw           []byte
			)
			if err := rows.Scan(&id, &nsPath, &isActive, &isTracked, &cfgRaw, &dirScopesRaw); err != nil {
				return err
			}
			var dirs []CodeReviewDirectoryScope
			_ = json.Unmarshal(dirScopesRaw, &dirs)
			if dirs == nil {
				dirs = []CodeReviewDirectoryScope{}
			}
			name := nsPath
			if idx := strings.LastIndex(nsPath, "/"); idx >= 0 && idx+1 < len(nsPath) {
				name = nsPath[idx+1:]
			}
			hasCustomCfg := len(cfgRaw) > 2 && string(cfgRaw) != "{}"
			scopes = append(scopes, CodeReviewRepoScope{
				ID:          id.String(),
				Name:        name,
				FullName:    nsPath,
				IsSelected:  (isActive && isTracked) || hasCustomCfg,
				Directories: dirs,
			})
		}
		return rows.Err()
	})
	return scopes, err
}

// GetAreaRiskMap aggregates finding density per file/directory area for a repository or workspace.
func (r *Repository) GetAreaRiskMap(ctx context.Context, wsID uuid.UUID, repoID *uuid.UUID) ([]map[string]any, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("database client unavailable")
	}
	out := make([]map[string]any, 0)
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT
				split_part(cf.file_path, '/', 1) AS area,
				COUNT(*)::int AS total_findings,
				COUNT(*) FILTER (WHERE cf.severity IN ('CRITICAL', 'HIGH'))::int AS high_risk_findings,
				COUNT(DISTINCT cf.file_path)::int AS affected_files
			FROM code_findings cf
			JOIN pull_request_reviews r ON r.id = cf.review_id
			WHERE cf.workspace_id = $1
			  AND ($2::uuid IS NULL OR r.repository_id = $2)
			GROUP BY 1
			ORDER BY high_risk_findings DESC, total_findings DESC
			LIMIT 50
		`, wsID, repoID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var area string
			var total, highRisk, files int
			if err := rows.Scan(&area, &total, &highRisk, &files); err != nil {
				return err
			}
			if area == "" {
				area = "(root)"
			}
			out = append(out, map[string]any{
				"area":             area,
				"totalFindings":    total,
				"highRiskFindings": highRisk,
				"affectedFiles":    files,
			})
		}
		return rows.Err()
	})
	return out, err
}

// ═══════════════════════════════════════════════════════════════
// 2. CUSTOM AGENTS RUN STATUS & TRY RUNS
// ═══════════════════════════════════════════════════════════════

// CustomAgentRunHealthSummary summarizes recent custom agent execution reliability.
type CustomAgentRunHealthSummary struct {
	Runs               int                    `json:"runs"`
	FailedPullRequests int                    `json:"failedPullRequests"`
	Last               map[string]any         `json:"last"`
	Streak             int                    `json:"streak"`
}

// CustomAgentStatusItem captures per-agent metrics for the code review settings UI.
type CustomAgentStatusItem struct {
	AgentID             string                       `json:"agentId"`
	PullRequests        int                          `json:"pullRequests"`
	Posted              int                          `json:"posted"`
	Dropped             int                          `json:"dropped"`
	Health              *CustomAgentRunHealthSummary `json:"health,omitempty"`
	UnfollowedCitations []map[string]any             `json:"unfollowedCitations,omitempty"`
}

// GetCustomAgentsStatus computes real run statistics for all custom agents in a window.
func (r *Repository) GetCustomAgentsStatus(ctx context.Context, wsID uuid.UUID, repoID *uuid.UUID, windowDays int) ([]CustomAgentStatusItem, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("database client unavailable")
	}
	if windowDays <= 0 || windowDays > 365 {
		windowDays = 30
	}
	since := time.Now().UTC().AddDate(0, 0, -windowDays)
	out := make([]CustomAgentStatusItem, 0)

	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT
				agent_id,
				COUNT(DISTINCT pr_number)::int AS prs,
				COALESCE(SUM(posted_count), 0)::int AS posted,
				COALESCE(SUM(dropped_count), 0)::int AS dropped,
				COUNT(*)::int AS runs,
				COUNT(DISTINCT pr_number) FILTER (WHERE status IN ('failed', 'incomplete'))::int AS failed_prs,
				(ARRAY_AGG(status ORDER BY created_at DESC))[1] AS last_status,
				(ARRAY_AGG(reason ORDER BY created_at DESC))[1] AS last_reason,
				(ARRAY_AGG(created_at ORDER BY created_at DESC))[1] AS last_at,
				(ARRAY_AGG(pr_number ORDER BY created_at DESC))[1] AS last_pr
			FROM custom_agent_runs
			WHERE workspace_id = $1
			  AND ($2::uuid IS NULL OR repository_id = $2)
			  AND created_at >= $3
			GROUP BY agent_id
			ORDER BY runs DESC
		`, wsID, repoID, since)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			var (
				agentID, lastStatus     string
				lastReason              *string
				prs, posted, dropped    int
				runs, failedPRs, lastPR int
				lastAt                  time.Time
			)
			if err := rows.Scan(&agentID, &prs, &posted, &dropped, &runs, &failedPRs, &lastStatus, &lastReason, &lastAt, &lastPR); err != nil {
				return err
			}
			lastMap := map[string]any{
				"status":   lastStatus,
				"at":       lastAt.UTC().Format(time.RFC3339),
				"prNumber": lastPR,
			}
			if lastReason != nil && *lastReason != "" {
				lastMap["reason"] = *lastReason
			}
			streak := 0
			if lastStatus == "failed" || lastStatus == "incomplete" {
				streak = 1
			}
			out = append(out, CustomAgentStatusItem{
				AgentID:      agentID,
				PullRequests: prs,
				Posted:       posted,
				Dropped:      dropped,
				Health: &CustomAgentRunHealthSummary{
					Runs:               runs,
					FailedPullRequests: failedPRs,
					Last:               lastMap,
					Streak:             streak,
				},
			})
		}
		return rows.Err()
	})
	return out, err
}

// CreateCustomAgentTryRun creates a persisted custom agent Try-It run record.
func (r *Repository) CreateCustomAgentTryRun(ctx context.Context, wsID uuid.UUID, repoID *uuid.UUID, agentID string, prNumber int, status string, traceJSON []byte) (uuid.UUID, error) {
	if r == nil || r.client == nil {
		return uuid.Nil, fmt.Errorf("database client unavailable")
	}
	if len(traceJSON) == 0 {
		traceJSON = []byte("{}")
	}
	id := uuid.New()
	now := time.Now().UTC()
	var completedAt *time.Time
	if status != "running" {
		completedAt = &now
	}
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO custom_agent_try_runs (
				id, workspace_id, repository_id, agent_id, pr_number, status, trace, created_at, completed_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7::jsonb, $8, $9)
		`, id, wsID, repoID, agentID, prNumber, status, string(traceJSON), now, completedAt)
		return err
	})
	return id, err
}

// GetCustomAgentTryRun returns the persisted trace for a custom agent Try-It run.
func (r *Repository) GetCustomAgentTryRun(ctx context.Context, wsID, runID uuid.UUID) (string, json.RawMessage, error) {
	if r == nil || r.client == nil {
		return "", nil, fmt.Errorf("database client unavailable")
	}
	var status string
	var trace []byte
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT status, trace FROM custom_agent_try_runs
			WHERE workspace_id = $1 AND id = $2
		`, wsID, runID).Scan(&status, &trace)
	})
	return status, trace, err
}

// ═══════════════════════════════════════════════════════════════
// 3. BUSINESS LOGIC VALIDATION RUNS & PREVIEWS
// ═══════════════════════════════════════════════════════════════

// GetBusinessLogicStatus computes real business-logic validation status from PostgreSQL.
func (r *Repository) GetBusinessLogicStatus(ctx context.Context, wsID uuid.UUID, repoID *uuid.UUID) (map[string]any, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("database client unavailable")
	}
	var (
		totalChecked       int
		metCount           int
		agreedCount        int
		agreedTotal        int
		couldntRead        int
		lastTaskID         string
		lastTracker        string
		lastAt             *time.Time
	)
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `
			SELECT
				COUNT(*)::int,
				COUNT(*) FILTER (WHERE verdict_status = 'compliant')::int,
				COUNT(*) FILTER (WHERE agreed IS TRUE)::int,
				COUNT(*) FILTER (WHERE agreed IS NOT NULL)::int,
				COUNT(*) FILTER (WHERE verdict_status IN ('task_missing', 'skipped') AND COALESCE(couldnt_read_reason, '') <> '')::int
			FROM business_logic_runs
			WHERE workspace_id = $1 AND ($2::uuid IS NULL OR repository_id = $2)
		`, wsID, repoID).Scan(&totalChecked, &metCount, &agreedCount, &agreedTotal, &couldntRead)
		if err != nil {
			return err
		}
		_ = tx.QueryRow(ctx, `
			SELECT task_id, tracker, created_at
			FROM business_logic_runs
			WHERE workspace_id = $1 AND ($2::uuid IS NULL OR repository_id = $2) AND task_id <> ''
			ORDER BY created_at DESC LIMIT 1
		`, wsID, repoID).Scan(&lastTaskID, &lastTracker, &lastAt)
		return nil
	})
	if err != nil {
		return nil, err
	}

	state := "idle"
	if totalChecked > 0 {
		state = "working"
	}
	stats := map[string]any{
		"pullRequestsChecked": totalChecked,
		"couldntRead":         couldntRead,
		"couldntReadByReason": map[string]int{},
	}
	if totalChecked > 0 {
		stats["metRate"] = float64(metCount) / float64(totalChecked)
	}
	if agreedTotal > 0 {
		stats["agreedRate"] = float64(agreedCount) / float64(agreedTotal)
	}
	res := map[string]any{
		"state": state,
		"stats": stats,
	}
	if lastAt != nil && lastTaskID != "" {
		res["lastTaskRead"] = map[string]any{
			"id":      lastTaskID,
			"tracker": lastTracker,
			"at":      lastAt.UTC().Format(time.RFC3339),
		}
	}
	return res, nil
}

// GetIntentCockpit aggregates business-logic alignment metrics across PRs, authors, and topics.
func (r *Repository) GetIntentCockpit(ctx context.Context, wsID uuid.UUID, start, end time.Time, teamID *uuid.UUID, repository string) (map[string]any, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("database client unavailable")
	}
	var (
		total        int
		compliant    int
		agreed       int
		agreedDenom  int
		outOfScope   int
		noTask       int
	)
	byAuthor := make([]map[string]any, 0)
	byTeam := make([]map[string]any, 0)
	topicCounts := map[string]int{}

	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `
			SELECT
				COUNT(*)::int,
				COUNT(*) FILTER (WHERE b.verdict_status = 'compliant')::int,
				COUNT(*) FILTER (WHERE b.agreed IS TRUE)::int,
				COUNT(*) FILTER (WHERE b.agreed IS NOT NULL)::int,
				COUNT(*) FILTER (WHERE b.out_of_scope_count > 0)::int,
				COUNT(*) FILTER (WHERE b.verdict_status IN ('task_missing', 'task_required'))::int
			FROM business_logic_runs b
			LEFT JOIN tracked_repositories tr ON tr.id = b.repository_id
			WHERE b.workspace_id = $1
			  AND b.created_at >= $2 AND b.created_at < $3
			  AND ($4::uuid IS NULL OR b.team_id = $4)
			  AND ($5 = '' OR tr.namespace_path = $5)
		`, wsID, start, end, teamID, repository).Scan(&total, &compliant, &agreed, &agreedDenom, &outOfScope, &noTask)
		if err != nil {
			return err
		}

		authorRows, err := tx.Query(ctx, `
			SELECT b.author, COUNT(*)::int, COUNT(*) FILTER (WHERE b.verdict_status = 'compliant')::int
			FROM business_logic_runs b
			LEFT JOIN tracked_repositories tr ON tr.id = b.repository_id
			WHERE b.workspace_id = $1 AND b.author <> ''
			  AND b.created_at >= $2 AND b.created_at < $3
			  AND ($4::uuid IS NULL OR b.team_id = $4)
			  AND ($5 = '' OR tr.namespace_path = $5)
			GROUP BY b.author
			ORDER BY 2 DESC
			LIMIT 25
		`, wsID, start, end, teamID, repository)
		if err != nil {
			return err
		}
		for authorRows.Next() {
			var author string
			var cnt, met int
			if err := authorRows.Scan(&author, &cnt, &met); err != nil {
				authorRows.Close()
				return err
			}
			rate := 0.0
			if cnt > 0 {
				rate = float64(met) / float64(cnt)
			}
			byAuthor = append(byAuthor, map[string]any{
				"author":       author,
				"pullRequests": cnt,
				"metRate":      rate,
			})
		}
		authorRows.Close()

		topicRows, err := tx.Query(ctx, `
			SELECT b.missed_topics
			FROM business_logic_runs b
			WHERE b.workspace_id = $1 AND b.created_at >= $2 AND b.created_at < $3
		`, wsID, start, end)
		if err != nil {
			return err
		}
		for topicRows.Next() {
			var raw []byte
			if err := topicRows.Scan(&raw); err == nil {
				var topics []string
				if json.Unmarshal(raw, &topics) == nil {
					for _, t := range topics {
						if t != "" {
							topicCounts[t]++
						}
					}
				}
			}
		}
		topicRows.Close()
		return nil
	})
	if err != nil {
		return nil, err
	}

	mostMissed := make([]map[string]any, 0, len(topicCounts))
	for topic, cnt := range topicCounts {
		mostMissed = append(mostMissed, map[string]any{
			"topic":        topic,
			"pullRequests": cnt,
		})
	}

	res := map[string]any{
		"pullRequests": total,
		"byAuthor":     byAuthor,
		"mostMissed":   mostMissed,
		"byTeam":       byTeam,
	}
	if total > 0 {
		res["metRate"] = float64(compliant) / float64(total)
		res["notInTaskRate"] = float64(outOfScope) / float64(total)
		res["withoutTaskRate"] = float64(noTask) / float64(total)
	}
	if agreedDenom > 0 {
		res["agreedRate"] = float64(agreed) / float64(agreedDenom)
	}
	return res, nil
}

// ListWorkspaceMCPTaskSources reads active MCP connections for the workspace.
func (r *Repository) ListWorkspaceMCPTaskSources(ctx context.Context, wsID uuid.UUID) ([]map[string]any, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("database client unavailable")
	}
	out := make([]map[string]any, 0)
	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT "integrationId", "appName", "provider", "allowedTools", COALESCE("mcpUrl", '')
			FROM "mcp-manager"."mcp_connections"
			WHERE "organizationId" = $1 AND "deletedAt" IS NULL AND UPPER("status") = 'ACTIVE'
			ORDER BY "appName" ASC
		`, wsID.String())
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id, appName, provider, mcpURL string
			var toolsRaw []byte
			if err := rows.Scan(&id, &appName, &provider, &toolsRaw, &mcpURL); err != nil {
				return err
			}
			kind := "managed"
			if strings.EqualFold(provider, "custom") {
				kind = "custom"
			}
			var tools []string
			_ = json.Unmarshal(toolsRaw, &tools)
			out = append(out, map[string]any{
				"integrationId": id,
				"name":          appName,
				"kind":          kind,
				"provider":      provider,
				"mcpUrl":        mcpURL,
				"inAuto":        kind == "managed",
				"tools":         tools,
			})
		}
		return rows.Err()
	})
	return out, err
}

// RecordBusinessLogicRun persists the result of a business-logic PR evaluation for status & intent cockpit telemetry.
func (r *Repository) RecordBusinessLogicRun(
	ctx context.Context,
	wsID uuid.UUID,
	teamID *uuid.UUID,
	repoID *uuid.UUID,
	prNumber int,
	author, tracker, taskID, verdictStatus string,
	metCount, partialCount, missingCount, outOfScopeCount int,
	couldntReadReason *string,
) error {
	if r == nil || r.client == nil {
		return fmt.Errorf("database client unavailable")
	}
	return r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO public.business_logic_runs (
				workspace_id, team_id, repository_id, pr_number, author,
				tracker, task_id, verdict_status, met_count, partial_count,
				missing_count, out_of_scope_count, couldnt_read_reason
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
		`, wsID, teamID, repoID, prNumber, author, tracker, taskID, verdictStatus,
			metCount, partialCount, missingCount, outOfScopeCount, couldntReadReason)
		return err
	})
}

// SaveBusinessLogicPreview stores a preview result token for later PR posting.
func (r *Repository) SaveBusinessLogicPreview(ctx context.Context, wsID uuid.UUID, repoID *uuid.UUID, prNumber int, prURL, commentBody string, payload []byte) (string, error) {
	if r == nil || r.client == nil {
		return "", fmt.Errorf("database client unavailable")
	}
	token := uuid.New().String()
	if len(payload) == 0 {
		payload = []byte("{}")
	}
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO business_logic_previews (
				token, workspace_id, repository_id, pr_number, pr_url, comment_body, payload
			) VALUES ($1, $2, $3, $4, $5, $6, $7::jsonb)
		`, token, wsID, repoID, prNumber, prURL, commentBody, string(payload))
		return err
	})
	return token, err
}

// MarkBusinessLogicPreviewPosted marks a preview token as posted to the SCM PR.
func (r *Repository) MarkBusinessLogicPreviewPosted(ctx context.Context, wsID uuid.UUID, token string) (string, int, *uuid.UUID, error) {
	if r == nil || r.client == nil {
		return "", 0, nil, fmt.Errorf("database client unavailable")
	}
	var commentBody string
	var prNumber int
	var repoID *uuid.UUID
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `
			SELECT comment_body, pr_number, repository_id
			FROM business_logic_previews
			WHERE workspace_id = $1 AND token = $2 AND expires_at > NOW()
		`, wsID, token).Scan(&commentBody, &prNumber, &repoID)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `
			UPDATE business_logic_previews SET posted = TRUE WHERE workspace_id = $1 AND token = $2
		`, wsID, token)
		return err
	})
	return commentBody, prNumber, repoID, err
}

// ═══════════════════════════════════════════════════════════════
// 4. CREDITS LEDGER & METERED CHARGES
// ═══════════════════════════════════════════════════════════════

// GetWorkspaceCreditBalanceUSD returns the net credit balance from org_credit_ledger & token_usage_records.
func (r *Repository) GetWorkspaceCreditBalanceUSD(ctx context.Context, wsID uuid.UUID) (map[string]any, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("database client unavailable")
	}
	var grantedCredits int64
	var usedUsd float64
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `
			SELECT COALESCE(SUM(delta_credits), 0)::bigint FROM org_credit_ledger WHERE workspace_id = $1
		`, wsID).Scan(&grantedCredits); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `
			SELECT COALESCE(SUM(cost_usd), 0)::float8 FROM token_usage_records WHERE workspace_id = $1 AND is_byok = FALSE
		`, wsID).Scan(&usedUsd)
	})
	if err != nil {
		return nil, err
	}
	// Each credit unit in org_credit_ledger represents $0.01 USD (100 credits = $1.00)
	grantedUsd := float64(grantedCredits) / 100.0
	balanceUsd := grantedUsd - usedUsd
	if balanceUsd < 0 {
		balanceUsd = 0
	}
	return map[string]any{
		"balanceUsd":   balanceUsd,
		"grantedUsd":   grantedUsd,
		"usedUsd":      usedUsd,
		"low":          grantedCredits > 0 && balanceUsd < 2.0,
		"exhausted":    grantedCredits > 0 && balanceUsd <= 0,
		"hasLedger":    grantedCredits > 0,
	}, nil
}

// ListCreditCharges returns metered LLM usage charges for the AI providers / credits view.
func (r *Repository) ListCreditCharges(ctx context.Context, wsID uuid.UUID, limit int, prNumber *int) ([]map[string]any, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("database client unavailable")
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	out := make([]map[string]any, 0)
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT
				t.id::text,
				COALESCE(t.model, ''),
				COALESCE(t.area, 'review'),
				t.prompt_tokens,
				t.completion_tokens,
				t.cost_usd::float8,
				t.created_at,
				r.pull_number
			FROM token_usage_records t
			LEFT JOIN pull_request_reviews r ON r.id = t.review_id
			WHERE t.workspace_id = $1
			  AND t.is_byok = FALSE
			  AND ($2::int IS NULL OR r.pull_number = $2)
			ORDER BY t.created_at DESC
			LIMIT $3
		`, wsID, prNumber, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id, model, area string
			var inTok, outTok int64
			var cost float64
			var createdAt time.Time
			var pr *int
			if err := rows.Scan(&id, &model, &area, &inTok, &outTok, &cost, &createdAt, &pr); err != nil {
				return err
			}
			status := "debited"
			if model == "" {
				status = "unpriced"
			}
			item := map[string]any{
				"spanId": id,
				"model":  model,
				"area":   area,
				"tokens": map[string]int64{
					"input":      inTok,
					"output":     outTok,
					"reasoning":  0,
					"cacheRead":  0,
					"cacheWrite": 0,
				},
				"amountUsd": cost,
				"status":    status,
				"spanAt":    createdAt.UTC().Format(time.RFC3339),
			}
			if pr != nil {
				item["prNumber"] = *pr
			}
			out = append(out, item)
		}
		return rows.Err()
	})
	return out, err
}

// ═══════════════════════════════════════════════════════════════
// 5. IN-APP NOTIFICATIONS & ROUTING RULES
// ═══════════════════════════════════════════════════════════════

// ListInAppNotifications returns paginated in-app notifications for a workspace/user.
func (r *Repository) ListInAppNotifications(ctx context.Context, wsID, userID uuid.UUID, page, limit int, unreadOnly bool) ([]map[string]any, int, error) {
	if r == nil || r.client == nil {
		return nil, 0, fmt.Errorf("database client unavailable")
	}
	if page < 1 {
		page = 1
	}
	if limit < 1 || limit > 100 {
		limit = 20
	}
	offset := (page - 1) * limit
	out := make([]map[string]any, 0)
	var total int

	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `
			SELECT COUNT(*)::int FROM in_app_notifications
			WHERE workspace_id = $1
			  AND (user_id IS NULL OR user_id = $2)
			  AND ($3::boolean = FALSE OR read_at IS NULL)
		`, wsID, userID, unreadOnly).Scan(&total); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `
			SELECT id::text, category, severity, title, body, link_url, metadata, read_at, created_at
			FROM in_app_notifications
			WHERE workspace_id = $1
			  AND (user_id IS NULL OR user_id = $2)
			  AND ($3::boolean = FALSE OR read_at IS NULL)
			ORDER BY created_at DESC
			LIMIT $4 OFFSET $5
		`, wsID, userID, unreadOnly, limit, offset)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id, category, severity, title, body string
			var linkURL *string
			var metaRaw []byte
			var readAt *time.Time
			var createdAt time.Time
			if err := rows.Scan(&id, &category, &severity, &title, &body, &linkURL, &metaRaw, &readAt, &createdAt); err != nil {
				return err
			}
			var meta map[string]any
			_ = json.Unmarshal(metaRaw, &meta)
			if meta == nil {
				meta = map[string]any{}
			}
			var readAtStr *string
			if readAt != nil {
				s := readAt.UTC().Format(time.RFC3339)
				readAtStr = &s
			}
			delivery := map[string]any{
				"uuid":        id,
				"event":       category,
				"criticality": severity,
				"title":       title,
				"body":        body,
				"category":    category,
				"metadata":    meta,
				"createdAt":   createdAt.UTC().Format(time.RFC3339),
			}
			if linkURL != nil {
				delivery["ctaUrl"] = *linkURL
			}
			out = append(out, map[string]any{
				"uuid":       id,
				"userId":     userID.String(),
				"deliveryId": id,
				"readAt":     readAtStr,
				"createdAt":  createdAt.UTC().Format(time.RFC3339),
				"delivery":   delivery,
			})
		}
		return rows.Err()
	})
	return out, total, err
}

// CountUnreadNotifications counts unread in-app notifications for a workspace/user.
func (r *Repository) CountUnreadNotifications(ctx context.Context, wsID, userID uuid.UUID) (int, error) {
	if r == nil || r.client == nil {
		return 0, fmt.Errorf("database client unavailable")
	}
	var count int
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT COUNT(*)::int FROM in_app_notifications
			WHERE workspace_id = $1 AND (user_id IS NULL OR user_id = $2) AND read_at IS NULL
		`, wsID, userID).Scan(&count)
	})
	return count, err
}

// MarkInAppNotificationRead marks a single notification read.
func (r *Repository) MarkInAppNotificationRead(ctx context.Context, wsID, userID, notifID uuid.UUID) error {
	if r == nil || r.client == nil {
		return fmt.Errorf("database client unavailable")
	}
	return r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			UPDATE in_app_notifications SET read_at = NOW()
			WHERE workspace_id = $1 AND id = $2 AND (user_id IS NULL OR user_id = $3) AND read_at IS NULL
		`, wsID, notifID, userID)
		return err
	})
}

// MarkAllInAppNotificationsRead marks all unread notifications read for the user.
func (r *Repository) MarkAllInAppNotificationsRead(ctx context.Context, wsID, userID uuid.UUID) error {
	if r == nil || r.client == nil {
		return fmt.Errorf("database client unavailable")
	}
	return r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			UPDATE in_app_notifications SET read_at = NOW()
			WHERE workspace_id = $1 AND (user_id IS NULL OR user_id = $2) AND read_at IS NULL
		`, wsID, userID)
		return err
	})
}

// ListNotificationRoutingRules returns persisted workspace notification routing rules.
func (r *Repository) ListNotificationRoutingRules(ctx context.Context, wsID uuid.UUID) ([]map[string]any, error) {
	if r == nil || r.client == nil {
		return nil, fmt.Errorf("database client unavailable")
	}
	out := make([]map[string]any, 0)
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id::text, event_key, channel, enabled, config, updated_at
			FROM workspace_notification_routing_rules
			WHERE workspace_id = $1
			ORDER BY event_key ASC
		`, wsID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id, eventKey, channel string
			var enabled bool
			var cfgRaw []byte
			var updatedAt time.Time
			if err := rows.Scan(&id, &eventKey, &channel, &enabled, &cfgRaw, &updatedAt); err != nil {
				return err
			}
			var cfg map[string]any
			_ = json.Unmarshal(cfgRaw, &cfg)
			role, _ := cfg["role"].(string)
			if role == "" {
				role = "*"
			}
			channels, _ := cfg["channels"].(map[string]any)
			if channels == nil {
				channels = map[string]any{channel: enabled}
			}
			out = append(out, map[string]any{
				"uuid":           id,
				"organizationId": wsID.String(),
				"event":          eventKey,
				"role":           role,
				"channels":       channels,
				"createdAt":      updatedAt.UTC().Format(time.RFC3339),
				"updatedAt":      updatedAt.UTC().Format(time.RFC3339),
			})
		}
		return rows.Err()
	})
	return out, err
}

// UpsertNotificationRoutingRule persists or removes a workspace routing rule.
func (r *Repository) UpsertNotificationRoutingRule(ctx context.Context, wsID uuid.UUID, eventKey, role string, channels map[string]bool, deleteRule bool) error {
	if r == nil || r.client == nil {
		return fmt.Errorf("database client unavailable")
	}
	channelKey := role
	if channelKey == "" {
		channelKey = "*"
	}
	return r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		if deleteRule {
			_, err := tx.Exec(ctx, `
				DELETE FROM workspace_notification_routing_rules WHERE workspace_id = $1 AND event_key = $2 AND channel = $3
			`, wsID, eventKey, channelKey)
			return err
		}
		cfgBytes, _ := json.Marshal(map[string]any{
			"role":     channelKey,
			"channels": channels,
		})
		_, err := tx.Exec(ctx, `
			INSERT INTO workspace_notification_routing_rules (id, workspace_id, event_key, channel, enabled, config, updated_at)
			VALUES ($1, $2, $3, $4, TRUE, $5::jsonb, NOW())
			ON CONFLICT (workspace_id, event_key, channel)
			DO UPDATE SET config = EXCLUDED.config, updated_at = NOW()
		`, uuid.New(), wsID, eventKey, channelKey, string(cfgBytes))
		return err
	})
}

// ResetNotificationRoutingRules clears custom workspace routing overrides back to catalog defaults.
func (r *Repository) ResetNotificationRoutingRules(ctx context.Context, wsID uuid.UUID) error {
	if r == nil || r.client == nil {
		return fmt.Errorf("database client unavailable")
	}
	return r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `DELETE FROM workspace_notification_routing_rules WHERE workspace_id = $1`, wsID)
		return err
	})
}
