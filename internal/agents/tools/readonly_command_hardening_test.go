package tools

import (
	"os"
	"path/filepath"
	"testing"
)

func TestValidateReadOnlyCommand_BlocksGitEscapeVectors(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()

	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "README.md"), []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "escape_link")); err != nil {
		t.Fatal(err)
	}

	blocked := []string{
		"git -C /etc status",
		"git -C/etc status",
		"git -C ../outside log",
		"git -C escape_link status",
		"git -Cescape_link status",
		"git --git-dir=/etc status",
		"git --git-dir /etc status",
		"git --git-dir escape_link status",
		"git --work-tree=/etc status",
		"git --work-tree /etc status",
		"git --work-tree=escape_link status",
		"git --exec-path=/tmp status",
		"git --namespace=evil status",
		"git -cfoo=bar status",
		"git -o/tmp/out log",
		"git -C status push",
		"git status escape_link",
		"git show HEAD:/etc/passwd",
		"git show HEAD:../secret.txt",
		"grep -f/etc/passwd foo README.md",
	}

	for _, cmd := range blocked {
		if _, err := validateReadOnlyCommandInRoot(cmd, root); err == nil {
			t.Errorf("expected dangerous command %q to be rejected", cmd)
		}
	}

	allowed := []string{
		"git diff HEAD~1..HEAD",
		"git -C . status",
		"git show HEAD:README.md",
		"git log --oneline -n 5",
	}
	for _, cmd := range allowed {
		if _, err := validateReadOnlyCommandInRoot(cmd, root); err != nil {
			t.Errorf("expected safe read-only command %q to be allowed, got: %v", cmd, err)
		}
	}
}
