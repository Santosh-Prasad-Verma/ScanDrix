// Copyright (c) ScanDrix Authors. All rights reserved.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package review

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	harnessContracts "github.com/scandrix/backend/internal/agentharness/contracts"
	"github.com/scandrix/backend/internal/agentharness/infrastructure/runner"
	"github.com/scandrix/backend/internal/integrations/github"
	"github.com/scandrix/backend/internal/llm"
	"github.com/scandrix/backend/internal/review/agentcore"
	"github.com/scandrix/backend/internal/review/diff"
	"github.com/scandrix/backend/internal/rules"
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

type recordingVerifierDouble struct {
	mu       sync.Mutex
	seen     []agentcore.FinderSuggestion
	decideFn func(item agentcore.FinderSuggestion) (harnessContracts.Verdict, error)
}

func (r *recordingVerifierDouble) Verify(_ context.Context, item agentcore.FinderSuggestion, _ harnessContracts.ToolContext) (harnessContracts.Verdict, error) {
	r.mu.Lock()
	r.seen = append(r.seen, item)
	fn := r.decideFn
	r.mu.Unlock()
	if fn == nil {
		return harnessContracts.Verdict{Keep: false, Confidence: "unverified", Rationale: "no decision configured"}, nil
	}
	return fn(item)
}

func TestVerifyOrDowngradeHeuristicFindings_RoutesOnlyHeuristicPrefixes(t *testing.T) {
	orch := NewOrchestrator(nil, nil, nil, nil)
	task := ExecutionTask{ReviewID: uuid.New(), WorkspaceID: uuid.New()}

	double := &recordingVerifierDouble{
		decideFn: func(item agentcore.FinderSuggestion) (harnessContracts.Verdict, error) {
			switch item.OneSentenceSummary {
			case "drop-rule":
				return harnessContracts.Verdict{Keep: false, Confidence: "high", Rationale: "static constant input"}, nil
			case "keep-t0":
				return harnessContracts.Verdict{Keep: true, Confidence: "high", Rationale: "handler.go:12 unescaped output"}, nil
			case "err-semgrep":
				return harnessContracts.Verdict{}, errors.New("verifier timeout")
			case "unverified-astgrep":
				return harnessContracts.Verdict{Keep: false, Confidence: "unverified", Rationale: "unverified: missing readFile grounding"}, nil
			default:
				return harnessContracts.Verdict{}, errors.New("unexpected finding routed to verifier: " + item.OneSentenceSummary)
			}
		},
	}

	input := []models.CodeFinding{
		{
			Title:     "drop-rule",
			FilePath:  "pkg/a.go",
			StartLine: 10,
			EndLine:   10,
			Severity:  models.SeverityHigh,
			Evidence:  &models.FindingEvidence{RuleID: "analyzer:rule:SQL", VerifierVerdict: "unverified"},
		},
		{
			Title:     "keep-t0",
			FilePath:  "pkg/handler.go",
			StartLine: 12,
			EndLine:   12,
			Severity:  models.SeverityCritical,
			Evidence:  &models.FindingEvidence{RuleID: "analyzer:t0:xss", VerifierVerdict: "unverified"},
		},
		{
			Title:     "err-semgrep",
			FilePath:  "pkg/b.go",
			StartLine: 4,
			EndLine:   4,
			Severity:  models.SeverityHigh,
			Evidence:  &models.FindingEvidence{RuleID: "analyzer:semgrep:js.eval", VerifierVerdict: "unverified"},
		},
		{
			Title:     "unverified-astgrep",
			FilePath:  "pkg/c.go",
			StartLine: 7,
			EndLine:   7,
			Severity:  models.SeverityMedium,
			Evidence:  &models.FindingEvidence{RuleID: "analyzer:ast-grep:go.err", VerifierVerdict: "unverified"},
		},
		{
			Title:     "gosec-det",
			FilePath:  "pkg/sec.go",
			StartLine: 20,
			EndLine:   20,
			Severity:  models.SeverityHigh,
			Evidence:  &models.FindingEvidence{RuleID: "analyzer:gosec:G104", VerifierVerdict: "verified"},
		},
		{
			Title:     "govet-det",
			FilePath:  "pkg/vet.go",
			StartLine: 30,
			EndLine:   30,
			Severity:  models.SeverityMedium,
			Evidence:  &models.FindingEvidence{RuleID: "analyzer:go-vet:printf", VerifierVerdict: "verified"},
		},
	}

	got := orch.verifyOrDowngradeHeuristicFindings(context.Background(), task, nil, input, aiSynthesisOutcome{
		heuristicVerifier: double,
	})

	require.Len(t, double.seen, 4, "only the 4 heuristic prefixes may be routed to the LLM verifier")
	seenTitles := make(map[string]bool, len(double.seen))
	for _, s := range double.seen {
		seenTitles[s.OneSentenceSummary] = true
	}
	assert.True(t, seenTitles["drop-rule"])
	assert.True(t, seenTitles["keep-t0"])
	assert.True(t, seenTitles["err-semgrep"])
	assert.True(t, seenTitles["unverified-astgrep"])
	assert.False(t, seenTitles["gosec-det"], "deterministic analyzer:gosec must NOT be routed through LLM dropper")
	assert.False(t, seenTitles["govet-det"], "deterministic analyzer:go-vet must NOT be routed through LLM dropper")

	byTitle := make(map[string]models.CodeFinding, len(got))
	for _, f := range got {
		byTitle[f.Title] = f
	}
	_, droppedPresent := byTitle["drop-rule"]
	assert.False(t, droppedPresent, "heuristic finding with keep=false must be dropped")
	require.Contains(t, byTitle, "keep-t0")
	assert.Equal(t, "verified", byTitle["keep-t0"].Evidence.VerifierVerdict)
	assert.Equal(t, "handler.go:12 unescaped output", byTitle["keep-t0"].Evidence.DeliberationSummary)
	require.Contains(t, byTitle, "err-semgrep")
	assert.Equal(t, "unverified", byTitle["err-semgrep"].Evidence.VerifierVerdict)
	require.Contains(t, byTitle, "unverified-astgrep")
	assert.Equal(t, "unverified", byTitle["unverified-astgrep"].Evidence.VerifierVerdict)
	require.Contains(t, byTitle, "gosec-det")
	assert.Equal(t, "verified", byTitle["gosec-det"].Evidence.VerifierVerdict)
	require.Contains(t, byTitle, "govet-det")
	assert.Equal(t, "verified", byTitle["govet-det"].Evidence.VerifierVerdict)
}

func TestVerifyOrDowngradeHeuristicFindings_FailsHonestOnSynthFailureOrNoVerifier(t *testing.T) {
	orch := NewOrchestrator(nil, nil, nil, nil)
	task := ExecutionTask{ReviewID: uuid.New(), WorkspaceID: uuid.New()}
	base := []models.CodeFinding{
		{
			Title:    "rule-hit",
			Evidence: &models.FindingEvidence{RuleID: "analyzer:rule:SECURITY", VerifierVerdict: "verified"},
		},
		{
			Title:    "gosec-hit",
			Evidence: &models.FindingEvidence{RuleID: "analyzer:gosec:G201", VerifierVerdict: "verified"},
		},
	}

	double := &recordingVerifierDouble{
		decideFn: func(_ agentcore.FinderSuggestion) (harnessContracts.Verdict, error) {
			t.Fatal("verifier must not be called when synth.failed == true")
			return harnessContracts.Verdict{}, nil
		},
	}

	t.Run("synth_failed", func(t *testing.T) {
		got := orch.verifyOrDowngradeHeuristicFindings(context.Background(), task, nil, base, aiSynthesisOutcome{
			failed:            true,
			heuristicVerifier: double,
		})
		require.Len(t, got, 2)
		assert.Equal(t, "unverified", got[0].Evidence.VerifierVerdict)
		assert.Equal(t, "verified", got[1].Evidence.VerifierVerdict)
	})

	t.Run("non_agentcore_no_verifier", func(t *testing.T) {
		got := orch.verifyOrDowngradeHeuristicFindings(context.Background(), task, nil, base, aiSynthesisOutcome{
			failed:            false,
			heuristicVerifier: nil,
		})
		require.Len(t, got, 2)
		assert.Equal(t, "unverified", got[0].Evidence.VerifierVerdict)
		assert.Equal(t, "verified", got[1].Evidence.VerifierVerdict)
	})
}

func TestOrchestrator_AgentCoreHybridVerification_EndToEnd(t *testing.T) {
	rawDiff := `diff --git a/cmd/run.go b/cmd/run.go
--- a/cmd/run.go
+++ b/cmd/run.go
@@ -1,2 +1,4 @@
 package cmd
+func Run(arg string) {
+	exec.Command("sh", "-c", arg)
+}
`
	ruleEval, err := rules.NewEvaluator([]rules.RuleSpec{
		{
			ID:          uuid.New(),
			Name:        "Shell Exec",
			PathPattern: "*.go",
			RegexRule:   `exec\.Command\("sh",\s*"-c"`,
			Severity:    models.SeverityHigh,
			Category:    "security",
			Description: "Shell command execution",
		},
	})
	require.NoError(t, err)

	makeRunner := func(mode string) harnessContracts.AgentRunner {
		return runner.NewGoAgentRunner(func(_ context.Context, req runner.ModelTurnRequest) (*runner.ModelTurnResult, error) {
			if strings.Contains(req.SystemPrompt, "strict adversarial code review verifier") {
				if mode == "error" {
					return nil, errors.New("verifier upstream timeout")
				}
				if len(req.Messages) == 1 {
					return &runner.ModelTurnResult{
						ToolCalls: []harnessContracts.ToolCallRecord{
							{ID: "tc-read", Name: "readFile", Input: map[string]any{"path": "cmd/run.go", "startLine": float64(1), "endLine": float64(5)}},
						},
					}, nil
				}
				if mode == "keep" {
					return &runner.ModelTurnResult{
						ToolCalls: []harnessContracts.ToolCallRecord{
							{
								ID:   "tc-verify",
								Name: "submitVerdict",
								Input: map[string]any{
									"keep":       true,
									"confidence": "high",
									"evidence":   `cmd/run.go:3: exec.Command("sh", "-c", arg)`,
									"rationale":  "Untrusted arg flows into shell command.",
								},
							},
						},
					}, nil
				}
				return &runner.ModelTurnResult{
					ToolCalls: []harnessContracts.ToolCallRecord{
						{
							ID:   "tc-verify",
							Name: "submitVerdict",
							Input: map[string]any{
								"keep":       false,
								"confidence": "high",
								"rationale":  "Static safe wrapper verified via callers.",
							},
						},
					},
				}, nil
			}
			return &runner.ModelTurnResult{
				ToolCalls: []harnessContracts.ToolCallRecord{
					{ID: "tc-empty", Name: "submitResult", Input: map[string]any{"suggestions": []any{}}},
				},
			}, nil
		})
	}

	t.Run("keep_true_promotes_verified_and_publishes", func(t *testing.T) {
		orch := NewOrchestrator(nil, nil, nil, ruleEval)
		orch.SetAgentRunner(makeRunner("keep"))
		pub := &agentCoreStubPublisher{}
		orch.SetSCMPublisher(pub)

		err := orch.ProcessReview(context.Background(), ExecutionTask{
			ReviewID:      uuid.New(),
			WorkspaceID:   uuid.New(),
			RepositoryID:  uuid.New(),
			RepoNamespace: "acme/run",
			PullNumber:    7,
			Title:         "Add runner",
			HeadSHA:       "deadbeef",
			RawDiff:       rawDiff,
			Provider:      models.ProviderGitHub,
		})
		require.NoError(t, err)
		require.Len(t, pub.submittedReviews, 1)
		require.Len(t, pub.submittedReviews[0].Comments, 1)
		assert.Contains(t, pub.submittedReviews[0].Comments[0].Body, "Shell Exec")
	})

	t.Run("keep_false_drops_false_positive", func(t *testing.T) {
		orch := NewOrchestrator(nil, nil, nil, ruleEval)
		orch.SetAgentRunner(makeRunner("drop"))
		pub := &agentCoreStubPublisher{}
		orch.SetSCMPublisher(pub)

		err := orch.ProcessReview(context.Background(), ExecutionTask{
			ReviewID:      uuid.New(),
			WorkspaceID:   uuid.New(),
			RepositoryID:  uuid.New(),
			RepoNamespace: "acme/run",
			PullNumber:    8,
			Title:         "Add runner",
			HeadSHA:       "deadbeef",
			RawDiff:       rawDiff,
			Provider:      models.ProviderGitHub,
		})
		require.NoError(t, err)
		require.Len(t, pub.submittedReviews, 1)
		assert.Empty(t, pub.submittedReviews[0].Comments)
	})

	t.Run("runner_error_keeps_unverified", func(t *testing.T) {
		t.Setenv("SCANDRIX_SECONDARY_VERIFIER_MODEL", "")
		orch := NewOrchestrator(nil, nil, nil, ruleEval)
		orch.SetAgentRunner(makeRunner("error"))
		patches, parseErr := diff.ParseUnifiedDiff(strings.NewReader(rawDiff))
		require.NoError(t, parseErr)
		task := ExecutionTask{
			ReviewID:      uuid.New(),
			WorkspaceID:   uuid.New(),
			RepositoryID:  uuid.New(),
			RepoNamespace: "acme/run",
			PullNumber:    9,
			Title:         "Add runner",
			HeadSHA:       "deadbeef",
			RawDiff:       rawDiff,
			Provider:      models.ProviderGitHub,
		}
		_, hv, vm, acErr := orch.runAgentCoreReview(context.Background(), task, patches, llm.ReviewRequest{Model: "claude-sonnet-4"}, resolvedReviewGuidance{}, nil)
		require.NoError(t, acErr)
		require.NotNil(t, hv)

		staticFindings := orch.runStaticAndASTAnalysis(context.Background(), task, patches, nil)
		require.NotEmpty(t, staticFindings)
		out := orch.verifyOrDowngradeHeuristicFindings(context.Background(), task, patches, staticFindings, aiSynthesisOutcome{
			heuristicVerifier: hv,
			verifierModelUsed: vm,
		})
		require.Len(t, out, len(staticFindings))
		for _, f := range out {
			require.NotNil(t, f.Evidence)
			assert.Equal(t, "unverified", f.Evidence.VerifierVerdict)
		}
	})
}

func TestResolveSecondaryVerifierForReview_EnvAndDistinctFamily(t *testing.T) {
	factoryCalls := 0
	var lastModel string
	orch := NewOrchestrator(nil, nil, nil, nil)
	orch.SetAgentRunnerFactory(func(req llm.ReviewRequest, _ bool) (harnessContracts.AgentRunner, string, error) {
		factoryCalls++
		lastModel = req.Model
		return runner.NewGoAgentRunner(func(_ context.Context, _ runner.ModelTurnRequest) (*runner.ModelTurnResult, error) {
			return &runner.ModelTurnResult{}, nil
		}), req.Model, nil
	})

	t.Run("unset_returns_nil", func(t *testing.T) {
		t.Setenv("SCANDRIX_SECONDARY_VERIFIER_MODEL", "")
		factoryCalls = 0
		sv, sm := orch.resolveSecondaryVerifierForReview(llm.ReviewRequest{}, "claude-sonnet-4", false, nil, false, nil)
		assert.Nil(t, sv)
		assert.Empty(t, sm)
		assert.Equal(t, 0, factoryCalls)
	})

	t.Run("same_model_returns_nil", func(t *testing.T) {
		t.Setenv("SCANDRIX_SECONDARY_VERIFIER_MODEL", "claude-sonnet-4")
		factoryCalls = 0
		sv, sm := orch.resolveSecondaryVerifierForReview(llm.ReviewRequest{}, "claude-sonnet-4", false, nil, false, nil)
		assert.Nil(t, sv)
		assert.Empty(t, sm)
		assert.Equal(t, 0, factoryCalls)
	})

	t.Run("same_family_returns_nil", func(t *testing.T) {
		t.Setenv("SCANDRIX_SECONDARY_VERIFIER_MODEL", "claude-opus-4")
		factoryCalls = 0
		sv, sm := orch.resolveSecondaryVerifierForReview(llm.ReviewRequest{}, "claude-sonnet-4", false, nil, false, nil)
		assert.Nil(t, sv)
		assert.Empty(t, sm)
		assert.Equal(t, 0, factoryCalls)
	})

	t.Run("distinct_family_wires_secondary", func(t *testing.T) {
		t.Setenv("SCANDRIX_SECONDARY_VERIFIER_MODEL", "gemini-2.5-pro")
		factoryCalls = 0
		sv, sm := orch.resolveSecondaryVerifierForReview(llm.ReviewRequest{}, "claude-sonnet-4", false, nil, false, nil)
		require.NotNil(t, sv)
		assert.Equal(t, "gemini-2.5-pro", sm)
		assert.Equal(t, 1, factoryCalls)
		assert.Equal(t, "gemini-2.5-pro", lastModel)
	})

	t.Run("prefixed_same_family_returns_nil", func(t *testing.T) {
		t.Setenv("SCANDRIX_SECONDARY_VERIFIER_MODEL", "openai/gpt-4o")
		factoryCalls = 0
		sv, sm := orch.resolveSecondaryVerifierForReview(llm.ReviewRequest{}, "openai/gpt-4.1", false, nil, false, nil)
		assert.Nil(t, sv)
		assert.Empty(t, sm)
		assert.Equal(t, 0, factoryCalls)
	})

	t.Run("openrouter_prefixed_same_family_factory_returns_nil", func(t *testing.T) {
		t.Setenv("SCANDRIX_SECONDARY_VERIFIER_MODEL", "openrouter-route-alias")
		factoryCalls = 0
		orchWithOpenAI := NewOrchestrator(nil, nil, nil, nil)
		orchWithOpenAI.SetAgentRunnerFactory(func(_ llm.ReviewRequest, _ bool) (harnessContracts.AgentRunner, string, error) {
			factoryCalls++
			return runner.NewGoAgentRunner(func(_ context.Context, _ runner.ModelTurnRequest) (*runner.ModelTurnResult, error) {
				return &runner.ModelTurnResult{}, nil
			}), "openai/gpt-4.1", nil
		})
		sv, sm := orchWithOpenAI.resolveSecondaryVerifierForReview(llm.ReviewRequest{}, "gpt-4o", false, nil, false, nil)
		assert.Nil(t, sv)
		assert.Empty(t, sm)
		assert.Equal(t, 1, factoryCalls)
	})
}

func TestModelFamily_PrefixedAndAggregatorIDs(t *testing.T) {
	assert.Equal(t, "openai", modelFamily("", "openai/gpt-4.1"))
	assert.Equal(t, "openai", modelFamily("", "openai/gpt-4o"))
	assert.Equal(t, "openai", modelFamily("openrouter", "openai/gpt-4.1"))
	assert.Equal(t, "openai", modelFamily("", "openai/o3-mini"))
	assert.Equal(t, "anthropic", modelFamily("openrouter", "anthropic/claude-sonnet-4"))
	assert.Equal(t, "anthropic", modelFamily("bedrock", "anthropic.claude-3-5-sonnet-20241022-v2:0"))
	assert.Equal(t, "anthropic", modelFamily("vertex", "claude-3-7-sonnet"))
	assert.Equal(t, "google", modelFamily("vertex", "gemini-2.5-pro"))
	assert.NotEqual(t, modelFamily("", "gemma-4"), modelFamily("", "gemini-2.5"))
	assert.NotEqual(t, "openai", modelFamily("", "o1x-custom"))
	assert.NotEqual(t, modelFamily("openrouter", "acme/alpha"), modelFamily("openrouter", "acme/beta"))
}

func TestSuggestionVerifier_SecondaryConsensus_CriticalHighOnly(t *testing.T) {
	primaryKeep := runner.NewGoAgentRunner(func(_ context.Context, _ runner.ModelTurnRequest) (*runner.ModelTurnResult, error) {
		return &runner.ModelTurnResult{
			ToolCalls: []harnessContracts.ToolCallRecord{
				{
					ID:   "tc-verify",
					Name: "submitVerdict",
					Input: map[string]any{
						"keep":       true,
						"confidence": "high",
						"rationale":  "primary confirmed",
					},
				},
			},
		}, nil
	})

	t.Run("high_dropped_when_secondary_drops", func(t *testing.T) {
		sec := &recordingVerifierDouble{
			decideFn: func(_ agentcore.FinderSuggestion) (harnessContracts.Verdict, error) {
				return harnessContracts.Verdict{Keep: false, Confidence: "high", Rationale: "guarded upstream"}, nil
			},
		}
		v := agentcore.NewSuggestionVerifier(primaryKeep, agentcore.BuildVerifierSpecParams{
			ModelID:             "claude-sonnet-4",
			SecondaryModelID:    "gemini-2.5-pro",
			SecondaryVerifier:   sec,
			DisableReadLineGate: true,
		})
		vd, err := v.Verify(context.Background(), agentcore.FinderSuggestion{Severity: "HIGH", RelevantFile: "a.go"}, harnessContracts.ToolContext{})
		require.NoError(t, err)
		assert.False(t, vd.Keep)
		assert.Len(t, sec.seen, 1)
		assert.Contains(t, vd.Rationale, "secondary cross-family verifier dropped")
	})

	t.Run("critical_kept_when_both_confirm", func(t *testing.T) {
		sec := &recordingVerifierDouble{
			decideFn: func(_ agentcore.FinderSuggestion) (harnessContracts.Verdict, error) {
				return harnessContracts.Verdict{Keep: true, Confidence: "high", Rationale: "confirmed"}, nil
			},
		}
		v := agentcore.NewSuggestionVerifier(primaryKeep, agentcore.BuildVerifierSpecParams{
			ModelID:             "claude-sonnet-4",
			SecondaryModelID:    "gemini-2.5-pro",
			SecondaryVerifier:   sec,
			DisableReadLineGate: true,
		})
		vd, err := v.Verify(context.Background(), agentcore.FinderSuggestion{Severity: "CRITICAL", RelevantFile: "a.go"}, harnessContracts.ToolContext{})
		require.NoError(t, err)
		assert.True(t, vd.Keep)
		assert.Len(t, sec.seen, 1)
		assert.Contains(t, vd.Rationale, "gemini-2.5-pro")
	})

	t.Run("high_unverified_when_secondary_errors", func(t *testing.T) {
		sec := &recordingVerifierDouble{
			decideFn: func(_ agentcore.FinderSuggestion) (harnessContracts.Verdict, error) {
				return harnessContracts.Verdict{}, errors.New("network error")
			},
		}
		v := agentcore.NewSuggestionVerifier(primaryKeep, agentcore.BuildVerifierSpecParams{
			ModelID:             "claude-sonnet-4",
			SecondaryModelID:    "gemini-2.5-pro",
			SecondaryVerifier:   sec,
			DisableReadLineGate: true,
		})
		vd, err := v.Verify(context.Background(), agentcore.FinderSuggestion{Severity: "HIGH", RelevantFile: "a.go"}, harnessContracts.ToolContext{})
		require.NoError(t, err)
		assert.False(t, vd.Keep)
		assert.Equal(t, "unverified", vd.Confidence)
		assert.Len(t, sec.seen, 1)
	})

	t.Run("medium_skips_secondary", func(t *testing.T) {
		sec := &recordingVerifierDouble{
			decideFn: func(_ agentcore.FinderSuggestion) (harnessContracts.Verdict, error) {
				return harnessContracts.Verdict{Keep: false, Confidence: "high", Rationale: "should not run"}, nil
			},
		}
		v := agentcore.NewSuggestionVerifier(primaryKeep, agentcore.BuildVerifierSpecParams{
			ModelID:             "claude-sonnet-4",
			SecondaryModelID:    "gemini-2.5-pro",
			SecondaryVerifier:   sec,
			DisableReadLineGate: true,
		})
		vd, err := v.Verify(context.Background(), agentcore.FinderSuggestion{Severity: "MEDIUM", RelevantFile: "a.go"}, harnessContracts.ToolContext{})
		require.NoError(t, err)
		assert.True(t, vd.Keep)
		assert.Empty(t, sec.seen)
	})

	t.Run("same_model_fails_closed", func(t *testing.T) {
		sec := &recordingVerifierDouble{
			decideFn: func(_ agentcore.FinderSuggestion) (harnessContracts.Verdict, error) {
				t.Fatal("secondary must not run when model matches primary")
				return harnessContracts.Verdict{}, nil
			},
		}
		v := agentcore.NewSuggestionVerifier(primaryKeep, agentcore.BuildVerifierSpecParams{
			ModelID:             "claude-sonnet-4",
			SecondaryModelID:    "CLAUDE-SONNET-4",
			SecondaryVerifier:   sec,
			DisableReadLineGate: true,
		})
		vd, err := v.Verify(context.Background(), agentcore.FinderSuggestion{Severity: "HIGH", RelevantFile: "a.go"}, harnessContracts.ToolContext{})
		require.NoError(t, err)
		assert.False(t, vd.Keep)
		assert.Equal(t, "unverified", vd.Confidence)
	})

	t.Run("same_family_different_model_fails_closed", func(t *testing.T) {
		sec := &recordingVerifierDouble{
			decideFn: func(_ agentcore.FinderSuggestion) (harnessContracts.Verdict, error) {
				t.Fatal("secondary must not run when model shares primary family")
				return harnessContracts.Verdict{}, nil
			},
		}
		v := agentcore.NewSuggestionVerifier(primaryKeep, agentcore.BuildVerifierSpecParams{
			ModelID:             "gpt-4o",
			SecondaryModelID:    "gpt-4.1",
			SecondaryVerifier:   sec,
			DisableReadLineGate: true,
		})
		vd, err := v.Verify(context.Background(), agentcore.FinderSuggestion{Severity: "HIGH", RelevantFile: "a.go"}, harnessContracts.ToolContext{})
		require.NoError(t, err)
		assert.False(t, vd.Keep)
		assert.Equal(t, "unverified", vd.Confidence)
	})

	t.Run("prefixed_same_family_fails_closed", func(t *testing.T) {
		sec := &recordingVerifierDouble{
			decideFn: func(_ agentcore.FinderSuggestion) (harnessContracts.Verdict, error) {
				t.Fatal("secondary must not run for prefixed same-family models")
				return harnessContracts.Verdict{}, nil
			},
		}
		v := agentcore.NewSuggestionVerifier(primaryKeep, agentcore.BuildVerifierSpecParams{
			ModelID:             "openai/gpt-4.1",
			SecondaryModelID:    "openai/gpt-4o",
			SecondaryVerifier:   sec,
			DisableReadLineGate: true,
		})
		vd, err := v.Verify(context.Background(), agentcore.FinderSuggestion{Severity: "HIGH", RelevantFile: "a.go"}, harnessContracts.ToolContext{})
		require.NoError(t, err)
		assert.False(t, vd.Keep)
		assert.Equal(t, "unverified", vd.Confidence)
	})
}

func TestOrchestrator_AgentCoreSecondaryConsensus_EndToEnd(t *testing.T) {
	t.Setenv("SCANDRIX_SECONDARY_VERIFIER_MODEL", "gemini-2.5-pro")
	rawDiff := `diff --git a/pkg/app.go b/pkg/app.go
--- a/pkg/app.go
+++ b/pkg/app.go
@@ -1,2 +1,5 @@
 package pkg
+func Handle(u string) {
+	http.Get(u)
+	_ = u
+}
`
	var secCalls sync.Mutex
	secCount := 0
	primaryRunner := runner.NewGoAgentRunner(func(_ context.Context, req runner.ModelTurnRequest) (*runner.ModelTurnResult, error) {
		if strings.Contains(req.SystemPrompt, "scandrix-security-review-agent") {
			return &runner.ModelTurnResult{
				ToolCalls: []harnessContracts.ToolCallRecord{
					{
						ID:   "tc-done",
						Name: "submitResult",
						Input: map[string]any{
							"suggestions": []map[string]any{
								{
									"relevantFile":       "pkg/app.go",
									"label":              "security",
									"severity":           "high",
									"oneSentenceSummary": "High SSRF candidate",
									"suggestionContent":  "Potential SSRF",
									"existingCode":       "http.Get(u)",
									"relevantLinesStart": 3,
									"relevantLinesEnd":   3,
								},
								{
									"relevantFile":       "pkg/app.go",
									"label":              "bug",
									"severity":           "medium",
									"oneSentenceSummary": "Medium unused assignment",
									"suggestionContent":  "Redundant discard",
									"existingCode":       "_ = u",
									"relevantLinesStart": 4,
									"relevantLinesEnd":   4,
								},
							},
						},
					},
				},
			}, nil
		}
		if strings.Contains(req.SystemPrompt, "strict adversarial code review verifier") {
			if len(req.Messages) == 1 {
				return &runner.ModelTurnResult{
					ToolCalls: []harnessContracts.ToolCallRecord{
						{ID: "tc-read", Name: "readFile", Input: map[string]any{"path": "pkg/app.go", "startLine": float64(1), "endLine": float64(5)}},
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
							"evidence":   "pkg/app.go:3-4",
							"rationale":  "primary confirmed",
						},
					},
				},
			}, nil
		}
		return &runner.ModelTurnResult{
			ToolCalls: []harnessContracts.ToolCallRecord{
				{ID: "tc-empty", Name: "submitResult", Input: map[string]any{"suggestions": []any{}}},
			},
		}, nil
	})

	orch := NewOrchestrator(nil, nil, nil, nil)
	orch.SetAgentRunner(primaryRunner)
	orch.SetAgentRunnerFactory(func(req llm.ReviewRequest, _ bool) (harnessContracts.AgentRunner, string, error) {
		return runner.NewGoAgentRunner(func(_ context.Context, vreq runner.ModelTurnRequest) (*runner.ModelTurnResult, error) {
			if len(vreq.Messages) == 1 {
				secCalls.Lock()
				secCount++
				secCalls.Unlock()
				return &runner.ModelTurnResult{
					ToolCalls: []harnessContracts.ToolCallRecord{
						{ID: "tc-sread", Name: "readFile", Input: map[string]any{"path": "pkg/app.go", "startLine": float64(1), "endLine": float64(5)}},
					},
				}, nil
			}
			return &runner.ModelTurnResult{
				ToolCalls: []harnessContracts.ToolCallRecord{
					{
						ID:   "tc-sverdict",
						Name: "submitVerdict",
						Input: map[string]any{
							"keep":       false,
							"confidence": "high",
							"rationale":  "secondary disagreed on HIGH finding",
						},
					},
				},
			}, nil
		}), req.Model, nil
	})

	patches, err := diff.ParseUnifiedDiff(strings.NewReader(rawDiff))
	require.NoError(t, err)
	resp, _, _, err := orch.runAgentCoreReview(context.Background(), ExecutionTask{
		ReviewID:      uuid.New(),
		WorkspaceID:   uuid.New(),
		RepositoryID:  uuid.New(),
		RepoNamespace: "acme/app",
		PullNumber:    12,
		Title:         "Handle",
		HeadSHA:       "cafebabe",
		RawDiff:       rawDiff,
		Provider:      models.ProviderGitHub,
	}, patches, llm.ReviewRequest{Model: "claude-sonnet-4"}, resolvedReviewGuidance{}, nil)
	require.NoError(t, err)
	require.NotNil(t, resp)

	secCalls.Lock()
	gotSecCalls := secCount
	secCalls.Unlock()
	assert.Equal(t, 1, gotSecCalls, "secondary verifier must run only for CRITICAL/HIGH findings")
	require.Len(t, resp.Findings, 1)
	assert.Equal(t, "Medium unused assignment", resp.Findings[0].Title)
	assert.Equal(t, "verified", resp.Findings[0].VerifierVerdict)
}
