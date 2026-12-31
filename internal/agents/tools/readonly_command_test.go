package tools

import (
	"os"
	"path/filepath"
	"testing"
)

// The read-only sandbox used to run `sh -c <string>` after checking a blocklist
// with strings.HasPrefix. Every shell metacharacter was live, so any of these
// executed a destructive command while starting with an allowed word.
//
// AUDIT_REMEDIATION.md: gosec G702, command injection.
func TestValidateReadOnlyCommandRejectsShellInjection(t *testing.T) {
	attacks := []string{
		"cat /etc/passwd; rm -rf /",
		"cat /etc/passwd && rm -rf /",
		"cat /etc/passwd || rm -rf /",
		"echo hi & rm -rf /",
		"echo $(rm -rf /)",
		"echo `rm -rf /`",
		"ls\nrm -rf /",
		"echo $HOME",
		"grep foo /etc/shadow | tee /tmp/x",
	}
	for _, cmd := range attacks {
		if argv, err := validateReadOnlyCommand(cmd); err == nil {
			t.Errorf("must reject %q, got argv %v", cmd, argv)
		}
	}
}

func TestValidateReadOnlyCommandRejectsWriteCommands(t *testing.T) {
	// The old blocklist covered most of these, but not e.g. `truncate`,
	// `shred`, `npm`, or `git push`.
	for _, cmd := range []string{
		"rm -rf /", "mv a b", "dd if=/dev/zero of=/dev/sda", "mkfs.ext4 /dev/sda",
		"truncate -s 0 file", "shred -u file", "git push", "git commit -m x",
		"git checkout .", "npm install", "curl http://evil", "wget http://evil",
		"python -c 'import os;os.system(\"rm -rf /\")'",
	} {
		if argv, err := validateReadOnlyCommand(cmd); err == nil {
			t.Errorf("must reject %q, got argv %v", cmd, argv)
		}
	}
}

func TestValidateReadOnlyCommandAllowsReadOnly(t *testing.T) {
	for _, cmd := range []string{
		"ls -la",
		"cat README.md",
		"grep -rn TODO .",
		"git status",
		"git log --oneline -10",
		"git diff HEAD~1",
		`grep -n "func main" main.go`,
		"wc -l internal/auth/oauth/oauth_service.go",
	} {
		if argv, err := validateReadOnlyCommand(cmd); err != nil {
			t.Errorf("must allow %q, got %v", cmd, err)
		} else if len(argv) == 0 {
			t.Errorf("%q produced an empty argv", cmd)
		}
	}
}

func TestSplitCommandDoesNotExpand(t *testing.T) {
	// The tokenizer must be literal: no globbing, no variable expansion, no
	// command substitution. These stay as single literal arguments.
	args, err := splitCommand(`echo "$HOME" '*' a\ b`)
	if err != nil {
		t.Fatalf("tokenize: %v", err)
	}
	// 4 args: echo | "$HOME" | "*" | "a b" (the backslash escapes the space).
	if len(args) != 4 {
		t.Fatalf("expected 4 args, got %d: %q", len(args), args)
	}
	want := []string{"echo", "$HOME", "*", "a b"}
	for i := range want {
		if args[i] != want[i] {
			t.Fatalf("arg %d = %q, want %q (full: %q)", i, args[i], want[i], args)
		}
	}
}

// A binary that only reads is not enough: its flags decide what it does.
// `find -delete` and `find -exec` write and execute, so the flag check has to
// run before the allowlist admits the binary at all.
func TestValidateReadOnlyCommandRejectsWritingAndExecutingFlags(t *testing.T) {
	rejected := []string{
		"find . -delete",
		"find . -name *.go -exec rm {} ;",
		"find . -execdir sh -c id \\;",
		"find . -ok cat {} \\;",
		"find . -fprintf out.txt %p",
		"diff -u a b --output=patch.diff",
		"diff --output patch.diff a b",
		"git diff --output=leak.patch",
		"git log -p --ext-diff",
	}
	for _, cmd := range rejected {
		t.Run(cmd, func(t *testing.T) {
			if _, err := validateReadOnlyCommand(cmd); err == nil {
				t.Fatalf("expected %q to be rejected, but it was allowed", cmd)
			}
		})
	}
}

// git subcommands that mutate were reachable through an allowed verb. They have
// to be rejected on the subcommand itself, not on their arguments.
func TestValidateReadOnlyCommandRejectsMutatingGitSubcommands(t *testing.T) {
	rejected := []string{
		"git remote remove origin",
		"git remote add upstream https://example.test/x.git",
		"git remote set-url origin https://example.test/x.git",
		"git branch -D main",
		"git branch new-feature",
		"git config user.name attacker",
		"git stash",
		"git clean -fd",
		"git checkout main",
		"git commit -m x",
		"git push",
	}
	for _, cmd := range rejected {
		t.Run(cmd, func(t *testing.T) {
			if _, err := validateReadOnlyCommand(cmd); err == nil {
				t.Fatalf("expected %q to be rejected, but it was allowed", cmd)
			}
		})
	}
}

// The allowlist must keep admitting the read-only invocations it exists for, so
// the flag check cannot be tightened into uselessness.
func TestValidateReadOnlyCommandStillAllowsReadOnlyInvocations(t *testing.T) {
	allowed := []string{
		"ls -la",
		"git status",
		"git log --oneline -20",
		"git diff HEAD~1..HEAD",
		"git show abc123",
		"git rev-parse HEAD",
		"git ls-files",
		"find . -type f",
		"grep -rn TODO internal/",
		"cat go.mod",
		"wc -l main.go",
	}
	for _, cmd := range allowed {
		t.Run(cmd, func(t *testing.T) {
			args, err := validateReadOnlyCommand(cmd)
			if err != nil {
				t.Fatalf("expected %q to be allowed, got %v", cmd, err)
			}
			if len(args) == 0 {
				t.Fatalf("expected an argument vector for %q", cmd)
			}
		})
	}
}

func TestValidateReadOnlyCommandRejectsArbitraryExecAndSensitiveReads(t *testing.T) {
	rejected := []string{
		"rg --pre=id TODO .",
		"rg --search-zip secret .",
		"grep -f /etc/shadow .",
		"git -c core.fsmonitor=id status",
		"git --upload-pack=id log",
		"cat /etc/passwd",
		"cat .env",
		"cat ../../etc/passwd",
		"find . -name '*.go' -type f",
		"cat a > evil.sh",
		"cat <(id)",
	}
	for _, cmd := range rejected {
		t.Run(cmd, func(t *testing.T) {
			if _, err := validateReadOnlyCommand(cmd); err == nil {
				t.Fatalf("expected %q to be rejected, but it was allowed", cmd)
			}
		})
	}
}

func TestValidateReadOnlyCommandInRoot_BlocksSymlinkEscapeAndDereferenceFlags(t *testing.T) {
	outsideDir := t.TempDir()
	outsideSecret := filepath.Join(outsideDir, "host_secret.txt")
	if err := os.WriteFile(outsideSecret, []byte("ROOT_HOST_SECRET\n"), 0600); err != nil {
		t.Fatalf("write outside secret: %v", err)
	}

	sandboxDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(sandboxDir, "safe.go"), []byte("package safe\n"), 0644); err != nil {
		t.Fatalf("write safe file: %v", err)
	}
	if err := os.Symlink(outsideSecret, filepath.Join(sandboxDir, "leak.txt")); err != nil {
		t.Fatalf("symlink file: %v", err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(sandboxDir, "leakdir")); err != nil {
		t.Fatalf("symlink dir: %v", err)
	}

	rejected := []string{
		"cat leak.txt",
		"head -n 5 leak.txt",
		"tail leak.txt",
		"grep ROOT leak.txt",
		"cat leakdir/host_secret.txt",
		"ls -la leakdir",
		"find -L . -type f",
		"find . -follow",
		"rg --follow ROOT .",
		"rg -L ROOT .",
		"grep -R ROOT .",
		"grep -Rn ROOT .",
		"ls -laL .",
		"stat -L leak.txt",
		"cat ./.env",
	}
	for _, cmd := range rejected {
		t.Run("reject/"+cmd, func(t *testing.T) {
			if argv, err := validateReadOnlyCommandInRoot(cmd, sandboxDir); err == nil {
				t.Fatalf("expected symlink escape / deref flag %q to be rejected, got argv=%v", cmd, argv)
			}
		})
	}

	if argv, err := validateReadOnlyCommandInRoot("cat safe.go", sandboxDir); err != nil || len(argv) != 2 {
		t.Fatalf("expected in-root cat safe.go to succeed, got argv=%v err=%v", argv, err)
	}
}
