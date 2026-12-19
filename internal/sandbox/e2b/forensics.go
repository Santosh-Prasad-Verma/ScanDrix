package e2b

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// SandboxV2Record captures full E2B /v2/sandboxes running/paused state and metadata for incident forensics.
type SandboxV2Record struct {
	SandboxID   string            `json:"sandboxID"`
	TemplateID  string            `json:"templateID,omitempty"`
	ClientID    string            `json:"clientID,omitempty"`
	State       string            `json:"state"`
	Metadata    map[string]string `json:"metadata,omitempty"`
	StartedAt   string            `json:"startedAt,omitempty"`
	EndAt       string            `json:"endAt,omitempty"`
	CpuCount    int               `json:"cpuCount,omitempty"`
	MemoryMB    int               `json:"memoryMB,omitempty"`
	EnvdVersion string            `json:"envdVersion,omitempty"`
}

// ForensicLeaseRecord mirrors redacted DB sandbox_leases rows exported alongside live E2B records.
type ForensicLeaseRecord struct {
	PrKey             string     `json:"pr_key"`
	SandboxID         string     `json:"sandbox_id,omitempty"`
	ExternalSandboxID string     `json:"external_sandbox_id,omitempty"`
	ProviderName      string     `json:"provider_name,omitempty"`
	OrganizationID    string     `json:"organization_id,omitempty"`
	RepositoryID      string     `json:"repository_id,omitempty"`
	PRNumber          string     `json:"pr_number,omitempty"`
	Consumer          string     `json:"consumer,omitempty"`
	State             string     `json:"state"`
	LeaseCount        int        `json:"lease_count"`
	CreatedAt         time.Time  `json:"created_at"`
	ExpiresAt         time.Time  `json:"expires_at"`
	KillAt            *time.Time `json:"kill_at,omitempty"`
	CleanupStatus     string     `json:"cleanup_status,omitempty"`
	CleanupAttempts   int        `json:"cleanup_attempts"`
	CleanupError      string     `json:"cleanup_error,omitempty"`
}

// ForensicDeletionResult records the outcome of post-export DELETE /sandboxes/{id}.
type ForensicDeletionResult struct {
	SandboxID  string `json:"sandbox_id"`
	State      string `json:"state"`
	StatusCode int    `json:"status_code"`
	Deleted    bool   `json:"deleted"`
	Error      string `json:"error,omitempty"`
}

// ForensicConfig configures P0-09 /v2/sandboxes forensic export prior to optional bulk DELETE.
type ForensicConfig struct {
	APIKey        string
	Endpoint      string
	TargetEnv     string
	AllEnvs       bool
	SandboxIDs    map[string]struct{}
	OutDir        string
	Lookback      time.Duration
	ConfirmDelete bool
	HTTPClient    *http.Client
	LeaseFetcher  func(ctx context.Context, since time.Time) ([]ForensicLeaseRecord, error)
}

// ForensicExportReport summarizes exported artifacts and optional post-export deletions.
type ForensicExportReport struct {
	ExportedAt       time.Time                `json:"exported_at"`
	Endpoint         string                   `json:"endpoint"`
	TargetEnv        string                   `json:"target_env,omitempty"`
	AllEnvs          bool                     `json:"all_envs"`
	TotalV2Listed    int                      `json:"total_v2_listed"`
	MatchedSandboxes int                      `json:"matched_sandboxes"`
	RunningCount     int                      `json:"running_count"`
	PausedCount      int                      `json:"paused_count"`
	ExportedLeases   int                      `json:"exported_leases"`
	DeletedCount     int                      `json:"deleted_count"`
	DeleteErrors     int                      `json:"delete_errors"`
	ArtifactFiles    map[string]string        `json:"artifact_files"`
	MatchedRecords   []SandboxV2Record        `json:"matched_records,omitempty"`
	Deletions        []ForensicDeletionResult `json:"deletions,omitempty"`
}

// RunForensicExport captures running & paused E2B sandboxes via GET /v2/sandboxes?state=running,paused
// and optional DB sandbox_leases into OutDir BEFORE performing any optional bulk DELETE.
func RunForensicExport(ctx context.Context, cfg ForensicConfig) (*ForensicExportReport, error) {
	if strings.TrimSpace(cfg.APIKey) == "" {
		return nil, errors.New("E2B_API_KEY is required for forensic v2 sandbox export")
	}
	outDir := strings.TrimSpace(cfg.OutDir)
	if outDir == "" {
		return nil, errors.New("OutDir is required so forensic state is preserved before any cleanup")
	}
	endpoint := strings.TrimRight(strings.TrimSpace(cfg.Endpoint), "/")
	if endpoint == "" {
		endpoint = "https://api." + defaultE2BDomain
	}
	targetEnv := strings.ToLower(strings.TrimSpace(cfg.TargetEnv))
	if !cfg.AllEnvs && targetEnv == "" {
		return nil, errors.New("TargetEnv is required (or pass AllEnvs=true explicitly) to prevent cross-environment access")
	}
	lookback := cfg.Lookback
	if lookback <= 0 {
		lookback = 72 * time.Hour
	}

	baseClient := cfg.HTTPClient
	if baseClient == nil {
		baseClient = defaultE2BHTTPClient
	}
	guard := NewPolicyGuardTransport(baseClient.Transport, endpoint)
	guardedClient := &http.Client{
		Transport: guard,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return fmt.Errorf("%w: HTTP redirects are blocked on E2B forensic client", ErrPolicyViolation)
		},
		Timeout: baseClient.Timeout,
	}
	if guardedClient.Timeout <= 0 {
		guardedClient.Timeout = 20 * time.Second
	}

	allV2, err := listSandboxesV2Full(ctx, guardedClient, endpoint, cfg.APIKey)
	if err != nil {
		return nil, err
	}

	matched := make([]SandboxV2Record, 0, len(allV2))
	var runningCnt, pausedCnt int
	for _, item := range allV2 {
		id := strings.TrimSpace(item.SandboxID)
		if id == "" {
			continue
		}
		if len(cfg.SandboxIDs) > 0 {
			if _, ok := cfg.SandboxIDs[id]; !ok {
				continue
			}
		}
		if !cfg.AllEnvs {
			itemEnv := strings.ToLower(strings.TrimSpace(item.Metadata["env"]))
			if itemEnv != targetEnv {
				continue
			}
		}
		if strings.EqualFold(strings.TrimSpace(item.State), "paused") {
			pausedCnt++
		} else {
			runningCnt++
		}
		matched = append(matched, item)
	}

	if err := os.MkdirAll(outDir, 0o750); err != nil {
		return nil, fmt.Errorf("create forensic output directory: %w", err)
	}

	artifacts := make(map[string]string)
	sbxPath := filepath.Join(outDir, "sandboxes-v2.json")
	sbxHash, err := writeForensicJSONFile(sbxPath, matched)
	if err != nil {
		return nil, fmt.Errorf("write sandboxes-v2.json: %w", err)
	}
	artifacts["sandboxes-v2.json"] = sbxHash

	var leases []ForensicLeaseRecord
	if cfg.LeaseFetcher != nil {
		since := time.Now().UTC().Add(-lookback)
		fetchedLeases, lErr := cfg.LeaseFetcher(ctx, since)
		if lErr != nil {
			return nil, fmt.Errorf("fetch forensic sandbox_leases: %w", lErr)
		}
		leases = fetchedLeases
		leasePath := filepath.Join(outDir, "leases-72h.json")
		leaseHash, wErr := writeForensicJSONFile(leasePath, leases)
		if wErr != nil {
			return nil, fmt.Errorf("write leases-72h.json: %w", wErr)
		}
		artifacts["leases-72h.json"] = leaseHash
	}

	report := &ForensicExportReport{
		ExportedAt:       time.Now().UTC(),
		Endpoint:         endpoint,
		TargetEnv:        targetEnv,
		AllEnvs:          cfg.AllEnvs,
		TotalV2Listed:    len(allV2),
		MatchedSandboxes: len(matched),
		RunningCount:     runningCnt,
		PausedCount:      pausedCnt,
		ExportedLeases:   len(leases),
		ArtifactFiles:    artifacts,
		MatchedRecords:   matched,
	}

	// Execute bulk DELETE strictly AFTER all forensic state has been persisted to OutDir.
	if cfg.ConfirmDelete && len(matched) > 0 {
		deletions := make([]ForensicDeletionResult, 0, len(matched))
		for _, rec := range matched {
			code, dErr := deleteSandboxForensic(ctx, guardedClient, endpoint, cfg.APIKey, rec.SandboxID)
			dr := ForensicDeletionResult{
				SandboxID:  rec.SandboxID,
				State:      rec.State,
				StatusCode: code,
				Deleted:    dErr == nil,
			}
			if dErr != nil {
				dr.Error = dErr.Error()
				report.DeleteErrors++
			} else {
				report.DeletedCount++
			}
			deletions = append(deletions, dr)
		}
		report.Deletions = deletions
		delPath := filepath.Join(outDir, "deletions.json")
		if delHash, dErr := writeForensicJSONFile(delPath, deletions); dErr == nil {
			artifacts["deletions.json"] = delHash
		}
	}

	summaryPath := filepath.Join(outDir, "summary.json")
	if sumHash, sErr := writeForensicJSONFile(summaryPath, report); sErr == nil {
		artifacts["summary.json"] = sumHash
	}

	manifestPath := filepath.Join(outDir, "manifest.sha256")
	var mf strings.Builder
	for name, sum := range artifacts {
		fmt.Fprintf(&mf, "%s  %s\n", sum, name)
	}
	if err := os.WriteFile(manifestPath, []byte(mf.String()), 0o640); err != nil {
		return nil, fmt.Errorf("write manifest.sha256: %w", err)
	}
	return report, nil
}

func listSandboxesV2Full(ctx context.Context, client *http.Client, endpoint, apiKey string) ([]SandboxV2Record, error) {
	var all []SandboxV2Record
	nextToken := ""
	seen := make(map[string]struct{})

	for page := 0; page < 100; page++ {
		reqURL := fmt.Sprintf("%s/v2/sandboxes?state=running,paused&limit=100", strings.TrimRight(endpoint, "/"))
		if nextToken != "" {
			reqURL += "&nextToken=" + url.QueryEscape(nextToken)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
		if err != nil {
			return nil, fmt.Errorf("create v2 list request: %w", err)
		}
		req.Header.Set("X-API-Key", apiKey)

		resp, err := client.Do(req)
		if err != nil {
			return nil, fmt.Errorf("GET /v2/sandboxes failed: %w", err)
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		_ = resp.Body.Close()
		if readErr != nil {
			return nil, fmt.Errorf("read GET /v2/sandboxes response: %w", readErr)
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, fmt.Errorf("GET /v2/sandboxes returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
		}

		var items []SandboxV2Record
		if err := json.Unmarshal(body, &items); err != nil {
			return nil, fmt.Errorf("decode GET /v2/sandboxes JSON: %w", err)
		}
		all = append(all, items...)

		tok := strings.TrimSpace(resp.Header.Get("X-Next-Token"))
		if tok == "" {
			break
		}
		if _, dup := seen[tok]; dup {
			break
		}
		seen[tok] = struct{}{}
		nextToken = tok
	}
	return all, nil
}

func deleteSandboxForensic(ctx context.Context, client *http.Client, endpoint, apiKey, sandboxID string) (int, error) {
	reqURL := fmt.Sprintf("%s/sandboxes/%s", strings.TrimRight(endpoint, "/"), url.PathEscape(sandboxID))
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, reqURL, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("X-API-Key", apiKey)
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
	_ = resp.Body.Close()
	if resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusNotFound {
		return resp.StatusCode, nil
	}
	return resp.StatusCode, fmt.Errorf("DELETE /sandboxes/%s failed (HTTP %d): %s", sandboxID, resp.StatusCode, strings.TrimSpace(string(body)))
}

func writeForensicJSONFile(path string, v any) (string, error) {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return "", err
	}
	data = append(data, '\n')
	if err := os.WriteFile(path, data, 0o640); err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

// ExposureWorkspaceCount summarizes sandbox lease activity for a single workspace ID
// without exposing repository names, diffs, or credentials.
type ExposureWorkspaceCount struct {
	WorkspaceID    string    `json:"workspace_id"`
	LeaseCount     int       `json:"lease_count"`
	FirstCreatedAt time.Time `json:"first_created_at"`
	LastCreatedAt  time.Time `json:"last_created_at"`
	UncleanedCount int       `json:"uncleaned_count"`
}

// ExposureDBMetrics holds non-secret PostgreSQL aggregate counts for P0-00 customer notification review.
type ExposureDBMetrics struct {
	EarliestLeaseAt              *time.Time               `json:"earliest_lease_at,omitempty"`
	LatestLeaseAt                *time.Time               `json:"latest_lease_at,omitempty"`
	TotalLeases                  int                      `json:"total_leases"`
	ActiveLeases                 int                      `json:"active_leases"`
	PausedLeases                 int                      `json:"paused_leases"`
	UncleanedLeases              int                      `json:"uncleaned_leases"`
	DistinctWorkspaces           int                      `json:"distinct_workspaces"`
	DistinctRepositories         int                      `json:"distinct_repositories"`
	AutoApproveOrgParamsCount    int                      `json:"auto_approve_org_params_count"`
	AutoApproveRepoSettingsCount int                      `json:"auto_approve_repo_settings_count"`
	GLBBEnabledWorkspacesCount   int                      `json:"gl_bb_enabled_workspaces_count"`
	SandboxPausedWorkspacesCount int                      `json:"sandbox_paused_workspaces_count"`
	GLBBConfiguredRepoTokens     int                      `json:"gl_bb_configured_repo_tokens"`
	WorkspaceBreakdown           []ExposureWorkspaceCount `json:"workspace_breakdown,omitempty"`
}

// ExposureReport summarizes P0-00 exposure counts from PostgreSQL (and optional E2B /v2/sandboxes)
// strictly without logging or serializing any credential values or secret ciphertexts.
type ExposureReport struct {
	GeneratedAt        time.Time         `json:"generated_at"`
	TargetEnv          string            `json:"target_env,omitempty"`
	Database           ExposureDBMetrics `json:"database"`
	LiveV2RunningCount *int              `json:"live_v2_running_count,omitempty"`
	LiveV2PausedCount  *int              `json:"live_v2_paused_count,omitempty"`
}

// CollectLiveV2Counts optionally augments an ExposureReport with current running/paused E2B sandbox counts.
func CollectLiveV2Counts(ctx context.Context, report *ExposureReport, apiKey, endpoint, targetEnv string, httpClient *http.Client) error {
	if report == nil || strings.TrimSpace(apiKey) == "" {
		return nil
	}
	ep := strings.TrimRight(strings.TrimSpace(endpoint), "/")
	if ep == "" {
		ep = "https://api." + defaultE2BDomain
	}
	baseClient := httpClient
	if baseClient == nil {
		baseClient = defaultE2BHTTPClient
	}
	guardedClient := &http.Client{
		Transport: NewPolicyGuardTransport(baseClient.Transport, ep),
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return fmt.Errorf("%w: HTTP redirects are blocked on E2B forensic client", ErrPolicyViolation)
		},
		Timeout: 20 * time.Second,
	}
	allV2, err := listSandboxesV2Full(ctx, guardedClient, ep, apiKey)
	if err != nil {
		return err
	}
	runCnt, pauseCnt := 0, 0
	cleanEnv := strings.ToLower(strings.TrimSpace(targetEnv))
	for _, rec := range allV2 {
		if cleanEnv != "" && strings.ToLower(strings.TrimSpace(rec.Metadata["env"])) != cleanEnv {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(rec.State), "paused") {
			pauseCnt++
		} else {
			runCnt++
		}
	}
	report.LiveV2RunningCount = &runCnt
	report.LiveV2PausedCount = &pauseCnt
	return nil
}
