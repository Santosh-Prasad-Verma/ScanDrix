package contracts

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/pkg/models"
)

// SandboxTier identifies the isolation technology tier.
type SandboxTier string

const (
	TierWorktree SandboxTier = "WORKTREE"    // Fast local ephemeral checkout
	TierMicroVM  SandboxTier = "E2B_MICROVM" // Isolated remote container/VM
	TierNull     SandboxTier = "NULL"        // In-memory / mock for testing
)

// ProviderType identifies the configured sandbox provider backend.
type ProviderType string

const (
	ProviderAuto  ProviderType = "auto"
	ProviderE2B   ProviderType = "e2b"
	ProviderLocal ProviderType = "local"
	ProviderNull  ProviderType = "null"
)

// CreateSandboxParams defines the parameters required to initialize and clone a repository into a sandbox.
type CreateSandboxParams struct {
	CloneURL        string             `json:"clone_url"`
	AuthToken       string             `json:"auth_token,omitempty"`
	AuthUsername    string             `json:"auth_username,omitempty"`
	Branch          string             `json:"branch"`
	Platform        models.SCMProvider `json:"platform"`
	PRNumber        int                `json:"pr_number,omitempty"`
	BaseBranch      string             `json:"base_branch,omitempty"`
	CheckoutSHA     string             `json:"checkout_sha,omitempty"`
	UnifiedDiff     string             `json:"unified_diff,omitempty"`
	IsFork          bool               `json:"is_fork,omitempty"`
	OpaqueArchive   []byte             `json:"-"`
	SandboxMetadata map[string]string  `json:"sandbox_metadata,omitempty"`
}

// SandboxRunResult reports the outcome of a command executed in a sandbox.
type SandboxRunResult struct {
	Stdout   string        `json:"stdout"`
	Stderr   string        `json:"stderr"`
	ExitCode int           `json:"exit_code"`
	Duration time.Duration `json:"duration"`
	TimedOut bool          `json:"timed_out"`
}

// RemoteCommands defines the high-level inspection commands used by review agents and tools inside a sandbox.
type RemoteCommands interface {
	Grep(ctx context.Context, pattern, path, glob string) (string, error)
	Read(ctx context.Context, path string, start, end int) (string, error)
	ListDir(ctx context.Context, path string, maxDepth int) (string, error)
	Exec(ctx context.Context, command string) (*SandboxRunResult, error)
}

// SandboxInstance represents an active, isolated execution environment with a cloned repository.
type SandboxInstance interface {
	GetID() uuid.UUID
	GetTier() SandboxTier
	GetRepoDir() string
	GetBaseBranch() string
	RemoteCommands() RemoteCommands
	Run(ctx context.Context, command string, envs map[string]string, timeout time.Duration) (*SandboxRunResult, error)
	ReadFile(relPath string) ([]byte, error)
	WriteFile(relPath string, data []byte) error
	Cleanup(ctx context.Context) error

	// Backward-compatibility bridge for ISandbox
	RunCommand(ctx context.Context, req CommandRequest) (*CommandResult, error)
	Destroy(ctx context.Context) error
}

// ISandboxProvider defines the factory contract for creating isolated code review sandboxes.
type ISandboxProvider interface {
	IsAvailable() bool
	CreateSandboxWithRepo(ctx context.Context, params CreateSandboxParams) (SandboxInstance, error)
}

// LoopbackSandboxProvider identifies local in-host sandbox providers that can reach API loopback addresses.
// Remote sandbox providers (E2B, Vercel, InstaBox, Sandscale, failover) must NOT implement this returning true.
type LoopbackSandboxProvider interface {
	IsLoopbackReachable() bool
}

// RemoteSandboxIdentity exposes the underlying cloud provider name and provider-native
// sandbox identifier for durable lease persistence and crash recovery reaping.
type RemoteSandboxIdentity interface {
	ProviderName() string
	ExternalSandboxID() string
}

// RemoteSandboxDestroyer terminates a remote sandbox directly by its provider-native ID during orphan reaping.
type RemoteSandboxDestroyer interface {
	ProviderName() string
	DestroyExternal(ctx context.Context, externalID string) error
}

var (
	// ErrSnapshotUnsupported is returned when a sandbox provider or executor does not support pause/snapshot.
	ErrSnapshotUnsupported = errors.New("sandbox snapshot/pause unsupported by provider")
	// ErrSnapshotNotFound is returned when a snapshot or paused sandbox ID no longer exists or expired.
	ErrSnapshotNotFound = errors.New("sandbox snapshot not found or expired")
)

// SnapshotCapableSandbox is optionally implemented by sandbox instances that support
// pausing/snapshotting their state and restoring from a snapshot ID.
type SnapshotCapableSandbox interface {
	CaptureSnapshot(ctx context.Context) (string, error)
	RestoreSnapshot(ctx context.Context, snapshotID string) error
}

// CommandRequest specifies an executable command to run inside a sandbox (compatibility).
type CommandRequest struct {
	Command    string            `json:"command"`
	Args       []string          `json:"args"`
	WorkDir    string            `json:"work_dir"`
	Env        map[string]string `json:"env"`
	TimeoutSec int               `json:"timeout_sec"`
}

// CommandResult reports the outcome of a command executed in a sandbox (compatibility).
type CommandResult struct {
	Stdout   string        `json:"stdout"`
	Stderr   string        `json:"stderr"`
	ExitCode int           `json:"exit_code"`
	Duration time.Duration `json:"duration"`
	TimedOut bool          `json:"timed_out"`
}

// ISandbox defines unified sandbox capabilities across local worktree and microVM (compatibility).
type ISandbox interface {
	GetID() uuid.UUID
	GetTier() SandboxTier
	WriteFile(relPath string, data []byte) error
	ReadFile(relPath string) ([]byte, error)
	RunCommand(ctx context.Context, req CommandRequest) (*CommandResult, error)
	Destroy(ctx context.Context) error
}

// ResolveRepoPath validates that path is relative to repoDir and does not contain ".." traversal.
func ResolveRepoPath(repoDir, relPath string) (string, error) {
	if filepath.IsAbs(relPath) || strings.HasPrefix(relPath, "/") || strings.HasPrefix(relPath, "\\") {
		return "", errors.New("security violation: absolute paths are not allowed in sandbox")
	}
	cleaned := filepath.Clean(relPath)
	if cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return "", errors.New("security violation: path traversal using '..' is not allowed in sandbox")
	}
	return filepath.Join(repoDir, cleaned), nil
}

// ShSingleQuote safely wraps a string in single quotes for shell command invocation.
func ShSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}

// ValidateCloneURL rejects git option-injection, ext:: arbitrary command transport,
// and unsafe protocols while preserving HTTPS, HTTP, and SSH git URLs.
// When allowLocalPath is false (cloud sandboxes), file:// and local paths are rejected.
func ValidateCloneURL(rawURL string, allowLocalPath bool) error {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return errors.New("clone URL is empty")
	}
	if strings.HasPrefix(trimmed, "-") {
		return fmt.Errorf("security violation: clone URL cannot start with '-': %q", trimmed)
	}
	if strings.ContainsAny(trimmed, "\r\n\x00") {
		return errors.New("security violation: clone URL contains control characters")
	}
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "ext::") || strings.Contains(lower, "ext::") {
		return errors.New("security violation: git ext:: transport is prohibited")
	}
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
		u, err := url.Parse(trimmed)
		if err != nil || u.Hostname() == "" {
			return errors.New("invalid clone HTTP(S) URL")
		}
		return nil
	}
	if strings.HasPrefix(lower, "ssh://") || strings.HasPrefix(trimmed, "git@") {
		return nil
	}
	if strings.HasPrefix(lower, "file://") || filepath.IsAbs(trimmed) || !strings.Contains(trimmed, "://") {
		if allowLocalPath && !strings.HasPrefix(lower, "file://") {
			return nil
		}
		return errors.New("security violation: file:// and arbitrary local git clone schemes are prohibited")
	}
	return fmt.Errorf("security violation: unsupported clone scheme in %q", trimmed)
}

// ValidateGitRef rejects branch/SHA references containing option flags, traversal, shell metacharacters, or control bytes.
func ValidateGitRef(ref string) error {
	trimmed := strings.TrimSpace(ref)
	if trimmed == "" {
		return nil
	}
	if strings.HasPrefix(trimmed, "-") || strings.Contains(trimmed, "..") ||
		strings.ContainsAny(trimmed, " \t\r\n\x00:;|&$<>`()'\"\\~^?*[]{}") {
		return fmt.Errorf("security violation: invalid git ref %q", ref)
	}
	return nil
}

// IsBlockedEnvKey returns true for process/linker/git hijack variables or platform/credential secrets
// that must never be forwarded into an untrusted code sandbox environment.
func IsBlockedEnvKey(key string) bool {
	upper := strings.ToUpper(strings.TrimSpace(key))
	if upper == "" || strings.ContainsAny(upper, "=\r\n\x00") {
		return true
	}
	switch upper {
	case "LD_PRELOAD", "LD_LIBRARY_PATH", "DYLD_INSERT_LIBRARIES", "DYLD_LIBRARY_PATH",
		"BASH_ENV", "ENV", "CDPATH", "IFS",
		"GIT_EXEC_PATH", "GIT_EXTERNAL_DIFF", "GIT_TEMPLATE_DIR", "GIT_SSH", "GIT_SSH_COMMAND",
		"GIT_ASKPASS", "SSH_ASKPASS", "PATH",
		"DATABASE_URL", "DIRECT_URL", "MIGRATION_DATABASE_URL", "REDIS_URL", "RABBITMQ_URL":
		return true
	}
	if strings.HasPrefix(upper, "GIT_CONFIG_") ||
		strings.HasPrefix(upper, "KMS_") ||
		strings.HasPrefix(upper, "JWT_") ||
		strings.HasPrefix(upper, "GITHUB_APP_") ||
		strings.HasPrefix(upper, "SCANDRIX_ENCRYPTION_") ||
		strings.HasPrefix(upper, "SUPABASE_SERVICE") ||
		strings.HasPrefix(upper, "AWS_") {
		return true
	}
	for _, secretSuffix := range []string{
		"_SECRET", "_SECRET_KEY", "_PRIVATE_KEY", "_ACCESS_KEY", "_API_KEY",
		"_SIGNING_KEY", "_WEBHOOK_SECRET", "_DATABASE_URL", "_PASSWORD", "_TOKEN",
	} {
		if strings.HasSuffix(upper, secretSuffix) {
			return true
		}
	}
	return false
}
