package warehouse

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/scandrix/backend/internal/netguard"
)

var snowflakeAccountRegex = regexp.MustCompile(`^[a-zA-Z0-9_-]+(\.[a-zA-Z0-9_-]+)*$`)

func snowflakeStatementEndpoint(rawAccount string) (string, error) {
	account := strings.TrimSpace(rawAccount)
	account = strings.TrimSuffix(account, ".snowflakecomputing.com")
	if account == "" || strings.Contains(account, ".snowflakecomputing.com") || net.ParseIP(account) != nil || !snowflakeAccountRegex.MatchString(account) {
		return "", fmt.Errorf("invalid snowflake account identifier %q", rawAccount)
	}
	endpoint := fmt.Sprintf("https://%s.snowflakecomputing.com/api/v2/statements", account)
	if _, err := netguard.Validate(endpoint, netguard.Options{
		AllowHostSuffix:      "snowflakecomputing.com",
		BlockPrivateNetworks: true,
	}); err != nil {
		return "", fmt.Errorf("snowflake endpoint blocked by SSRF policy: %w", err)
	}
	return endpoint, nil
}

// SnowflakeDriver implements WarehouseDriver for Snowflake Cloud Data Warehouse.
type SnowflakeDriver struct {
	httpClient *http.Client
}

// NewSnowflakeDriver creates an instance of SnowflakeDriver.
func NewSnowflakeDriver(client *http.Client) *SnowflakeDriver {
	if client == nil {
		client = netguard.NewClient(30, netguard.Options{
			AllowHostSuffix:      "snowflakecomputing.com",
			BlockPrivateNetworks: true,
		})
	}
	return &SnowflakeDriver{httpClient: client}
}

// Type returns the warehouse driver discriminator.
func (d *SnowflakeDriver) Type() WarehouseType {
	return WarehouseTypeSnowflake
}

// GenerateSchemaDDL produces Snowflake-compatible DDL for initializing tables and clustering keys.
func (d *SnowflakeDriver) GenerateSchemaDDL(cfg *WarehouseConfig) string {
	db := "SCANDRIX_ANALYTICS"
	schema := "PUBLIC"
	if cfg != nil && cfg.SnowflakeDatabase != "" {
		db = strings.ToUpper(cfg.SnowflakeDatabase)
	}
	if cfg != nil && cfg.SnowflakeSchema != "" {
		schema = strings.ToUpper(cfg.SnowflakeSchema)
	}

	return fmt.Sprintf(`-- ==============================================================================
-- ScanDrix Enterprise Analytics Data Warehouse DDL for Snowflake
-- Target: %s.%s
-- ==============================================================================

CREATE DATABASE IF NOT EXISTS %s;
USE DATABASE %s;

CREATE SCHEMA IF NOT EXISTS %s;
USE SCHEMA %s;

-- 1. Pull Requests Dimension & Fact Table
CREATE TABLE IF NOT EXISTS SCANDRIX_PRS (
    id VARCHAR(64) PRIMARY KEY,
    workspace_id VARCHAR(64) NOT NULL,
    repo_id VARCHAR(64) NOT NULL,
    pr_number INTEGER NOT NULL,
    title VARCHAR(512),
    author VARCHAR(256),
    state VARCHAR(32) NOT NULL,
    additions INTEGER DEFAULT 0,
    deletions INTEGER DEFAULT 0,
    changed_files INTEGER DEFAULT 0,
    cycle_time_seconds NUMBER(18,2) DEFAULT 0,
    review_latency_seconds NUMBER(18,2) DEFAULT 0,
    created_at TIMESTAMP_TZ NOT NULL,
    completed_at TIMESTAMP_TZ,
    synced_at TIMESTAMP_TZ DEFAULT CURRENT_TIMESTAMP()
)
CLUSTER BY (workspace_id, repo_id, DATE(created_at));

-- 2. Code Review Findings & Triage Fact Table
CREATE TABLE IF NOT EXISTS SCANDRIX_FINDINGS (
    id VARCHAR(64) PRIMARY KEY,
    workspace_id VARCHAR(64) NOT NULL,
    review_id VARCHAR(64) NOT NULL,
    rule_id VARCHAR(128) NOT NULL,
    category VARCHAR(64) NOT NULL,
    severity VARCHAR(32) NOT NULL,
    file_path VARCHAR(1024),
    line_number INTEGER,
    status VARCHAR(32) NOT NULL,
    confidence_score NUMBER(5,4),
    detected_at TIMESTAMP_TZ NOT NULL,
    synced_at TIMESTAMP_TZ DEFAULT CURRENT_TIMESTAMP()
)
CLUSTER BY (workspace_id, category, severity, DATE(detected_at));

-- 3. DORA Metrics Aggregate Table
CREATE TABLE IF NOT EXISTS SCANDRIX_DORA_METRICS (
    workspace_id VARCHAR(64) NOT NULL,
    period VARCHAR(32) NOT NULL,
    deployment_frequency VARCHAR(64),
    lead_time_minutes NUMBER(18,2),
    change_failure_rate NUMBER(5,4),
    time_to_restore_minutes NUMBER(18,2),
    rating VARCHAR(32),
    computed_at TIMESTAMP_TZ NOT NULL,
    synced_at TIMESTAMP_TZ DEFAULT CURRENT_TIMESTAMP(),
    PRIMARY KEY (workspace_id, period)
);

-- 4. LLM Token Usage & Cost Attribution Fact Table
CREATE TABLE IF NOT EXISTS SCANDRIX_TOKEN_USAGE (
    id VARCHAR(64) DEFAULT UUID_STRING() PRIMARY KEY,
    workspace_id VARCHAR(64) NOT NULL,
    task VARCHAR(64) NOT NULL,
    model VARCHAR(128) NOT NULL,
    prompt_tokens INTEGER DEFAULT 0,
    completion_tokens INTEGER DEFAULT 0,
    total_tokens INTEGER DEFAULT 0,
    estimated_cost_usd NUMBER(12,6) DEFAULT 0.0,
    timestamp TIMESTAMP_TZ NOT NULL,
    synced_at TIMESTAMP_TZ DEFAULT CURRENT_TIMESTAMP()
)
CLUSTER BY (workspace_id, task, DATE(timestamp));
`, db, schema, db, db, schema, schema)
}

// TestConnection checks Snowflake credentials and endpoint responsiveness.
func (d *SnowflakeDriver) TestConnection(ctx context.Context, cfg *WarehouseConfig) (*ConnectionTestResult, error) {
	start := time.Now()
	result := &ConnectionTestResult{
		WarehouseType: string(WarehouseTypeSnowflake),
		TestedAt:      start,
	}

	if cfg == nil {
		result.Success = false
		result.Message = "Configuration is missing"
		return result, fmt.Errorf("configuration is missing")
	}

	if strings.TrimSpace(cfg.SnowflakeAccount) == "" {
		result.Success = false
		result.Message = "Snowflake Account identifier is required"
		return result, fmt.Errorf("snowflake account identifier is required")
	}
	if strings.TrimSpace(cfg.SnowflakeWarehouse) == "" {
		result.Success = false
		result.Message = "Snowflake Warehouse name is required"
		return result, fmt.Errorf("snowflake warehouse name is required")
	}
	if strings.TrimSpace(cfg.SnowflakeDatabase) == "" {
		result.Success = false
		result.Message = "Snowflake Database name is required"
		return result, fmt.Errorf("snowflake database name is required")
	}
	if strings.TrimSpace(cfg.SnowflakeUsername) == "" {
		result.Success = false
		result.Message = "Snowflake Username is required"
		return result, fmt.Errorf("snowflake username is required")
	}

	expectedTables := []string{"SCANDRIX_PRS", "SCANDRIX_FINDINGS", "SCANDRIX_DORA_METRICS", "SCANDRIX_TOKEN_USAGE"}

	// Validate and construct Snowflake SQL REST endpoint strictly under *.snowflakecomputing.com
	endpoint, endpointErr := snowflakeStatementEndpoint(cfg.SnowflakeAccount)
	if endpointErr != nil {
		result.Success = false
		result.Message = "Invalid Snowflake Account identifier"
		return result, endpointErr
	}

	if d.httpClient == nil {
		result.Success = false
		result.LatencyMs = time.Since(start).Milliseconds()
		result.Message = "Snowflake HTTP client is unconfigured"
		return result, fmt.Errorf("snowflake HTTP client is unconfigured")
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewBufferString(`{"statement":"SELECT CURRENT_VERSION();"}`))
	if err != nil {
		result.Success = false
		result.LatencyMs = time.Since(start).Milliseconds()
		result.Message = "Failed to construct Snowflake connection probe request"
		return result, fmt.Errorf("failed creating snowflake test request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "ScanDrix-Warehouse-Ingest/1.0")

	if cfg.SnowflakePassword != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.SnowflakePassword)
	}

	resp, err := d.httpClient.Do(req)
	result.LatencyMs = time.Since(start).Milliseconds()
	if err != nil {
		result.Success = false
		result.Message = fmt.Sprintf("Snowflake connection request failed: %v", err)
		return result, fmt.Errorf("snowflake connection request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		bodySnippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		msg := strings.TrimSpace(string(bodySnippet))
		result.Success = false
		if msg != "" {
			result.Message = fmt.Sprintf("Snowflake API returned HTTP %d: %s", resp.StatusCode, msg)
		} else {
			result.Message = fmt.Sprintf("Snowflake API returned HTTP %d", resp.StatusCode)
		}
		return result, fmt.Errorf("snowflake connection probe failed with HTTP %d", resp.StatusCode)
	}

	result.Success = true
	result.Message = fmt.Sprintf("Successfully connected to Snowflake account %s (Warehouse: %s, Database: %s)",
		cfg.SnowflakeAccount, cfg.SnowflakeWarehouse, cfg.SnowflakeDatabase)
	result.DiscoveredTables = expectedTables
	return result, nil
}

// FormatBatchPayload formats the batch into idempotent Snowflake SQL MERGE INTO statements.
func (d *SnowflakeDriver) FormatBatchPayload(batch *WarehouseBatch) (string, error) {
	if batch == nil {
		return "", fmt.Errorf("batch is nil")
	}

	var sb strings.Builder
	sb.WriteString("-- ScanDrix Idempotent Snowflake Sync Batch\n")
	sb.WriteString(fmt.Sprintf("-- Workspace ID: %s | Generated: %s\n", batch.WorkspaceID.String(), batch.GeneratedAt.Format(time.RFC3339)))
	sb.WriteString("BEGIN TRANSACTION;\n\n")

	// Helper for safe SQL string escaping
	esc := func(s string) string {
		clean := strings.ReplaceAll(s, "\x00", "")
		clean = strings.ReplaceAll(clean, "\\", "\\\\")
		return strings.ReplaceAll(clean, "'", "''")
	}

	// 1. Merge PRs
	if len(batch.PRs) > 0 {
		sb.WriteString("-- 1. MERGE INTO SCANDRIX_PRS\n")
		for _, pr := range batch.PRs {
			completedVal := "NULL"
			if pr.CompletedAt != nil {
				completedVal = fmt.Sprintf("'%s'::TIMESTAMP_TZ", pr.CompletedAt.Format(time.RFC3339))
			}

			sb.WriteString(fmt.Sprintf(`MERGE INTO SCANDRIX_PRS AS target
USING (
  SELECT '%s' AS id, '%s' AS workspace_id, '%s' AS repo_id, %d AS pr_number,
         '%s' AS title, '%s' AS author, '%s' AS state, %d AS additions,
         %d AS deletions, %d AS changed_files, %.2f AS cycle_time_seconds,
         %.2f AS review_latency_seconds, '%s'::TIMESTAMP_TZ AS created_at,
         %s AS completed_at
) AS src
ON target.id = src.id
WHEN MATCHED THEN
  UPDATE SET target.title = src.title, target.state = src.state, target.additions = src.additions,
             target.deletions = src.deletions, target.changed_files = src.changed_files,
             target.cycle_time_seconds = src.cycle_time_seconds, target.review_latency_seconds = src.review_latency_seconds,
             target.completed_at = src.completed_at, target.synced_at = CURRENT_TIMESTAMP()
WHEN NOT MATCHED THEN
  INSERT (id, workspace_id, repo_id, pr_number, title, author, state, additions, deletions, changed_files, cycle_time_seconds, review_latency_seconds, created_at, completed_at, synced_at)
  VALUES (src.id, src.workspace_id, src.repo_id, src.pr_number, src.title, src.author, src.state, src.additions, src.deletions, src.changed_files, src.cycle_time_seconds, src.review_latency_seconds, src.created_at, src.completed_at, CURRENT_TIMESTAMP());
`,
				esc(pr.ID), esc(pr.WorkspaceID), esc(pr.RepoID), pr.PRNumber,
				esc(pr.Title), esc(pr.Author), esc(pr.State), pr.Additions,
				pr.Deletions, pr.ChangedFiles, pr.CycleTimeSeconds,
				pr.ReviewLatencySeconds, pr.CreatedAt.Format(time.RFC3339),
				completedVal,
			))
		}
		sb.WriteString("\n")
	}

	// 2. Merge Findings
	if len(batch.Findings) > 0 {
		sb.WriteString("-- 2. MERGE INTO SCANDRIX_FINDINGS\n")
		for _, f := range batch.Findings {
			sb.WriteString(fmt.Sprintf(`MERGE INTO SCANDRIX_FINDINGS AS target
USING (
  SELECT '%s' AS id, '%s' AS workspace_id, '%s' AS review_id, '%s' AS rule_id,
         '%s' AS category, '%s' AS severity, '%s' AS file_path, %d AS line_number,
         '%s' AS status, %.4f AS confidence_score, '%s'::TIMESTAMP_TZ AS detected_at
) AS src
ON target.id = src.id
WHEN MATCHED THEN
  UPDATE SET target.status = src.status, target.confidence_score = src.confidence_score, target.synced_at = CURRENT_TIMESTAMP()
WHEN NOT MATCHED THEN
  INSERT (id, workspace_id, review_id, rule_id, category, severity, file_path, line_number, status, confidence_score, detected_at, synced_at)
  VALUES (src.id, src.workspace_id, src.review_id, src.rule_id, src.category, src.severity, src.file_path, src.line_number, src.status, src.confidence_score, src.detected_at, CURRENT_TIMESTAMP());
`,
				esc(f.ID), esc(f.WorkspaceID), esc(f.ReviewID), esc(f.RuleID),
				esc(f.Category), esc(f.Severity), esc(f.FilePath), f.LineNumber,
				esc(f.Status), f.ConfidenceScore, f.DetectedAt.Format(time.RFC3339),
			))
		}
		sb.WriteString("\n")
	}

	// 3. Merge DORA
	if len(batch.DORAMetrics) > 0 {
		sqlNullableString := func(p *string) string {
			if p == nil {
				return "NULL"
			}
			return fmt.Sprintf("'%s'", esc(*p))
		}
		sqlNullableFloat := func(p *float64, decimals int) string {
			if p == nil {
				return "NULL"
			}
			return fmt.Sprintf("%.*f", decimals, *p)
		}

		sb.WriteString("-- 3. MERGE INTO SCANDRIX_DORA_METRICS\n")
		for _, d := range batch.DORAMetrics {
			sb.WriteString(fmt.Sprintf(`MERGE INTO SCANDRIX_DORA_METRICS AS target
USING (
  SELECT '%s' AS workspace_id, '%s' AS period, %s AS deployment_frequency,
         %s AS lead_time_minutes, %s AS change_failure_rate,
         %s AS time_to_restore_minutes, '%s' AS rating, '%s'::TIMESTAMP_TZ AS computed_at
) AS src
ON target.workspace_id = src.workspace_id AND target.period = src.period
WHEN MATCHED THEN
  UPDATE SET target.deployment_frequency = src.deployment_frequency, target.lead_time_minutes = src.lead_time_minutes,
             target.change_failure_rate = src.change_failure_rate, target.time_to_restore_minutes = src.time_to_restore_minutes,
             target.rating = src.rating, target.computed_at = src.computed_at, target.synced_at = CURRENT_TIMESTAMP()
WHEN NOT MATCHED THEN
  INSERT (workspace_id, period, deployment_frequency, lead_time_minutes, change_failure_rate, time_to_restore_minutes, rating, computed_at, synced_at)
  VALUES (src.workspace_id, src.period, src.deployment_frequency, src.lead_time_minutes, src.change_failure_rate, src.time_to_restore_minutes, src.rating, src.computed_at, CURRENT_TIMESTAMP());
`,
				esc(d.WorkspaceID), esc(d.Period), sqlNullableString(d.DeploymentFrequency),
				sqlNullableFloat(d.LeadTimeMinutes, 2), sqlNullableFloat(d.ChangeFailureRate, 4),
				sqlNullableFloat(d.TimeToRestoreMinutes, 2), esc(d.Rating), d.ComputedAt.Format(time.RFC3339),
			))
		}
		sb.WriteString("\n")
	}

	// 4. Insert Token Usage
	if len(batch.TokenUsage) > 0 {
		sb.WriteString("-- 4. INSERT INTO SCANDRIX_TOKEN_USAGE\n")
		for _, u := range batch.TokenUsage {
			sb.WriteString(fmt.Sprintf(`INSERT INTO SCANDRIX_TOKEN_USAGE (workspace_id, task, model, prompt_tokens, completion_tokens, total_tokens, estimated_cost_usd, timestamp, synced_at)
VALUES ('%s', '%s', '%s', %d, %d, %d, %.6f, '%s'::TIMESTAMP_TZ, CURRENT_TIMESTAMP());
`,
				esc(u.WorkspaceID), esc(u.Task), esc(u.Model), u.PromptTokens, u.CompletionTokens, u.TotalTokens, u.EstimatedCostUSD, u.Timestamp.Format(time.RFC3339),
			))
		}
		sb.WriteString("\n")
	}

	sb.WriteString("COMMIT;\n")
	return sb.String(), nil
}

// ExportBatch generates and submits the batch to Snowflake.
func (d *SnowflakeDriver) ExportBatch(ctx context.Context, cfg *WarehouseConfig, batch *WarehouseBatch) (*ExportResult, error) {
	start := time.Now()
	res := &ExportResult{
		WarehouseType: WarehouseTypeSnowflake,
		ExecutedAt:    start,
		ExecutionLog:  make([]string, 0),
	}

	if cfg == nil {
		return res, fmt.Errorf("snowflake configuration is required")
	}
	if batch == nil {
		return res, fmt.Errorf("warehouse batch is nil")
	}

	sqlPayload, err := d.FormatBatchPayload(batch)
	if err != nil {
		return res, fmt.Errorf("failed to format Snowflake payload: %w", err)
	}

	res.PayloadBytes = int64(len(sqlPayload))
	res.ExecutionLog = append(res.ExecutionLog, fmt.Sprintf("Generated %d bytes of idempotent Snowflake SQL statements", res.PayloadBytes))
	res.ExecutionLog = append(res.ExecutionLog, fmt.Sprintf("Batch contains: %d PRs, %d Findings, %d DORA rows, %d Token usage rows",
		len(batch.PRs), len(batch.Findings), len(batch.DORAMetrics), len(batch.TokenUsage)))

	// Always validate account identifier before any export (even dry-run / passwordless stage)
	if strings.TrimSpace(cfg.SnowflakeAccount) != "" {
		if _, err := snowflakeStatementEndpoint(cfg.SnowflakeAccount); err != nil {
			return res, err
		}
	}

	// Check if live API submission is requested
	if cfg.SnowflakeAccount != "" && cfg.SnowflakePassword != "" {
		endpoint, err := snowflakeStatementEndpoint(cfg.SnowflakeAccount)
		if err != nil {
			return res, err
		}

		bodyMap := map[string]interface{}{
			"statement": sqlPayload,
			"warehouse": cfg.SnowflakeWarehouse,
			"database":  cfg.SnowflakeDatabase,
			"schema":    cfg.SnowflakeSchema,
			"role":      cfg.SnowflakeRole,
		}
		payloadBytes, mErr := json.Marshal(bodyMap)
		if mErr != nil {
			return res, fmt.Errorf("failed marshaling Snowflake request payload: %w", mErr)
		}

		req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewBuffer(payloadBytes))
		if reqErr != nil {
			return res, fmt.Errorf("failed creating Snowflake request: %w", reqErr)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+cfg.SnowflakePassword)
		req.Header.Set("User-Agent", "ScanDrix-Warehouse-Ingest/1.0")

		resp, doErr := d.httpClient.Do(req)
		if doErr != nil {
			res.ExecutionLog = append(res.ExecutionLog, fmt.Sprintf("Live HTTP dispatch failed: %v", doErr))
			return res, fmt.Errorf("snowflake live dispatch failed: %w", doErr)
		}
		defer resp.Body.Close()
		res.ExecutionLog = append(res.ExecutionLog, fmt.Sprintf("Dispatched to Snowflake SQL REST API (HTTP %d)", resp.StatusCode))
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			bodySnippet, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
			return res, fmt.Errorf("snowflake API returned error status %d: %s", resp.StatusCode, string(bodySnippet))
		}
		res.RecordsWritten = batch.TotalRecords()
		res.Success = true
		res.ExecutionDuration = time.Since(start)
		res.ExecutionLog = append(res.ExecutionLog, fmt.Sprintf("Ingestion completed successfully in %s", res.ExecutionDuration))
		return res, nil
	}

	res.DryRun = true
	res.Success = false
	res.RecordsWritten = 0
	res.ExecutionDuration = time.Since(start)
	res.ExecutionLog = append(res.ExecutionLog, "Dry-run only: Snowflake credentials missing; SQL payload generated but not transmitted")
	return res, nil
}
