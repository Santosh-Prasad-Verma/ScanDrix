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
