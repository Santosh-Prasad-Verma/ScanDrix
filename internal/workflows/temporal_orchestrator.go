package workflows

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
)

const (
	DefaultTemporalTaskQueue = "scandrix-durable-workflows"

	SignalPause          = "scandrix.pause"
	SignalResume         = "scandrix.resume"
	SignalHumanApproval  = "scandrix.human_approval"
	SignalSteer          = "scandrix.steer"
	QueryWorkflowState   = "scandrix.state"
)

// DurableRunKind identifies stateful multi-minute ScanDrix workflows orchestrated by Temporal.
type DurableRunKind string

const (
	KindCodingAgent DurableRunKind = "coding_agent"
	KindDeepVerify  DurableRunKind = "deep_verify"
	KindFeaturePlan DurableRunKind = "feature_plan"
)

// DurableRunInput carries immutable inputs for a Temporal workflow execution.
type DurableRunInput struct {
	RunID                 string         `json:"run_id"`
	WorkspaceID           string         `json:"workspace_id"`
	RepositoryID          string         `json:"repository_id,omitempty"`
	Kind                  DurableRunKind `json:"kind"`
	Prompt                string         `json:"prompt"`
	RequireHumanApproval  bool           `json:"require_human_approval"`
	ApprovalTimeout       time.Duration  `json:"approval_timeout,omitempty"`
	Steps                 []string       `json:"steps,omitempty"`
}

// HumanApprovalSignal delivers approve/reject decisions from ChatOps, PR comment, or Web UI.
type HumanApprovalSignal struct {
	Approved bool   `json:"approved"`
	Actor    string `json:"actor"`
	Reason   string `json:"reason,omitempty"`
}

// SteeringSignal delivers mid-run user redirection without discarding workflow state.
type SteeringSignal struct {
	Actor       string `json:"actor"`
	Instruction string `json:"instruction"`
}

// DurableRunState exposes live Temporal workflow state via queries.
type DurableRunState struct {
	RunID            string   `json:"run_id"`
	Phase            string   `json:"phase"`
	CurrentStepIndex int      `json:"current_step_index"`
	Paused           bool     `json:"paused"`
	AwaitingApproval bool     `json:"awaiting_approval"`
	Approved         *bool    `json:"approved,omitempty"`
	SteeringHistory  []string `json:"steering_history,omitempty"`
	CompletedSteps   []string `json:"completed_steps,omitempty"`
	LastError        string   `json:"last_error,omitempty"`
}

// DurableRunOutput summarizes final workflow completion or cancellation.
type DurableRunOutput struct {
	Status          string   `json:"status"` // COMPLETED | REJECTED | CANCELLED | TIMED_OUT
	CompletedSteps  []string `json:"completed_steps"`
	SteeringApplied []string `json:"steering_applied,omitempty"`
	Summary         string   `json:"summary"`
}

// StepExecutionInput is passed cleanly to deterministic Temporal activities.
type StepExecutionInput struct {
	RunID           string         `json:"run_id"`
	WorkspaceID     string         `json:"workspace_id"`
	Kind            DurableRunKind `json:"kind"`
	StepName        string         `json:"step_name"`
	Prompt          string         `json:"prompt"`
	SteeringNotes   []string       `json:"steering_notes,omitempty"`
}

// StepExecutionResult returns activity output back into Temporal history.
type StepExecutionResult struct {
	StepName string `json:"step_name"`
	Summary  string `json:"summary"`
}

// StepExecutor defines backend implementation hooks executed as durable Temporal activities.
type StepExecutor interface {
	ExecuteStep(ctx context.Context, input StepExecutionInput) (StepExecutionResult, error)
	CleanupRun(ctx context.Context, runID, reason string) error
}

// Activities hosts Temporal activity methods bound to a StepExecutor.
type Activities struct {
	Executor StepExecutor
}

// RunWorkflowStep executes one durable workflow step inside an activity with retry protection.
func (a *Activities) RunWorkflowStep(ctx context.Context, input StepExecutionInput) (StepExecutionResult, error) {
	if a == nil || a.Executor == nil {
		return StepExecutionResult{}, errors.New("step executor unavailable")
	}
	return a.Executor.ExecuteStep(ctx, input)
}

// CleanupWorkflowRun runs compensating cleanup on cancellation or rejection.
func (a *Activities) CleanupWorkflowRun(ctx context.Context, runID, reason string) error {
	if a == nil || a.Executor == nil {
		return nil
	}
	return a.Executor.CleanupRun(ctx, runID, reason)
}

// DurableAgentWorkflow executes stateful steps with pause/resume, mid-run steering, human approval gates, and cleanup.
func DurableAgentWorkflow(ctx workflow.Context, input DurableRunInput) (DurableRunOutput, error) {
	steps := input.Steps
	if len(steps) == 0 {
		steps = []string{"plan", "execute", "verify"}
	}
	if input.ApprovalTimeout <= 0 {
		input.ApprovalTimeout = 24 * time.Hour
	}

	state := DurableRunState{
		RunID: input.RunID,
		Phase: "running",
	}
	if err := workflow.SetQueryHandler(ctx, QueryWorkflowState, func() (DurableRunState, error) {
		return state, nil
	}); err != nil {
		return DurableRunOutput{}, err
	}

	pauseCh := workflow.GetSignalChannel(ctx, SignalPause)
	resumeCh := workflow.GetSignalChannel(ctx, SignalResume)
	approvalCh := workflow.GetSignalChannel(ctx, SignalHumanApproval)
	steerCh := workflow.GetSignalChannel(ctx, SignalSteer)

	drainNonBlockingSignals := func() {
		for {
			drained := false
			if pauseCh.ReceiveAsync(&struct{}{}) {
				state.Paused = true
				state.Phase = "paused"
				drained = true
			}
			if resumeCh.ReceiveAsync(&struct{}{}) {
				state.Paused = false
				if !state.AwaitingApproval {
					state.Phase = "running"
				}
				drained = true
			}
			var s SteeringSignal
			if steerCh.ReceiveAsync(&s) {
				note := strings.TrimSpace(s.Instruction)
				if note != "" {
					state.SteeringHistory = append(state.SteeringHistory, note)
				}
				drained = true
			}
			if !drained {
				break
			}
		}
	}

	waitWhilePaused := func() bool {
		drainNonBlockingSignals()
		for state.Paused {
			if ctx.Err() != nil {
				return false
			}
			sel := workflow.NewSelector(ctx)
			sel.AddReceive(resumeCh, func(c workflow.ReceiveChannel, _ bool) {
				var dummy struct{}
				c.Receive(ctx, &dummy)
				state.Paused = false
				state.Phase = "running"
			})
			sel.AddReceive(steerCh, func(c workflow.ReceiveChannel, _ bool) {
				var s SteeringSignal
				c.Receive(ctx, &s)
				if note := strings.TrimSpace(s.Instruction); note != "" {
					state.SteeringHistory = append(state.SteeringHistory, note)
				}
			})
			sel.AddReceive(ctx.Done(), func(c workflow.ReceiveChannel, _ bool) {
				var dummy struct{}
				c.Receive(ctx, &dummy)
			})
			sel.Select(ctx)
			if ctx.Err() != nil {
				return false
			}
		}
		return true
	}

	actOpts := workflow.ActivityOptions{
		StartToCloseTimeout: 10 * time.Minute,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    2 * time.Second,
			BackoffCoefficient: 2.0,
			MaximumInterval:    30 * time.Second,
			MaximumAttempts:    3,
		},
	}
	actCtx := workflow.WithActivityOptions(ctx, actOpts)

	cleanupOnCancel := func(reason string) {
		discCtx, _ := workflow.NewDisconnectedContext(ctx)
		cleanOpts := workflow.WithActivityOptions(discCtx, workflow.ActivityOptions{StartToCloseTimeout: 1 * time.Minute})
		_ = workflow.ExecuteActivity(cleanOpts, "CleanupWorkflowRun", input.RunID, reason).Get(cleanOpts, nil)
	}

	var lastSummary string
	for idx, stepName := range steps {
		state.CurrentStepIndex = idx
		if !waitWhilePaused() {
			cleanupOnCancel("workflow cancelled while paused")
			return DurableRunOutput{
				Status:          "CANCELLED",
				CompletedSteps:  state.CompletedSteps,
				SteeringApplied: state.SteeringHistory,
				Summary:         "Workflow cancelled",
			}, nil
		}

		// Pause for explicit human approval signal before the final apply/verify mutation step when required.
		if input.RequireHumanApproval && idx == len(steps)-1 && state.Approved == nil {
			state.AwaitingApproval = true
			state.Phase = "awaiting_human_approval"
			timerCtx, timerCancel := workflow.WithCancel(ctx)
			timerFuture := workflow.NewTimer(timerCtx, input.ApprovalTimeout)
			timedOut := false

			for state.Approved == nil && !timedOut && ctx.Err() == nil {
				sel := workflow.NewSelector(ctx)
				sel.AddReceive(approvalCh, func(c workflow.ReceiveChannel, _ bool) {
					var sig HumanApprovalSignal
					c.Receive(ctx, &sig)
					approved := sig.Approved
					state.Approved = &approved
					state.AwaitingApproval = false
				})
				sel.AddReceive(steerCh, func(c workflow.ReceiveChannel, _ bool) {
					var s SteeringSignal
					c.Receive(ctx, &s)
					if note := strings.TrimSpace(s.Instruction); note != "" {
						state.SteeringHistory = append(state.SteeringHistory, note)
					}
				})
				sel.AddFuture(timerFuture, func(f workflow.Future) {
					if err := f.Get(ctx, nil); err == nil {
						timedOut = true
					}
				})
				sel.AddReceive(ctx.Done(), func(c workflow.ReceiveChannel, _ bool) {
					var dummy struct{}
					c.Receive(ctx, &dummy)
				})
				sel.Select(ctx)
			}
			timerCancel()

			if ctx.Err() != nil {
				cleanupOnCancel("workflow cancelled awaiting approval")
				return DurableRunOutput{Status: "CANCELLED", CompletedSteps: state.CompletedSteps, SteeringApplied: state.SteeringHistory}, nil
			}
			if timedOut {
				state.Phase = "timed_out"
				cleanupOnCancel("human approval timed out")
				return DurableRunOutput{Status: "TIMED_OUT", CompletedSteps: state.CompletedSteps, SteeringApplied: state.SteeringHistory, Summary: "Approval timed out"}, nil
			}
			if state.Approved != nil && !*state.Approved {
				state.Phase = "rejected"
				cleanupOnCancel("human rejected approval")
				return DurableRunOutput{Status: "REJECTED", CompletedSteps: state.CompletedSteps, SteeringApplied: state.SteeringHistory, Summary: "Rejected by human reviewer"}, nil
			}
			state.Phase = "running"
		}

		drainNonBlockingSignals()
		var res StepExecutionResult
		err := workflow.ExecuteActivity(actCtx, "RunWorkflowStep", StepExecutionInput{
			RunID:         input.RunID,
			WorkspaceID:   input.WorkspaceID,
			Kind:          input.Kind,
			StepName:      stepName,
			Prompt:        input.Prompt,
			SteeringNotes: append([]string(nil), state.SteeringHistory...),
		}).Get(actCtx, &res)
		if err != nil {
			if temporal.IsCanceledError(err) || ctx.Err() != nil {
				cleanupOnCancel("workflow cancelled during step execution")
				return DurableRunOutput{Status: "CANCELLED", CompletedSteps: state.CompletedSteps, SteeringApplied: state.SteeringHistory}, nil
			}
			state.LastError = err.Error()
			state.Phase = "failed"
			return DurableRunOutput{}, err
		}
		state.CompletedSteps = append(state.CompletedSteps, stepName)
		lastSummary = res.Summary
	}

	state.Phase = "completed"
	return DurableRunOutput{
		Status:          "COMPLETED",
		CompletedSteps:  state.CompletedSteps,
		SteeringApplied: state.SteeringHistory,
		Summary:         lastSummary,
	}, nil
}

// TemporalConfig configures Temporal client & worker registration alongside fast RabbitMQ outbox buffering.
type TemporalConfig struct {
	HostPort  string
	Namespace string
	TaskQueue string
}

// LoadTemporalConfigFromEnv reads Temporal settings from environment variables.
func LoadTemporalConfigFromEnv() TemporalConfig {
	tq := strings.TrimSpace(os.Getenv("TEMPORAL_TASK_QUEUE"))
	if tq == "" {
		tq = DefaultTemporalTaskQueue
	}
	ns := strings.TrimSpace(os.Getenv("TEMPORAL_NAMESPACE"))
	if ns == "" {
		ns = client.DefaultNamespace
	}
	return TemporalConfig{
		HostPort:  strings.TrimSpace(os.Getenv("TEMPORAL_HOST_PORT")),
		Namespace: ns,
		TaskQueue: tq,
	}
}

// DurableOrchestrator manages Temporal client lifecycle and workflow signals/queries.
type DurableOrchestrator struct {
	client    client.Client
	taskQueue string
}

// NewDurableOrchestrator dials Temporal when HostPort is configured; returns (nil, nil) fail-open when disabled.
func NewDurableOrchestrator(cfg TemporalConfig) (*DurableOrchestrator, error) {
	if strings.TrimSpace(cfg.HostPort) == "" {
		return nil, nil
	}
	c, err := client.Dial(client.Options{
		HostPort:  cfg.HostPort,
		Namespace: cfg.Namespace,
	})
	if err != nil {
		return nil, fmt.Errorf("dial temporal %q: %w", cfg.HostPort, err)
	}
	tq := cfg.TaskQueue
	if tq == "" {
		tq = DefaultTemporalTaskQueue
	}
	return &DurableOrchestrator{client: c, taskQueue: tq}, nil
}

// Close closes the underlying Temporal client connection.
func (o *DurableOrchestrator) Close() {
	if o != nil && o.client != nil {
		o.client.Close()
	}
}

// StartWorker registers DurableAgentWorkflow and Activities on the configured task queue.
func (o *DurableOrchestrator) StartWorker(executor StepExecutor) (worker.Worker, error) {
	if o == nil || o.client == nil {
		return nil, errors.New("temporal orchestrator not initialized")
	}
	w := worker.New(o.client, o.taskQueue, worker.Options{})
	w.RegisterWorkflow(DurableAgentWorkflow)
	acts := &Activities{Executor: executor}
	w.RegisterActivity(acts.RunWorkflowStep)
	w.RegisterActivity(acts.CleanupWorkflowRun)
	if err := w.Start(); err != nil {
		return nil, err
	}
	return w, nil
}

// ScopedWorkflowID constructs a tenant-isolated Temporal workflow ID.
func ScopedWorkflowID(workspaceID, runID string) (string, error) {
	ws := strings.TrimSpace(workspaceID)
	run := strings.TrimSpace(runID)
	if ws == "" || run == "" {
		return "", errors.New("workspace_id and run_id are required")
	}
	return "scandrix-run-" + ws + "-" + run, nil
}

// StartDurableRun launches a new stateful workflow execution scoped to input.WorkspaceID.
func (o *DurableOrchestrator) StartDurableRun(ctx context.Context, input DurableRunInput) (string, error) {
	if o == nil || o.client == nil {
		return "", errors.New("temporal orchestrator not configured (TEMPORAL_HOST_PORT missing)")
	}
	wfID, err := ScopedWorkflowID(input.WorkspaceID, input.RunID)
	if err != nil {
		return "", err
	}
	we, err := o.client.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
		ID:        wfID,
		TaskQueue: o.taskQueue,
	}, DurableAgentWorkflow, input)
	if err != nil {
		return "", err
	}
	return we.GetRunID(), nil
}

func (o *DurableOrchestrator) PauseRun(ctx context.Context, workspaceID, runID string) error {
	wfID, err := ScopedWorkflowID(workspaceID, runID)
	if err != nil {
		return err
	}
	return o.client.SignalWorkflow(ctx, wfID, "", SignalPause, struct{}{})
}
func (o *DurableOrchestrator) ResumeRun(ctx context.Context, workspaceID, runID string) error {
	wfID, err := ScopedWorkflowID(workspaceID, runID)
	if err != nil {
		return err
	}
	return o.client.SignalWorkflow(ctx, wfID, "", SignalResume, struct{}{})
}
func (o *DurableOrchestrator) ApproveRun(ctx context.Context, workspaceID, runID string, sig HumanApprovalSignal) error {
	wfID, err := ScopedWorkflowID(workspaceID, runID)
	if err != nil {
		return err
	}
	return o.client.SignalWorkflow(ctx, wfID, "", SignalHumanApproval, sig)
}
func (o *DurableOrchestrator) SteerRun(ctx context.Context, workspaceID, runID string, sig SteeringSignal) error {
	wfID, err := ScopedWorkflowID(workspaceID, runID)
	if err != nil {
		return err
	}
	return o.client.SignalWorkflow(ctx, wfID, "", SignalSteer, sig)
}
func (o *DurableOrchestrator) CancelRun(ctx context.Context, workspaceID, runID string) error {
	wfID, err := ScopedWorkflowID(workspaceID, runID)
	if err != nil {
		return err
	}
	return o.client.CancelWorkflow(ctx, wfID, "")
}
func (o *DurableOrchestrator) QueryRunState(ctx context.Context, workspaceID, runID string) (DurableRunState, error) {
	wfID, err := ScopedWorkflowID(workspaceID, runID)
	if err != nil {
		return DurableRunState{}, err
	}
	resp, err := o.client.QueryWorkflow(ctx, wfID, "", QueryWorkflowState)
	if err != nil {
		return DurableRunState{}, err
	}
	var st DurableRunState
	if err := resp.Get(&st); err != nil {
		return DurableRunState{}, err
	}
	return st, nil
}
