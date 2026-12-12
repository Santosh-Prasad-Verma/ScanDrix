package zoho

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/scandrix/backend/internal/netguard"
)

// oauthTokenSource manages Zoho OAuth 2.0 refresh-token exchange and caching
// for both Zoho CRM and Zoho Desk clients without duplicating token logic.
type oauthTokenSource struct {
	accountsURL   string
	clientID      string
	clientSecret  string
	refreshToken  string
	allowLoopback bool
	mu            sync.RWMutex
	accessToken   string
	tokenExpiry   time.Time
}

func validateZohoEndpoint(rawURL string, allowLoopback bool, serviceLabel string) error {
	if _, err := netguard.Validate(rawURL, netguard.Options{
		AllowHTTPLoopback:    allowLoopback,
		BlockPrivateNetworks: !allowLoopback,
	}); err != nil {
		return fmt.Errorf("%s: URL blocked by SSRF policy: %w", serviceLabel, err)
	}
	if !allowLoopback {
		if err := netguard.ValidateAirgapURL(rawURL); err != nil {
			return fmt.Errorf("%s: URL blocked by air-gap policy: %w", serviceLabel, err)
		}
	}
	return nil
}

func (s *oauthTokenSource) getAccessToken(ctx context.Context, httpClient *http.Client, serviceLabel string) (string, error) {
	s.mu.RLock()
	if s.accessToken != "" && time.Now().Before(s.tokenExpiry) {
		token := s.accessToken
		s.mu.RUnlock()
		return token, nil
	}
	s.mu.RUnlock()

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.accessToken != "" && time.Now().Before(s.tokenExpiry) {
		return s.accessToken, nil
	}

	tokenURL := fmt.Sprintf("%s/oauth/v2/token", strings.TrimRight(s.accountsURL, "/"))
	if err := validateZohoEndpoint(tokenURL, s.allowLoopback, serviceLabel); err != nil {
		return "", err
	}

	data := url.Values{}
	data.Set("refresh_token", s.refreshToken)
	data.Set("client_id", s.clientID)
	data.Set("client_secret", s.clientSecret)
	data.Set("grant_type", "refresh_token")

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(data.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("token refresh failed (%d)", resp.StatusCode)
	}

	var tokenResp struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
		Error       string `json:"error"`
	}
	if err := json.Unmarshal(respBytes, &tokenResp); err != nil {
		return "", err
	}
	if tokenResp.Error != "" {
		return "", fmt.Errorf("zoho oauth error: %s", tokenResp.Error)
	}
	if strings.TrimSpace(tokenResp.AccessToken) == "" {
		return "", fmt.Errorf("zoho oauth returned empty access token")
	}

	s.accessToken = tokenResp.AccessToken
	expiresIn := tokenResp.ExpiresIn
	if expiresIn <= 60 {
		expiresIn = 3600
	}
	s.tokenExpiry = time.Now().Add(time.Duration(expiresIn-60) * time.Second)

	return s.accessToken, nil
}

func firstNonEmptyEnv(keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	return ""
}
