package orchestrator

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestVerifyRuleFindingTwoStage_AllVerdictsAndReadLineGate(t *testing.T) {
	rule := DrixyRule{ID: uuid.New(), Name: "No raw exec", Prompt: "Never shell out with user input"}
	finding := AgentFinding{FilePath: "internal/exec.go", StartLine: 15, Description: "Calls sh -c"}

	// 1. Hallucinated line not in Stage-1 reads -> insufficient_evidence without calling Stage-2 judge.
	judgeCalled := false
	res := VerifyRuleFindingTwoStage(context.Background(), finding, rule,
		func(_ context.Context, _ AgentFinding, _ DrixyRule) ([]RuleEvidenceRead, error) {
			return []RuleEvidenceRead{{Path: "internal/exec.go", StartLine: 1, Content: "1: package main\n2: func ok() {}"}}, nil
		},
		func(_ context.Context, _, _ string) (string, error) {
			judgeCalled = true
			return `{"verdict":"violated","rationale":"bad"}`, nil
		},
	)
	assert.False(t, judgeCalled)
	assert.Equal(t, RuleVerdictInsufficientEvidence, res.Verdict)
	assert.False(t, res.ReadVerifiedInCode)

	// 2. Real read + violated verdict -> kept as violated.
	res = VerifyRuleFindingTwoStage(context.Background(), finding, rule,
		func(_ context.Context, _ AgentFinding, _ DrixyRule) ([]RuleEvidenceRead, error) {
			return []RuleEvidenceRead{{Path: "internal/exec.go", StartLine: 14, Content: "14: func run(u string) {\n15: exec.Command(\"sh\", \"-c\", u)\n16: }"}}, nil
		},
		func(_ context.Context, _, _ string) (string, error) {
			return `{"verdict":"violated","rationale":"shells out","citedPath":"internal/exec.go","citedLine":15}`, nil
		},
	)
	require.Equal(t, RuleVerdictViolated, res.Verdict)
	assert.True(t, res.ReadVerifiedInCode)

	// 3. Existing regression test pins behavior -> downgraded to not_applicable.
	res = VerifyRuleFindingTwoStage(context.Background(), finding, rule,
		func(_ context.Context, _ AgentFinding, _ DrixyRule) ([]RuleEvidenceRead, error) {
			return []RuleEvidenceRead{{Path: "internal/exec.go", StartLine: 15, Content: "15: exec.Command(\"sh\", \"-c\", u)"}}, nil
		},
		func(_ context.Context, _, _ string) (string, error) {
			return `{"verdict":"violated","rationale":"pinned","pinnedByTest":true}`, nil
		},
	)
	assert.Equal(t, RuleVerdictNotApplicable, res.Verdict)

	// 4. Satisfied verdict passes through.
	res = VerifyRuleFindingTwoStage(context.Background(), finding, rule,
		func(_ context.Context, _ AgentFinding, _ DrixyRule) ([]RuleEvidenceRead, error) {
			return []RuleEvidenceRead{{Path: "internal/exec.go", StartLine: 15, Content: "15: exec.Command(\"echo\", u)"}}, nil
		},
		func(_ context.Context, _, _ string) (string, error) {
			return `{"verdict":"satisfied","rationale":"uses safe exec args"}`, nil
		},
	)
	assert.Equal(t, RuleVerdictSatisfied, res.Verdict)
}
