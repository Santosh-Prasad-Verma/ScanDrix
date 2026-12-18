package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/verify"
)

// runVerifyCmd implements `scandrix verify` for Local CLI Playwright/FFmpeg execution
// against a local dev server URL while persisting redacted run/scenario telemetry to ScanDrix.
func runVerifyCmd(args []string) int {
	fs := flag.NewFlagSet("verify", flag.ContinueOnError)
	var (
		targetURL  string
		repoIDStr  string
		envIDStr   string
		branch     string
		commitSHA  string
		budget     int
		headless   bool
		format     string
		apiURL     string
		caCertPath string
		token      string
		stepURL    string
	)
	fs.StringVar(&targetURL, "target-url", "", "Target local application URL (e.g. http://localhost:3000)")
	fs.StringVar(&repoIDStr, "repository-id", "", "ScanDrix repository UUID")
	fs.StringVar(&envIDStr, "environment-id", "", "Coding environment UUID")
	fs.StringVar(&branch, "branch", "main", "Git branch name")
	fs.StringVar(&commitSHA, "commit", "local-cli", "Commit SHA")
	fs.StringVar(&stepURL, "path", "/", "URL path to verify when running ad-hoc scenario")
	fs.IntVar(&budget, "budget", 50, "QA Action Budget limit")
	fs.BoolVar(&headless, "headless", true, "Run browser headless")
	fs.StringVar(&format, "format", "text", "text | json")
	fs.StringVar(&apiURL, "api-url", strings.TrimSpace(os.Getenv("SCANDRIX_API_URL")), "API base URL")
	fs.StringVar(&caCertPath, "ca-cert", "", "Optional custom CA PEM bundle path")
	fs.StringVar(&token, "token", strings.TrimSpace(os.Getenv("SCANDRIX_TOKEN")), "Bearer JWT")

	if err := fs.Parse(args); err != nil {
		return 1
	}
	if strings.TrimSpace(targetURL) == "" {
		fmt.Fprintln(os.Stderr, "Error: --target-url is required (e.g. --target-url http://localhost:3000)")
		return 1
	}
	validatedURL, resolvedToken, httpClient, err := resolveAPIURLAndToken(apiURL, token, caCertPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Invalid API configuration: %v\n", err)
		return 1
	}
	apiURL = validatedURL
	token = resolvedToken

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Build ad-hoc scenario directly; if API credentials + repoID are supplied, also persist to Verify API.
	sc := verify.VerifyScenario{
		ID:         uuid.New(),
		Title:      "CLI Verify " + stepURL,
		Goal:       "Verify target URL responds cleanly without HTTP 5xx errors or missing landmarks.",
		Steps:      []verify.JourneyStep{{Action: "goto", URL: stepURL}, {Action: "snapshot"}},
		Assertions: []string{"No HTTP 5xx errors"},
		Origin:     "user_added",
		ActiveOnPR: true,
	}

	out := verify.ExecuteScenarioLocalPlaywright(ctx, verify.PlaywrightExecutionConfig{
		TargetBaseURL: targetURL,
		Headless:      headless,
		ActionBudget:  budget,
	}, uuid.Nil, uuid.New(), uuid.New(), sc)

	// Persist local_cli run + scenario execution when authenticated against ScanDrix API.
	if token != "" && repoIDStr != "" && envIDStr != "" && httpClient != nil {
		_ = persistLocalVerifyRun(ctx, httpClient, apiURL, token, repoIDStr, envIDStr, commitSHA, budget, sc, out)
	}

	if format == "json" {
		enc, _ := json.MarshalIndent(out, "", "  ")
		fmt.Println(string(enc))
	} else {
		fmt.Printf("ScanDrix Verify [%s] (%d/%d actions): %s\n", out.Outcome, out.ActionsUsed, budget, out.Summary)
	}

	if out.Outcome == verify.OutcomeBugs || out.Outcome == verify.OutcomeFailed || out.Outcome == verify.OutcomeBlockers {
		return 2
	}
	return 0
}

func persistLocalVerifyRun(
	ctx context.Context,
	client *http.Client,
	apiURL, token, repoID, envID, commitSHA string,
	budget int,
	sc verify.VerifyScenario,
	out verify.PlaywrightRunOutput,
) error {
	createBody, _ := json.Marshal(map[string]any{
		"repository_id":       repoID,
		"environment_id":      envID,
		"run_type":            "local_cli",
		"commit_sha":          commitSHA,
		"trigger_source":      "cli",
		"action_budget_limit": budget,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiURL+"/api/verify/runs", bytes.NewReader(createBody))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("create run status %d", resp.StatusCode)
	}
	var created struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(raw, &created) != nil || created.ID == "" {
		return nil
	}

	execPayload := map[string]any{
		"finish_stage": true,
		"execution": map[string]any{
			"scenario_id":           sc.ID.String(),
			"outcome":               out.Outcome,
			"run_summary":           out.Summary,
			"fix_prompt_md":         out.FixPromptMD,
			"actions_used":          out.ActionsUsed,
			"timeline_markers_json": out.Markers,
			"api_requests_json":     out.HTTPTraces,
		},
	}
	if out.FindingType != "" && out.FindingTitle != "" {
		execPayload["finding"] = map[string]any{
			"scope_kind":    "repository_journey",
			"finding_type":  out.FindingType,
			"title":         out.FindingTitle,
			"description":   out.Summary,
			"actual_behavior": out.ActualResult,
		}
	}
	execBytes, _ := json.Marshal(execPayload)
	eReq, err := http.NewRequestWithContext(ctx, http.MethodPost, apiURL+"/api/verify/runs/"+created.ID+"/executions", bytes.NewReader(execBytes))
	if err != nil {
		return err
	}
	eReq.Header.Set("Content-Type", "application/json")
	eReq.Header.Set("Authorization", "Bearer "+token)
	eResp, err := client.Do(eReq)
	if err == nil {
		eResp.Body.Close()
	}
	return err
}
