package fixcommits

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/cache/limiter"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/pathguard"
	"github.com/scandrix/backend/internal/provenance/intoto"
	sandboxContracts "github.com/scandrix/backend/internal/sandbox/contracts"
	"github.com/scandrix/backend/pkg/models"
)

type scmTargetKey struct{}

// SCMTarget carries tenant + repository identity for live SCM fix-commit adapters.
type SCMTarget struct {
	WorkspaceID  uuid.UUID
	RepositoryID string
	FilePath     string
}

// WithSCMTarget binds workspace and repository identifiers onto ctx for GitFixCommiter implementations.
func WithSCMTarget(ctx context.Context, wsID uuid.UUID, repositoryID, filePath string) context.Context {
	return context.WithValue(ctx, scmTargetKey{}, SCMTarget{
		WorkspaceID:  wsID,
		RepositoryID: strings.TrimSpace(repositoryID),
		FilePath:     strings.TrimSpace(filePath),
	})
}

// SCMTargetFromContext extracts workspace and repository identifiers previously bound by WithSCMTarget.
func SCMTargetFromContext(ctx context.Context) (SCMTarget, bool) {
	if ctx == nil {
		return SCMTarget{}, false
	}
	t, ok := ctx.Value(scmTargetKey{}).(SCMTarget)
	return t, ok
}

type FixMode string

const (
	ModeDryRun     FixMode = "dry_run"
	ModeNewBranch  FixMode = "new_branch"
	ModeCommitToPR FixMode = "commit_to_pr"
)

type FixStatus string

const (
	StatusPreview  FixStatus = "preview"
	StatusApplied  FixStatus = "applied"
	StatusReverted FixStatus = "reverted"
	StatusRejected FixStatus = "rejected"
)

var (
	secretLiteralRe          = regexp.MustCompile(`(?i)(?:sk-[a-zA-Z0-9]{20,}|ghp_[a-zA-Z0-9]{20,}|AKIA[0-9A-Z]{16}|-----BEGIN (?:RSA|EC|OPENSSH|PRIVATE) KEY-----)`)
	safeRunnerPathRe         = regexp.MustCompile(`^[A-Za-z0-9._/\-]+$`)
	ErrSandboxNotVerified    = errors.New("automated fix commit refused: sandbox test verification must succeed (exit code 0)")
	ErrUnsafeVerifyCommand   = errors.New("automated fix commit refused: verify/repro command is not an allowlisted test runner")
	ErrPreFixReproDidNotFail = errors.New("proof-of-bug failed: reproducer passed unexpectedly on pre-fix code")
	ErrProtectedBranch       = errors.New("automated fix commit refused directly against protected branch; use new_branch mode")
	ErrSecretDetected        = errors.New("automated fix commit refused: secret literal detected in replacement patch")
	ErrFixNotFound           = errors.New("fix commit record not found")
)

// GitFixCommiter abstracts remote SCM branch creation, commit creation, and revert operations.
type GitFixCommiter interface {
	CommitToBranch(ctx context.Context, repoNS, targetBranch, filePath, content, commitMsg string) (commitSHA string, err error)
	CreateBranchAndCommit(ctx context.Context, repoNS, baseBranch, newBranch, filePath, content, commitMsg string) (commitSHA string, err error)
	RevertCommit(ctx context.Context, repoNS, targetBranch, commitSHA, msg string) (revertSHA string, err error)
}

// SandboxCloneTarget carries real clone URL, auth token, and SCM provider for isolated sandbox verification.
type SandboxCloneTarget struct {
	CloneURL  string
	AuthToken string
	Platform  models.SCMProvider
}

// SandboxTargetResolver is an optional extension on GitFixCommiter that resolves clone credentials for sandboxes.
type SandboxTargetResolver interface {
	ResolveSandboxCloneTarget(ctx context.Context) (*SandboxCloneTarget, error)
}

// BranchProtectionResolver is an optional extension on GitFixCommiter that resolves
// branch protection rules from server-side repository settings and live SCM APIs.
type BranchProtectionResolver interface {
	IsBranchProtected(ctx context.Context, branch string) (bool, error)
}

// FixApplyInput parameterizes applying or previewing an automated remediation commit.
// Security-critical properties (sandbox verification and protected branches) are never accepted
// from callers and are always resolved/executed server-side.
type FixApplyInput struct {
	WorkspaceID       uuid.UUID
	RepositoryID      string
	RepoNamespace     string
	PullNumber        int
	FindingID         string
	Mode              FixMode
	TargetBranch      string
	NewBranchName     string
	FilePath          string
	ReplacementCode   string
	VerifyCommand     string
	ReproCommand      string
	ReproTestPath     string
	ReproTestCode     string
	RequireProofOfBug bool
	CommitMessage     string
	Actor             string
}

// FixCommitRecord tracks automated fix commit state, sandbox proof, and DSSE provenance.
type FixCommitRecord struct {
	ID                 uuid.UUID            `json:"id"`
	WorkspaceID        uuid.UUID            `json:"workspaceId"`
	RepositoryID       string               `json:"repositoryId"`
	PullNumber         int                  `json:"pullNumber"`
	FindingID          string               `json:"findingId,omitempty"`
	Mode               FixMode              `json:"mode"`
	TargetBranch       string               `json:"targetBranch"`
	FilePath           string               `json:"filePath"`
	CommitSHA          string               `json:"commitSha,omitempty"`
	RevertCommitSHA    string               `json:"revertCommitSha,omitempty"`
	Status             FixStatus            `json:"status"`
	SandboxVerified    bool                 `json:"sandboxVerified"`
	ProofOfBugVerified bool                 `json:"proofOfBugVerified,omitempty"`
	ProofMethod        string               `json:"proofMethod,omitempty"`
	Attestation        *intoto.DSSEEnvelope `json:"attestation,omitempty"`
	Actor              string               `json:"actor,omitempty"`
	CreatedAt          time.Time            `json:"createdAt"`
}

// FixStore abstracts tenant-isolated persistence for fix_commits.
type FixStore interface {
	SaveFixCommit(ctx context.Context, rec FixCommitRecord) (*FixCommitRecord, error)
	GetFixCommit(ctx context.Context, wsID, fixID uuid.UUID) (*FixCommitRecord, error)
	MarkReverted(ctx context.Context, wsID, fixID uuid.UUID, revertSHA string) (*FixCommitRecord, error)
}

// Manager orchestrates safe dry-run previews, sandbox-gated automated commits, DSSE attestations, and reverts.
type Manager struct {
	store    FixStore
	git      GitFixCommiter
	locks    limiter.MultiPodLockCoordinator
	attestor *intoto.ProvenanceAttestor
	sandbox  sandboxContracts.ISandboxProvider
}

func NewManager(store FixStore, git GitFixCommiter, locks limiter.MultiPodLockCoordinator, attestor *intoto.ProvenanceAttestor) *Manager {
	if locks == nil {
		locks = limiter.NewRedisDistributedLock(nil, limiter.RedisLockOptions{AllowLocalFallback: true})
	}
	return &Manager{store: store, git: git, locks: locks, attestor: attestor}
}

// WithSandboxProvider binds a real ISandboxProvider so fix commits execute isolated tests before pushing.
func (m *Manager) WithSandboxProvider(p sandboxContracts.ISandboxProvider) *Manager {
	if m != nil {
		m.sandbox = p
	}
	return m
}

// ApplyFix validates path boundaries, secrets, branch protection, and mandatory green sandbox checks
// before executing dry_run preview, new_branch, or commit_to_pr mutations with DSSE provenance.
func (m *Manager) ApplyFix(ctx context.Context, in FixApplyInput) (*FixCommitRecord, error) {
	if in.WorkspaceID == uuid.Nil {
		return nil, errors.New("workspace_id is required")
	}
	if _, err := pathguard.Resolve("/workspace/repo", strings.TrimSpace(in.FilePath)); err != nil {
		return nil, fmt.Errorf("unsafe fix target path rejected: %w", err)
	}
	if secretLiteralRe.MatchString(in.ReplacementCode) {
		return nil, ErrSecretDetected
	}
	mode := NormalizeFixMode(in.Mode)
	targetBranch := strings.TrimSpace(in.TargetBranch)
	if targetBranch == "" {
		return nil, errors.New("targetBranch is required")
	}
	if !isSafeBranchName(targetBranch) {
		return nil, errors.New("unsafe targetBranch rejected")
	}

	rec := FixCommitRecord{
		ID:              uuid.New(),
		WorkspaceID:     in.WorkspaceID,
		RepositoryID:    strings.TrimSpace(in.RepositoryID),
		PullNumber:      in.PullNumber,
		FindingID:       strings.TrimSpace(in.FindingID),
		Mode:            mode,
		TargetBranch:    targetBranch,
		FilePath:        strings.TrimSpace(in.FilePath),
		SandboxVerified: false,
		Actor:           strings.TrimSpace(in.Actor),
		CreatedAt:       time.Now().UTC(),
	}

	if mode == ModeDryRun {
		rec.Status = StatusPreview
		if m.store != nil {
			return m.store.SaveFixCommit(ctx, rec)
		}
		return &rec, nil
	}

	scmCtx := WithSCMTarget(ctx, in.WorkspaceID, in.RepositoryID, rec.FilePath)
	if mode == ModeCommitToPR {
		protected, pErr := m.isServerBranchProtected(scmCtx, targetBranch, true)
		if pErr != nil {
			return nil, fmt.Errorf("%w: %w", ErrProtectedBranch, pErr)
		}
		if protected {
			return nil, ErrProtectedBranch
		}
	}

	newBranch := strings.TrimSpace(in.NewBranchName)
	if mode == ModeNewBranch && newBranch != "" {
		if !isSafeBranchName(newBranch) {
			return nil, errors.New("unsafe newBranchName rejected")
		}
		protected, pErr := m.isServerBranchProtected(scmCtx, newBranch, false)
		if pErr != nil {
			return nil, fmt.Errorf("%w: %w", ErrProtectedBranch, pErr)
		}
		if protected {
			return nil, ErrProtectedBranch
		}
	}

	sandboxOutcome, vErr := m.runSandboxVerification(ctx, in, targetBranch)
	if vErr != nil {
		if errors.Is(vErr, ErrSandboxNotVerified) || errors.Is(vErr, ErrUnsafeVerifyCommand) {
			return nil, vErr
		}
		return nil, fmt.Errorf("%w: %w", ErrSandboxNotVerified, vErr)
	}
	if !sandboxOutcome.verified {
		return nil, ErrSandboxNotVerified
	}
	rec.SandboxVerified = true
	rec.ProofOfBugVerified = sandboxOutcome.proofOfBugVerified
	rec.ProofMethod = sandboxOutcome.proofMethod
	if m.git == nil {
		return nil, errors.New("SCM fix commiter unavailable")
	}

	lockKey := fmt.Sprintf("fixcommit:%s:%s:%d", in.WorkspaceID.String(), in.RepositoryID, in.PullNumber)
	lease, err := m.locks.Acquire(ctx, lockKey, uuid.NewString(), 25*time.Second)
	if err != nil {
		return nil, fmt.Errorf("acquire fix commit lock: %w", err)
	}
	defer func() {
		relCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = m.locks.Release(relCtx, lease)
	}()

	msg := strings.TrimSpace(in.CommitMessage)
	if msg == "" {
		msg = fmt.Sprintf("fix(scandrix): remediate finding in %s", rec.FilePath)
	}

	var sha string
	if mode == ModeNewBranch {
		if newBranch == "" {
			newBranch = fmt.Sprintf("scandrix/fix-pr-%d-%s", in.PullNumber, rec.ID.String()[:6])
		}
		sha, err = m.git.CreateBranchAndCommit(scmCtx, in.RepoNamespace, targetBranch, newBranch, rec.FilePath, in.ReplacementCode, msg)
		rec.TargetBranch = newBranch
	} else {
		sha, err = m.git.CommitToBranch(scmCtx, in.RepoNamespace, targetBranch, rec.FilePath, in.ReplacementCode, msg)
	}
	if err != nil {
		return nil, fmt.Errorf("apply fix commit: %w", err)
	}
	rec.CommitSHA = sha
	rec.Status = StatusApplied

	if m.attestor != nil {
		if env, attErr := m.attestor.AttestGenericStatement(
			[]intoto.ResourceDescriptor{{
				Name:   in.RepoNamespace + ":" + rec.FilePath,
				Digest: map[string]string{"gitCommit": sha},
			}},
			"https://scandrix.dev/attestations/fix-commit/v1",
			map[string]any{
				"workspace_id":          in.WorkspaceID.String(),
				"pull_number":           in.PullNumber,
				"finding_id":            rec.FindingID,
				"mode":                  string(mode),
				"target_branch":         rec.TargetBranch,
				"sandbox_verified":      true,
				"proof_of_bug_verified": rec.ProofOfBugVerified,
				"proof_method":          rec.ProofMethod,
				"actor":                 rec.Actor,
			},
		); attErr == nil {
			rec.Attestation = env
		}
	}

	if m.store != nil {
		return m.store.SaveFixCommit(ctx, rec)
	}
	return &rec, nil
}

// RevertFix reverts a previously applied fix commit on the remote SCM and updates state.
func (m *Manager) RevertFix(ctx context.Context, wsID, fixID uuid.UUID, repoNS, actor string) (*FixCommitRecord, error) {
	if m.store == nil || m.git == nil {
		return nil, errors.New("fix store or SCM commiter unavailable")
	}
	rec, err := m.store.GetFixCommit(ctx, wsID, fixID)
	if err != nil {
		return nil, err
	}
	if rec == nil {
		return nil, ErrFixNotFound
	}
	if rec.Status != StatusApplied || rec.CommitSHA == "" {
		return nil, errors.New("fix commit is not in revertible applied state")
	}

	scmCtx := WithSCMTarget(ctx, wsID, rec.RepositoryID, rec.FilePath)
	revSHA, err := m.git.RevertCommit(scmCtx, repoNS, rec.TargetBranch, rec.CommitSHA, fmt.Sprintf("Revert ScanDrix fix %s (requested by %s)", rec.CommitSHA, actor))
	if err != nil {
		return nil, fmt.Errorf("revert fix commit: %w", err)
	}
	return m.store.MarkReverted(ctx, wsID, fixID, revSHA)
}

type sandboxVerifyOutcome struct {
	verified           bool
	proofOfBugVerified bool
	proofMethod        string
}

func (m *Manager) runSandboxVerification(ctx context.Context, in FixApplyInput, branch string) (sandboxVerifyOutcome, error) {
	if m.sandbox == nil || !m.sandbox.IsAvailable() {
		return sandboxVerifyOutcome{}, ErrSandboxNotVerified
	}
	params := sandboxContracts.CreateSandboxParams{
		Branch:   branch,
		PRNumber: in.PullNumber,
		Platform: models.ProviderGitHub,
		SandboxMetadata: map[string]string{
			"repo_namespace": in.RepoNamespace,
			"repository_id":  in.RepositoryID,
			"finding_id":     in.FindingID,
		},
	}
	if tr, ok := m.git.(SandboxTargetResolver); ok {
		scmCtx := WithSCMTarget(ctx, in.WorkspaceID, in.RepositoryID, in.FilePath)
		target, tErr := tr.ResolveSandboxCloneTarget(scmCtx)
		if tErr != nil {
			return sandboxVerifyOutcome{}, tErr
		}
		if target != nil {
			params.CloneURL = target.CloneURL
			params.AuthToken = target.AuthToken
			if target.Platform != "" {
				params.Platform = target.Platform
			}
		}
	}
	if strings.TrimSpace(params.CloneURL) == "" && strings.TrimSpace(in.RepoNamespace) != "" {
		params.CloneURL = "https://github.com/" + strings.TrimPrefix(strings.TrimSpace(in.RepoNamespace), "/") + ".git"
	}
	if err := sandboxContracts.ValidateCloneURL(params.CloneURL, false); err != nil {
		return sandboxVerifyOutcome{}, err
	}
	inst, err := m.sandbox.CreateSandboxWithRepo(ctx, params)
	if err != nil {
		return sandboxVerifyOutcome{}, err
	}
	defer func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = inst.Destroy(cleanCtx)
	}()

	reproPath := strings.TrimSpace(in.ReproTestPath)
	hasReproTest := reproPath != "" && strings.TrimSpace(in.ReproTestCode) != ""
	reproCmdRaw := strings.TrimSpace(in.ReproCommand)
	runProofOfBug := in.RequireProofOfBug || reproCmdRaw != "" || hasReproTest
	var reproArgv []string
	if runProofOfBug {
		if reproCmdRaw == "" {
			if hasReproTest {
				reproCmdRaw = inferFixReproCommand(reproPath)
			}
			if reproCmdRaw == "" {
				var cErr error
				reproCmdRaw, cErr = defaultFixVerifyCommand(in.VerifyCommand, in.FilePath)
				if cErr != nil {
					return sandboxVerifyOutcome{}, cErr
				}
			}
		}
		var vErr error
		reproArgv, vErr = validateFixRunnerCommand(reproCmdRaw)
		if vErr != nil {
			return sandboxVerifyOutcome{}, vErr
		}
	}

	verifyCmdRaw, vErr := defaultFixVerifyCommand(in.VerifyCommand, in.FilePath)
	if vErr != nil {
		return sandboxVerifyOutcome{}, vErr
	}
	verifyArgv, vErr := validateFixRunnerCommand(verifyCmdRaw)
	if vErr != nil {
		return sandboxVerifyOutcome{}, vErr
	}

	if hasReproTest {
		if !isSafeFixRelPath(reproPath) {
			return sandboxVerifyOutcome{}, fmt.Errorf("unsafe reproTestPath rejected")
		}
		if secretLiteralRe.MatchString(in.ReproTestCode) {
			return sandboxVerifyOutcome{}, ErrSecretDetected
		}
		if wErr := inst.WriteFile(reproPath, []byte(in.ReproTestCode)); wErr != nil {
			return sandboxVerifyOutcome{}, wErr
		}
	}

	outcome := sandboxVerifyOutcome{proofMethod: "verify_only"}
	if runProofOfBug {
		outcome.proofMethod = "dynamic_repro"
		preRes, preErr := inst.Run(ctx, quoteArgv(reproArgv), nil, 90*time.Second)
		if preErr != nil || preRes == nil || preRes.TimedOut {
			return outcome, fmt.Errorf("%w: pre-fix reproducer failed to run: %v", ErrSandboxNotVerified, preErr)
		}
		if preRes.ExitCode == 0 {
			return outcome, fmt.Errorf("%w: %w", ErrSandboxNotVerified, ErrPreFixReproDidNotFail)
		}
	}

	if err := inst.WriteFile(in.FilePath, []byte(in.ReplacementCode)); err != nil {
		return outcome, err
	}

	if runProofOfBug {
		postRes, postErr := inst.Run(ctx, quoteArgv(reproArgv), nil, 90*time.Second)
		if postErr != nil || postRes == nil || postRes.TimedOut || postRes.ExitCode != 0 {
			return outcome, postErr
		}
		outcome.proofOfBugVerified = true
	}

	if !runProofOfBug || (strings.TrimSpace(in.VerifyCommand) != "" && strings.Join(verifyArgv, " ") != strings.Join(reproArgv, " ")) {
		res, err := inst.Run(ctx, quoteArgv(verifyArgv), nil, 90*time.Second)
		if err != nil || res == nil || res.TimedOut || res.ExitCode != 0 {
			return outcome, err
		}
	}
	outcome.verified = true
	return outcome, nil
}

func quoteArgv(argv []string) string {
	quoted := make([]string, len(argv))
	for i, a := range argv {
		quoted[i] = sandboxContracts.ShSingleQuote(a)
	}
	return strings.Join(quoted, " ")
}

func isSafeFixRelPath(p string) bool {
	cleaned := path.Clean(strings.ReplaceAll(p, "\\", "/"))
	return cleaned != "" && cleaned != "." && !strings.HasPrefix(cleaned, "/") && !strings.HasPrefix(cleaned, "../") && cleaned != ".." && !strings.ContainsRune(p, 0)
}

func inferFixReproCommand(reproPath string) string {
	trimmed := strings.TrimSpace(reproPath)
	if !safeRunnerPathRe.MatchString(trimmed) || !isSafeFixRelPath(trimmed) {
		return ""
	}
	lower := strings.ToLower(trimmed)
	dir := path.Dir(trimmed)
	if dir == "" || dir == "." {
		dir = "."
	} else {
		dir = "./" + strings.TrimPrefix(dir, "./")
	}
	switch {
	case strings.HasSuffix(lower, "_test.go"):
		return "go test -v " + dir
	case strings.HasSuffix(lower, ".py"):
		return "pytest -q " + trimmed
	case strings.HasSuffix(lower, ".test.ts") || strings.HasSuffix(lower, ".test.js"):
		return "npx --no-install vitest run " + trimmed
	default:
		return ""
	}
}

func defaultFixVerifyCommand(explicit, filePath string) (string, error) {
	if cmd := strings.TrimSpace(explicit); cmd != "" {
		return cmd, nil
	}
	lower := strings.ToLower(strings.TrimSpace(filePath))
	switch {
	case strings.HasSuffix(lower, ".go"):
		return "go test ./...", nil
	case strings.HasSuffix(lower, ".py"):
		return "pytest -q", nil
	case strings.HasSuffix(lower, ".ts"), strings.HasSuffix(lower, ".tsx"), strings.HasSuffix(lower, ".js"), strings.HasSuffix(lower, ".jsx"):
		return "npm test", nil
	case strings.HasSuffix(lower, ".rs"):
		return "cargo test", nil
	default:
		return "", fmt.Errorf("%w: no default sandbox test runner for %q", ErrUnsafeVerifyCommand, filePath)
	}
}

func validateFixRunnerCommand(raw string) ([]string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, fmt.Errorf("%w: empty command", ErrUnsafeVerifyCommand)
	}
	if strings.ContainsAny(trimmed, ";|&$`\n\r<>(){}*?\\'\"") {
		return nil, fmt.Errorf("%w: shell metacharacters or quotes are prohibited", ErrUnsafeVerifyCommand)
	}
	argv := strings.Fields(trimmed)
	if len(argv) == 0 {
		return nil, fmt.Errorf("%w: empty command", ErrUnsafeVerifyCommand)
	}
	// Reject traversal or absolute path arguments across all runners; allow "./..." for go test.
	for _, a := range argv[1:] {
		if strings.HasPrefix(a, "/") || strings.HasPrefix(a, "~") || strings.Contains(a, "\\") {
			return nil, fmt.Errorf("%w: disallowed path argument %q", ErrUnsafeVerifyCommand, a)
		}
		if a != "./..." && (a == ".." || strings.HasPrefix(a, "../") || strings.Contains(a, "/../") || strings.HasSuffix(a, "/..")) {
			return nil, fmt.Errorf("%w: path traversal argument %q prohibited", ErrUnsafeVerifyCommand, a)
		}
	}
	blockedFlags := map[string]bool{
		"-exec": true, "-toolexec": true, "-overlay": true, "-modfile": true,
		"--override-ini": true, "-c": true, "-o": true, "-p": true, "--config": true,
		"--require": true, "-r": true,
	}
	for _, a := range argv[1:] {
		flagName := a
		if idx := strings.IndexByte(a, '='); idx >= 0 {
			flagName = a[:idx]
		}
		if blockedFlags[flagName] {
			return nil, fmt.Errorf("%w: flag %q prohibited", ErrUnsafeVerifyCommand, flagName)
		}
	}

	switch argv[0] {
	case "go":
		if len(argv) < 2 || (argv[1] != "test" && argv[1] != "vet" && argv[1] != "build") {
			return nil, fmt.Errorf("%w: only go test/vet/build allowed", ErrUnsafeVerifyCommand)
		}
		return argv, nil
	case "pytest", "jest":
		return argv, nil
	case "python", "python3":
		if len(argv) < 3 || argv[1] != "-m" || argv[2] != "pytest" {
			return nil, fmt.Errorf("%w: only %s -m pytest allowed", ErrUnsafeVerifyCommand, argv[0])
		}
		return argv, nil
	case "npm", "pnpm", "yarn":
		if len(argv) < 2 || argv[1] != "test" {
			return nil, fmt.Errorf("%w: only %s test allowed", ErrUnsafeVerifyCommand, argv[0])
		}
		return argv, nil
	case "vitest":
		if len(argv) < 2 || argv[1] != "run" {
			return nil, fmt.Errorf("%w: only vitest run allowed", ErrUnsafeVerifyCommand)
		}
		return argv, nil
	case "npx":
		if len(argv) < 4 || argv[1] != "--no-install" || (argv[2] != "vitest" && argv[2] != "jest") {
			return nil, fmt.Errorf("%w: only npx --no-install vitest/jest allowed", ErrUnsafeVerifyCommand)
		}
		if argv[2] == "vitest" && argv[3] != "run" {
			return nil, fmt.Errorf("%w: only npx --no-install vitest run allowed", ErrUnsafeVerifyCommand)
		}
		return argv, nil
	case "cargo":
		if len(argv) < 2 || (argv[1] != "test" && argv[1] != "check") {
			return nil, fmt.Errorf("%w: only cargo test/check allowed", ErrUnsafeVerifyCommand)
		}
		return argv, nil
	case "mvn", "gradle":
		if len(argv) < 2 || argv[1] != "test" {
			return nil, fmt.Errorf("%w: only %s test allowed", ErrUnsafeVerifyCommand, argv[0])
		}
		return argv, nil
	default:
		return nil, fmt.Errorf("%w: binary %q is not allowlisted", ErrUnsafeVerifyCommand, argv[0])
	}
}

// NormalizeFixMode normalizes user/caller fix mode values onto supported FixMode constants.
func NormalizeFixMode(m FixMode) FixMode {
	switch FixMode(strings.ToLower(strings.TrimSpace(string(m)))) {
	case ModeNewBranch:
		return ModeNewBranch
	case ModeCommitToPR:
		return ModeCommitToPR
	default:
		return ModeDryRun
	}
}

func isSafeBranchName(branch string) bool {
	trimmed := strings.TrimSpace(branch)
	if trimmed == "" || strings.HasPrefix(trimmed, "-") || strings.Contains(trimmed, "..") {
		return false
	}
	return !strings.ContainsAny(trimmed, " \t\r\n^~:\\")
}

// errRemoteProtectionIndeterminate marks remote API lookups that could not confirm protection status.
var ErrProtectionLookupIndeterminate = errors.New("unable to confirm remote branch protection")

func (m *Manager) isServerBranchProtected(scmCtx context.Context, branch string, failClosedOnLookupErr bool) (bool, error) {
	if isDefaultProtectedBranch(branch) {
		return true, nil
	}
	if bpResolver, ok := m.git.(BranchProtectionResolver); ok {
		protected, err := bpResolver.IsBranchProtected(scmCtx, branch)
		if err != nil {
			if failClosedOnLookupErr || !errors.Is(err, ErrProtectionLookupIndeterminate) {
				return false, err
			}
			return false, nil
		}
		if protected {
			return true, nil
		}
	}
	return false, nil
}

func isDefaultProtectedBranch(branch string) bool {
	lower := strings.ToLower(strings.TrimSpace(branch))
	return lower == "main" || lower == "master" || lower == "production" || lower == "prod"
}

// PgFixCommitStore persists fix_commits under PostgreSQL FORCE ROW LEVEL SECURITY.
type PgFixCommitStore struct {
	client *database.Client
}

func NewPgFixCommitStore(client *database.Client) *PgFixCommitStore {
	if client == nil || client.Pool == nil {
		return nil
	}
	return &PgFixCommitStore{client: client}
}

func (s *PgFixCommitStore) SaveFixCommit(ctx context.Context, rec FixCommitRecord) (*FixCommitRecord, error) {
	if s == nil || s.client == nil || s.client.Pool == nil {
		return &rec, nil
	}
	attBytes := []byte("{}")
	if rec.Attestation != nil {
		if b, err := json.Marshal(rec.Attestation); err == nil {
			attBytes = b
		}
	}
	var saved FixCommitRecord
	err := s.client.ExecWithTenant(ctx, rec.WorkspaceID, func(tx pgx.Tx) error {
		var modeStr, statusStr string
		var rawAtt []byte
		scanErr := tx.QueryRow(ctx, `
			INSERT INTO fix_commits (
				id, workspace_id, repository_id, pull_number, finding_id, mode, target_branch,
				file_path, commit_sha, revert_commit_sha, status, sandbox_verified,
				proof_of_bug_verified, proof_method, attestation_json, actor, created_at, updated_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15::jsonb, $16, now(), now())
			RETURNING id, workspace_id, repository_id, pull_number, finding_id, mode, target_branch,
			          file_path, commit_sha, revert_commit_sha, status, sandbox_verified,
			          proof_of_bug_verified, proof_method, attestation_json, actor, created_at
		`, rec.ID, rec.WorkspaceID, rec.RepositoryID, rec.PullNumber, rec.FindingID, string(rec.Mode),
			rec.TargetBranch, rec.FilePath, rec.CommitSHA, rec.RevertCommitSHA, string(rec.Status),
			rec.SandboxVerified, rec.ProofOfBugVerified, rec.ProofMethod, string(attBytes), rec.Actor).Scan(
			&saved.ID, &saved.WorkspaceID, &saved.RepositoryID, &saved.PullNumber, &saved.FindingID, &modeStr,
			&saved.TargetBranch, &saved.FilePath, &saved.CommitSHA, &saved.RevertCommitSHA, &statusStr,
			&saved.SandboxVerified, &saved.ProofOfBugVerified, &saved.ProofMethod, &rawAtt, &saved.Actor, &saved.CreatedAt,
		)
		if scanErr != nil {
			return scanErr
		}
		saved.Mode = FixMode(modeStr)
		saved.Status = FixStatus(statusStr)
		if len(rawAtt) > 2 {
			var env intoto.DSSEEnvelope
			if json.Unmarshal(rawAtt, &env) == nil {
				saved.Attestation = &env
			}
		}
		return nil
	})
	return &saved, err
}

func (s *PgFixCommitStore) GetFixCommit(ctx context.Context, wsID, fixID uuid.UUID) (*FixCommitRecord, error) {
	if s == nil || s.client == nil || s.client.Pool == nil {
		return nil, nil
	}
	var saved *FixCommitRecord
	err := s.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		var r FixCommitRecord
		var modeStr, statusStr string
		scanErr := tx.QueryRow(ctx, `
			SELECT id, workspace_id, repository_id, pull_number, finding_id, mode, target_branch,
			       file_path, commit_sha, revert_commit_sha, status, sandbox_verified,
			       proof_of_bug_verified, proof_method, actor, created_at
			FROM fix_commits
			WHERE workspace_id = $1 AND id = $2
		`, wsID, fixID).Scan(&r.ID, &r.WorkspaceID, &r.RepositoryID, &r.PullNumber, &r.FindingID,
			&modeStr, &r.TargetBranch, &r.FilePath, &r.CommitSHA, &r.RevertCommitSHA, &statusStr,
			&r.SandboxVerified, &r.ProofOfBugVerified, &r.ProofMethod, &r.Actor, &r.CreatedAt)
		if scanErr != nil {
			if errors.Is(scanErr, pgx.ErrNoRows) {
				return nil
			}
			return scanErr
		}
		r.Mode = FixMode(modeStr)
		r.Status = FixStatus(statusStr)
		saved = &r
		return nil
	})
	return saved, err
}

func (s *PgFixCommitStore) MarkReverted(ctx context.Context, wsID, fixID uuid.UUID, revertSHA string) (*FixCommitRecord, error) {
	if s == nil || s.client == nil || s.client.Pool == nil {
		return nil, nil
	}
	var saved FixCommitRecord
	err := s.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		var modeStr, statusStr string
		scanErr := tx.QueryRow(ctx, `
			UPDATE fix_commits
			SET status = 'reverted', revert_commit_sha = $3, updated_at = now()
			WHERE workspace_id = $1 AND id = $2
			RETURNING id, workspace_id, repository_id, pull_number, finding_id, mode, target_branch,
			          file_path, commit_sha, revert_commit_sha, status, sandbox_verified,
			          proof_of_bug_verified, proof_method, actor, created_at
		`, wsID, fixID, revertSHA).Scan(&saved.ID, &saved.WorkspaceID, &saved.RepositoryID, &saved.PullNumber, &saved.FindingID,
			&modeStr, &saved.TargetBranch, &saved.FilePath, &saved.CommitSHA, &saved.RevertCommitSHA, &statusStr,
			&saved.SandboxVerified, &saved.ProofOfBugVerified, &saved.ProofMethod, &saved.Actor, &saved.CreatedAt)
		if scanErr != nil {
			return scanErr
		}
		saved.Mode = FixMode(modeStr)
		saved.Status = FixStatus(statusStr)
		return nil
	})
	return &saved, err
}

// MemFixCommitStore implements FixStore in memory for unit tests.
type MemFixCommitStore struct {
	mu    sync.RWMutex
	items map[uuid.UUID]FixCommitRecord
}

func NewMemFixCommitStore() *MemFixCommitStore {
	return &MemFixCommitStore{items: make(map[uuid.UUID]FixCommitRecord)}
}

func (m *MemFixCommitStore) SaveFixCommit(_ context.Context, rec FixCommitRecord) (*FixCommitRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if rec.ID == uuid.Nil {
		rec.ID = uuid.New()
	}
	m.items[rec.ID] = rec
	cp := rec
	return &cp, nil
}

func (m *MemFixCommitStore) GetFixCommit(_ context.Context, wsID, fixID uuid.UUID) (*FixCommitRecord, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	r, ok := m.items[fixID]
	if !ok || r.WorkspaceID != wsID {
		return nil, nil
	}
	cp := r
	return &cp, nil
}

func (m *MemFixCommitStore) MarkReverted(_ context.Context, wsID, fixID uuid.UUID, revertSHA string) (*FixCommitRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.items[fixID]
	if !ok || r.WorkspaceID != wsID {
		return nil, ErrFixNotFound
	}
	r.Status = StatusReverted
	r.RevertCommitSHA = revertSHA
	m.items[fixID] = r
	cp := r
	return &cp, nil
}
