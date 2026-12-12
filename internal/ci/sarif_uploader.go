package ci

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/scandrix/backend/internal/netguard"
)

// SARIFUploadInput parameters to upload a gzip-compressed base64 SARIF report to GitHub Code Scanning.
type SARIFUploadInput struct {
	Owner      string
	Repo       string
	CommitSHA  string
	Ref        string
	Token      string
	ToolName   string
	Report     SARIFReport
	BaseAPIURL string // defaults to https://api.github.com
}

// SARIFUploader submits SARIF v2.1.0 security scans to GitHub Code Scanning.
type SARIFUploader struct {
	client *http.Client
}

// NewSARIFUploader builds an SSRF-safe GitHub Code Scanning uploader.
func NewSARIFUploader(overrideClient ...*http.Client) *SARIFUploader {
	var c *http.Client
	if len(overrideClient) > 0 && overrideClient[0] != nil {
		c = overrideClient[0]
	} else {
		c = netguard.NewClient(30, netguard.Options{
			AllowedHosts:         []string{"api.github.com"},
			AllowHostSuffix:      "github.com",
			BlockPrivateNetworks: true,
			DisableRedirects:     true,
		})
	}
	return &SARIFUploader{client: c}
}

// UploadSARIF gzip-compresses and base64-encodes the SARIF report per GitHub Code Scanning spec.
func (u *SARIFUploader) UploadSARIF(ctx context.Context, in SARIFUploadInput) (string, error) {
	if strings.TrimSpace(in.Owner) == "" || strings.TrimSpace(in.Repo) == "" {
		return "", errors.New("owner and repo are required for SARIF upload")
	}
	if strings.TrimSpace(in.CommitSHA) == "" || strings.TrimSpace(in.Ref) == "" {
		return "", errors.New("commitSHA and ref are required for SARIF upload")
	}
	if strings.TrimSpace(in.Token) == "" {
		return "", errors.New("SCM token unavailable for SARIF upload")
	}

	rawJSON, err := json.Marshal(in.Report)
	if err != nil {
		return "", fmt.Errorf("marshal SARIF report: %w", err)
	}
	var gzBuf bytes.Buffer
	gz := gzip.NewWriter(&gzBuf)
	if _, err := gz.Write(rawJSON); err != nil {
		return "", err
	}
	if err := gz.Close(); err != nil {
		return "", err
	}

	baseURL := strings.TrimRight(strings.TrimSpace(in.BaseAPIURL), "/")
	if baseURL == "" {
		baseURL = "https://api.github.com"
	}

	payload, _ := json.Marshal(map[string]any{
		"commit_sha": in.CommitSHA,
		"ref":        in.Ref,
		"sarif":      base64.StdEncoding.EncodeToString(gzBuf.Bytes()),
		"tool_name":  firstStr(in.ToolName, "ScanDrix"),
	})

	url := fmt.Sprintf("%s/repos/%s/%s/code-scanning/sarifs", baseURL, in.Owner, in.Repo)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+in.Token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")

	resp, err := u.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("github SARIF upload returned HTTP %d", resp.StatusCode)
	}
	var res struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(body, &res)
	return res.ID, nil
}

func firstStr(a, b string) string {
	if t := strings.TrimSpace(a); t != "" {
		return t
	}
	return b
}
