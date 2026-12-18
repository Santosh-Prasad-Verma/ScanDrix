package github

import (
	"bytes"
	"context"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/scandrix/backend/internal/cache/limiter"
	"github.com/scandrix/backend/internal/netguard"
)

// AppInstallationToken represents a scoped short-lived GitHub App installation token.
type AppInstallationToken struct {
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
}

// AppTokenRotator manages GitHub App private keys, generating JWTs, auto-refreshing installation tokens,
// and enforcing per-installation API rate limiting (§16.5).
type AppTokenRotator struct {
	appID        string
	privateKey   *rsa.PrivateKey
	httpClient   *http.Client
	mu           sync.RWMutex
	cachedTokens map[int64]*AppInstallationToken
	limiters     map[int64]*limiter.TokenBucketLimiter
}

// NewAppTokenRotator initializes a token rotator from PEM-encoded RSA private key bytes.
func NewAppTokenRotator(appID string, privateKeyPEM []byte) (*AppTokenRotator, error) {
	block, _ := pem.Decode(privateKeyPEM)
	if block == nil {
		return nil, errors.New("failed decoding PEM block from private key")
	}

	key, err := x509.ParsePKCS1PrivateKey(block.Bytes)
	if err != nil {
		// Attempt PKCS8 fallback
		pkcs8Key, errPKCS8 := x509.ParsePKCS8PrivateKey(block.Bytes)
		if errPKCS8 != nil {
			return nil, fmt.Errorf("failed parsing RSA private key: %w (pkcs8: %v)", err, errPKCS8)
		}
		var ok bool
		key, ok = pkcs8Key.(*rsa.PrivateKey)
		if !ok {
			return nil, errors.New("parsed PKCS8 key is not an RSA private key")
		}
	}

	return &AppTokenRotator{
		appID:        appID,
		privateKey:   key,
		httpClient:   netguard.NewClient(10, netguard.Options{AllowedHosts: []string{"api.github.com"}, BlockPrivateNetworks: true, MaxResponseBytes: netguard.DefaultMaxResponseBytes}),
		cachedTokens: make(map[int64]*AppInstallationToken),
		limiters:     make(map[int64]*limiter.TokenBucketLimiter),
	}, nil
}

// InitAppTokenRotator initializes an AppTokenRotator when both App ID and private
// key PEM are configured. When neither is provided, it returns (nil, nil) so callers
// can treat GitHub App support as optional.
func InitAppTokenRotator(appID, privateKeyPEM string) (*AppTokenRotator, error) {
	appID = strings.TrimSpace(appID)
	privateKeyPEM = strings.TrimSpace(privateKeyPEM)
	if appID == "" || privateKeyPEM == "" {
		return nil, nil
	}
	return NewAppTokenRotator(appID, []byte(privateKeyPEM))
}

// SetHTTPClient overrides the outbound HTTP client (primarily used in tests).
func (r *AppTokenRotator) SetHTTPClient(client *http.Client) {
	if client != nil {
		r.httpClient = client
	}
}

// AllowInstallationRequest verifies that an installation has not exhausted its API request allocation (§16.5).
func (r *AppTokenRotator) AllowInstallationRequest(ctx context.Context, installationID int64) bool {
	r.mu.Lock()
	l, exists := r.limiters[installationID]
	if !exists {
		// GitHub App rate limit baseline: 5000 req/hr = ~1.4 req/sec, burst capacity 100
		l = limiter.NewTokenBucketLimiter(limiter.RateLimitConfig{
			Capacity:          100,
			RefillRatePerSec:  1.4,
			ExpirationTimeout: 2 * time.Hour,
		})
		r.limiters[installationID] = l
	}
	r.mu.Unlock()

	res, err := l.Allow(ctx, fmt.Sprintf("gh:inst:%d", installationID), 1)
	return err == nil && res != nil && res.Allowed
}

// GenerateAppJWT creates a signed RS256 JWT valid for 10 minutes to authenticate as the GitHub App.
func (r *AppTokenRotator) GenerateAppJWT() (string, error) {
	now := time.Now().UTC()
	claims := jwt.MapClaims{
		"iat": now.Add(-60 * time.Second).Unix(), // 60s clock drift margin
		"exp": now.Add(9 * time.Minute).Unix(),
		"iss": r.appID,
	}

	token := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	return token.SignedString(r.privateKey)
}

// GetInstallationToken returns an unexpired token for the specified installation ID, auto-refreshing if needed.
func (r *AppTokenRotator) GetInstallationToken(ctx context.Context, installationID int64) (string, error) {
	r.mu.RLock()
	cached, exists := r.cachedTokens[installationID]
	r.mu.RUnlock()

	// If token exists and is valid for at least 5 more minutes, return cached
	if exists && time.Now().UTC().Add(5*time.Minute).Before(cached.ExpiresAt) {
		return cached.Token, nil
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	// Double-check after lock
	if cached, exists = r.cachedTokens[installationID]; exists && time.Now().UTC().Add(5*time.Minute).Before(cached.ExpiresAt) {
		return cached.Token, nil
	}

	jwtStr, err := r.GenerateAppJWT()
	if err != nil {
		return "", fmt.Errorf("failed generating GitHub App JWT: %w", err)
	}

	reqURL := fmt.Sprintf("https://api.github.com/app/installations/%d/access_tokens", installationID)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, reqURL, nil)
	if err != nil {
		return "", err
	}

	httpReq.Header.Set("Authorization", "Bearer "+jwtStr)
	httpReq.Header.Set("Accept", "application/vnd.github+json")
	httpReq.Header.Set("User-Agent", "ScanDrix-Engine")

	resp, err := r.httpClient.Do(httpReq)
	if err != nil {
		return "", fmt.Errorf("failed requesting installation token: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("github api error (%d): %s", resp.StatusCode, netguard.ReadErrorSnippet(resp.Body, 4096))
	}

	var tokenResp AppInstallationToken
	if err := json.NewDecoder(resp.Body).Decode(&tokenResp); err != nil {
		return "", fmt.Errorf("failed parsing installation token response: %w", err)
	}

	r.cachedTokens[installationID] = &tokenResp
	return tokenResp.Token, nil
}

// MintScopedRepoReadToken mints an uncached single-repository read-only GitHub installation
// token (permissions: {"contents": "read"}) for isolated clone enclave jobs and must be revoked
// by the caller via RevokeInstallationToken inside defer (P0-05).
func (r *AppTokenRotator) MintScopedRepoReadToken(ctx context.Context, installationID int64, repoNamespace string) (string, error) {
	if r == nil || installationID <= 0 {
		return "", errors.New("invalid GitHub App installation ID")
	}
	repoName := strings.Trim(strings.TrimSpace(repoNamespace), "/")
	if idx := strings.LastIndex(repoName, "/"); idx >= 0 {
		repoName = repoName[idx+1:]
	}
	repoName = strings.TrimSuffix(strings.TrimSpace(repoName), ".git")
	if repoName == "" {
		return "", fmt.Errorf("invalid repository namespace %q for scoped token", repoNamespace)
	}

	jwtStr, err := r.GenerateAppJWT()
	if err != nil {
		return "", fmt.Errorf("failed generating GitHub App JWT: %w", err)
	}

	reqBody, err := json.Marshal(struct {
		Repositories []string          `json:"repositories"`
		Permissions  map[string]string `json:"permissions"`
	}{
		Repositories: []string{repoName},
		Permissions:  map[string]string{"contents": "read"},
	})
	if err != nil {
		return "", err
	}

	reqURL := fmt.Sprintf("https://api.github.com/app/installations/%d/access_tokens", installationID)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, reqURL, bytes.NewReader(reqBody))
	if err != nil {
		return "", err
	}
	httpReq.Header.Set("Authorization", "Bearer "+jwtStr)
	httpReq.Header.Set("Accept", "application/vnd.github+json")
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("User-Agent", "ScanDrix-Engine")

	resp, err := r.httpClient.Do(httpReq)
	if err != nil {
		return "", fmt.Errorf("failed minting scoped installation token: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("github api error (%d): %s", resp.StatusCode, netguard.ReadErrorSnippet(resp.Body, 4096))
	}

	var tokenResp AppInstallationToken
	if err := json.NewDecoder(resp.Body).Decode(&tokenResp); err != nil {
		return "", fmt.Errorf("failed parsing scoped installation token response: %w", err)
	}
	if strings.TrimSpace(tokenResp.Token) == "" {
		return "", errors.New("github api returned empty installation token")
	}
	return tokenResp.Token, nil
}

// RevokeInstallationToken revokes a short-lived GitHub App installation access token via
// DELETE https://api.github.com/installation/token after cloning completes or errors.
func (r *AppTokenRotator) RevokeInstallationToken(ctx context.Context, token string) error {
	cleanTok := strings.TrimSpace(token)
	if r == nil || cleanTok == "" {
		return nil
	}
	reqURL := "https://api.github.com/installation/token"
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodDelete, reqURL, nil)
	if err != nil {
		return err
	}
	httpReq.Header.Set("Authorization", "Bearer "+cleanTok)
	httpReq.Header.Set("Accept", "application/vnd.github+json")
	httpReq.Header.Set("User-Agent", "ScanDrix-Engine")

	resp, err := r.httpClient.Do(httpReq)
	if err != nil {
		return fmt.Errorf("failed revoking installation token: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusUnauthorized {
		return nil
	}
	return fmt.Errorf("github revoke token failed (HTTP %d): %s", resp.StatusCode, netguard.ReadErrorSnippet(resp.Body, 1024))
}
