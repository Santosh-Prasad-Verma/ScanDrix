package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/analytics/olap"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/netguard"
)

type scheduledReportsCron struct {
	repo          *database.Repository
	store         *olap.ReportsStore
	signingSecret string
	interval      time.Duration
	httpClient    *http.Client
}

func newScheduledReportsCron(repo *database.Repository, signingSecret string, interval time.Duration) *scheduledReportsCron {
	if interval <= 0 {
		interval = 5 * time.Minute
	}
	var dbc *database.Client
	if repo != nil {
		dbc = repo.Client()
	}
	return &scheduledReportsCron{
		repo:          repo,
		store:         olap.NewReportsStore(dbc),
		signingSecret: signingSecret,
		interval:      interval,
		httpClient:    netguard.NewClient(10, netguard.Options{BlockPrivateNetworks: true}),
	}
}

func (c *scheduledReportsCron) Name() string            { return "ScheduledReportsCron" }
func (c *scheduledReportsCron) Interval() time.Duration { return c.interval }

func (c *scheduledReportsCron) Run(ctx context.Context) error {
	if c.repo == nil || c.repo.Client() == nil || c.store == nil {
		return nil
	}
	var due []olap.ScheduledReport
	if err := c.repo.Client().ExecAsSystem(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id, workspace_id, title, nl_prompt, compiled_spec_json, group_by, subgroup_by, cron_expr, timezone, month_end_day, delivery_channels_json
			FROM public.scheduled_reports
			WHERE enabled = true AND next_run_at IS NOT NULL AND next_run_at <= now()
			ORDER BY next_run_at ASC
			LIMIT 20
			FOR UPDATE SKIP LOCKED
		`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var rep olap.ScheduledReport
			if err := rows.Scan(&rep.ID, &rep.WorkspaceID, &rep.Title, &rep.NLPrompt, &rep.CompiledSpec, &rep.GroupBy, &rep.SubgroupBy, &rep.CronExpr, &rep.Timezone, &rep.MonthEndDay, &rep.DeliveryChannels); err != nil {
				return err
			}
			due = append(due, rep)
		}
		return rows.Err()
	}); err != nil {
		slog.Warn("Failed claiming due scheduled reports", "error", err)
		return nil
	}

	now := time.Now().UTC()
	for _, rep := range due {
		rid := rep.ID
		var spec struct {
			WindowDays int `json:"window_days"`
		}
		_ = json.Unmarshal(rep.CompiledSpec, &spec)
		run, _, err := c.store.ExecuteNLReportQueryWithWindow(ctx, rep.WorkspaceID, &rid, rep.GroupBy, rep.SubgroupBy, spec.WindowDays, c.signingSecret)
		if err != nil {
			slog.Warn("Failed executing scheduled NL report", "report_id", rep.ID, "error", err)
		} else {
			c.deliverScheduledReport(ctx, rep, run)
		}
		nextAt, nErr := olap.NextReportRunAfter(rep.CronExpr, rep.Timezone, rep.MonthEndDay, now)
		if nErr != nil {
			nextAt = now.Add(24 * time.Hour)
		}
		_ = c.repo.Client().ExecAsSystem(ctx, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE public.scheduled_reports SET last_run_at = $2, next_run_at = $3, updated_at = now() WHERE id = $1`, rep.ID, now, nextAt)
			return err
		})
	}
	return nil
}

func (c *scheduledReportsCron) deliverScheduledReport(ctx context.Context, rep olap.ScheduledReport, run olap.ReportRun) {
	if len(rep.DeliveryChannels) == 0 || string(rep.DeliveryChannels) == "[]" {
		return
	}
	var targets []struct {
		Type       string `json:"type"`
		WebhookURL string `json:"webhook_url"`
	}
	if err := json.Unmarshal(rep.DeliveryChannels, &targets); err != nil {
		return
	}
	for _, tgt := range targets {
		cleanURL := strings.TrimSpace(tgt.WebhookURL)
		if cleanURL == "" {
			continue
		}
		if _, err := netguard.Validate(cleanURL, netguard.Options{BlockPrivateNetworks: true}); err != nil {
			slog.Warn("Blocked unsafe scheduled report webhook URL", "report_id", rep.ID, "error", err)
			continue
		}
		payload, _ := json.Marshal(map[string]any{
			"text":        "*ScanDrix Scheduled Report: " + rep.Title + "*\n" + run.SummaryMarkdown,
			"report_id":   rep.ID,
			"run_id":      run.ID,
			"row_count":   run.RowCount,
			"hmac_sha256": run.SignedExportKey,
		})
		req, rErr := http.NewRequestWithContext(ctx, http.MethodPost, cleanURL, bytes.NewReader(payload))
		if rErr != nil {
			continue
		}
		req.Header.Set("Content-Type", "application/json")
		resp, dErr := c.httpClient.Do(req)
		if dErr == nil {
			resp.Body.Close()
		}
	}
}
