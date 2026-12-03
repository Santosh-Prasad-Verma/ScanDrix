package controllers

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/auth/oauth"
	"github.com/scandrix/backend/internal/cache"
	platformgithub "github.com/scandrix/backend/internal/platform/github"
	"github.com/scandrix/backend/pkg/models"
)

// GitHubRepository defines the data access contract for GitHub app integrations (Clean Architecture).
type GitHubRepository interface {
	GetIntegrationConnection(ctx context.Context, wsID uuid.UUID, provider models.SCMProvider) (*models.IntegrationConnection, error)
	ListTrackedRepositories(ctx context.Context, wsID uuid.UUID) ([]models.TrackedRepository, error)
	UpsertGitHubAppInstallation(ctx context.Context, wsID uuid.UUID, accountName string, installationID int64, repoCount int) error
}

// GitHubController handles GitHub app integration callbacks and organization discovery.
type GitHubController struct {
	repo            GitHubRepository
	cache           *cache.Client
	httpClient      *http.Client
	oauthService    *oauth.OAuthService
	tokenRotator    *platformgithub.AppTokenRotator
	appClientID     string
	appClientSecret string
	githubAPIBase   string
}

// SetCacheClient attaches a Redis cache client to invalidate integration caches after linking.
func (c *GitHubController) SetCacheClient(client *cache.Client) {
	if c != nil {
		c.cache = client
	}
}

// NewGitHubController initializes the GitHub integration controller.
func NewGitHubController(repo GitHubRepository) *GitHubController {
	if isNilInterface(repo) {
		repo = nil
	}
	return &GitHubController{
		repo:          repo,
		githubAPIBase: "https://api.github.com",
		httpClient: &http.Client{
			Timeout: 10 * time.Second,
		},
	}
}

// SetAppIntegrationDeps wires the GitHub App token rotator and user-authorization OAuth credentials.
func (c *GitHubController) SetAppIntegrationDeps(
	oauthSvc *oauth.OAuthService,
	rotator *platformgithub.AppTokenRotator,
	appClientID, appClientSecret string,
) {
	c.oauthService = oauthSvc
	c.tokenRotator = rotator
	c.appClientID = strings.TrimSpace(appClientID)
	c.appClientSecret = strings.TrimSpace(appClientSecret)
}

// Routes mounts the GitHub handshake endpoints.
func (c *GitHubController) Routes() chi.Router {
	r := chi.NewRouter()

	r.Get("/integration", c.handleGetIntegrationStatus)
	r.Get("/installation-authorization", c.handleGetInstallationAuthorization)
	r.Post("/installation", c.handleLinkInstallation)
	r.Get("/organization-name", c.handleGetOrganizationName)

	return r
}

func (c *GitHubController) handleGetInstallationAuthorization(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || wsID == uuid.Nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}
	clientID := strings.TrimSpace(c.appClientID)
	if clientID == "" {
		clientID = strings.TrimSpace(os.Getenv("GITHUB_APP_CLIENT_ID"))
	}
	if clientID == "" {
		clientID = strings.TrimSpace(os.Getenv("GITHUB_CLIENT_ID"))
	}
	if clientID == "" {
		http.Error(w, `{"error":"GitHub App OAuth client ID is not configured (set GITHUB_APP_CLIENT_ID)"}`, http.StatusServiceUnavailable)
		return
	}

	installationID := strings.TrimSpace(r.URL.Query().Get("installationId"))
	newConnection := strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("newConnection")), "true")
	appBase := strings.TrimRight(strings.TrimSpace(os.Getenv("APP_BASE_URL")), "/")
	if appBase == "" {
		appBase = strings.TrimRight(strings.TrimSpace(os.Getenv("NEXTAUTH_URL")), "/")
	}
	statePayload, _ := json.Marshal(map[string]any{
		"installationId": installationID,
		"newConnection":  newConnection,
		"workspaceId":    wsID.String(),
	})

	u := url.URL{
		Scheme: "https",
		Host:   "github.com",
		Path:   "/login/oauth/authorize",
	}
	q := u.Query()
	q.Set("client_id", clientID)
	q.Set("state", base64.RawURLEncoding.EncodeToString(statePayload))
	if appBase != "" {
		q.Set("redirect_uri", appBase+"/api/auth/callback/github/installation")
	}
	u.RawQuery = q.Encode()

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"statusCode": http.StatusOK,
		"data": map[string]any{
			"url": u.String(),
		},
	})
}

// handleLinkInstallation verifies and binds a GitHub App installation_id to the active workspace.
func (c *GitHubController) handleLinkInstallation(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || wsID == uuid.Nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}
	if c.repo == nil {
		http.Error(w, `{"error":"database service unavailable"}`, http.StatusServiceUnavailable)
		return
	}
	if c.tokenRotator == nil {
		http.Error(w, `{"error":"GitHub App integration is not configured on this server"}`, http.StatusServiceUnavailable)
		return
	}

	var req struct {
		InstallationID json.RawMessage `json:"installation_id"`
		Code           string          `json:"code"`
		SetupAction    string          `json:"setup_action"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"invalid request payload"}`, http.StatusBadRequest)
		return
	}

	installIDStr := strings.Trim(strings.TrimSpace(string(req.InstallationID)), `"`)
	installationID, parseErr := strconv.ParseInt(installIDStr, 10, 64)
	if parseErr != nil || installationID <= 0 {
		http.Error(w, `{"error":"a valid positive installation_id is required"}`, http.StatusBadRequest)
		return
	}

	// Ownership verification: if this workspace does not already own installationID,
	// prove the authorizing user owns/has access to installationID via GitHub OAuth code.
	existingConn, _ := c.repo.GetIntegrationConnection(r.Context(), wsID, models.ProviderGitHub)
	alreadyLinked := existingConn != nil && existingConn.IsConnected && existingConn.InstallationID == installationID

	code := strings.TrimSpace(req.Code)
	if !alreadyLinked {
		if code == "" {
			http.Error(w, `{"error":"GitHub authorization code is required to verify installation ownership"}`, http.StatusBadRequest)
			return
		}
		if c.oauthService == nil || c.appClientID == "" || c.appClientSecret == "" {
			http.Error(w, `{"error":"GitHub App OAuth credentials are not configured"}`, http.StatusServiceUnavailable)
			return
		}
		userToken, exErr := c.oauthService.ExchangeGitHubAppCode(r.Context(), c.appClientID, c.appClientSecret, code)
		if exErr != nil || userToken == "" {
			http.Error(w, `{"error":"failed verifying GitHub authorization code"}`, http.StatusUnauthorized)
			return
		}
		allowed, vErr := c.verifyUserInstallationAccess(r.Context(), userToken, installationID)
		if vErr != nil {
			http.Error(w, `{"error":"failed verifying installation ownership with GitHub"}`, http.StatusBadGateway)
			return
		}
		if !allowed {
			http.Error(w, `{"error":"you do not have permission to link this GitHub App installation"}`, http.StatusForbidden)
			return
		}
	}

	// Query installation metadata using GitHub App JWT and installation token
	appJWT, err := c.tokenRotator.GenerateAppJWT()
	if err != nil {
		http.Error(w, `{"error":"failed signing GitHub App JWT"}`, http.StatusInternalServerError)
		return
	}
	accountName, suspended, err := c.fetchAppInstallationMeta(r.Context(), appJWT, installationID)
	if err != nil {
		http.Error(w, `{"error":"could not verify GitHub App installation metadata"}`, http.StatusBadGateway)
		return
	}
	if suspended {
		http.Error(w, `{"error":"this GitHub App installation is suspended"}`, http.StatusForbidden)
		return
	}

	installToken, err := c.tokenRotator.GetInstallationToken(r.Context(), installationID)
	if err != nil {
		http.Error(w, `{"error":"failed minting GitHub installation access token"}`, http.StatusBadGateway)
		return
	}
	repoCount := c.fetchInstallationRepoCount(r.Context(), installToken)

	if err := c.repo.UpsertGitHubAppInstallation(r.Context(), wsID, accountName, installationID, repoCount); err != nil {
		http.Error(w, `{"error":"failed saving GitHub App installation"}`, http.StatusInternalServerError)
		return
	}
	syncedCount := c.syncInstallationRepositories(r.Context(), wsID, installToken)
	if repoCount <= 0 && syncedCount > 0 {
		repoCount = syncedCount
	}
	if c.cache != nil {
		prefix := "scandrix:v1:ws:" + wsID.String() + ":"
		_ = c.cache.Delete(r.Context(), prefix+"integrations_view", prefix+"checklist", prefix+"tracked_repos", prefix+"repo_count")
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status":         "CONNECTED",
		"provider":       "github",
		"authType":       "app",
		"installationId": strconv.FormatInt(installationID, 10),
		"accountName":    accountName,
		"repoCount":      repoCount,
	})
}

func (c *GitHubController) verifyUserInstallationAccess(ctx context.Context, userToken string, targetInstallID int64) (bool, error) {
	base := strings.TrimRight(c.githubAPIBase, "/")
	for page := 1; page <= 5; page++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/user/installations?per_page=100&page=%d", base, page), nil)
		if err != nil {
			return false, err
		}
		req.Header.Set("Authorization", "Bearer "+userToken)
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
		req.Header.Set("User-Agent", "ScanDrix-Platform")

		resp, err := c.httpClient.Do(req)
		if err != nil {
			return false, err
		}
		var payload struct {
			Installations []struct {
				ID int64 `json:"id"`
			} `json:"installations"`
		}
		decErr := json.NewDecoder(resp.Body).Decode(&payload)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || decErr != nil {
			return false, fmt.Errorf("github /user/installations returned %d", resp.StatusCode)
		}
		for _, inst := range payload.Installations {
			if inst.ID == targetInstallID {
				return true, nil
			}
		}
		if len(payload.Installations) < 100 {
			break
		}
	}
	return false, nil
}

func (c *GitHubController) fetchAppInstallationMeta(ctx context.Context, appJWT string, installationID int64) (accountName string, suspended bool, err error) {
	base := strings.TrimRight(c.githubAPIBase, "/")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/app/installations/%d", base, installationID), nil)
	if err != nil {
		return "", false, err
	}
	req.Header.Set("Authorization", "Bearer "+appJWT)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "ScanDrix-Platform")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return "", false, fmt.Errorf("github installation lookup HTTP %d: %s", resp.StatusCode, string(body))
	}

	var meta struct {
		Account struct {
			Login string `json:"login"`
		} `json:"account"`
		SuspendedAt *string `json:"suspended_at"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&meta); err != nil {
		return "", false, err
	}
	return meta.Account.Login, meta.SuspendedAt != nil, nil
}

func (c *GitHubController) fetchInstallationRepoCount(ctx context.Context, installToken string) int {
	base := strings.TrimRight(c.githubAPIBase, "/")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/installation/repositories?per_page=1", base), nil)
	if err != nil {
		return 0
	}
	req.Header.Set("Authorization", "Bearer "+installToken)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "ScanDrix-Platform")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0
	}
	var payload struct {
		TotalCount int `json:"total_count"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return 0
	}
	return payload.TotalCount
}

func (c *GitHubController) syncInstallationRepositories(ctx context.Context, wsID uuid.UUID, installToken string) int {
	type repoTracker interface {
		TrackRepository(ctx context.Context, wsID uuid.UUID, provider models.SCMProvider, externalID, namespacePath, defaultBranch string) (*models.TrackedRepository, error)
	}
	tracker, ok := c.repo.(repoTracker)
	if !ok || tracker == nil || strings.TrimSpace(installToken) == "" {
		return 0
	}
	base := strings.TrimRight(c.githubAPIBase, "/")
	synced := 0
	for page := 1; page <= 5; page++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/installation/repositories?per_page=100&page=%d", base, page), nil)
		if err != nil {
			break
		}
		req.Header.Set("Authorization", "Bearer "+installToken)
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
		req.Header.Set("User-Agent", "ScanDrix-Platform")

		resp, err := c.httpClient.Do(req)
		if err != nil {
			break
		}
		var payload struct {
			Repositories []struct {
				ID            int64  `json:"id"`
				FullName      string `json:"full_name"`
				DefaultBranch string `json:"default_branch"`
			} `json:"repositories"`
		}
		decErr := json.NewDecoder(resp.Body).Decode(&payload)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || decErr != nil {
			break
		}
		for _, r := range payload.Repositories {
			if strings.TrimSpace(r.FullName) == "" {
				continue
			}
			extID := strconv.FormatInt(r.ID, 10)
			if extID == "0" {
				extID = r.FullName
			}
			branch := strings.TrimSpace(r.DefaultBranch)
			if branch == "" {
				branch = "main"
			}
			if _, tErr := tracker.TrackRepository(ctx, wsID, models.ProviderGitHub, extID, r.FullName, branch); tErr == nil {
				synced++
			}
		}
		if len(payload.Repositories) < 100 {
			break
		}
	}
	return synced
}

// handleGetIntegrationStatus confirms a GitHub app installation handshake for the web client.
func (c *GitHubController) handleGetIntegrationStatus(w http.ResponseWriter, r *http.Request) {
	wsID, _ := auth.WorkspaceFromContext(r.Context())
	installID := strings.TrimSpace(r.URL.Query().Get("installId"))
	if installID == "" {
		installID = strings.TrimSpace(r.URL.Query().Get("installation_id"))
	}

	accountName := c.resolveActiveGitHubAccount(r.Context(), wsID)

	status := "SUCCESS"
	if installID != "" {
		isLinked := false
		if c.repo != nil && wsID != uuid.Nil {
			if conn, err := c.repo.GetIntegrationConnection(r.Context(), wsID, models.ProviderGitHub); err == nil && conn != nil && conn.IsConnected {
				if strconv.FormatInt(conn.InstallationID, 10) == installID {
					isLinked = true
				} else if repos, err := c.repo.ListTrackedRepositories(r.Context(), wsID); err == nil && len(repos) > 0 {
					isLinked = true
				}
			}
		}
		if !isLinked {
			status = "PENDING"
		}
	}

	respData := map[string]any{
		"status":           status,
		"organizationName": accountName,
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status":           status,
		"organizationName": accountName,
		"data":             respData,
	})
}

// handleGetOrganizationName returns the GitHub organization or username for the active installation.
func (c *GitHubController) handleGetOrganizationName(w http.ResponseWriter, r *http.Request) {
	wsID, _ := auth.WorkspaceFromContext(r.Context())

	accountName := c.resolveActiveGitHubAccount(r.Context(), wsID)

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"data":             accountName,
		"organizationName": accountName,
	})
}

// resolveActiveGitHubAccount returns the GitHub account name connected to the
// calling workspace, or "" when the workspace has no GitHub integration.
//
// AUDIT_REMEDIATION.md F-44. This used to fall back, in order, to the
// GITHUB_USER environment variable and then to a live authenticated call to
// api.github.com/user using the platform's GITHUB_TOKEN. Both were reachable
// from an unauthenticated request, so:
//
//   - any anonymous caller could learn which GitHub account the platform is
//     connected as, and
//   - any anonymous caller could make the platform issue an outbound API call
//     with its own token, and
//   - once authentication was required, the same fallbacks would still have
//     disclosed the *operator's* account to every tenant that has not linked
//     GitHub, which is a cross-tenant leak rather than a per-tenant one.
//
// A workspace either has its own integration record or it has nothing to show.
// The previous final fallback returned the literal string "Connected Account",
// which reads as a real account name in the UI while being a fabrication
// (AGENTS.md 2.2), so unknown is now reported as unknown.
func (c *GitHubController) resolveActiveGitHubAccount(ctx context.Context, wsID uuid.UUID) string {
	if c.repo == nil || wsID == uuid.Nil {
		return ""
	}
	conn, err := c.repo.GetIntegrationConnection(ctx, wsID, models.ProviderGitHub)
	if err != nil || conn == nil {
		return ""
	}
	return conn.AccountName
}
