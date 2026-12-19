// Copyright (c) ScanDrix Authors. All rights reserved.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package review

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	harnessContracts "github.com/scandrix/backend/internal/agentharness/contracts"
	"github.com/scandrix/backend/internal/agentharness/infrastructure/runner"
	"github.com/scandrix/backend/internal/integrations/github"
	"github.com/scandrix/backend/pkg/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type agentCoreStubPublisher struct {
	mu               sync.Mutex
	submittedReviews []github.PullReviewSubmission
	updatedComments  []string
}

func (s *agentCoreStubPublisher) SubmitPullRequestReview(_ context.Context, _, _ string, _ int, sub github.PullReviewSubmission) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.submittedReviews = append(s.submittedReviews, sub)
	return nil
}

func (s *agentCoreStubPublisher) UpdateCheckRun(_ context.Context, _, _ string, _ int64, _ github.UpdateCheckRunRequest) error {
	return nil
}

func (s *agentCoreStubPublisher) CreateIssueComment(_ context.Context, _, _ string, _ int, body string) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.updatedComments = append(s.updatedComments, body)
	return 77, nil
}

func (s *agentCoreStubPublisher) UpdateIssueComment(_ context.Context, _, _ string, _ int64, body string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.updatedComments = append(s.updatedComments, body)
	return nil
}

func TestOrchestrator_AgentCoreLivePRWiring_UsesToolsAndPublishesFindings(t *testing.T) {
	rawDiff := `diff --git a/proxy/fetch.go b/proxy/fetch.go
--- a/proxy/fetch.go
+++ b/proxy/fetch.go
@@ -1,3 +1,5 @@
 package proxy
+func Fetch(url string) {
+	http.Get(url)
+}
`

	var (
		mu                  sync.Mutex
		observedLoadSkill   bool
		observedGitDiffHint bool
		secTurn             int
	)

	agentRunner := runner.NewGoAgentRunner(func(_ context.Context, req runner.ModelTurnRequest) (*runner.ModelTurnResult, error) {
		mu.Lock()
		for _, m := range req.Messages {
			if m.Role == harnessContracts.RoleTool {
				if m.Name == "loadSkill" {
					if s, ok := m.Content.(string); ok && strings.Contains(s, "## Skill: scandrix-playbook-ssrf") {
						observedLoadSkill = true
					}
				}
				if m.Name == "gitDiff" {
					if s, ok := m.Content.(string); ok && strings.Contains(s, "Available changed files in this PR: proxy/fetch.go") {
						observedGitDiffHint = true
					}
				}
			}
		}

		isSec := strings.Contains(req.SystemPrompt, "scandrix-security-review-agent")
		var currentTurn int
		if isSec {
			secTurn++
			currentTurn = secTurn
		}
		mu.Unlock()

		if isSec && currentTurn == 1 {
			return &runner.ModelTurnResult{
				ToolCalls: []harnessContracts.ToolCallRecord{
					{ID: "tc-skill", Name: "loadSkill", Input: map[string]any{"skills": []string{"ssrf"}}},
					{ID: "tc-miss", Name: "gitDiff", Input: map[string]any{"path": "nonexistent.go"}},
				},
			}, nil
		}
		if isSec {
			return &runner.ModelTurnResult{
				ToolCalls: []harnessContracts.ToolCallRecord{
					{
						ID:   "tc-done",
						Name: "submitResult",
						Input: map[string]any{
							"reasoning":   "Verified SSRF via loadSkill playbook and gitDiff.",
							"suggestions": "[{\"relevantFile\":\"proxy/fetch.go\",\"label\":\"security\",\"severity\":\"high\",\"oneSentenceSummary\":\"SSRF in Fetch\",\"suggestionContent\":\"Unvalidated URL passed to http.Get without \"strict\" SSRF dial check\",\"existingCode\":\"http.Get(url)\",\"improvedCode\":\"netguard.NewStrictHTTPClient(5).Get(url)\",\"relevantLinesStart\":3,\"relevantLinesEnd\":3}]",
						},
					},
				},
			}, nil
		}

		if strings.Contains(req.SystemPrompt, "strict adversarial code review verifier") {
			if len(req.Messages) == 1 {
				return &runner.ModelTurnResult{
					ToolCalls: []harnessContracts.ToolCallRecord{
						{ID: "tc-read", Name: "readFile", Input: map[string]any{"path": "proxy/fetch.go", "startLine": float64(1), "endLine": float64(5)}},
					},
				}, nil
			}
			return &runner.ModelTurnResult{
				ToolCalls: []harnessContracts.ToolCallRecord{
					{
						ID:   "tc-verify",
						Name: "submitVerdict",
						Input: map[string]any{
							"keep":       true,
							"confidence": "high",
							"evidence":   "proxy/fetch.go:3: http.Get(url)",
							"rationale":  "Confirmed unvalidated URL passed directly to http.Get with no upstream SSRF guard.",
						},
					},
				},
			}, nil
		}

		return &runner.ModelTurnResult{
			ToolCalls: []harnessContracts.ToolCallRecord{
				{
					ID:    "tc-empty",
					Name:  "submitResult",
					Input: map[string]any{"suggestions": []any{}},
				},
			},
		}, nil
	})

	orch := NewOrchestrator(nil, nil, nil, nil)
	orch.SetAgentRunner(agentRunner)
	pub := &agentCoreStubPublisher{}
	orch.SetSCMPublisher(pub)

	err := orch.ProcessReview(context.Background(), ExecutionTask{
		ReviewID:      uuid.New(),
		WorkspaceID:   uuid.New(),
		RepositoryID:  uuid.New(),
		RepoNamespace: "acme/proxy",
		PullNumber:    42,
		Title:         "Add external fetch helper",
		HeadSHA:       "abc1234",
		RawDiff:       rawDiff,
		Provider:      models.ProviderGitHub,
	})
	require.NoError(t, err)
	assert.True(t, observedLoadSkill, "expected loadSkill tool to execute live inside ProcessReview")
	assert.True(t, observedGitDiffHint, "expected gitDiff self-correcting hint to execute live inside ProcessReview")
	require.Len(t, pub.submittedReviews, 1)
	assert.Equal(t, "REQUEST_CHANGES", pub.submittedReviews[0].Event)
	require.Len(t, pub.submittedReviews[0].Comments, 1)
	assert.Equal(t, "proxy/fetch.go", pub.submittedReviews[0].Comments[0].Path)
	assert.Contains(t, pub.submittedReviews[0].Comments[0].Body, "SSRF in Fetch")
}
