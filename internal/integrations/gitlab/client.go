package gitlab

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"

	"github.com/scandrix/backend/internal/netguard"
)

// Client interacts with GitLab REST API v4.
type Client struct {
	baseURL       string
	token         string
	httpClient    *http.Client
	allowLoopback bool
}

// NewClient initializes a GitLab API client.
func NewClient(baseURL, token string) *Client {
	if baseURL == "" {
		baseURL = "https://gitlab.com/api/v4"
	}
	return &Client{
		baseURL: baseURL,
		token:   token,
		httpClient: netguard.NewClient(30, netguard.Options{
			BlockPrivateNetworks: true,
		}),
	}
}

func (c *Client) validateURL(targetURL string) error {
	if _, err := netguard.Validate(targetURL, netguard.Options{
		AllowHTTPLoopback:    c.allowLoopback,
		BlockPrivateNetworks: !c.allowLoopback,
	}); err != nil {
		return fmt.Errorf("gitlab baseURL blocked by SSRF policy: %w", err)
	}
	return nil
}

// FetchMergeRequestDiff retrieves raw diff for a GitLab Merge Request.
func (c *Client) FetchMergeRequestDiff(ctx context.Context, projectPath string, mrIID int) (string, error) {
	encodedProject := url.PathEscape(projectPath)
	targetURL := fmt.Sprintf("%s/projects/%s/merge_requests/%d/raw_diff", c.baseURL, encodedProject, mrIID)
	if err := c.validateURL(targetURL); err != nil {
		return "", err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return "", err
	}

	if c.token != "" {
		req.Header.Set("PRIVATE-TOKEN", c.token)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("gitlab diff request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("gitlab diff error (HTTP %d): %s", resp.StatusCode, netguard.ReadErrorSnippet(resp.Body, 4096))
	}

	data, err := netguard.ReadBodyBounded(resp.Body, netguard.DefaultMaxDiffBytes)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// PostDiscussion creates a line discussion on a GitLab Merge Request.
func (c *Client) PostDiscussion(ctx context.Context, projectPath string, mrIID int, noteBody string) error {
	encodedProject := url.PathEscape(projectPath)
	targetURL := fmt.Sprintf("%s/projects/%s/merge_requests/%d/discussions", c.baseURL, encodedProject, mrIID)
	if err := c.validateURL(targetURL); err != nil {
		return err
	}

	payload := map[string]string{"body": noteBody}
	jsonBytes, err := json.Marshal(payload)
	if err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(jsonBytes))
	if err != nil {
		return err
	}

	req.Header.Set("Content-Type", "application/json")
	if c.token != "" {
		req.Header.Set("PRIVATE-TOKEN", c.token)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("gitlab post discussion failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("gitlab post discussion rejected (HTTP %d): %s", resp.StatusCode, netguard.ReadErrorSnippet(resp.Body, 4096))
	}

	return nil
}
