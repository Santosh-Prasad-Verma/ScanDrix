package agentcore

import (
	"context"
	"errors"
	"testing"

	"github.com/scandrix/backend/internal/agentharness/contracts"
	"github.com/scandrix/backend/internal/agentharness/infrastructure/tools"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPadVerifierReadRange_ExpandsShortReads(t *testing.T) {
	s, e := PadVerifierReadRange(30, 35)
	assert.Equal(t, 10, s)
	assert.Equal(t, 45, e)

	// Clamps start at line 1.
	s, e = PadVerifierReadRange(5, 8)
	assert.Equal(t, 1, s)
	assert.Equal(t, 18, e)

	// Window >= 20 lines left unpadded.
	s, e = PadVerifierReadRange(10, 40)
	assert.Equal(t, 10, s)
	assert.Equal(t, 40, e)
}

func TestReadEvidenceLedger_AndVerifierPoliciesAndReadLineGate(t *testing.T) {
	ledger := NewReadEvidenceLedger()
	ledger.Record("internal/auth/login.go", 10, "10: if user == nil {\n11:   return nil\n12: }\n13:   \n")
	assert.True(t, ledger.ReadContainsLine("internal/auth/login.go", 10))
	assert.True(t, ledger.ReadContainsLine("login.go", 11))
	assert.False(t, ledger.ReadContainsLine("internal/auth/login.go", 13), "blank line must not satisfy evidence check")
	assert.False(t, ledger.ReadContainsLine("internal/auth/login.go", 50))

	// BuildVerifierAgentSpec attaches budget + force-finalize (noToolsOnLastStep).
	var gotStart, gotEnd int
	readTool := &BaseAgentTool{
		ToolName: "readFile",
		ExecHandler: func(_ contracts.ToolContext, input any) (contracts.ToolResult, error) {
			m := input.(map[string]any)
			gotStart = parseJSONInt(m["startLine"])
			gotEnd = parseJSONInt(m["endLine"])
			return contracts.ToolResult{Output: "42: db.Exec(q)\n"}, nil
		},
	}
	reg := tools.NewInMemoryToolRegistry(readTool)
	spec := BuildVerifierAgentSpec(BuildVerifierSpecParams{Tools: reg, MaxSteps: 6})
	require.Len(t, spec.Policies, 2)
	assert.Equal(t, "budget", spec.Policies[0].Name())
	assert.Equal(t, "force-finalize", spec.Policies[1].Name())

	dir, err := spec.Policies[1].PrepareStep(context.Background(), contracts.StepView{StepNumber: 5, MaxSteps: 6})
	require.NoError(t, err)
	assert.Equal(t, []string{VerifyDoneTool}, dir.ActiveTools)

	// Negative test: mock claims keep=true WITHOUT calling readFile -> downgraded to keep=false, unverified.
	noReadRunner := &mockRunner{
		runFn: func(_ context.Context, _ contracts.AgentSpec, _ contracts.AgentRunInput, _ contracts.ToolContext) (*contracts.RunState, error) {
			return &contracts.RunState{
				Status: contracts.StatusCompleted,
				Artifacts: []contracts.Artifact{{
					Type: VerifyDoneTool,
					Payload: map[string]any{
						"keep":       true,
						"confidence": "high",
						"evidence":   "auth.go:42: hallucinated",
						"rationale":  "fake claim",
					},
				}},
			}, nil
		},
	}
	vNoRead := NewSuggestionVerifier(noReadRunner, BuildVerifierSpecParams{Tools: reg, FullMaxSteps: 6})
	verdict, err := vNoRead.Verify(context.Background(), FinderSuggestion{
		RelevantFile:       "auth.go",
		RelevantLinesStart: 42,
		RelevantLinesEnd:   42,
		SuggestionContent:  "SQLi",
	}, contracts.ToolContext{RunID: "r1"})
	require.NoError(t, err)
	assert.False(t, verdict.Keep)
	assert.Equal(t, "unverified", verdict.Confidence)
	assert.Contains(t, verdict.Rationale, "readContainsLine failed")

	// Positive test: mock invokes wrapped readFile (verifying -20/+10 padding) -> kept!
	withReadRunner := &mockRunner{
		runFn: func(_ context.Context, sp contracts.AgentSpec, input contracts.AgentRunInput, tCtx contracts.ToolContext) (*contracts.RunState, error) {
			assert.Contains(t, input.Prompt, "VERIFIER_REPEAT_RULE")
			rf, ok := sp.Tools.Get("readFile")
			require.True(t, ok)
			_, rErr := rf.Execute(tCtx, map[string]any{"path": "auth.go", "startLine": float64(42), "endLine": float64(42)})
			require.NoError(t, rErr)
			return &contracts.RunState{
				Status: contracts.StatusCompleted,
				Artifacts: []contracts.Artifact{{
					Type: VerifyDoneTool,
					Payload: map[string]any{
						"keep":       true,
						"confidence": "high",
						"evidence":   "auth.go:42: db.Exec(q)",
						"rationale":  "confirmed",
					},
				}},
			}, nil
		},
	}
	vWithRead := NewSuggestionVerifier(withReadRunner, BuildVerifierSpecParams{
		Tools:        reg,
		FullMaxSteps: 6,
		PreviousReviewDecisions: []PreviousReviewDecision{
			{FilePath: "other.go", Line: 10, Title: "Already dismissed", Status: "dismissed", Reason: "intended"},
		},
	})
	verdict, err = vWithRead.Verify(context.Background(), FinderSuggestion{
		RelevantFile:       "auth.go",
		RelevantLinesStart: 42,
		RelevantLinesEnd:   42,
		SuggestionContent:  "SQLi",
	}, contracts.ToolContext{RunID: "r2"})
	require.NoError(t, err)
	assert.True(t, verdict.Keep)
	assert.Equal(t, 22, gotStart, "expected -20 padding from line 42")
	assert.Equal(t, 52, gotEnd, "expected +10 padding from line 42")

	// Prove-to-post confidence gate: keep=true with confidence=low MUST be withheld.
	lowConfRunner := &mockRunner{
		runFn: func(_ context.Context, sp contracts.AgentSpec, _ contracts.AgentRunInput, tCtx contracts.ToolContext) (*contracts.RunState, error) {
			rf, ok := sp.Tools.Get("readFile")
			require.True(t, ok)
			_, rErr := rf.Execute(tCtx, map[string]any{"path": "auth.go", "startLine": float64(42), "endLine": float64(42)})
			require.NoError(t, rErr)
			return &contracts.RunState{
				Status: contracts.StatusCompleted,
				Artifacts: []contracts.Artifact{{
					Type: VerifyDoneTool,
					Payload: map[string]any{
						"keep":       true,
						"confidence": "low",
						"evidence":   "auth.go:42: db.Exec(q)",
						"rationale":  "uncertain speculation",
					},
				}},
			}, nil
		},
	}
	vLow := NewSuggestionVerifier(lowConfRunner, BuildVerifierSpecParams{Tools: reg, FullMaxSteps: 6})
	verdict, err = vLow.Verify(context.Background(), FinderSuggestion{
		RelevantFile:       "auth.go",
		RelevantLinesStart: 42,
		RelevantLinesEnd:   42,
		SuggestionContent:  "maybe race",
	}, contracts.ToolContext{RunID: "r3"})
	require.NoError(t, err)
	assert.False(t, verdict.Keep)
	assert.Equal(t, "low", verdict.Confidence)
	assert.Contains(t, verdict.Rationale, "low-confidence verifier verdict withheld")

	// Context-sufficiency gate: context_sufficient=false MUST withhold keep=true.
	insuffRunner := &mockRunner{
		runFn: func(_ context.Context, sp contracts.AgentSpec, _ contracts.AgentRunInput, tCtx contracts.ToolContext) (*contracts.RunState, error) {
			rf, ok := sp.Tools.Get("readFile")
			require.True(t, ok)
			_, rErr := rf.Execute(tCtx, map[string]any{"path": "auth.go", "startLine": float64(42), "endLine": float64(42)})
			require.NoError(t, rErr)
			return &contracts.RunState{
				Status: contracts.StatusCompleted,
				Artifacts: []contracts.Artifact{{
					Type: VerifyDoneTool,
					Payload: map[string]any{
						"keep":               true,
						"confidence":         "high",
						"context_sufficient": false,
						"rationale":          "missing package.json to check TypeORM version",
					},
				}},
			}, nil
		},
	}
	vInsuff := NewSuggestionVerifier(insuffRunner, BuildVerifierSpecParams{Tools: reg, FullMaxSteps: 6})
	verdict, err = vInsuff.Verify(context.Background(), FinderSuggestion{
		RelevantFile:       "auth.go",
		RelevantLinesStart: 42,
		RelevantLinesEnd:   42,
		SuggestionContent:  "TypeORM null skipped",
	}, contracts.ToolContext{RunID: "r4"})
	require.NoError(t, err)
	assert.False(t, verdict.Keep)
	assert.Equal(t, "unverified", verdict.Confidence)
	assert.Contains(t, verdict.Rationale, "insufficient cross-file/manifest context")
}

func TestToolFailureStreakTracker_CapsAtThree(t *testing.T) {
	calls := 0
	failingTool := &BaseAgentTool{
		ToolName: "grep",
		ExecHandler: func(_ contracts.ToolContext, _ any) (contracts.ToolResult, error) {
			calls++
			return contracts.ToolResult{}, errors.New("ripgrep timeout")
		},
	}
	tracker := NewToolFailureStreakTracker(3)
	wrapped := WrapToolWithFailureStreak(failingTool, tracker)
	tCtx := contracts.ToolContext{RunID: "task-1"}

	r1, err := wrapped.Execute(tCtx, nil)
	assert.Error(t, err)
	assert.NotContains(t, r1.Output, "WARNING")

	r2, _ := wrapped.Execute(tCtx, nil)
	assert.Contains(t, r2.Output, "WARNING")
	assert.True(t, r2.IsError)

	r3, err := wrapped.Execute(tCtx, nil)
	assert.NoError(t, err)
	assert.True(t, r3.IsError)
	assert.Contains(t, r3.Output, "skipped after 3 consecutive failures")

	// 4th call MUST NOT invoke inner tool!
	r4, err := wrapped.Execute(tCtx, nil)
	assert.NoError(t, err)
	assert.True(t, r4.IsError)
	assert.Equal(t, 3, calls, "underlying tool must not execute once streak cap is reached")
}

type stubVerifier struct {
	verdict contracts.Verdict
	err     error
	calls   int
}

func (s *stubVerifier) Verify(_ context.Context, _ FinderSuggestion, _ contracts.ToolContext) (contracts.Verdict, error) {
	s.calls++
	return s.verdict, s.err
}

func TestSuggestionVerifier_SyntaxDisproveAndDualConsensus(t *testing.T) {
	files := map[string]string{
		"ok.go":   "package p\nfunc f(a int) int { return a + 1 }\n",
		"ok.json": `{"a": 1, "b": [2, 3]}`,
		"ok.py":   "def f(a=1, b=2):\n    return a + b\n",
		"bad.go":  "package p\nfunc f( {\n",
	}
	readTool := &BaseAgentTool{
		ToolName: "readFile",
		ExecHandler: func(_ contracts.ToolContext, input any) (contracts.ToolResult, error) {
			m := input.(map[string]any)
			p := m["path"].(string)
			return contracts.ToolResult{Output: files[p]}, nil
		},
	}
	reg := tools.NewInMemoryToolRegistry(readTool)
	keepHigh := &mockRunner{
		runFn: func(_ context.Context, spec contracts.AgentSpec, _ contracts.AgentRunInput, tCtx contracts.ToolContext) (*contracts.RunState, error) {
			rf, _ := spec.Tools.Get("readFile")
			_, _ = rf.Execute(tCtx, map[string]any{"path": "ok.go", "startLine": 1, "endLine": 1})
			return &contracts.RunState{
				Artifacts: []contracts.Artifact{{
					Type:    VerifyDoneTool,
					Payload: map[string]any{"keep": true, "confidence": "high", "rationale": "claimed syntax error"},
				}},
			}, nil
		},
	}
	makeRunner := func(path string, keep bool) contracts.AgentRunner {
		return &mockRunner{
			runFn: func(_ context.Context, spec contracts.AgentSpec, _ contracts.AgentRunInput, tCtx contracts.ToolContext) (*contracts.RunState, error) {
				rf, _ := spec.Tools.Get("readFile")
				_, _ = rf.Execute(tCtx, map[string]any{"path": path, "startLine": 1, "endLine": 1})
				return &contracts.RunState{
					Artifacts: []contracts.Artifact{{
						Type:    VerifyDoneTool,
						Payload: map[string]any{"keep": keep, "confidence": "high", "rationale": "test"},
					}},
				}, nil
			},
		}
	}

	// Valid .go/.json/.py claiming syntax error MUST be disproved and dropped.
	for _, fn := range []string{"ok.go", "ok.json", "ok.py"} {
		v := NewSuggestionVerifier(makeRunner(fn, true), BuildVerifierSpecParams{Tools: reg, FullMaxSteps: 6})
		vd, err := v.Verify(context.Background(), FinderSuggestion{
			RelevantFile: fn, RelevantLinesStart: 1, RelevantLinesEnd: 1,
			SuggestionContent: "Function signature contains a syntax error",
		}, contracts.ToolContext{RunID: fn})
		require.NoError(t, err)
		assert.False(t, vd.Keep, "expected valid %s syntax-error claim to be disproved", fn)
		assert.Contains(t, vd.Rationale, "execution-grounded gate")
	}

	// Real syntax error in bad.go MUST survive.
	vBad := NewSuggestionVerifier(makeRunner("bad.go", true), BuildVerifierSpecParams{Tools: reg, FullMaxSteps: 6})
	vdBad, err := vBad.Verify(context.Background(), FinderSuggestion{
		RelevantFile: "bad.go", RelevantLinesStart: 1, RelevantLinesEnd: 1,
		SuggestionContent: "Function signature contains a syntax error",
	}, contracts.ToolContext{RunID: "bad"})
	require.NoError(t, err)
	assert.True(t, vdBad.Keep)

	// 2-of-2 cross-family consensus tests.
	secDrop := &stubVerifier{verdict: contracts.Verdict{Keep: false, Confidence: "high", Rationale: "upstream guard"}}
	vDrop := NewSuggestionVerifier(keepHigh, BuildVerifierSpecParams{
		ModelID: "gemma-4", SecondaryModelID: "gemini-2.5", SecondaryVerifier: secDrop, Tools: reg, FullMaxSteps: 6,
	})
	vd, err := vDrop.Verify(context.Background(), FinderSuggestion{
		RelevantFile: "ok.go", RelevantLinesStart: 1, RelevantLinesEnd: 1, SuggestionContent: "logic bug", Severity: "high",
	}, contracts.ToolContext{RunID: "c1"})
	require.NoError(t, err)
	assert.False(t, vd.Keep)
	assert.Equal(t, 1, secDrop.calls)

	secKeep := &stubVerifier{verdict: contracts.Verdict{Keep: true, Confidence: "high"}}
	vKeep := NewSuggestionVerifier(keepHigh, BuildVerifierSpecParams{
		ModelID: "gemma-4", SecondaryModelID: "gemini-2.5", SecondaryVerifier: secKeep, Tools: reg, FullMaxSteps: 6,
	})
	vd, err = vKeep.Verify(context.Background(), FinderSuggestion{
		RelevantFile: "ok.go", RelevantLinesStart: 1, RelevantLinesEnd: 1, SuggestionContent: "logic bug", Severity: "high",
	}, contracts.ToolContext{RunID: "c2"})
	require.NoError(t, err)
	assert.True(t, vd.Keep)
	assert.Equal(t, 1, secKeep.calls)

	// Primary drop skips secondary call.
	secSkip := &stubVerifier{verdict: contracts.Verdict{Keep: true}}
	vSkip := NewSuggestionVerifier(makeRunner("ok.go", false), BuildVerifierSpecParams{
		ModelID: "gemma-4", SecondaryModelID: "gemini-2.5", SecondaryVerifier: secSkip, Tools: reg, FullMaxSteps: 6,
	})
	vd, err = vSkip.Verify(context.Background(), FinderSuggestion{
		RelevantFile: "ok.go", RelevantLinesStart: 1, RelevantLinesEnd: 1, SuggestionContent: "logic bug", Severity: "high",
	}, contracts.ToolContext{RunID: "c3"})
	require.NoError(t, err)
	assert.False(t, vd.Keep)
	assert.Equal(t, 0, secSkip.calls)

	// Secondary error fails closed.
	secErr := &stubVerifier{err: errors.New("rate limit")}
	vErr := NewSuggestionVerifier(keepHigh, BuildVerifierSpecParams{
		ModelID: "gemma-4", SecondaryModelID: "gemini-2.5", SecondaryVerifier: secErr, Tools: reg, FullMaxSteps: 6,
	})
	vd, err = vErr.Verify(context.Background(), FinderSuggestion{
		RelevantFile: "ok.go", RelevantLinesStart: 1, RelevantLinesEnd: 1, SuggestionContent: "logic bug", Severity: "high",
	}, contracts.ToolContext{RunID: "c4"})
	require.NoError(t, err)
	assert.False(t, vd.Keep)
	assert.Equal(t, "unverified", vd.Confidence)

	// Same model family rejected (fail-closed).
	secSame := &stubVerifier{verdict: contracts.Verdict{Keep: true}}
	vSame := NewSuggestionVerifier(keepHigh, BuildVerifierSpecParams{
		ModelID: "gemma-4", SecondaryModelID: "GEMMA-4", SecondaryVerifier: secSame, Tools: reg, FullMaxSteps: 6,
	})
	vd, err = vSame.Verify(context.Background(), FinderSuggestion{
		RelevantFile: "ok.go", RelevantLinesStart: 1, RelevantLinesEnd: 1, SuggestionContent: "logic bug", Severity: "high",
	}, contracts.ToolContext{RunID: "c5"})
	require.NoError(t, err)
	assert.False(t, vd.Keep)
	assert.Equal(t, 0, secSame.calls)
}
