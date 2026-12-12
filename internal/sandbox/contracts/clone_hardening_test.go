package contracts

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestIsProductionLikeEnv(t *testing.T) {
	envVars := []string{"APP_ENV", "ENVIRONMENT", "SCANDRIX_ENV", "GO_ENV"}
	clearAll := func() {
		for _, k := range envVars {
			t.Setenv(k, "")
		}
	}

	clearAll()
	if IsProductionLikeEnv() {
		t.Fatal("expected unset environment variables not to be treated as production-like")
	}

	for _, envKey := range envVars {
		for _, val := range []string{"production", "PROD", "staging", "Stage"} {
			clearAll()
			t.Setenv(envKey, val)
			if !IsProductionLikeEnv() {
				t.Fatalf("expected %s=%q to be treated as production-like", envKey, val)
			}
		}
	}

	clearAll()
	t.Setenv("APP_ENV", "development")
	t.Setenv("GO_ENV", "test")
	if IsProductionLikeEnv() {
		t.Fatal("expected development/test environment not to be treated as production-like")
	}
}

func TestBuildClonePlan_HardensGitAndPatch(t *testing.T) {
	plan, err := BuildClonePlan("/home/user/repo", CreateSandboxParams{
		CloneURL:    "https://github.com/acme/widget.git",
		Branch:      "feat/hardening",
		BaseBranch:  "main",
		UnifiedDiff: "diff --git a/a.txt b/a.txt\n--- a/a.txt\n+++ b/a.txt\n@@ -1 +1 @@\n-old\n+new\n",
	})
	if err != nil {
		t.Fatalf("BuildClonePlan failed: %v", err)
	}

	requiredMainFragments := []string{
		"git config --local core.hooksPath /dev/null",
		"git config --local core.fsmonitor false",
		"git config --local core.sshCommand /bin/false",
		"git config --local submodule.recurse false",
		"git config --local protocol.file.allow never",
		"git config --local protocol.ext.allow never",
		"git config --local transfer.fsckObjects true",
		"git config --local fetch.fsckObjects true",
	}
	for _, frag := range requiredMainFragments {
		if !strings.Contains(plan.MainCmd, frag) {
			t.Errorf("MainCmd missing hardening fragment %q: %s", frag, plan.MainCmd)
		}
	}

	if !strings.Contains(plan.PatchApply, "mktemp") || !strings.Contains(plan.PatchApply, "trap 'rm -f") {
		t.Errorf("PatchApply should use mktemp + EXIT trap: %s", plan.PatchApply)
	}
	for _, forbidden := range []string{"/tmp/scandrix-cli.patch", "--reject", "|| true"} {
		if strings.Contains(plan.PatchApply, forbidden) {
			t.Errorf("PatchApply must not contain %q: %s", forbidden, plan.PatchApply)
		}
	}
}

func TestCloneIntoSandbox_FailsClosedOnPatchAndBaseFetchFailure(t *testing.T) {
	params := CreateSandboxParams{
		CloneURL:    "https://github.com/acme/widget.git",
		Branch:      "main",
		BaseBranch:  "develop",
		UnifiedDiff: "diff --git a/a b/a\n",
	}

	t.Run("fails when patch apply returns non-zero exit", func(t *testing.T) {
		call := 0
		err := CloneIntoSandbox(context.Background(), "test", "/home/user/repo", params, func(ctx context.Context, cmd string, envs map[string]string, timeout time.Duration) (*SandboxRunResult, error) {
			call++
			if call == 2 {
				return &SandboxRunResult{ExitCode: 1, Stderr: "patch does not apply"}, nil
			}
			return &SandboxRunResult{ExitCode: 0}, nil
		})
		if err == nil {
			t.Fatal("expected error when patch apply fails with non-zero exit")
		}
	})

	t.Run("fails when patch apply returns transport error", func(t *testing.T) {
		call := 0
		err := CloneIntoSandbox(context.Background(), "test", "/home/user/repo", params, func(ctx context.Context, cmd string, envs map[string]string, timeout time.Duration) (*SandboxRunResult, error) {
			call++
			if call == 2 {
				return nil, errors.New("sandbox reset")
			}
			return &SandboxRunResult{ExitCode: 0}, nil
		})
		if err == nil {
			t.Fatal("expected error when patch apply returns transport error")
		}
	})

	t.Run("fails when base fetch fails", func(t *testing.T) {
		call := 0
		err := CloneIntoSandbox(context.Background(), "test", "/home/user/repo", params, func(ctx context.Context, cmd string, envs map[string]string, timeout time.Duration) (*SandboxRunResult, error) {
			call++
			if call == 3 {
				return &SandboxRunResult{ExitCode: 128, Stderr: "couldn't find remote ref"}, nil
			}
			return &SandboxRunResult{ExitCode: 0}, nil
		})
		if err == nil {
			t.Fatal("expected error when base branch fetch fails")
		}
	})
}
