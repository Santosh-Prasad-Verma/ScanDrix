package review

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	harnessContracts "github.com/scandrix/backend/internal/agentharness/contracts"
	"github.com/scandrix/backend/internal/llm"
	"github.com/scandrix/backend/internal/review/agentcore"
	"github.com/scandrix/backend/pkg/models"
)

type stubOrgParamReader struct {
	params map[string]*models.OrganizationParameter
}

func (s *stubOrgParamReader) GetOrganizationParameter(_ context.Context, _ uuid.UUID, key string) (*models.OrganizationParameter, error) {
	if s.params == nil {
		return nil, nil
	}
	return s.params[key], nil
}

type stubRepoSettingsReader struct {
	settings models.RepositoryReviewSettings
}

func (s *stubRepoSettingsReader) GetRepositoryReviewSettings(_ context.Context, _, _ uuid.UUID) (models.RepositoryReviewSettings, error) {
	return s.settings, nil
}

type staticAgentRunner struct {
	fn func(ctx context.Context, spec harnessContracts.AgentSpec, input harnessContracts.AgentRunInput, toolCtx harnessContracts.ToolContext) (*harnessContracts.RunState, error)
}

func (r *staticAgentRunner) Run(ctx context.Context, spec harnessContracts.AgentSpec, input harnessContracts.AgentRunInput, toolCtx harnessContracts.ToolContext) (*harnessContracts.RunState, error) {
	return r.fn(ctx, spec, input, toolCtx)
}

func TestShouldAutoApproveCleanPRs_HierarchyAndDefaults(t *testing.T) {
	ctx := context.Background()
	wsID := uuid.New()

	baseSettings, err := models.DecodeRepositoryReviewSettings(nil, true)
	require.NoError(t, err)

	assert.False(t, ShouldAutoApproveCleanPRs(ctx, nil, wsID, baseSettings), "default with no config must not auto-approve")

	orgEnabledPayload, _ := json.Marshal(map[string]any{"auto_approve_clean_prs": true})
	orgReader := &stubOrgParamReader{
		params: map[string]*models.OrganizationParameter{
			"review_parameters": {ConfigValue: orgEnabledPayload},
		},
	}
	assert.True(t, ShouldAutoApproveCleanPRs(ctx, orgReader, wsID, baseSettings), "workspace opt-in should apply when repo leaves approval unset")

	repoDisabled, _ := models.DecodeRepositoryReviewSettings(nil, true, []byte(`{"pullRequestApprovalActive": false}`))
	assert.False(t, ShouldAutoApproveCleanPRs(ctx, orgReader, wsID, repoDisabled), "explicit repo false must override workspace true")

	repoEnabled, _ := models.DecodeRepositoryReviewSettings(nil, true, []byte(`{"pullRequestApprovalActive": true}`))
	assert.True(t, ShouldAutoApproveCleanPRs(ctx, nil, wsID, repoEnabled), "explicit repo true must enable auto-approval")
}

func TestReviewVerdict_CleanDefaultVsExplicitApproval(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("OPENROUTER_API_KEY", "")
	t.Setenv("API_AGENT_REVIEW_ENABLED", "false")
	t.Setenv("SCANDRIX_BEHAVIOR_SUMMARY_ENABLED", "false")

	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id":"cmpl-clean",
			"model":"gpt-5-mini",
			"choices":[{"index":0,"message":{"role":"assistant","content":"{\"summary\":\"Clean change.\",\"review_verdict\":\"COMMENT\",\"findings\":[]}"},"finish_reason":"stop"}],
			"usage":{"prompt_tokens":12,"completion_tokens":8,"total_tokens":20}
		}`))
	}))
	defer llmSrv.Close()

	gw := llm.NewGateway("", "", "", llmSrv.URL)
	rawDiff := "diff --git a/pkg/ok.go b/pkg/ok.go\n--- a/pkg/ok.go\n+++ b/pkg/ok.go\n@@ -1 +1,2 @@\n package ok\n+func Helper() {}\n"

	// 1. Default settings: clean PR submits COMMENT (never APPROVE) and attaches Review Evidence.
	orchDefault := NewOrchestrator(nil, gw, nil, nil)
	defaultSettings, _ := models.DecodeRepositoryReviewSettings(nil, true)
	orchDefault.settingsReader = &stubRepoSettingsReader{settings: defaultSettings}
	pubDefault := &botSkipStickyPublisherSpy{}
	orchDefault.SetSCMPublisher(pubDefault)

	err := orchDefault.ProcessReview(context.Background(), ExecutionTask{
		ReviewID:      uuid.New(),
		WorkspaceID:   uuid.New(),
		RepositoryID:  uuid.New(),
		RepoNamespace: "acme/core",
		PullNumber:    101,
		Title:         "Add clean helper",
		HeadSHA:       "clean111",
		Author:        "dev",
		CheckRunID:    501,
		RawDiff:       rawDiff,
		Manual:        true,
		Provider:      models.ProviderGitHub,
	})
	require.NoError(t, err)
	require.Len(t, pubDefault.submittedReviews, 1)
	assert.Equal(t, "COMMENT", pubDefault.submittedReviews[0].Event)
	assert.NotContains(t, pubDefault.submittedReviews[0].Body, "Drixy Approved")
	require.NotEmpty(t, pubDefault.updatedComments)
	sticky := pubDefault.updatedComments[len(pubDefault.updatedComments)-1]
	assert.Contains(t, sticky, "Review Evidence & Verdict Audit")
	assert.Contains(t, sticky, "Comment-Only (Passed)")
	assert.Contains(t, sticky, "| Model Used |")
	assert.NotContains(t, sticky, "none / deterministic")
	require.Len(t, pubDefault.updatedCheckRuns, 1)
	assert.Equal(t, "success", pubDefault.updatedCheckRuns[0].Conclusion)

	// 2. Explicit opt-in with semantic analysis & full coverage: submits APPROVE.
	orchOptIn := NewOrchestrator(nil, gw, nil, nil)
	optInSettings, _ := models.DecodeRepositoryReviewSettings(nil, true, []byte(`{"pullRequestApprovalActive": true}`))
	orchOptIn.settingsReader = &stubRepoSettingsReader{settings: optInSettings}
	pubOptIn := &botSkipStickyPublisherSpy{}
	orchOptIn.SetSCMPublisher(pubOptIn)

	err = orchOptIn.ProcessReview(context.Background(), ExecutionTask{
		ReviewID:      uuid.New(),
		WorkspaceID:   uuid.New(),
		RepositoryID:  uuid.New(),
		RepoNamespace: "acme/core",
		PullNumber:    102,
		Title:         "Opt-in clean helper",
		HeadSHA:       "clean222",
		Author:        "dev",
		CheckRunID:    502,
		RawDiff:       rawDiff,
		Manual:        true,
		Provider:      models.ProviderGitHub,
	})
	require.NoError(t, err)
	require.Len(t, pubOptIn.submittedReviews, 1)
	assert.Equal(t, "APPROVE", pubOptIn.submittedReviews[0].Event)
	assert.Contains(t, pubOptIn.submittedReviews[0].Body, "Drixy Approved")
}

func TestReviewVerdict_LowCoverageAndStaticOnlyBlockApprovalEvenWhenOptedIn(t *testing.T) {
	t.Setenv("SCANDRIX_BEHAVIOR_SUMMARY_ENABLED", "false")
	rawDiff := "diff --git a/auth/session.go b/auth/session.go\n--- a/auth/session.go\n+++ b/auth/session.go\n@@ -1 +1,2 @@\n package auth\n+func ValidateSession() bool { return true }\n"
	optInSettings, _ := models.DecodeRepositoryReviewSettings(nil, true, []byte(`{"pullRequestApprovalActive": true}`))

	// 1. AgentRunner runs but leaves diff files untouched -> LowCoverage blocks APPROVE.
	orchLowCov := NewOrchestrator(nil, nil, nil, nil)
	orchLowCov.settingsReader = &stubRepoSettingsReader{settings: optInSettings}
	orchLowCov.SetAgentRunner(&staticAgentRunner{
		fn: func(_ context.Context, _ harnessContracts.AgentSpec, _ harnessContracts.AgentRunInput, _ harnessContracts.ToolContext) (*harnessContracts.RunState, error) {
			return &harnessContracts.RunState{Status: harnessContracts.StatusCompleted}, nil
		},
	})
	pubLowCov := &botSkipStickyPublisherSpy{}
	orchLowCov.SetSCMPublisher(pubLowCov)

	err := orchLowCov.ProcessReview(context.Background(), ExecutionTask{
		ReviewID:      uuid.New(),
		WorkspaceID:   uuid.New(),
		RepositoryID:  uuid.New(),
		RepoNamespace: "acme/auth",
		PullNumber:    201,
		HeadSHA:       "cov111",
		Author:        "dev",
		CheckRunID:    601,
		RawDiff:       rawDiff,
		Manual:        true,
		Provider:      models.ProviderGitHub,
	})
	require.NoError(t, err)
	require.Len(t, pubLowCov.submittedReviews, 1)
	assert.Equal(t, "COMMENT", pubLowCov.submittedReviews[0].Event)
	assert.Contains(t, pubLowCov.submittedReviews[0].Body, "Low Diff Coverage")
	require.Len(t, pubLowCov.updatedCheckRuns, 1)
	assert.Equal(t, "neutral", pubLowCov.updatedCheckRuns[0].Conclusion)

	// 2. Static-only deterministic mode (no LLM, only AST behavior pass) -> blocks APPROVE.
	t.Setenv("SCANDRIX_BEHAVIOR_SUMMARY_ENABLED", "true")
	orchStatic := NewOrchestrator(nil, nil, nil, nil)
	orchStatic.settingsReader = &stubRepoSettingsReader{settings: optInSettings}
	pubStatic := &botSkipStickyPublisherSpy{}
	orchStatic.SetSCMPublisher(pubStatic)

	err = orchStatic.ProcessReview(context.Background(), ExecutionTask{
		ReviewID:      uuid.New(),
		WorkspaceID:   uuid.New(),
		RepositoryID:  uuid.New(),
		RepoNamespace: "acme/auth",
		PullNumber:    202,
		HeadSHA:       "stat222",
		Author:        "dev",
		CheckRunID:    602,
		RawDiff:       rawDiff,
		Manual:        true,
		Provider:      models.ProviderGitHub,
	})
	require.NoError(t, err)
	require.Len(t, pubStatic.submittedReviews, 1)
	assert.Equal(t, "COMMENT", pubStatic.submittedReviews[0].Event)
	assert.Contains(t, pubStatic.submittedReviews[0].Body, "Static & AST Review")
	require.Len(t, pubStatic.updatedCheckRuns, 1)
	assert.Equal(t, "neutral", pubStatic.updatedCheckRuns[0].Conclusion)
}

func TestExecuteMultiAgentReviewWithTelemetry_FailsClosedOnProviderError(t *testing.T) {
	orch := agentcore.NewMultiAgentReviewOrchestrator()
	failingRunner := &staticAgentRunner{
		fn: func(_ context.Context, _ harnessContracts.AgentSpec, _ harnessContracts.AgentRunInput, _ harnessContracts.ToolContext) (*harnessContracts.RunState, error) {
			return nil, errors.New("simulated provider timeout")
		},
	}

	_, err := orch.ExecuteMultiAgentReviewWithTelemetry(
		context.Background(),
		failingRunner,
		agentcore.ReviewAgentInput{
			PRNumber: 9,
			ChangedFiles: []agentcore.ChangedFile{
				{Filename: "main.go", Patch: "+func main() {}"},
			},
		},
		harnessContracts.ToolContext{RunID: "err-run", Context: context.Background()},
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "agentcore")
}
