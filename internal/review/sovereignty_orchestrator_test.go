package review_test

import (
	"context"
	"encoding/json"
	"io"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/enterprise/retention"
	"github.com/scandrix/backend/internal/llm"
	"github.com/scandrix/backend/internal/review"
	"github.com/scandrix/backend/internal/rules"
	"github.com/scandrix/backend/pkg/models"
	"github.com/stretchr/testify/require"
)

type spyRetentionPurger struct {
	calledFor []uuid.UUID
}

func (p *spyRetentionPurger) PurgeWorkspaceImmediate(_ context.Context, wsID uuid.UUID) (retention.PurgeSummary, error) {
	p.calledFor = append(p.calledFor, wsID)
	return retention.PurgeSummary{ReviewArtifactsDeleted: 1}, nil
}

type spyArtifactDriver struct {
	uploaded []string
}

func (s *spyArtifactDriver) UploadArtifact(_ context.Context, _, _, filename string, _ io.Reader) (string, error) {
	s.uploaded = append(s.uploaded, filename)
	return "ok", nil
}

func (s *spyArtifactDriver) DownloadArtifact(_ context.Context, _, _ string) ([]byte, error) {
	return nil, nil
}

type spySovereigntyParamReader struct {
	raw json.RawMessage
}

func (s *spySovereigntyParamReader) GetOrganizationParameter(_ context.Context, wsID uuid.UUID, key string) (*models.OrganizationParameter, error) {
	if key != "data_sovereignty_config" {
		return nil, nil
	}
	return &models.OrganizationParameter{
		WorkspaceID: wsID,
		ConfigKey:   key,
		ConfigValue: s.raw,
		IsActive:    true,
	}, nil
}

func TestOrchestrator_ZeroDiffRetentionSkipsArtifactUpload(t *testing.T) {
	ctx := context.Background()
	evaluator, _ := rules.NewEvaluator(rules.DefaultCatalog())
	gw := llm.NewGateway("", "", "", "")
	spyStorage := &spyArtifactDriver{}

	orch := review.NewOrchestrator(nil, gw, spyStorage, evaluator)
	spyPurger := &spyRetentionPurger{}
	orch.SetRetentionPurger(spyPurger)
	orch.SetSCMPublisher(&mockSCMPublisher{})
	orch.SetOrgParamReader(&spySovereigntyParamReader{
		raw: json.RawMessage(`{"region":"eu-central-1","strictGdpr":true,"zeroDiffRetention":true,"privateVpcOnly":false}`),
	})

	wsID := uuid.New()
	err := orch.ProcessReview(ctx, review.ExecutionTask{
		ReviewID:      uuid.New(),
		WorkspaceID:   wsID,
		RepositoryID:  uuid.New(),
		RepoNamespace: "acme/core",
		PullNumber:    11,
		Title:         "Enforce residency",
		RawDiff:       "diff --git a/main.go b/main.go\n+package main\n",
		CheckRunID:    9,
	})
	require.NoError(t, err)
	require.Equal(t, []uuid.UUID{wsID}, spyPurger.calledFor, "zeroDiffRetention=true must trigger PurgeWorkspaceImmediate on review completion")
	for _, uploadedName := range spyStorage.uploaded {
		require.NotContains(t, uploadedName, ".diff", "zeroDiffRetention=true must prevent archiving raw PR diffs")
	}

	// Control run with zeroDiffRetention=false uploads pr-12.diff normally.
	spyStorageControl := &spyArtifactDriver{}
	spyPurgerControl := &spyRetentionPurger{}
	orchControl := review.NewOrchestrator(nil, gw, spyStorageControl, evaluator)
	orchControl.SetRetentionPurger(spyPurgerControl)
	orchControl.SetSCMPublisher(&mockSCMPublisher{})
	orchControl.SetOrgParamReader(&spySovereigntyParamReader{
		raw: json.RawMessage(`{"region":"us-east-1","strictGdpr":false,"zeroDiffRetention":false,"privateVpcOnly":false}`),
	})
	err = orchControl.ProcessReview(ctx, review.ExecutionTask{
		ReviewID:      uuid.New(),
		WorkspaceID:   uuid.New(),
		RepositoryID:  uuid.New(),
		RepoNamespace: "acme/core",
		PullNumber:    12,
		Title:         "Normal retention",
		RawDiff:       "diff --git a/main.go b/main.go\n+package main\n",
		CheckRunID:    10,
	})
	require.NoError(t, err)
	require.Contains(t, spyStorageControl.uploaded, "pr-12.diff")
}
