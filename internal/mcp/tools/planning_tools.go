package tools

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/auth"
)

// CodingPlanSummary mirrors Coding Plans for IDE / Coding Agent MCP handoff consumption.
type CodingPlanSummary struct {
	ID              string  `json:"id"`
	RepositoryID    *string `json:"repositoryId,omitempty"`
	SourceKind      string  `json:"sourceKind"`
	Title           string  `json:"title"`
	Status          string  `json:"status"`
	ActiveVersionID *string `json:"activeVersionId,omitempty"`
	UpdatedAt       string  `json:"updatedAt"`
}

// CodingPlanDetail returns full active plan markdown/phases for `mcp_fetch` IDE handoffs.
type CodingPlanDetail struct {
	Plan            CodingPlanSummary `json:"plan"`
	ActiveVersionID string            `json:"activeVersionId,omitempty"`
	VersionNum      int               `json:"versionNum,omitempty"`
	BaseCommitSHA   string            `json:"baseCommitSha,omitempty"`
	ContentMarkdown string            `json:"contentMarkdown,omitempty"`
	PhasesJSON      any               `json:"phasesJson,omitempty"`
}

// PlanningBackend defines durable tenant-scoped Coding Plan queries for MCP tools.
type PlanningBackend interface {
	ListCodingPlans(ctx context.Context, wsID uuid.UUID, limit int) ([]CodingPlanSummary, error)
	GetCodingPlan(ctx context.Context, wsID, planID uuid.UUID) (*CodingPlanDetail, error)
}

// SetPlanning attaches the durable PlanningBackend to LiveBackends cleanly.
func (b *LiveBackends) SetPlanning(pl PlanningBackend) {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.Planning = pl
	b.mu.Unlock()
}

func (b *LiveBackends) getPlanning() PlanningBackend {
	if b == nil {
		return nil
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.Planning
}

// GetPlanningToolsWithBackends returns `list_coding_plans` and `get_coding_plan` MCP tools.
func GetPlanningToolsWithBackends(backends *LiveBackends) []MCPTool {
	return []MCPTool{
		{
			Name:        "list_coding_plans",
			Description: "List CodeRabbit Coding Plans created in the authenticated ScanDrix workspace.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"limit": map[string]string{"type": "integer", "description": "Maximum plans to return (default 30)"},
				},
			},
			Handler: func(ctx context.Context, args map[string]any) (any, error) {
				pl := backends.getPlanning()
				if pl == nil {
					return map[string]any{"status": "unavailable", "reason": "planning_backend_not_configured", "plans": []any{}}, nil
				}
				wsID, err := auth.WorkspaceFromContext(ctx)
				if err != nil || wsID == uuid.Nil {
					return nil, fmt.Errorf("unauthorized: workspace context required")
				}
				limit := 30
				if v, ok := args["limit"].(float64); ok && v > 0 {
					limit = int(v)
				}
				plans, err := pl.ListCodingPlans(ctx, wsID, limit)
				if err != nil {
					return nil, err
				}
				return map[string]any{"plans": plans}, nil
			},
		},
		{
			Name:        "get_coding_plan",
			Description: "Fetch a full ScanDrix Coding Plan and its active version phases for IDE or Coding Agent execution.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"planId": map[string]string{"type": "string", "description": "Coding Plan UUID"},
				},
				"required": []string{"planId"},
			},
			Handler: func(ctx context.Context, args map[string]any) (any, error) {
				pl := backends.getPlanning()
				if pl == nil {
					return nil, fmt.Errorf("planning backend unavailable")
				}
				wsID, err := auth.WorkspaceFromContext(ctx)
				if err != nil || wsID == uuid.Nil {
					return nil, fmt.Errorf("unauthorized: workspace context required")
				}
				rawID, _ := args["planId"].(string)
				planID, err := uuid.Parse(strings.TrimSpace(rawID))
				if err != nil || planID == uuid.Nil {
					return nil, fmt.Errorf("valid planId UUID required")
				}
				return pl.GetCodingPlan(ctx, wsID, planID)
			},
		},
	}
}
