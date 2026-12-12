package oauth

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type OAuthProvider string

const (
	ProviderGitHub    OAuthProvider = "github"
	ProviderGitLab    OAuthProvider = "gitlab"
	ProviderBitbucket OAuthProvider = "bitbucket"
	ProviderGoogle    OAuthProvider = "google"
)

var (
	ErrUnsupportedProvider = errors.New("unsupported oauth provider")
	ErrInvalidOAuthCode    = errors.New("invalid or expired oauth code")
	ErrEmailNotFound       = errors.New("verified primary email not found from oauth provider")
)

// OAuthUserProfile contains normalized user information from the SCM provider.
type OAuthUserProfile struct {
	Provider    OAuthProvider `json:"provider"`
	ProviderID  string        `json:"provider_id"`
	Email       string        `json:"email"`
	DisplayName string        `json:"display_name"`
	Username    string        `json:"username"`
	AvatarURL   string        `json:"avatar_url"`
	AccessToken string        `json:"access_token,omitempty"`
	IDToken     string        `json:"-"`
}

// ProviderConfig specifies OAuth 2.0 credentials and endpoints.
type ProviderConfig struct {
	ClientID     string
	ClientSecret string
	RedirectURI  string
	AuthURL      string
	TokenURL     string
	UserURL      string
	EmailURL     string
	Scope        string
}

// OAuthService coordinates social login with GitHub, GitLab, and Bitbucket.
type OAuthService struct {
	providers  map[OAuthProvider]ProviderConfig
	httpClient *http.Client
}

// NewOAuthService initializes the OAuth provider registry.
func NewOAuthService(githubCfg, gitlabCfg ProviderConfig, bitbucketCfgs ...ProviderConfig) *OAuthService {
	providers := make(map[OAuthProvider]ProviderConfig)

	// Defaults for GitHub
	if githubCfg.AuthURL == "" {
		githubCfg.AuthURL = "https://github.com/login/oauth/authorize"
	}
	if githubCfg.TokenURL == "" {
		githubCfg.TokenURL = "https://github.com/login/oauth/access_token"
	}
	if githubCfg.UserURL == "" {
		githubCfg.UserURL = "https://api.github.com/user"
	}
	if githubCfg.EmailURL == "" {
		githubCfg.EmailURL = "https://api.github.com/user/emails"
	}
	if githubCfg.Scope == "" {
		githubCfg.Scope = "read:user,user:email"
	}
	providers[ProviderGitHub] = githubCfg

	// Defaults for GitLab
	if gitlabCfg.AuthURL == "" {
		gitlabCfg.AuthURL = "https://gitlab.com/oauth/authorize"
	}
	if gitlabCfg.TokenURL == "" {
		gitlabCfg.TokenURL = "https://gitlab.com/oauth/token"
	}
	if gitlabCfg.UserURL == "" {
		gitlabCfg.UserURL = "https://gitlab.com/api/v4/user"
	}
	if gitlabCfg.Scope == "" {
		gitlabCfg.Scope = "read_user"
	}
	providers[ProviderGitLab] = gitlabCfg

	// Defaults for Bitbucket
	var bitbucketCfg ProviderConfig
	if len(bitbucketCfgs) > 0 {
		bitbucketCfg = bitbucketCfgs[0]
	}
	if bitbucketCfg.AuthURL == "" {
		bitbucketCfg.AuthURL = "https://bitbucket.org/site/oauth2/authorize"
	}
	if bitbucketCfg.TokenURL == "" {
		bitbucketCfg.TokenURL = "https://bitbucket.org/site/oauth2/access_token"
	}
	if bitbucketCfg.UserURL == "" {
		bitbucketCfg.UserURL = "https://api.bitbucket.org/2.0/user"
	}
	if bitbucketCfg.EmailURL == "" {
		bitbucketCfg.EmailURL = "https://api.bitbucket.org/2.0/user/emails"
	}
	if bitbucketCfg.Scope == "" {
		bitbucketCfg.Scope = "account email"
	}
	providers[ProviderBitbucket] = bitbucketCfg

	return &OAuthService{
		providers: providers,
		httpClient: &http.Client{
			Timeout: 10 * time.Second,
		},
	}
}

// WithGoogle registers Google OAuth 2.0 / OpenID Connect configuration on the service.
func (s *OAuthService) WithGoogle(googleCfg ProviderConfig) *OAuthService {
	if s == nil {
		return s
	}
	if googleCfg.AuthURL == "" {
		googleCfg.AuthURL = "https://accounts.google.com/o/oauth2/v2/auth"
	}
	if googleCfg.TokenURL == "" {
		googleCfg.TokenURL = "https://oauth2.googleapis.com/token"
	}
	if googleCfg.UserURL == "" {
		googleCfg.UserURL = "https://openidconnect.googleapis.com/v1/userinfo"
	}
	if googleCfg.Scope == "" {
		googleCfg.Scope = "openid email profile"
	}
	s.providers[ProviderGoogle] = googleCfg
	return s
}

// SetHTTPClient enables injecting mock HTTP client for unit tests.
func (s *OAuthService) SetHTTPClient(client *http.Client) {
	s.httpClient = client
}

// IsProviderConfigured reports whether a provider has both an OAuth client ID
// and client secret configured and can complete an authorization-code exchange.
func (s *OAuthService) IsProviderConfigured(provider OAuthProvider) bool {
	if s == nil {
		return false
	}
	cfg, ok := s.providers[provider]
	if !ok {
		return false
	}
	return strings.TrimSpace(cfg.ClientID) != "" && strings.TrimSpace(cfg.ClientSecret) != ""
}

// ConfiguredProviders returns the availability status for each supported OAuth login provider.
func (s *OAuthService) ConfiguredProviders() map[string]bool {
	return map[string]bool{
		string(ProviderGoogle):    s.IsProviderConfigured(ProviderGoogle),
		string(ProviderGitHub):    s.IsProviderConfigured(ProviderGitHub),
		string(ProviderGitLab):    s.IsProviderConfigured(ProviderGitLab),
		string(ProviderBitbucket): s.IsProviderConfigured(ProviderBitbucket),
	}
}

// GetAuthorizationURL returns the redirect URL to send the user's browser to.
// GetAuthorizationURL builds the authorize URL without PKCE.
func (s *OAuthService) GetAuthorizationURL(provider OAuthProvider, state string) (string, error) {
	return s.GetAuthorizationURLWithPKCE(provider, state, "", "")
}

// GetAuthorizationURLWithPKCE builds the authorize URL including the S256 PKCE
// code challenge and the ID-token nonce.
func (s *OAuthService) GetAuthorizationURLWithPKCE(provider OAuthProvider, state, codeChallenge, nonce string) (string, error) {
	return s.GetAuthorizationURLWithPKCEAndScope(provider, state, codeChallenge, nonce, "")
}

// GetAuthorizationURLWithPKCEAndScope builds the authorize URL with an optional
// scope override (e.g. requesting repository write scopes when linking an SCM workspace).
func (s *OAuthService) GetAuthorizationURLWithPKCEAndScope(provider OAuthProvider, state, codeChallenge, nonce, scopeOverride string) (string, error) {
	cfg, ok := s.providers[provider]
	if !ok || cfg.ClientID == "" {
		return "", ErrUnsupportedProvider
	}

	u, err := url.Parse(cfg.AuthURL)
	if err != nil {
		return "", err
	}

	scope := strings.TrimSpace(scopeOverride)
	if scope == "" {
		scope = cfg.Scope
	}

	q := u.Query()
	q.Set("client_id", cfg.ClientID)
	if cfg.RedirectURI != "" {
		q.Set("redirect_uri", cfg.RedirectURI)
	}
	q.Set("scope", scope)
	// PKCE (RFC 7636) and ID-token nonce.
	// AUDIT_REMEDIATION.md: the user OAuth flow previously sent neither,
	// so an intercepted authorization code could be replayed.
	if codeChallenge != "" {
		q.Set("code_challenge", codeChallenge)
		q.Set("code_challenge_method", "S256")
	}
	if nonce != "" {
		q.Set("nonce", nonce)
	}
	q.Set("state", state)
	q.Set("response_type", "code")
	u.RawQuery = q.Encode()

	return u.String(), nil
}

func (s *OAuthService) postTokenRequest(ctx context.Context, tokenURL string, values url.Values) (string, error) {
	accessToken, _, err := s.postTokenRequestFull(ctx, tokenURL, values)
	return accessToken, err
}

func (s *OAuthService) postTokenRequestFull(ctx context.Context, tokenURL string, values url.Values) (string, string, error) {
	req, err := http.NewRequestWithContext(ctx, "POST", tokenURL, strings.NewReader(values.Encode()))
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return "", "", fmt.Errorf("token exchange failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", "", ErrInvalidOAuthCode
	}

	var tokenResp struct {
		AccessToken string `json:"access_token"`
		TokenType   string `json:"token_type"`
		IDToken     string `json:"id_token"`
		Error       string `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&tokenResp); err != nil || tokenResp.AccessToken == "" {
		return "", "", ErrInvalidOAuthCode
	}
	return tokenResp.AccessToken, tokenResp.IDToken, nil
}

// VerifyOIDCIDTokenNonce extracts the OIDC `nonce` claim from an ID token JWT payload and verifies
// it matches expectedNonce in constant time, failing closed on empty/missing/mismatched values.
func VerifyOIDCIDTokenNonce(idToken, expectedNonce string) error {
	trimmedToken := strings.TrimSpace(idToken)
	trimmedExpected := strings.TrimSpace(expectedNonce)
	if trimmedToken == "" {
		return errors.New("oidc id_token is missing")
	}
	if trimmedExpected == "" {
		return errors.New("expected oidc nonce is missing")
	}
	parts := strings.Split(trimmedToken, ".")
	if len(parts) != 3 {
		return errors.New("malformed oidc id_token format")
	}
	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return fmt.Errorf("failed decoding oidc id_token payload: %w", err)
	}
	var claims map[string]any
	if err := json.Unmarshal(payloadBytes, &claims); err != nil {
		return fmt.Errorf("failed parsing oidc id_token claims: %w", err)
	}
	claimNonce, ok := claims["nonce"].(string)
	claimNonce = strings.TrimSpace(claimNonce)
	if !ok || claimNonce == "" {
		return errors.New("oidc id_token missing nonce claim")
	}
	if len(claimNonce) != len(trimmedExpected) || subtle.ConstantTimeCompare([]byte(claimNonce), []byte(trimmedExpected)) != 1 {
		return errors.New("oidc id_token nonce mismatch")
	}
	return nil
}

// ExchangeGitHubAppCode exchanges a user authorization code issued during GitHub App
// installation using the GitHub App's client credentials.
func (s *OAuthService) ExchangeGitHubAppCode(ctx context.Context, clientID, clientSecret, code string) (string, error) {
	tokenURL := "https://github.com/login/oauth/access_token"
	if cfg, ok := s.providers[ProviderGitHub]; ok && cfg.TokenURL != "" {
		tokenURL = cfg.TokenURL
	}
	return s.postTokenRequest(ctx, tokenURL, url.Values{
		"client_id":     {clientID},
		"client_secret": {clientSecret},
		"code":          {code},
	})
}

// ExchangeAccessToken exchanges an authorization code directly for the provider's OAuth access token.
func (s *OAuthService) ExchangeAccessToken(ctx context.Context, provider OAuthProvider, code string) (string, error) {
	cfg, ok := s.providers[provider]
	if !ok {
		return "", ErrUnsupportedProvider
	}

	tokenValues := url.Values{
		"client_id":     {cfg.ClientID},
		"client_secret": {cfg.ClientSecret},
		"code":          {code},
	}
	if cfg.RedirectURI != "" {
		tokenValues.Set("redirect_uri", cfg.RedirectURI)
	}
	if provider == ProviderGitLab || provider == ProviderGoogle || provider == ProviderBitbucket {
		tokenValues.Set("grant_type", "authorization_code")
	}

	return s.postTokenRequest(ctx, cfg.TokenURL, tokenValues)
}

// ExchangeCode exchanges an authorization code for user profile details.
// ExchangeCode redeems an authorization code without PKCE.
func (s *OAuthService) ExchangeCode(ctx context.Context, provider OAuthProvider, code string) (*OAuthUserProfile, error) {
	return s.ExchangeCodeWithPKCE(ctx, provider, code, "")
}

// ExchangeCodeWithPKCE redeems an authorization code, presenting the PKCE code
// verifier that matches the challenge sent on the authorize leg.
func (s *OAuthService) ExchangeCodeWithPKCE(ctx context.Context, provider OAuthProvider, code, codeVerifier string) (*OAuthUserProfile, error) {
	cfg, ok := s.providers[provider]
	if !ok {
		return nil, ErrUnsupportedProvider
	}

	// 1. Request access token
	tokenValues := url.Values{
		"client_id":     {cfg.ClientID},
		"client_secret": {cfg.ClientSecret},
		"code":          {code},
	}
	if cfg.RedirectURI != "" {
		tokenValues.Set("redirect_uri", cfg.RedirectURI)
	}
	if provider == ProviderGitLab || provider == ProviderGoogle || provider == ProviderBitbucket {
		tokenValues.Set("grant_type", "authorization_code")
	}

	// The verifier is only ever sent to the token endpoint, never to the
	// browser, so a stolen authorization code cannot be redeemed.
	if codeVerifier != "" {
		tokenValues.Set("code_verifier", codeVerifier)
	}

	accessToken, idToken, err := s.postTokenRequestFull(ctx, cfg.TokenURL, tokenValues)
	if err != nil {
		return nil, err
	}

	// 2. Fetch user profile
	userReq, err := http.NewRequestWithContext(ctx, "GET", cfg.UserURL, nil)
	if err != nil {
		return nil, err
	}
	userReq.Header.Set("Authorization", "Bearer "+accessToken)
	userReq.Header.Set("Accept", "application/json")

	userResp, err := s.httpClient.Do(userReq)
	if err != nil {
		return nil, fmt.Errorf("fetching user info failed: %w", err)
	}
	defer userResp.Body.Close()

	if userResp.StatusCode != http.StatusOK {
		return nil, errors.New("failed fetching user info from provider")
	}

	var rawUser map[string]any
	if err := json.NewDecoder(userResp.Body).Decode(&rawUser); err != nil {
		return nil, err
	}

	profile := &OAuthUserProfile{
		Provider:    provider,
		AccessToken: accessToken,
		IDToken:     idToken,
	}

	if provider == ProviderGitHub {
		if id, ok := rawUser["id"].(float64); ok {
			profile.ProviderID = fmt.Sprintf("%.0f", id)
		}
		if login, ok := rawUser["login"].(string); ok {
			profile.Username = login
		}
		if name, ok := rawUser["name"].(string); ok {
			profile.DisplayName = name
		}
		if avatar, ok := rawUser["avatar_url"].(string); ok {
			profile.AvatarURL = avatar
		}
		if cfg.EmailURL != "" {
			// Always fetch verified primary email from GitHub /user/emails
			profile.Email = s.fetchGitHubPrimaryEmail(ctx, accessToken, cfg.EmailURL)
		}
	} else if provider == ProviderGoogle {
		if sub, ok := rawUser["sub"].(string); ok {
			profile.ProviderID = sub
		}
		if name, ok := rawUser["name"].(string); ok {
			profile.DisplayName = name
		}
		if pic, ok := rawUser["picture"].(string); ok {
			profile.AvatarURL = pic
		}
		email, _ := rawUser["email"].(string)
		verified, _ := rawUser["email_verified"].(bool)
		if verified && strings.TrimSpace(email) != "" {
			profile.Email = strings.ToLower(strings.TrimSpace(email))
		}
		if profile.Email != "" {
			profile.Username = strings.Split(profile.Email, "@")[0]
		}
	} else if provider == ProviderGitLab {
		if id, ok := rawUser["id"].(float64); ok {
			profile.ProviderID = fmt.Sprintf("%.0f", id)
		}
		if username, ok := rawUser["username"].(string); ok {
			profile.Username = username
		}
		if name, ok := rawUser["name"].(string); ok {
			profile.DisplayName = name
		}
		if avatar, ok := rawUser["avatar_url"].(string); ok {
			profile.AvatarURL = avatar
		}
		// Require confirmed email on GitLab (state alone is not sufficient)
		confirmedAt, _ := rawUser["confirmed_at"].(string)
		if email, ok := rawUser["email"].(string); ok && email != "" {
			if confirmedAt != "" {
				profile.Email = email
			}
		}
	} else if provider == ProviderBitbucket {
		if uuidVal, ok := rawUser["uuid"].(string); ok {
			profile.ProviderID = uuidVal
		}
		if username, ok := rawUser["username"].(string); ok {
			profile.Username = username
		}
		if name, ok := rawUser["display_name"].(string); ok {
			profile.DisplayName = name
		}
		if links, ok := rawUser["links"].(map[string]any); ok {
			if avatar, ok := links["avatar"].(map[string]any); ok {
				if href, ok := avatar["href"].(string); ok {
					profile.AvatarURL = href
				}
			}
		}
		if cfg.EmailURL != "" {
			profile.Email = s.fetchBitbucketPrimaryEmail(ctx, accessToken, cfg.EmailURL)
		}
	}

	if profile.Email == "" {
		return nil, ErrEmailNotFound
	}
	if profile.DisplayName == "" {
		profile.DisplayName = profile.Username
	}

	return profile, nil
}

func (s *OAuthService) fetchBitbucketPrimaryEmail(ctx context.Context, token, emailURL string) string {
	req, err := http.NewRequestWithContext(ctx, "GET", emailURL, nil)
	if err != nil {
		return ""
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")

	resp, err := s.httpClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		return ""
	}
	defer resp.Body.Close()

	var res struct {
		Values []struct {
			Email       string `json:"email"`
			IsPrimary   bool   `json:"is_primary"`
			IsConfirmed bool   `json:"is_confirmed"`
		} `json:"values"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&res); err != nil {
		return ""
	}

	for _, e := range res.Values {
		if e.IsPrimary && e.IsConfirmed {
			return e.Email
		}
	}
	// Fallback to any confirmed email if primary flag is missing
	for _, e := range res.Values {
		if e.IsConfirmed && strings.TrimSpace(e.Email) != "" {
			return strings.TrimSpace(e.Email)
		}
	}
	return ""
}

func (s *OAuthService) fetchGitHubPrimaryEmail(ctx context.Context, token, emailURL string) string {
	req, err := http.NewRequestWithContext(ctx, "GET", emailURL, nil)
	if err != nil {
		return ""
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")

	resp, err := s.httpClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		return ""
	}
	defer resp.Body.Close()

	var emails []struct {
		Email    string `json:"email"`
		Primary  bool   `json:"primary"`
		Verified bool   `json:"verified"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&emails); err != nil {
		return ""
	}

	for _, e := range emails {
		if e.Primary && e.Verified {
			return e.Email
		}
	}
	return ""
}
