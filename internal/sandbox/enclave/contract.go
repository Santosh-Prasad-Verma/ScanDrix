package enclave

import (
	"errors"
	"fmt"
	"strings"

	sandbox "github.com/scandrix/backend/internal/sandbox/contracts"
	"github.com/scandrix/backend/pkg/models"
)

var (
	// ErrInvalidCloneRequest indicates an untrusted or malformed enclave clone input.
	ErrInvalidCloneRequest = errors.New("INVALID_CLONE_REQUEST")
	// ErrBitbucketForkDiffOnly indicates Bitbucket Cloud fork PRs must stay diff-only at launch (P0-05).
	ErrBitbucketForkDiffOnly = errors.New("BITBUCKET_FORK_DIFF_ONLY")
	// ErrCommitSHAMismatch indicates fetched HEAD did not match the expected 40-hex HeadSHA.
	ErrCommitSHAMismatch = errors.New("ENCLAVE_COMMIT_SHA_MISMATCH")
	// ErrEnclaveAuth indicates missing or invalid shared bearer secret on the clone enclave endpoint.
	ErrEnclaveAuth = errors.New("ENCLAVE_UNAUTHORIZED")
)

// CloneRequest defines the bounded contract sent from scandrix-worker to the isolated clone enclave.
type CloneRequest struct {
	Provider      models.SCMProvider `json:"provider"`
	RepoNamespace string             `json:"repo_namespace"`
	RepoURL       string             `json:"repo_url,omitempty"`
	PRNumber      int                `json:"pr_number"`
	SourceBranch  string             `json:"source_branch,omitempty"`
	BaseBranch    string             `json:"base_branch,omitempty"`
	HeadSHA       string             `json:"head_sha"`
	AuthToken     string             `json:"auth_token,omitempty"`
	AuthUsername  string             `json:"auth_username,omitempty"`
	IsFork        bool               `json:"is_fork,omitempty"`
	UnifiedDiff   string             `json:"unified_diff,omitempty"`
}

// CloneResult carries either opaque compressed .tar.gz bytes (<= 16 MiB) or a clean skip verdict.
type CloneResult struct {
	Status       string `json:"status"` // ok | skipped
	SkipReason   string `json:"skip_reason,omitempty"`
	ResolvedSHA  string `json:"resolved_sha,omitempty"`
	FileCount    int    `json:"file_count,omitempty"`
	ArchiveBytes int64  `json:"archive_bytes,omitempty"`
	ArchiveTarGz []byte `json:"-"` // never logged or marshaled as JSON strings
}

// ValidatedClonePlan holds sanitized, allowlisted parameters ready for shell-free git execution.
type ValidatedClonePlan struct {
	CleanURL     string
	Refspec      string
	HeadSHA      string
	AuthHeader   string
	UnifiedDiff  string
	NormalizedNS string
}

// ValidateCloneRequest enforces all P0-05 enclave boundary invariants before invoking git.
func ValidateCloneRequest(req CloneRequest) (*ValidatedClonePlan, error) {
	return validateCloneRequestInternal(req, false)
}

func validateCloneRequestInternal(req CloneRequest, allowLoopbackForTest bool) (*ValidatedClonePlan, error) {
	if req.PRNumber <= 0 {
		return nil, fmt.Errorf("%w: PRNumber must be positive, got %d", ErrInvalidCloneRequest, req.PRNumber)
	}
	if err := sandbox.ValidateStrict40HexSHA(req.HeadSHA); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidCloneRequest, err)
	}

	cleanNS, err := sandbox.NormalizeAllowlistedRepoNamespace(req.RepoNamespace)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidCloneRequest, err)
	}

	expectedURL, err := sandbox.BuildAllowlistedCloneURL(req.Provider, cleanNS)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidCloneRequest, err)
	}

	cleanURL := strings.TrimSpace(req.RepoURL)
	if !allowLoopbackForTest {
		if cleanURL == "" {
			cleanURL = expectedURL
		}
		if err := sandbox.ValidateAllowlistedCloneURL(cleanURL); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalidCloneRequest, err)
		}
		// Ensure caller cannot pass a mismatched RepoURL pointing at a different repo/tenant than RepoNamespace.
		if !strings.EqualFold(cleanURL, expectedURL) {
			return nil, fmt.Errorf("%w: RepoURL %q does not match canonical URL %q for verified namespace %q", ErrInvalidCloneRequest, cleanURL, expectedURL, cleanNS)
		}
	} else if cleanURL == "" {
		return nil, fmt.Errorf("%w: RepoURL is required in test mode", ErrInvalidCloneRequest)
	} else if err := sandbox.ValidateCloneURL(cleanURL, false); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidCloneRequest, err)
	}

	if strings.EqualFold(strings.TrimSpace(string(req.Provider)), string(models.ProviderBitbucket)) {
		if req.IsFork {
			return nil, fmt.Errorf("%w: Bitbucket Cloud fork PRs must remain diff-only at launch", ErrBitbucketForkDiffOnly)
		}
		if err := sandbox.ValidateGitRef(req.SourceBranch); err != nil || strings.TrimSpace(req.SourceBranch) == "" {
			return nil, fmt.Errorf("%w: Bitbucket Cloud same-repo clone requires validated source_branch", ErrInvalidCloneRequest)
		}
	}

	refspec := sandbox.GetPRRefspec(req.Provider, req.PRNumber, expectedURL, strings.TrimSpace(req.SourceBranch))
	if err := sandbox.ValidateGitRef(refspec); err != nil || strings.TrimSpace(refspec) == "" {
		return nil, fmt.Errorf("%w: invalid derived PR refspec %q", ErrInvalidCloneRequest, refspec)
	}

	authHeader, err := sandbox.BuildAuthHeader(req.Provider, req.AuthToken, req.AuthUsername)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidCloneRequest, err)
	}

	return &ValidatedClonePlan{
		CleanURL:     cleanURL,
		Refspec:      refspec,
		HeadSHA:      strings.ToLower(strings.TrimSpace(req.HeadSHA)),
		AuthHeader:   authHeader,
		UnifiedDiff:  req.UnifiedDiff,
		NormalizedNS: cleanNS,
	}, nil
}
