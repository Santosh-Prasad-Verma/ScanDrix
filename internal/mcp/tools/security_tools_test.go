package tools

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/pkg/models"
)

type fakeSecurityMCPBackend struct {
	findings []SecurityFindingSummary
	scans    []SecurityScanSummary
	updated  *SecurityFindingSummary
	started  *SecurityScanSummary
}

func (f *fakeSecurityMCPBackend) ListSecurityFindings(_ context.Context, _ uuid.UUID, _ *uuid.UUID, _ string, focusMode bool, _ int) ([]SecurityFindingSummary, error) {
	if focusMode && len(f.findings) > 1 {
		return f.findings[:1], nil
	}
	return f.findings, nil
}
func (f *fakeSecurityMCPBackend) UpdateSecurityFinding(_ context.Context, _, findingID uuid.UUID, status, vexStatus, _ string) (*SecurityFindingSummary, error) {
	res := SecurityFindingSummary{ID: findingID.String(), Status: status, VEXStatus: vexStatus}
	f.updated = &res
	return &res, nil
}
func (f *fakeSecurityMCPBackend) ListSecurityScans(_ context.Context, _ uuid.UUID, _ int) ([]SecurityScanSummary, error) {
	return f.scans, nil
}
func (f *fakeSecurityMCPBackend) StartSecurityScan(_ context.Context, _, repoID uuid.UUID, mode string, maxUsd *float64, maxTokens *int64) (*SecurityScanSummary, error) {
	res := SecurityScanSummary{UUID: uuid.NewString(), RepositoryID: repoID.String(), Mode: mode, MaxUsd: maxUsd, MaxTokens: maxTokens, Status: "running"}
	f.started = &res
	return &res, nil
}

func TestSecurityMCPTools_AllFourToolsExecuteUnderTenantContext(t *testing.T) {
	backends := &LiveBackends{}
	fb := &fakeSecurityMCPBackend{
		findings: []SecurityFindingSummary{
			{ID: uuid.NewString(), Severity: "CRITICAL", Title: "SQLi", FilePath: "db.go"},
			{ID: uuid.NewString(), Severity: "LOW", Title: "Info", FilePath: "doc.go"},
		},
		scans: []SecurityScanSummary{{UUID: uuid.NewString(), Status: "completed"}},
	}
	backends.SetSecurity(fb)

	tools := GetSecurityToolsWithBackends(backends)
	byName := make(map[string]MCPTool, len(tools))
	for _, tl := range tools {
		byName[tl.Name] = tl
	}

	wsID := uuid.New()
	ctx := auth.WithAccountContext(context.Background(), &models.AccountProfile{
		ID:          uuid.New(),
		WorkspaceID: wsID,
		Role:        models.RoleAdmin,
	})
	ctx = auth.WithWorkspaceContext(ctx, wsID)

	listFindingsOut, err := byName["list_security_findings"].Handler(ctx, map[string]any{"focusMode": true})
	if err != nil {
		t.Fatalf("list_security_findings failed: %v", err)
	}
	lfMap := listFindingsOut.(map[string]any)
	if lfMap["count"].(int) != 1 || !lfMap["focusMode"].(bool) {
		t.Fatalf("expected 1 finding with focusMode=true, got %+v", lfMap)
	}

	fid := uuid.NewString()
	_, err = byName["update_security_finding"].Handler(ctx, map[string]any{
		"findingId": fid, "status": "DISMISSED", "vexStatus": "not_affected",
	})
	if err != nil || fb.updated == nil || fb.updated.VEXStatus != "not_affected" {
		t.Fatalf("update_security_finding failed: err=%v updated=%+v", err, fb.updated)
	}

	scansOut, err := byName["list_security_scans"].Handler(ctx, map[string]any{})
	if err != nil || scansOut.(map[string]any)["count"].(int) != 1 {
		t.Fatalf("list_security_scans failed: err=%v out=%+v", err, scansOut)
	}

	_, err = byName["start_security_scan"].Handler(ctx, map[string]any{
		"repositoryId": uuid.NewString(), "mode": "full", "maxUsd": 2.5, "maxTokens": float64(50000),
	})
	if err != nil || fb.started == nil || *fb.started.MaxUsd != 2.5 {
		t.Fatalf("start_security_scan failed: err=%v started=%+v", err, fb.started)
	}
}
