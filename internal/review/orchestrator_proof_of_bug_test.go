// Copyright (c) ScanDrix Authors. All rights reserved.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package review

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	harnessContracts "github.com/scandrix/backend/internal/agentharness/contracts"
	"github.com/scandrix/backend/internal/agentharness/infrastructure/runner"
	sandboxContracts "github.com/scandrix/backend/internal/sandbox/contracts"
	"github.com/scandrix/backend/pkg/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type orchestratorTempDirSandbox struct {
	id  uuid.UUID
	dir string
}

func (s *orchestratorTempDirSandbox) GetID() uuid.UUID { return s.id }
func (s *orchestratorTempDirSandbox) GetTier() sandboxContracts.SandboxTier {
	return sandboxContracts.TierMicroVM
}
func (s *orchestratorTempDirSandbox) GetRepoDir() string                              { return s.dir }
func (s *orchestratorTempDirSandbox) GetBaseBranch() string                           { return "main" }
func (s *orchestratorTempDirSandbox) RemoteCommands() sandboxContracts.RemoteCommands { return nil }
func (s *orchestratorTempDirSandbox) Cleanup(_ context.Context) error                 { return nil }
func (s *orchestratorTempDirSandbox) Destroy(_ context.Context) error                 { return nil }
func (s *orchestratorTempDirSandbox) ReadFile(relPath string) ([]byte, error) {
	return os.ReadFile(filepath.Join(s.dir, relPath))
}
func (s *orchestratorTempDirSandbox) WriteFile(relPath string, data []byte) error {
	target := filepath.Join(s.dir, relPath)
	if err := os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
		return err
	}
	return os.WriteFile(target, data, 0o600)
}
func (s *orchestratorTempDirSandbox) Run(ctx context.Context, cmdStr string, _ map[string]string, timeout time.Duration) (*sandboxContracts.SandboxRunResult, error) {
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	cmd := exec.CommandContext(ctx, "sh", "-c", cmdStr)
	cmd.Dir = s.dir
	out, err := cmd.CombinedOutput()
	exitCode := 0
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			exitCode = ee.ExitCode()
		} else {
			return nil, err
		}
	}
	return &sandboxContracts.SandboxRunResult{
		ExitCode: exitCode,
		Stdout:   string(out),
		TimedOut: ctx.Err() == context.DeadlineExceeded,
	}, nil
}
func (s *orchestratorTempDirSandbox) RunCommand(_ context.Context, _ sandboxContracts.CommandRequest) (*sandboxContracts.CommandResult, error) {
	return &sandboxContracts.CommandResult{ExitCode: 0}, nil
}

type stubProofSandboxLeaseMgr struct {
	sb sandboxContracts.SandboxInstance
}

func (m *stubProofSandboxLeaseMgr) Acquire(_ context.Context, _, _ string, _ time.Duration, _ *sandboxContracts.CreateSandboxParams) (*sandboxContracts.AcquireResult, error) {
	return &sandboxContracts.AcquireResult{
		Sandbox:    m.sb,
		LeaseID:    "lease-pob-1",
		SandboxID:  m.sb.GetID().String(),
		WasCreated: true,
	}, nil
}
func (m *stubProofSandboxLeaseMgr) Release(_ context.Context, _ string, _ *sandboxContracts.ReleaseOptions) error {
	return nil
}
func (m *stubProofSandboxLeaseMgr) Invalidate(_ context.Context, _ string) error {
	return nil
}

func TestOrchestrator_DynamicProofOfBugSynthesizedInLivePRReview(t *testing.T) {
	dir := t.TempDir()
	sb := &orchestratorTempDirSandbox{id: uuid.New(), dir: dir}
	require.NoError(t, sb.WriteFile("go.mod", []byte("module example.com/prpob\n\ngo 1.22\n")))

	vulnFile := `package cmdutil

import "os/exec"

func BuildEcho(userInput string) *exec.Cmd {
	return exec.Command("sh", "-c", "echo " + userInput)
}
`
	require.NoError(t, sb.WriteFile("cmdutil/exec.go", []byte(vulnFile)))

	rawDiff := `diff --git a/cmdutil/exec.go b/cmdutil/exec.go
index 1111111..2222222 100644
--- a/cmdutil/exec.go
+++ b/cmdutil/exec.go
@@ -1,6 +1,7 @@
 package cmdutil
 
 import "os/exec"
 
 func BuildEcho(userInput string) *exec.Cmd {
+	return exec.Command("sh", "-c", "echo " + userInput)
 }
`

	agentRunner := runner.NewGoAgentRunner(func(_ context.Context, req runner.ModelTurnRequest) (*runner.ModelTurnResult, error) {
		if strings.Contains(req.SystemPrompt, "strict adversarial code review verifier") {
			if len(req.Messages) == 1 {
				return &runner.ModelTurnResult{
					ToolCalls: []harnessContracts.ToolCallRecord{
						{ID: "tc-read", Name: "readFile", Input: map[string]any{"path": "cmdutil/exec.go", "startLine": float64(1), "endLine": float64(7)}},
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
							"evidence":   `cmdutil/exec.go:6: return exec.Command("sh", "-c", "echo " + userInput)`,
							"rationale":  "Confirmed unsanitized userInput passed directly to sh -c.",
						},
					},
				},
			}, nil
		}
		if req.SystemPrompt != "" && req.Messages != nil {
			// Emit finding with targeted snippet replacement matching cmdutil/exec.go.
			return &runner.ModelTurnResult{
				ToolCalls: []harnessContracts.ToolCallRecord{
					{
						ID:   "tc-cmdi",
						Name: "submitResult",
						Input: map[string]any{
							"suggestions": []map[string]any{
								{
									"relevantFile":       "cmdutil/exec.go",
									"label":              "security",
									"severity":           "high",
									"oneSentenceSummary": "Command injection via sh -c string concatenation",
									"suggestionContent":  "Unsanitized user input passed directly into sh -c command interpreter.",
									"existingCode":       `return exec.Command("sh", "-c", "echo " + userInput)`,
									"improvedCode":       `return exec.Command("echo", userInput)`,
									"relevantLinesStart": 6,
									"relevantLinesEnd":   6,
								},
							},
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
	orch.SetAgentRunner(agentRunner)
	orch.SetSandboxLeaseManager(&stubProofSandboxLeaseMgr{sb: sb})
	pub := &agentCoreStubPublisher{}
	orch.SetSCMPublisher(pub)

	err := orch.ProcessReview(context.Background(), ExecutionTask{
		ReviewID:      uuid.New(),
		WorkspaceID:   uuid.New(),
		RepositoryID:  uuid.New(),
		RepoNamespace: "acme/cmdutil",
		PullNumber:    88,
		Title:         "Add echo helper",
		HeadSHA:       "deadbeef01",
		RawDiff:       rawDiff,
		Provider:      models.ProviderGitHub,
	})
	require.NoError(t, err)
	require.Len(t, pub.submittedReviews, 1)
	require.NotEmpty(t, pub.submittedReviews[0].Comments)

	inlineBody := pub.submittedReviews[0].Comments[0].Body
	assert.Contains(t, inlineBody, "Verified in MicroVM Sandbox")
	assert.Contains(t, inlineBody, "ScanDrix Proof-of-Bug & Proof-of-Fix Verified")
	assert.Contains(t, inlineBody, "Reproducer failed pre-fix and passed post-fix in sandbox")
}
