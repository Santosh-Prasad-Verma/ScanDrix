package workflows

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/testsuite"
)

type stubExecutor struct {
	mu       sync.Mutex
	steps    []StepExecutionInput
	cleaned  []string
}

func (s *stubExecutor) ExecuteStep(ctx context.Context, input StepExecutionInput) (StepExecutionResult, error) {
	s.mu.Lock()
	s.steps = append(s.steps, input)
	s.mu.Unlock()
	return StepExecutionResult{StepName: input.StepName, Summary: "done " + input.StepName}, nil
}

func (s *stubExecutor) CleanupRun(ctx context.Context, runID, reason string) error {
	s.mu.Lock()
	s.cleaned = append(s.cleaned, runID+":"+reason)
	s.mu.Unlock()
	return nil
}

func TestDurableAgentWorkflow_PauseResumeSteerHumanApproval(t *testing.T) {
	var ts testsuite.WorkflowTestSuite
	env := ts.NewTestWorkflowEnvironment()
	exec := &stubExecutor{}
	acts := &Activities{Executor: exec}
	env.RegisterActivity(acts.RunWorkflowStep)
	env.RegisterActivity(acts.CleanupWorkflowRun)

	// Immediately pause before step 0, steer mid-run, resume, and approve before final step
	env.RegisterDelayedCallback(func() {
		env.SignalWorkflow(SignalPause, struct{}{})
	}, 0)
	env.RegisterDelayedCallback(func() {
		env.SignalWorkflow(SignalSteer, SteeringSignal{
			Actor:       "tarun",
			Instruction: "Ensure migrations include FORCE ROW LEVEL SECURITY",
		})
	}, 200*time.Millisecond)
	env.RegisterDelayedCallback(func() {
		env.SignalWorkflow(SignalResume, struct{}{})
	}, 400*time.Millisecond)
	env.RegisterDelayedCallback(func() {
		env.SignalWorkflow(SignalHumanApproval, HumanApprovalSignal{
			Approved: true,
			Actor:    "tarun",
		})
	}, 800*time.Millisecond)

	env.ExecuteWorkflow(DurableAgentWorkflow, DurableRunInput{
		RunID:                "wf-1",
		WorkspaceID:          "ws-1",
		Kind:                 KindCodingAgent,
		Prompt:               "Add RLS policy",
		RequireHumanApproval: true,
		ApprovalTimeout:      5 * time.Minute,
		Steps:                []string{"plan", "implement", "verify"},
	})

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())

	var out DurableRunOutput
	require.NoError(t, env.GetWorkflowResult(&out))
	require.Equal(t, "COMPLETED", out.Status)
	require.Equal(t, []string{"plan", "implement", "verify"}, out.CompletedSteps)
	require.Contains(t, out.SteeringApplied, "Ensure migrations include FORCE ROW LEVEL SECURITY")
	require.Len(t, exec.steps, 3)

	// Query state confirms final completed phase
	qRes, err := env.QueryWorkflow(QueryWorkflowState)
	require.NoError(t, err)
	var st DurableRunState
	require.NoError(t, qRes.Get(&st))
	require.Equal(t, "completed", st.Phase)
}

func TestDurableAgentWorkflow_CancellationTriggersCleanup(t *testing.T) {
	var ts testsuite.WorkflowTestSuite
	env := ts.NewTestWorkflowEnvironment()
	exec := &stubExecutor{}
	acts := &Activities{Executor: exec}
	env.RegisterActivity(acts.RunWorkflowStep)
	env.RegisterActivity(acts.CleanupWorkflowRun)

	env.RegisterDelayedCallback(func() {
		env.CancelWorkflow()
	}, 300*time.Millisecond)

	env.ExecuteWorkflow(DurableAgentWorkflow, DurableRunInput{
		RunID:                "wf-cancel",
		WorkspaceID:          "ws-1",
		Kind:                 KindDeepVerify,
		Prompt:               "Verify PoC",
		RequireHumanApproval: true,
		ApprovalTimeout:      5 * time.Minute,
		Steps:                []string{"plan", "verify"},
	})

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())

	var out DurableRunOutput
	require.NoError(t, env.GetWorkflowResult(&out))
	require.Equal(t, "CANCELLED", out.Status)
	require.NotEmpty(t, exec.cleaned)
}

func TestScopedWorkflowID_RequiresWorkspaceAndRunID(t *testing.T) {
	_, err := ScopedWorkflowID("", "run-1")
	require.Error(t, err)
	_, err = ScopedWorkflowID("ws-1", "")
	require.Error(t, err)
	id, err := ScopedWorkflowID("ws-1", "run-1")
	require.NoError(t, err)
	require.Equal(t, "scandrix-run-ws-1-run-1", id)
}
