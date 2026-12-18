package tools

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/auth"
)

type stubPlanningBackend struct {
	plans []CodingPlanSummary
}

func (s *stubPlanningBackend) ListCodingPlans(_ context.Context, _ uuid.UUID, _ int) ([]CodingPlanSummary, error) {
	return s.plans, nil
}

func (s *stubPlanningBackend) GetCodingPlan(_ context.Context, _ uuid.UUID, planID uuid.UUID) (*CodingPlanDetail, error) {
	return &CodingPlanDetail{
		Plan:            CodingPlanSummary{ID: planID.String(), Title: "Sample Plan", Status: "ready"},
		ActiveVersionID: uuid.NewString(),
		VersionNum:      1,
		ContentMarkdown: "# Architecture Plan",
	}, nil
}

func TestPlanningMCPTools_TenantAuthAndDispatch(t *testing.T) {
	backends := &LiveBackends{}
	toolList := GetPlanningToolsWithBackends(backends)
	if len(toolList) != 2 {
		t.Fatalf("expected 2 planning MCP tools, got %d", len(toolList))
	}

	wsID := uuid.New()
	ctx := auth.WithWorkspaceContext(context.Background(), wsID)

	// Unconfigured backend fails cleanly with status=unavailable for list_coding_plans
	res, err := toolList[0].Handler(ctx, map[string]any{})
	if err != nil {
		t.Fatalf("expected graceful unavailable response, got %v", err)
	}
	if m, ok := res.(map[string]any); !ok || m["status"] != "unavailable" {
		t.Fatalf("expected status=unavailable, got %+v", res)
	}

	// Attached backend serves real plan summaries and details
	planID := uuid.New()
	backends.SetPlanning(&stubPlanningBackend{
		plans: []CodingPlanSummary{{ID: planID.String(), Title: "Add OAuth PKCE", Status: "ready"}},
	})
	res, err = toolList[0].Handler(ctx, map[string]any{"limit": float64(10)})
	if err != nil {
		t.Fatalf("list_coding_plans failed: %v", err)
	}
	if _, ok := res.(map[string]any)["plans"]; !ok {
		t.Fatalf("expected plans array in response")
	}

	det, err := toolList[1].Handler(ctx, map[string]any{"planId": planID.String()})
	if err != nil {
		t.Fatalf("get_coding_plan failed: %v", err)
	}
	detail, ok := det.(*CodingPlanDetail)
	if !ok || !strings.Contains(detail.ContentMarkdown, "Architecture Plan") {
		t.Fatalf("unexpected plan detail: %+v", det)
	}
}
