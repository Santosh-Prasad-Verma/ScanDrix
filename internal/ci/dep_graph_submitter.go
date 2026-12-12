package ci

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/scandrix/backend/internal/netguard"
)

// DependencyNode represents a single PURL-identified dependency inside a manifest.
type DependencyNode struct {
	PackageURL   string   `json:"package_url"`
	Relationship string   `json:"relationship,omitempty"` // "direct" | "indirect"
	Scope        string   `json:"scope,omitempty"`        // "runtime" | "development"
	Dependencies []string `json:"dependencies,omitempty"`
}

// DependencySnapshotInput submits scanned lockfile dependencies to GitHub Dependency Graph API.
type DependencySnapshotInput struct {
	Owner        string
	Repo         string
	Version      int
	JobID        string
	SHA          string
	Ref          string
	Token        string
	ManifestPath string
	Resolved     map[string]DependencyNode
	BaseAPIURL   string
}

// DependencyGraphSubmitter uploads SBOM / Dependency Graph Snapshots to GitHub.
type DependencyGraphSubmitter struct {
	client *http.Client
}

func NewDependencyGraphSubmitter(overrideClient ...*http.Client) *DependencyGraphSubmitter {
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
	return &DependencyGraphSubmitter{client: c}
}

func (d *DependencyGraphSubmitter) SubmitSnapshot(ctx context.Context, in DependencySnapshotInput) (string, error) {
	if strings.TrimSpace(in.Owner) == "" || strings.TrimSpace(in.Repo) == "" {
		return "", errors.New("owner and repo are required for dependency graph snapshot")
	}
	if strings.TrimSpace(in.SHA) == "" || strings.TrimSpace(in.Ref) == "" {
		return "", errors.New("sha and ref are required for dependency graph snapshot")
	}
	if strings.TrimSpace(in.Token) == "" {
		return "", errors.New("SCM token unavailable for dependency graph snapshot")
	}
	manifest := firstStr(in.ManifestPath, "package.json")

	payload, _ := json.Marshal(map[string]any{
		"version": in.Version,
		"job": map[string]any{
			"id":        firstStr(in.JobID, "scandrix-sbom"),
			"correlator": "scandrix-dependency-scan",
		},
		"sha": in.SHA,
		"ref": in.Ref,
		"detector": map[string]string{
			"name":    "ScanDrix",
			"version": "1.0.0",
			"url":     "https://scandrix.dev",
		},
		"scanned": time.Now().UTC().Format(time.RFC3339),
		"manifests": map[string]any{
			manifest: map[string]any{
				"name": manifest,
				"file": map[string]string{"source_location": manifest},
				"resolved": in.Resolved,
			},
		},
	})

	baseURL := strings.TrimRight(strings.TrimSpace(in.BaseAPIURL), "/")
	if baseURL == "" {
		baseURL = "https://api.github.com"
	}
	url := fmt.Sprintf("%s/repos/%s/%s/dependency-graph/snapshots", baseURL, in.Owner, in.Repo)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+in.Token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")

	resp, err := d.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("github dependency snapshot returned HTTP %d", resp.StatusCode)
	}
	var out struct {
		ID      json.RawMessage `json:"id"`
		Result  string          `json:"result"`
		Message string          `json:"message"`
	}
	_ = json.Unmarshal(body, &out)
	return firstStr(out.Result, string(out.ID)), nil
}
