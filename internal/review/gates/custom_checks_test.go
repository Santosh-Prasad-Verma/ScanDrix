package gates_test

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/review/gates"
	"github.com/scandrix/backend/pkg/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type spyStatusPoster struct {
	published []string
}

func (s *spyStatusPoster) PublishCommitStatus(_ context.Context, _ models.SCMProvider, _, _, _, name, _ string) error {
	s.published = append(s.published, name)
	return nil
}

func TestCustomPreMergeChecks_ParseEvaluateOverrideAndInconclusive(t *testing.T) {
	ctx := context.Background()
	files := map[string][]byte{
		".scandrix/pre-merge-checks/soc2-auth.md":     []byte("---\nname: SOC2 Auth Policy\nmode: enforce\napply_to:\n  - internal/auth/**\n---\nVerify MFA and RBAC guards remain intact on auth routes."),
		".scandrix/pre-merge-checks/tests-check.yaml": []byte("name: Test Coverage Check\nmode: enforce\ncriteria: PR must have unit tests for changed handlers.\n"),
	}

	defs, err := gates.ParseCustomCheckFiles(files)
	require.NoError(t, err)
	require.Len(t, defs, 2)

	ovStore := gates.NewMemCheckOverrideStore()
	wsID := uuid.New()
	checkName, reason, ok := gates.ParseCheckOverrideComment("[IGNORED] SOC2 Auth Policy: Hotfix pre-approved by security team")
	require.True(t, ok)
	require.NoError(t, ovStore.UpsertOverride(ctx, gates.CustomCheckOverride{
		WorkspaceID:   wsID,
		RepoNamespace: "acme/api",
		PullNumber:    14,
		CheckName:     checkName,
		Reason:        reason,
		Actor:         "sec-lead",
	}))

	poster := &spyStatusPoster{}
	eng := gates.NewEngine(nil, gates.NewSCMCheckPublisher(nil, nil, poster, nil))

	results, err := eng.EvaluateCustomChecks(ctx, defs, gates.CustomCheckInput{
		WorkspaceID:   wsID,
		RepositoryID:  "repo-1",
		RepoNamespace: "acme/api",
		PullNumber:    14,
		HeadSHA:       "sha-999",
		Provider:      models.ProviderGitLab,
		ChangedFiles:  []string{"internal/auth/login.go"},
	}, ovStore, nil, nil)
	require.NoError(t, err)
	require.Len(t, results, 2)

	var soc2Res, testRes gates.CustomCheckResult
	for _, r := range results {
		switch r.Name {
		case "SOC2 Auth Policy":
			soc2Res = r
		case "Test Coverage Check":
			testRes = r
		}
	}
	assert.True(t, soc2Res.Ignored)
	assert.Equal(t, gates.CustomCheckPassed, soc2Res.Status)
	assert.Equal(t, "Check / SOC2 Auth Policy", soc2Res.CheckRunName)
	assert.Equal(t, gates.CustomCheckError, testRes.Status)
	assert.Contains(t, poster.published, "Check / SOC2 Auth Policy")
	assert.Contains(t, poster.published, "Check / Test Coverage Check")

	// When natural-language check hits judge error or missing judge -> strictly inconclusive
	resultsErr, err := eng.EvaluateCustomChecks(ctx, []gates.CustomCheckDefinition{
		{Name: "Architecture Boundary", Mode: gates.ModeWarn, Criteria: "Ensure clean hexagonal ports separation"},
	}, gates.CustomCheckInput{
		WorkspaceID:   wsID,
		RepoNamespace: "acme/api",
		PullNumber:    15,
		ChangedFiles:  []string{"cmd/api/main.go"},
	}, nil, func(_ context.Context, _ gates.CustomCheckDefinition, _ gates.CustomCheckInput) (gates.CustomCheckStatus, string, error) {
		return "", "", errors.New("model timeout")
	}, nil)
	require.NoError(t, err)
	require.Len(t, resultsErr, 1)
	assert.Equal(t, gates.CustomCheckInconclusive, resultsErr[0].Status)
}
