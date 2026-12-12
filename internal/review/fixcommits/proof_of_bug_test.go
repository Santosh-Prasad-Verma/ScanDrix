// Copyright (c) ScanDrix Authors. All rights reserved.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package fixcommits_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/review/fixcommits"
	sandboxContracts "github.com/scandrix/backend/internal/sandbox/contracts"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type realWorkspaceSandboxProvider struct {
	initialFiles map[string]string
}

func (p *realWorkspaceSandboxProvider) IsAvailable() bool { return true }

func (p *realWorkspaceSandboxProvider) CreateSandboxWithRepo(ctx context.Context, _ sandboxContracts.CreateSandboxParams) (sandboxContracts.SandboxInstance, error) {
	dir, err := os.MkdirTemp("", "scandrix-fixcommit-pob-*")
	if err != nil {
		return nil, err
	}
	inst := &realWorkspaceSandboxInstance{id: uuid.New(), dir: dir}
	for k, v := range p.initialFiles {
		if wErr := inst.WriteFile(k, []byte(v)); wErr != nil {
			_ = os.RemoveAll(dir)
			return nil, wErr
		}
	}
	return inst, nil
}

type realWorkspaceSandboxInstance struct {
	id  uuid.UUID
	dir string
}

func (s *realWorkspaceSandboxInstance) GetID() uuid.UUID                              { return s.id }
func (s *realWorkspaceSandboxInstance) GetTier() sandboxContracts.SandboxTier         { return sandboxContracts.TierMicroVM }
func (s *realWorkspaceSandboxInstance) GetRepoDir() string                            { return s.dir }
func (s *realWorkspaceSandboxInstance) GetBaseBranch() string                         { return "main" }
func (s *realWorkspaceSandboxInstance) RemoteCommands() sandboxContracts.RemoteCommands { return nil }
func (s *realWorkspaceSandboxInstance) Cleanup(_ context.Context) error               { return os.RemoveAll(s.dir) }
func (s *realWorkspaceSandboxInstance) Destroy(_ context.Context) error               { return os.RemoveAll(s.dir) }
func (s *realWorkspaceSandboxInstance) ReadFile(relPath string) ([]byte, error) {
	return os.ReadFile(filepath.Join(s.dir, relPath))
}
func (s *realWorkspaceSandboxInstance) WriteFile(relPath string, data []byte) error {
	target := filepath.Join(s.dir, relPath)
	if err := os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
		return err
	}
	return os.WriteFile(target, data, 0o600)
}
func (s *realWorkspaceSandboxInstance) Run(ctx context.Context, cmdStr string, _ map[string]string, timeout time.Duration) (*sandboxContracts.SandboxRunResult, error) {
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
func (s *realWorkspaceSandboxInstance) RunCommand(_ context.Context, _ sandboxContracts.CommandRequest) (*sandboxContracts.CommandResult, error) {
	return &sandboxContracts.CommandResult{ExitCode: 0}, nil
}

func TestFixCommitManager_ProofOfBugToProofOfFix_RealGoExecution(t *testing.T) {
	ctx := context.Background()
	wsID := uuid.New()

	vulnFile := `package auth

func IsAdminToken(tok string) bool {
	return tok != ""
}
`
	fixedFile := `package auth

func IsAdminToken(tok string) bool {
	return tok == "verified-admin-token"
}
`
	reproTest := `package auth

import "testing"

func TestProofOfBug_RejectsUnprivilegedToken(t *testing.T) {
	if IsAdminToken("guest-token") {
		t.Fatal("vulnerable IsAdminToken accepted arbitrary non-empty token")
	}
	if !IsAdminToken("verified-admin-token") {
		t.Fatal("valid admin token should pass")
	}
}
`

	sbProvider := &realWorkspaceSandboxProvider{
		initialFiles: map[string]string{
			"go.mod":       "module example.com/authfix\n\ngo 1.22\n",
			"auth/auth.go": vulnFile,
		},
	}
	git := &stubGitCommiter{commitSHA: "sha-pob-fixed", revertSHA: "sha-reverted"}
	mgr := fixcommits.NewManager(nil, git, nil, nil).WithSandboxProvider(sbProvider)

	t.Run("accepts fix commit only when repro fails pre-fix and passes post-fix", func(t *testing.T) {
		rec, err := mgr.ApplyFix(ctx, fixcommits.FixApplyInput{
			WorkspaceID:       wsID,
			RepositoryID:      "repo-auth",
			RepoNamespace:     "acme/auth",
			PullNumber:        55,
			FindingID:         "AUTH-1",
			Mode:              fixcommits.ModeNewBranch,
			TargetBranch:      "main",
			NewBranchName:     "scandrix/fix-auth-55",
			FilePath:          "auth/auth.go",
			ReplacementCode:   fixedFile,
			ReproTestPath:     "auth/auth_repro_test.go",
			ReproTestCode:     reproTest,
			VerifyCommand:     "go vet ./auth",
			RequireProofOfBug: true,
			Actor:             "sec-bot",
		})
		require.NoError(t, err)
		require.NotNil(t, rec)
		assert.Equal(t, fixcommits.StatusApplied, rec.Status)
		assert.True(t, rec.SandboxVerified)
		assert.True(t, rec.ProofOfBugVerified)
		assert.Equal(t, "dynamic_repro", rec.ProofMethod)
		assert.Equal(t, "sha-pob-fixed", rec.CommitSHA)
	})

	t.Run("refuses fix commit when reproducer passes unexpectedly on pre-fix code", func(t *testing.T) {
		nonFailingRepro := `package auth
import "testing"
func TestProofOfBug_AlwaysPasses(t *testing.T) {}
`
		_, err := mgr.ApplyFix(ctx, fixcommits.FixApplyInput{
			WorkspaceID:       wsID,
			RepositoryID:      "repo-auth",
			RepoNamespace:     "acme/auth",
			PullNumber:        56,
			FindingID:         "AUTH-2",
			Mode:              fixcommits.ModeNewBranch,
			TargetBranch:      "main",
			FilePath:          "auth/auth.go",
			ReplacementCode:   fixedFile,
			ReproTestPath:     "auth/auth_repro_test.go",
			ReproTestCode:     nonFailingRepro,
			RequireProofOfBug: true,
		})
		require.Error(t, err)
		assert.ErrorIs(t, err, fixcommits.ErrSandboxNotVerified)
		assert.ErrorIs(t, err, fixcommits.ErrPreFixReproDidNotFail)
	})
}
