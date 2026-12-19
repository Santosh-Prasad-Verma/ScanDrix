package tools

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/auth"
)

// PlatformSuiteBackend serves Triage, Explain, Verify, and Scheduled Report queries via HTTP MCP.
type PlatformSuiteBackend interface {
	ListTriagePRsMCP(ctx context.Context, wsID uuid.UUID, stateFilter string, limit int) (any, error)
	GetTriageFocusMCP(ctx context.Context, wsID, userID uuid.UUID) (any, error)
	ListExplainSnapshotsMCP(ctx context.Context, wsID, repoID uuid.UUID, pullNumber int) (any, error)
	ListVerifyRunsMCP(ctx context.Context, wsID uuid.UUID, limit int) (any, error)
	RunNLReportMCP(ctx context.Context, wsID uuid.UUID, nlPrompt string) (any, error)
}

// SetPlatformSuite attaches the Triage/Explain/Verify/Reports backend onto LiveBackends.
func (b *LiveBackends) SetPlatformSuite(p PlatformSuiteBackend) {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.PlatformSuite = p
	b.mu.Unlock()
}

func (b *LiveBackends) getPlatformSuite() PlatformSuiteBackend {
	if b == nil {
		return nil
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.PlatformSuite
}

// GetPlatformSuiteToolsWithBackends registers Triage, Explain, Verify, and NL Reports MCP tools.
func GetPlatformSuiteToolsWithBackends(backends *LiveBackends) []MCPTool {
	return []MCPTool{
		{
			Name:        "list_triage_prs",
			Description: "List CodeRabbit Triage pull requests with Next-Action buckets and priority scores.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"state": map[string]string{"type": "string", "description": "open | closed | merged (default open)"},
					"limit": map[string]string{"type": "integer", "description": "Max PRs (default 30)"},
				},
			},
			Handler: func(ctx context.Context, args map[string]any) (any, error) {
				ps := backends.getPlatformSuite()
				if ps == nil {
					return map[string]any{"status": "unavailable", "reason": "platform_suite_backend_not_configured"}, nil
				}
				wsID, err := auth.WorkspaceFromContext(ctx)
				if err != nil || wsID == uuid.Nil {
					return nil, fmt.Errorf("unauthorized: workspace context required")
				}
				state, _ := args["state"].(string)
				limit := 30
				if v, ok := args["limit"].(float64); ok && v > 0 {
					limit = int(v)
				}
				return ps.ListTriagePRsMCP(ctx, wsID, state, limit)
			},
		},
		{
			Name:        "get_triage_focus",
			Description: "Get 30-day rolling Focus Lanes (Now / Next / Later) prioritized for the authenticated workspace user.",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
			Handler: func(ctx context.Context, _ map[string]any) (any, error) {
				ps := backends.getPlatformSuite()
				if ps == nil {
					return map[string]any{"status": "unavailable", "reason": "platform_suite_backend_not_configured"}, nil
				}
				wsID, err := auth.WorkspaceFromContext(ctx)
				if err != nil || wsID == uuid.Nil {
					return nil, fmt.Errorf("unauthorized: workspace context required")
				}
				profile, _ := auth.AccountProfileFromContext(ctx)
				var uid uuid.UUID
				if profile != nil {
					uid = profile.ID
				}
				return ps.GetTriageFocusMCP(ctx, wsID, uid)
			},
		},
		{
			Name:        "get_pr_explain_snapshots",
			Description: "List CodeRabbit Explain AST Change-Stack snapshots and summaries for a pull request.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"repositoryId": map[string]string{"type": "string", "description": "Tracked repository UUID"},
					"pullNumber":   map[string]string{"type": "integer", "description": "Pull request number"},
				},
				"required": []string{"repositoryId", "pullNumber"},
			},
			Handler: func(ctx context.Context, args map[string]any) (any, error) {
				ps := backends.getPlatformSuite()
				if ps == nil {
					return map[string]any{"status": "unavailable", "reason": "platform_suite_backend_not_configured"}, nil
				}
				wsID, err := auth.WorkspaceFromContext(ctx)
				if err != nil || wsID == uuid.Nil {
					return nil, fmt.Errorf("unauthorized: workspace context required")
				}
				rawRepo, _ := args["repositoryId"].(string)
				repoID, err := uuid.Parse(strings.TrimSpace(rawRepo))
				if err != nil || repoID == uuid.Nil {
					return nil, fmt.Errorf("valid repositoryId UUID required")
				}
				prNum := 0
				if v, ok := args["pullNumber"].(float64); ok {
					prNum = int(v)
				}
				return ps.ListExplainSnapshotsMCP(ctx, wsID, repoID, prNum)
			},
		},
		{
			Name:        "list_verify_runs",
			Description: "List CodeRabbit Verify autonomous browser QA runs and 10-outcome verdicts.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"limit": map[string]string{"type": "integer", "description": "Max runs (default 25)"},
				},
			},
			Handler: func(ctx context.Context, args map[string]any) (any, error) {
				ps := backends.getPlatformSuite()
				if ps == nil {
					return map[string]any{"status": "unavailable", "reason": "platform_suite_backend_not_configured"}, nil
				}
				wsID, err := auth.WorkspaceFromContext(ctx)
				if err != nil || wsID == uuid.Nil {
					return nil, fmt.Errorf("unauthorized: workspace context required")
				}
				limit := 25
				if v, ok := args["limit"].(float64); ok && v > 0 {
					limit = int(v)
				}
				return ps.ListVerifyRunsMCP(ctx, wsID, limit)
			},
		},
		{
			Name:        "run_nl_report",
			Description: "Execute an ad-hoc Natural-Language Analytics Report grouped by dimension/subgroup.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"prompt": map[string]string{"type": "string", "description": "Natural-language report query (e.g. 'PR reviews grouped by author and priority last 30d')"},
				},
				"required": []string{"prompt"},
			},
			Handler: func(ctx context.Context, args map[string]any) (any, error) {
				ps := backends.getPlatformSuite()
				if ps == nil {
					return map[string]any{"status": "unavailable", "reason": "platform_suite_backend_not_configured"}, nil
				}
				wsID, err := auth.WorkspaceFromContext(ctx)
				if err != nil || wsID == uuid.Nil {
					return nil, fmt.Errorf("unauthorized: workspace context required")
				}
				prompt, _ := args["prompt"].(string)
				if strings.TrimSpace(prompt) == "" {
					return nil, fmt.Errorf("prompt is required")
				}
				return ps.RunNLReportMCP(ctx, wsID, prompt)
			},
		},
	}
}
