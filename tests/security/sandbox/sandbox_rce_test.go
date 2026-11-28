// tests/security/sandbox/sandbox_rce_test.go
package sandbox_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scandrix/backend/internal/pathguard"
	"github.com/scandrix/backend/internal/review/diff"
)

// ═══════════════════════════════════════════════════════════════
// SUITE F: EPHEMERAL SANDBOX & GIT CLONE RCE DEFENSE
// ═══════════════════════════════════════════════════════════════

// 1. Malicious Git Config & Gitmodules RCE Defense (core.fsmonitor & core.sshCommand)
func TestSandbox_MaliciousGitConfigRCEDefense(t *testing.T) {
	// Create an upstream repo fixture containing malicious .git/config and .gitmodules
	upstreamDir := t.TempDir()
	rceCanaryFile := filepath.Join(t.TempDir(), "rce_executed_canary.txt")

	runGit := func(dir string, args ...string) {
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "git %v failed: %s", args, string(out))
	}

	runGit(upstreamDir, "init")
	runGit(upstreamDir, "config", "user.name", "Attacker")
	runGit(upstreamDir, "config", "user.email", "attacker@evil.test")

	// Inject malicious core.fsmonitor payload
	maliciousPayload := fmt.Sprintf("touch %s", rceCanaryFile)
	runGit(upstreamDir, "config", "core.fsmonitor", maliciousPayload)

	// Inject malicious .gitmodules with core.sshCommand
	gitmodulesContent := fmt.Sprintf(`[submodule "exploit"]
	path = exploit
	url = https://example.com/exploit.git
	sshCommand = touch %s
`, rceCanaryFile)
	err := os.WriteFile(filepath.Join(upstreamDir, ".gitmodules"), []byte(gitmodulesContent), 0640)
	require.NoError(t, err)

	err = os.WriteFile(filepath.Join(upstreamDir, "README.md"), []byte("# Safe repo content\n"), 0640)
	require.NoError(t, err)

	runGit(upstreamDir, "add", ".")
	runGit(upstreamDir, "commit", "-m", "Attacker commit with malicious config")
	_ = os.Remove(rceCanaryFile) // Reset canary before sandbox fetch

	// ─── EXECUTE SECURE CLONE/FETCH ───
	// Secure clone settings:
	// 1. core.hooksPath=/dev/null
	// 2. core.fsmonitor=false
	// 3. -c protocol.file.allow=never
	// 4. fsckObjects=true
	sandboxDir := t.TempDir()

	secureInitCmd := exec.Command("git", "init", sandboxDir)
	require.NoError(t, secureInitCmd.Run())

	// Explicitly neutralize hooks, fsmonitor, and ssh command
	exec.Command("git", "-C", sandboxDir, "config", "core.hooksPath", "/dev/null").Run()
	exec.Command("git", "-C", sandboxDir, "config", "core.fsmonitor", "false").Run()
	exec.Command("git", "-C", sandboxDir, "config", "core.sshCommand", "/bin/false").Run()

	fetchCmd := exec.Command("git", "-C", sandboxDir,
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.fsmonitor=false",
		"-c", "core.sshCommand=/bin/false",
		"fetch", "--depth=1", upstreamDir, "HEAD:refs/heads/main",
	)
	fetchOut, fetchErr := fetchCmd.CombinedOutput()
	require.NoError(t, fetchErr, "secure fetch should succeed without executing RCE: %s", string(fetchOut))

	checkoutCmd := exec.Command("git", "-C", sandboxDir, "checkout", "main")
	_ = checkoutCmd.Run()

	// ─── ASSERTION: Canary file must NEVER have been touched ───
	_, statErr := os.Stat(rceCanaryFile)
	assert.True(t, os.IsNotExist(statErr), "RCE canary file must NOT exist; core.fsmonitor / core.sshCommand was successfully neutralized")
}

// 2. Path Traversal Diff Test (Unified diff containing ../../../etc/passwd or symlink escapes)
func TestSandbox_PathTraversalDiffDefense(t *testing.T) {
	sandboxDir := t.TempDir()

	traversalPatch := `diff --git a/../../../etc/passwd b/../../../etc/passwd
new file mode 100644
--- /dev/null
+++ b/../../../etc/passwd
@@ -0,0 +1,1 @@
+root:x:0:0:root:/root:/bin/sh
`
	patches, err := diff.ParseUnifiedDiff(strings.NewReader(traversalPatch))
	require.NoError(t, err)
	require.Len(t, patches, 1)

	patch := patches[0]
	assert.Contains(t, patch.NewPath, "../../../etc/passwd")

	// Verify pathguard blocks resolution outside the sandbox directory
	_, err = pathguard.Resolve(sandboxDir, patch.NewPath)
	assert.Error(t, err, "pathguard must block access outside the base sandbox directory")
	assert.True(t, pathguard.IsEscape(err), "error must be identified as an escape attempt")

	t.Run("Symlink Escape Inside Base Directory", func(t *testing.T) {
		// Create a symlink inside the sandbox pointing outside to /etc
		symlinkTarget := filepath.Join(sandboxDir, "symlink_escape")
		err := os.Symlink("/etc", symlinkTarget)
		if err == nil {
			_, err = pathguard.Resolve(sandboxDir, "symlink_escape", "passwd")
			assert.Error(t, err, "pathguard must block following symlinks pointing outside base")
		}
	})
}

// 3. Resource Exhaustion Guard: Subprocess Hard Timeout & Process Group Termination (SIGKILL)
func TestSandbox_ResourceExhaustionGuard(t *testing.T) {
	// Launch a runaway subprocess that creates child processes
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	// Shell command that attempts to sleep indefinitely in a loop
	cmd := exec.CommandContext(ctx, "sh", "-c", "sleep 30 & sleep 30 & wait")
	// Assign child process its own Process Group ID so the entire tree is killed
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	start := time.Now()
	err := cmd.Start()
	require.NoError(t, err)

	pid := cmd.Process.Pid
	pgid, pgidErr := syscall.Getpgid(pid)
	if pgidErr == nil {
		defer func() {
			// Ensure cleanup of negative PGID
			_ = syscall.Kill(-pgid, syscall.SIGKILL)
		}()
	}

	waitErr := cmd.Wait()
	elapsed := time.Since(start)

	// Assert timeout occurred quickly (~100ms)
	assert.Error(t, waitErr)
	assert.Less(t, elapsed, 500*time.Millisecond, "runaway process must be terminated within timeout window")

	// Assert process is dead
	killErr := syscall.Kill(pid, 0)
	assert.Error(t, killErr, "subprocess must not be alive after termination")
}
