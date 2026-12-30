package review

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/integrations/github"
	"github.com/scandrix/backend/internal/llm"
	"github.com/scandrix/backend/pkg/models"
	"github.com/stretchr/testify/require"
)

type botSkipStickyPublisherSpy struct {
	createdComments  []string
	updatedComments  []string
	submittedReviews []github.PullReviewSubmission
	updatedCheckRuns []github.UpdateCheckRunRequest
}

func (s *botSkipStickyPublisherSpy) CreateIssueComment(_ context.Context, _, _ string, _ int, body string) (int64, error) {
	s.createdComments = append(s.createdComments, body)
	return int64(len(s.createdComments)), nil
}

func (s *botSkipStickyPublisherSpy) UpdateIssueComment(_ context.Context, _, _ string, _ int64, body string) error {
	s.updatedComments = append(s.updatedComments, body)
	return nil
}

func (s *botSkipStickyPublisherSpy) SubmitPullRequestReview(_ context.Context, _, _ string, _ int, sub github.PullReviewSubmission) error {
	s.submittedReviews = append(s.submittedReviews, sub)
	return nil
}

func (s *botSkipStickyPublisherSpy) UpdateCheckRun(_ context.Context, _, _ string, _ int64, req github.UpdateCheckRunRequest) error {
	s.updatedCheckRuns = append(s.updatedCheckRuns, req)
	return nil
}

type botPolicySettingsReader struct {
	settings models.RepositoryReviewSettings
}

func (r *botPolicySettingsReader) GetRepositoryReviewSettings(_ context.Context, _, _ uuid.UUID) (models.RepositoryReviewSettings, error) {
	return r.settings, nil
}

func TestDefaultSettingsSkipBotPRsAndPublishCleanNotice(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("OPENROUTER_API_KEY", "")

	defaults, err := models.DecodeRepositoryReviewSettings(nil, true)
	require.NoError(t, err)
	require.True(t, defaults.IgnoreBots, "new repositories should skip bot PRs by default")

	var llmCalls atomic.Int32
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		llmCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"1","model":"test","choices":[{"index":0,"message":{"role":"assistant","content":"{\"summary\":\"Looks clean.\",\"findings\":[]}"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":5,"total_tokens":10}}`))
	}))
	defer llmSrv.Close()

	gw := llm.NewGateway("", "", "", llmSrv.URL)
	orch := NewOrchestrator(nil, gw, nil, nil)
	orch.settingsReader = &botPolicySettingsReader{settings: defaults}
	pub := &botSkipStickyPublisherSpy{}
	orch.SetSCMPublisher(pub)

	rawDiff := "diff --git a/Dockerfile b/Dockerfile\n--- a/Dockerfile\n+++ b/Dockerfile\n@@ -1 +1 @@\n-FROM golang:1.25\n+FROM golang:1.26\n"

	// 1. Automated dependabot PR -> skipped cleanly without calling LLM, posting sticky skip note + neutral check.
	err = orch.ProcessReview(context.Background(), ExecutionTask{
		ReviewID:      uuid.New(),
		WorkspaceID:   uuid.New(),
		RepositoryID:  uuid.New(),
		RepoNamespace: "acme/infra",
		PullNumber:    38,
		Author:        "dependabot[bot]",
		HeadSHA:       "abc1234",
		CheckRunID:    500,
		RawDiff:       rawDiff,
		Provider:      models.ProviderGitHub,
	})
	require.NoError(t, err)
	require.Zero(t, llmCalls.Load())
	require.Len(t, pub.createdComments, 1)
	require.Contains(t, pub.createdComments[0], "ScanDrix Review Skipped")
	require.Contains(t, pub.createdComments[0], "@scandrix review")
	require.Empty(t, pub.submittedReviews)
	require.Len(t, pub.updatedCheckRuns, 1)
	require.Equal(t, "neutral", pub.updatedCheckRuns[0].Conclusion)

	// 2. Manual "@scandrix review" override on the same bot PR executes cleanly AND avoids duplicate summary walls.
	pub2 := &botSkipStickyPublisherSpy{}
	orch.SetSCMPublisher(pub2)
	err = orch.ProcessReview(context.Background(), ExecutionTask{
		ReviewID:      uuid.New(),
		WorkspaceID:   uuid.New(),
		RepositoryID:  uuid.New(),
		RepoNamespace: "acme/infra",
		PullNumber:    38,
		Author:        "dependabot[bot]",
		HeadSHA:       "abc1234",
		CheckRunID:    501,
		Manual:        true,
		RawDiff:       rawDiff,
		Provider:      models.ProviderGitHub,
	})
	require.NoError(t, err)
	require.Equal(t, int32(1), llmCalls.Load())
	require.Len(t, pub2.updatedComments, 1)
	require.NotContains(t, pub2.updatedComments[0], "drixy_")
	require.NotContains(t, pub2.updatedComments[0], "Changed Files")
	require.NotContains(t, pub2.updatedComments[0], "Drixy Guide: Usage and Configuration")
	require.Contains(t, pub2.updatedComments[0], "Comment `@scandrix review` to re-run")
	require.NotContains(t, pub2.updatedComments[0], "| Metric | Count |")
	require.Len(t, pub2.submittedReviews, 1)
	require.Equal(t, "COMMENT", pub2.submittedReviews[0].Event)
	// Clean default review body must stay concise and NOT duplicate the Walkthrough / Changed Files table.
	require.NotContains(t, pub2.submittedReviews[0].Body, "Changed Files")
	require.Contains(t, pub2.submittedReviews[0].Body, ReviewSHAMarker("abc1234"))
}
