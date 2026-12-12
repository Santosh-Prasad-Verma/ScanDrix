package workflows

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	defaultCloudflareBaseURL = "https://api.cloudflare.com/client/v4/accounts"
	defaultWorkflowTimeout   = 6 * time.Second
	maxWorkflowResponseBytes = 1 << 20 // 1 MiB
	maxCallbackClockSkewSec  = 300
)

// WorkflowAction enumerates durable tasks handled by the ScanDrix Cloudflare Workflow worker.
type WorkflowAction string

const (
	ActionRepoReindex     WorkflowAction = "repo_reindex"
	ActionTrialNurturing  WorkflowAction = "trial_nurturing"
	ActionWatchdogSweep   WorkflowAction = "watchdog_sweep"
)

// Config configures the Cloudflare Workflows REST v4 client.
type Config struct {
	AccountID      string
	WorkflowName   string
	APIToken       string
	BaseURL        string
	CallbackSecret string
	Timeout        time.Duration
}

// TriggerParams holds the durable instance trigger payload submitted to Cloudflare Workflows.
type TriggerParams struct {
	InstanceID  string         `json:"instance_id,omitempty"`
	Action      WorkflowAction `json:"action"`
	WorkspaceID string         `json:"workspace_id,omitempty"`
	RepoID      string         `json:"repo_id,omitempty"`
	RepoName    string         `json:"repo_name,omitempty"`
	HeadSHA     string         `json:"head_sha,omitempty"`
	Email       string         `json:"email,omitempty"`
	ChunkSize   int            `json:"chunk_size,omitempty"`
	Metadata    map[string]any `json:"metadata,omitempty"`
}

// TriggerResult summarizes the created Cloudflare Workflow instance response.
type TriggerResult struct {
	ID     string `json:"id"`
	Status string `json:"status"`
}

// CloudflareClient triggers durable Cloudflare Workflow instances via REST v4
// and verifies HMAC-SHA256 callback webhooks from ScanDrix's edge Worker.
type CloudflareClient struct {
	endpoint       string
	apiToken       string
	callbackSecret string
	httpClient     *http.Client
}

// NewCloudflareClient returns nil when Workflow credentials/name are unconfigured so callers fail open cleanly.
func NewCloudflareClient(cfg Config) (*CloudflareClient, error) {
	accountID := strings.TrimSpace(cfg.AccountID)
	workflowName := strings.TrimSpace(cfg.WorkflowName)
	token := strings.TrimSpace(cfg.APIToken)
	if accountID == "" || workflowName == "" || token == "" {
		return nil, nil
	}

	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" {
		base = defaultCloudflareBaseURL
	}
	endpoint := fmt.Sprintf(
		"%s/%s/workflows/%s/instances",
		base,
		url.PathEscape(accountID),
		url.PathEscape(workflowName),
	)
	parsed, err := url.Parse(endpoint)
	if err != nil {
		return nil, fmt.Errorf("invalid cloudflare workflow endpoint: %w", err)
	}
	host := strings.ToLower(parsed.Hostname())
	if parsed.Scheme != "https" && host != "127.0.0.1" && host != "localhost" && host != "::1" {
		return nil, fmt.Errorf("cloudflare workflows endpoint must use https scheme")
	}

	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultWorkflowTimeout
	}

	return &CloudflareClient{
		endpoint:       endpoint,
		apiToken:       token,
		callbackSecret: strings.TrimSpace(cfg.CallbackSecret),
		httpClient: &http.Client{
			Timeout: timeout,
		},
	}, nil
}

// Configured returns true when this client has a valid target workflow endpoint and token.
func (c *CloudflareClient) Configured() bool {
	return c != nil && c.endpoint != "" && c.apiToken != ""
}

// SelectAPIToken returns the first non-empty Cloudflare API token from candidate values.
func SelectAPIToken(candidates ...string) string {
	for _, c := range candidates {
		if trimmed := strings.TrimSpace(c); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

// Trigger starts a durable Cloudflare Workflow instance.
func (c *CloudflareClient) Trigger(ctx context.Context, p TriggerParams) (*TriggerResult, error) {
	if !c.Configured() {
		return nil, nil
	}
	if p.Action == "" {
		return nil, fmt.Errorf("workflow action is required")
	}

	reqBody := map[string]any{
		"params": map[string]any{
			"action":       p.Action,
			"workspace_id": p.WorkspaceID,
			"repo_id":      p.RepoID,
			"repo_name":    p.RepoName,
			"head_sha":     p.HeadSHA,
			"email":        p.Email,
			"chunk_size":   p.ChunkSize,
			"metadata":     p.Metadata,
		},
	}
	if id := strings.TrimSpace(p.InstanceID); id != "" {
		reqBody["id"] = id
	}

	raw, err := json.Marshal(reqBody)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.apiToken)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("cloudflare workflow trigger failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, maxWorkflowResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("cloudflare workflow response read failed: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("cloudflare workflow trigger HTTP %d", resp.StatusCode)
	}

	var apiResp struct {
		Success bool `json:"success"`
		Result  struct {
			ID     string `json:"id"`
			Status string `json:"status"`
		} `json:"result"`
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	if err := json.Unmarshal(respBytes, &apiResp); err != nil {
		return nil, fmt.Errorf("cloudflare workflow invalid json response: %w", err)
	}

	id := apiResp.Result.ID
	if id == "" {
		id = apiResp.ID
	}
	status := apiResp.Result.Status
	if status == "" {
		status = apiResp.Status
	}
	if status == "" {
		status = "queued"
	}
	return &TriggerResult{ID: id, Status: status}, nil
}

// SignCallback produces the timestamp + v1=<hex> HMAC-SHA256 header used by workers/cloudflare-ops.
func SignCallback(secret string, timestamp int64, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(strconv.FormatInt(timestamp, 10)))
	mac.Write([]byte("."))
	mac.Write(body)
	return "v1=" + hex.EncodeToString(mac.Sum(nil))
}

// VerifyCallback validates an incoming Cloudflare Workflow callback signature and clock window.
func VerifyCallback(secret, timestampHeader, sigHeader string, body []byte, now time.Time) error {
	secret = strings.TrimSpace(secret)
	if secret == "" {
		return fmt.Errorf("cloudflare workflow callback secret not configured")
	}
	ts, err := strconv.ParseInt(strings.TrimSpace(timestampHeader), 10, 64)
	if err != nil || ts <= 0 {
		return fmt.Errorf("invalid workflow callback timestamp")
	}
	skew := now.UTC().Unix() - ts
	if skew < -maxCallbackClockSkewSec || skew > maxCallbackClockSkewSec {
		return fmt.Errorf("workflow callback timestamp expired")
	}
	sig := strings.TrimSpace(sigHeader)
	if !strings.HasPrefix(sig, "v1=") {
		return fmt.Errorf("invalid workflow callback signature scheme")
	}
	expected := SignCallback(secret, ts, body)
	if subtle.ConstantTimeCompare([]byte(sig), []byte(expected)) != 1 {
		return fmt.Errorf("workflow callback signature mismatch")
	}
	return nil
}
