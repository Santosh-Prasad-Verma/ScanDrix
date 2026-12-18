package contracts

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/scandrix/backend/pkg/models"
)

var (
	strict40HexSHARegex = regexp.MustCompile(`^[0-9a-fA-F]{40}$`)
	repoSegmentRegex    = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

	// AllowedCloudCloneHosts pins launch-tier SCM hosts for the isolated clone enclave (P0-05).
	AllowedCloudCloneHosts = map[string]struct{}{
		"github.com":    {},
		"gitlab.com":    {},
		"bitbucket.org": {},
	}
)

// ValidateStrict40HexSHA requires an exact 40-character hexadecimal SHA-1 commit digest.
func ValidateStrict40HexSHA(sha string) error {
	trimmed := strings.TrimSpace(sha)
	if !strict40HexSHARegex.MatchString(trimmed) {
		return fmt.Errorf("security violation: HeadSHA must be exact 40-hex SHA-1, got %q", sha)
	}
	return nil
}

// NormalizeAllowlistedRepoNamespace validates a DB/verified repository namespace and forbids traversal/control chars.
func NormalizeAllowlistedRepoNamespace(namespace string) (string, error) {
	trimmed := strings.Trim(strings.TrimSpace(namespace), "/")
	trimmed = strings.TrimSuffix(trimmed, ".git")
	if trimmed == "" || strings.HasPrefix(trimmed, "-") || strings.ContainsAny(trimmed, " \t\r\n\x00\\?#@:") {
		return "", fmt.Errorf("security violation: invalid repository namespace %q", namespace)
	}
	parts := strings.Split(trimmed, "/")
	if len(parts) < 2 || len(parts) > 20 {
		return "", fmt.Errorf("security violation: repository namespace must be owner/repo, got %q", namespace)
	}
	for _, seg := range parts {
		if seg == "" || seg == "." || seg == ".." || !repoSegmentRegex.MatchString(seg) {
			return "", fmt.Errorf("security violation: unsafe path segment %q in repository namespace %q", seg, namespace)
		}
	}
	return strings.Join(parts, "/"), nil
}

// BuildAllowlistedCloneURL constructs an HTTPS clone URL strictly on an allowlisted launch SCM host.
func BuildAllowlistedCloneURL(provider models.SCMProvider, namespace string) (string, error) {
	cleanNS, err := NormalizeAllowlistedRepoNamespace(namespace)
	if err != nil {
		return "", err
	}
	var host string
	switch strings.ToLower(strings.TrimSpace(string(provider))) {
	case "", "github":
		host = "github.com"
	case "gitlab":
		host = "gitlab.com"
	case "bitbucket":
		host = "bitbucket.org"
	default:
		return "", fmt.Errorf("security violation: provider %q not allowlisted for isolated clone enclave", provider)
	}
	return fmt.Sprintf("https://%s/%s.git", host, cleanNS), nil
}

// ValidateAllowlistedCloneURL verifies rawURL uses https://, contains no userinfo/query/fragment,
// and targets ONLY github.com, gitlab.com, or bitbucket.org (P0-05).
func ValidateAllowlistedCloneURL(rawURL string) error {
	if err := ValidateCloneURL(rawURL, false); err != nil {
		return err
	}
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return fmt.Errorf("invalid clone URL: %w", err)
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return fmt.Errorf("security violation: enclave clone URL requires https scheme, got %q", u.Scheme)
	}
	if u.User != nil {
		return errors.New("security violation: clone URL must not embed credentials/userinfo")
	}
	if u.RawQuery != "" || u.Fragment != "" || u.Port() != "" {
		return errors.New("security violation: clone URL must not specify port, query, or fragment")
	}
	host := strings.ToLower(u.Hostname())
	if _, ok := AllowedCloudCloneHosts[host]; !ok {
		return fmt.Errorf("security violation: host %q is outside SCM allowlist (github.com, gitlab.com, bitbucket.org)", host)
	}
	if _, err := NormalizeAllowlistedRepoNamespace(u.Path); err != nil {
		return err
	}
	return nil
}

// BuildAuthHeader constructs the platform-specific HTTP Authorization header for git over HTTPS.
func BuildAuthHeader(platform models.SCMProvider, token, username string) (string, error) {
	if token == "" {
		return "", nil
	}

	switch platform {
	case models.ProviderGitHub:
		creds := "x-access-token:" + token
		return "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte(creds)), nil

	case models.ProviderGitLab:
		creds := "oauth2:" + token
		return "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte(creds)), nil

	case models.ProviderAzure:
		creds := "oauth2:" + token
		return "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte(creds)), nil

	case models.ProviderBitbucket:
		gitUsername := username
		if strings.HasPrefix(token, "ATATT") {
			gitUsername = "x-bitbucket-api-token-auth"
		}
		if gitUsername == "" {
			return "", fmt.Errorf("bitbucket authentication requires a username or an Atlassian API token")
		}
		creds := gitUsername + ":" + token
		return "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte(creds)), nil

	case models.ProviderForgejo:
		return "Authorization: token " + token, nil

	default:
		creds := "x-access-token:" + token
		return "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte(creds)), nil
	}
}

// GetPRRefspec determines the remote refspec for fetching the PR/MR head.
func GetPRRefspec(platform models.SCMProvider, prNumber int, cloneURL, branch string) string {
	switch platform {
	case models.ProviderGitHub:
		return fmt.Sprintf("refs/pull/%d/head", prNumber)
	case models.ProviderGitLab:
		return fmt.Sprintf("refs/merge-requests/%d/head", prNumber)
	case models.ProviderBitbucket:
		if strings.Contains(strings.ToLower(cloneURL), "bitbucket.org") {
			return fmt.Sprintf("refs/heads/%s", branch)
		}
		return fmt.Sprintf("refs/pull-requests/%d/from", prNumber)
	case models.ProviderAzure:
		return fmt.Sprintf("refs/pull/%d/merge", prNumber)
	case models.ProviderForgejo:
		return fmt.Sprintf("refs/pull/%d/head", prNumber)
	default:
		return fmt.Sprintf("refs/pull/%d/head", prNumber)
	}
}
