// Copyright (c) ScanDrix Authors. All rights reserved.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package services

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/database"
	cmcontracts "github.com/scandrix/backend/internal/platform/domain/contracts"
	"github.com/scandrix/backend/internal/platform/domain/types"
	"github.com/scandrix/backend/internal/sandbox/previewdast"
	"github.com/scandrix/backend/internal/scan"
	"github.com/scandrix/backend/internal/security/threatmodel"
	"github.com/scandrix/backend/pkg/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeDeepScanStore struct {
	ledgerRecord   *database.RepositorySecurityLedgerRecord
	orgParams      map[string]json.RawMessage
	savedStatus    string
	savedCoverage  json.RawMessage
	savedThreat    json.RawMessage
	savedOutcome   json.RawMessage
	upsertedIssues []string
}

func (f *fakeDeepScanStore) GetSecurityScan(ctx context.Context, wsID, scanID uuid.UUID) (*database.SecurityScanRecord, error) {
	return &database.SecurityScanRecord{UUID: scanID.String(), Status: "running"}, nil
}

func (f *fakeDeepScanStore) UpdateSecurityScanResultWithThreatModel(
	ctx context.Context,
	wsID, scanID uuid.UUID,
	status string,
	commitSha *string,
	coverageJSON, threatModelJSON, outcomeJSON []byte,
	spendUsd float64,
	inputTokens, outputTokens int64,
	requests int,
	errMessage *string,
) error {
	f.savedStatus = status
	f.savedCoverage = append([]byte(nil), coverageJSON...)
	f.savedThreat = append([]byte(nil), threatModelJSON...)
	f.savedOutcome = append([]byte(nil), outcomeJSON...)
	return nil
}

func (f *fakeDeepScanStore) UpsertSecurityScanIssue(
	ctx context.Context,
	wsID, repoID, scanID uuid.UUID,
	title, description, filePath string,
	startLine, endLine int,
	severity, category, remediation, fingerprint string,
	metadataJSON []byte,
) error {
	f.upsertedIssues = append(f.upsertedIssues, fmt.Sprintf("%s:%s", filePath, title))
	return nil
}

func (f *fakeDeepScanStore) GetOrganizationParameter(ctx context.Context, wsID uuid.UUID, key string) (*models.OrganizationParameter, error) {
	if f.orgParams != nil {
		if raw, ok := f.orgParams[key]; ok {
			return &models.OrganizationParameter{
				WorkspaceID: wsID,
				ConfigKey:   key,
				ConfigValue: raw,
			}, nil
		}
	}
	return nil, nil
}

func (f *fakeDeepScanStore) GetRepositorySecurityLedger(ctx context.Context, wsID, repoID uuid.UUID) (*database.RepositorySecurityLedgerRecord, error) {
	return f.ledgerRecord, nil
}

func (f *fakeDeepScanStore) UpsertRepositorySecurityLedger(
	ctx context.Context,
	wsID, repoID, scanID uuid.UUID,
	targetKey string,
	threatModelJSON, coverageLedgerJSON []byte,
) error {
	f.ledgerRecord = &database.RepositorySecurityLedgerRecord{
		WorkspaceID:    wsID,
		RepositoryID:   repoID,
		TargetKey:      targetKey,
		ThreatModel:    append([]byte(nil), threatModelJSON...),
		CoverageLedger: append([]byte(nil), coverageLedgerJSON...),
	}
	return nil
}

type fakeSCMAdapter struct {
	cmcontracts.ICodeManagementService
	tree  []*types.TreeItem
	files map[string]*types.RepositoryFile
}

func (a *fakeSCMAdapter) GetRepositoryTree(ctx context.Context, orgData types.OrganizationAndTeamData, repoName string) ([]*types.TreeItem, error) {
	return a.tree, nil
}

func (a *fakeSCMAdapter) GetRepositoryContentBatch(ctx context.Context, orgData types.OrganizationAndTeamData, repo types.RepositoryDescriptor, files []string, ref string) (map[string]*types.RepositoryFile, error) {
	out := make(map[string]*types.RepositoryFile, len(files))
	for _, f := range files {
		if rf, ok := a.files[f]; ok {
			out[f] = rf
		}
	}
	return out, nil
}

func TestExecuteDeepSecurityScan_DerivesThreatModelAndAdvancesIncrementalCoverage(t *testing.T) {
	wsID := uuid.New()
	repoID := uuid.New()
	scan1 := uuid.New()
	scan2 := uuid.New()

	// Build >120 files so alphabetical truncation would miss zzz/webhook_handler.go
	tree := make([]*types.TreeItem, 0, 125)
	fileMap := make(map[string]*types.RepositoryFile, 125)
	for i := 0; i < 122; i++ {
		p := fmt.Sprintf("pkg/util/helper_%03d.go", i)
		sha := fmt.Sprintf("sha-%03d", i)
		tree = append(tree, &types.TreeItem{Path: p, Type: "blob", SHA: sha})
		fileMap[p] = &types.RepositoryFile{Path: p, Content: "package util\nfunc F() {}\n", SHA: sha}
	}
	// Critical late-alphabetical files that static alphabetical 120-file truncation used to skip
	highRiskPaths := []struct {
		path string
		body string
	}{
		{
			path: "zzz/auth/jwt_guard.go",
			body: "package auth\nconst secretKey = \"unsafe_literal_secret_token_for_testing_12345\"\nfunc Handle() { _ = secretKey }\n",
		},
		{
			path: "zzz/api/webhook_handler.go",
			body: "package api\nfunc Webhook() { http.Get(\"https://example.com\") }\n",
		},
		{
			path: "zzz/db/repo_query.go",
			body: "package db\nfunc Q(u string) { _ = \"SELECT * FROM users WHERE name = \" + u }\n",
		},
	}
	for _, hr := range highRiskPaths {
		tree = append(tree, &types.TreeItem{Path: hr.path, Type: "blob", SHA: "sha-hr"})
		fileMap[hr.path] = &types.RepositoryFile{Path: hr.path, Content: hr.body, SHA: "sha-hr"}
	}

	store := &fakeDeepScanStore{}
	adapter := &fakeSCMAdapter{tree: tree, files: fileMap}
	scmCtx := &ResolvedSCMContext{
		Tracked:    &models.TrackedRepository{DefaultBranch: "main"},
		Descriptor: types.RepositoryDescriptor{FullName: "acme/scandrix-test"},
		Adapter:    adapter,
	}

	// Run 1: incremental (120 limit out of 125 files). Risk ranking must select zzz/* auth/api/db files immediately!
	executeDeepSecurityScanWithContext(
		context.Background(), store, scmCtx, nil,
		wsID, repoID, scan1, "incremental", nil, nil, nil,
	)

	assert.Equal(t, "completed", store.savedStatus)
	require.NotEmpty(t, store.savedThreat)
	require.NotNil(t, store.ledgerRecord)
	assert.Contains(t, store.upsertedIssues, "zzz/auth/jwt_guard.go:Hardcoded Secret Detected")
	assert.Contains(t, store.upsertedIssues, "zzz/db/repo_query.go:Potential SQL Injection via String Concatenation")

	var report threatmodel.ThreatModelReport
	require.NoError(t, json.Unmarshal(store.savedThreat, &report))
	assert.Equal(t, "acme/scandrix-test", report.TargetKey)
	assert.NotEmpty(t, report.AttackSurface)

	var covTelemetry map[string]any
	require.NoError(t, json.Unmarshal(store.savedCoverage, &covTelemetry))
	assert.EqualValues(t, 125, covTelemetry["unitsTotal"])
	assert.EqualValues(t, 5, covTelemetry["pendingAfterLimit"])

	var outcomeMap map[string]any
	require.NoError(t, json.Unmarshal(store.savedOutcome, &outcomeMap))
	assert.Equal(t, "no_llm_gateway_configured", outcomeMap["llmAuditUnavailableReason"])

	// Run 2: ledger must have persisted entries and surface both covered + uncovered counts cleanly
	var persistedLedger scan.RepoCoverageLedger
	require.NoError(t, json.Unmarshal(store.ledgerRecord.CoverageLedger, &persistedLedger))
	plan := persistedLedger.SelectNextScanCandidates([]scan.RepoFileCandidate{
		{Path: "pkg/util/helper_119.go", BlobSHA: "sha-119"},
		{Path: "zzz/auth/jwt_guard.go", BlobSHA: "sha-hr"},
	}, 2, false)
	assert.Equal(t, 2, plan.TotalCodeFiles)

	// Run 2 executes cleanly using hydrated baseline without panicking or losing findings
	executeDeepSecurityScanWithContext(
		context.Background(), store, scmCtx, nil,
		wsID, repoID, scan2, "incremental", nil, nil, nil,
	)
	assert.Equal(t, "completed", store.savedStatus)
}

func TestExecuteDeepSecurityScan_OptionalAllowlistedPreviewDASTWiring(t *testing.T) {
	prevFactory := newPreviewDASTRunner
	defer func() { newPreviewDASTRunner = prevFactory }()

	newPreviewDASTRunner = func() *previewdast.Runner {
		return previewdast.NewRunner(previewdast.Config{
			Enabled:           true,
			AllowLocalPreview: true,
			LookPathFn:        func(s string) (string, error) { return "/usr/bin/" + s, nil },
			ExecFn: func(_ context.Context, _ string, _ []string) ([]byte, []byte, int, error) {
				return []byte(`{"findings":[{"title":"Open Redirect on /login","description":"Unvalidated next param","severity":"HIGH","endpoint":"/login","cwe":"CWE-601"}]}`), nil, 0, nil
			},
		})
	}

	wsID := uuid.New()
	repoID := uuid.New()
	scanID := uuid.New()
	store := &fakeDeepScanStore{
		orgParams: map[string]json.RawMessage{
			"dast_preview_config": json.RawMessage(`{"enabled":true,"authorized":true,"targetUrl":"http://127.0.0.1:8080","allowedTargets":["http://127.0.0.1:8080"],"scanMode":"quick"}`),
		},
	}
	adapter := &fakeSCMAdapter{
		tree: []*types.TreeItem{{Path: "main.go", Type: "blob", SHA: "sha-main"}},
		files: map[string]*types.RepositoryFile{
			"main.go": {Path: "main.go", Content: "package main\nfunc main() {}\n"},
		},
	}
	scmCtx := &ResolvedSCMContext{
		Adapter: adapter,
		Tracked: &models.TrackedRepository{DefaultBranch: "main"},
		Descriptor: types.RepositoryDescriptor{
			FullName: "acme/preview-app",
		},
	}

	executeDeepSecurityScanWithContext(
		context.Background(), store, scmCtx, nil,
		wsID, repoID, scanID, "quick", nil, nil, nil,
	)

	assert.Equal(t, "completed", store.savedStatus)
	assert.Contains(t, store.upsertedIssues, "/login:Open Redirect on /login")
	var outcome map[string]any
	require.NoError(t, json.Unmarshal(store.savedOutcome, &outcome))
	assert.Equal(t, "completed", outcome["dastStatus"])
	assert.EqualValues(t, 1, outcome["dastFindings"])
}
