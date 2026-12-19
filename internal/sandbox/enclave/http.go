package enclave

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	sandbox "github.com/scandrix/backend/internal/sandbox/contracts"
)

const (
	headerResolvedSHA  = "X-ScanDrix-Resolved-SHA"
	headerFileCount    = "X-ScanDrix-File-Count"
	maxEnclaveReqBytes = 4 * 1024 * 1024 // bounds optional UnifiedDiff payloads cleanly
	enclaveContentGzip = "application/gzip"
	enclaveContentJSON = "application/json"
)

// NewHTTPHandler serves POST /v1/clone requests inside the isolated clone enclave container.
// Requires constant-time Bearer token auth matching sharedSecret (failing closed if unconfigured).
func NewHTTPHandler(exec *Executor, sharedSecret string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", enclaveContentJSON)
		_, _ = w.Write([]byte(`{"status":"ok","service":"clone-enclave"}`))
	})
	mux.HandleFunc("/v1/clone", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if strings.TrimSpace(sharedSecret) == "" {
			http.Error(w, "clone enclave secret not configured", http.StatusServiceUnavailable)
			return
		}
		if !verifyBearerToken(r.Header.Get("Authorization"), sharedSecret) {
			http.Error(w, ErrEnclaveAuth.Error(), http.StatusUnauthorized)
			return
		}

		r.Body = http.MaxBytesReader(w, r.Body, maxEnclaveReqBytes)
		rawBody, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "invalid clone request body", http.StatusBadRequest)
			return
		}

		var req CloneRequest
		if err := json.Unmarshal(rawBody, &req); err != nil {
			http.Error(w, "invalid JSON clone request", http.StatusBadRequest)
			return
		}

		res, err := exec.Clone(r.Context(), req)
		if err != nil {
			status := http.StatusBadGateway
			if errors.Is(err, ErrInvalidCloneRequest) || errors.Is(err, ErrCommitSHAMismatch) {
				status = http.StatusUnprocessableEntity
			}
			w.Header().Set("Content-Type", enclaveContentJSON)
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}

		if res.Status == "skipped" {
			w.Header().Set("Content-Type", enclaveContentJSON)
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(res)
			return
		}

		w.Header().Set("Content-Type", enclaveContentGzip)
		w.Header().Set(headerResolvedSHA, res.ResolvedSHA)
		w.Header().Set(headerFileCount, strconv.Itoa(res.FileCount))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(res.ArchiveTarGz)
	})
	return mux
}

func verifyBearerToken(authHdr, expectedSecret string) bool {
	if !strings.HasPrefix(authHdr, "Bearer ") {
		return false
	}
	supplied := strings.TrimSpace(strings.TrimPrefix(authHdr, "Bearer "))
	if supplied == "" || expectedSecret == "" {
		return false
	}
	a := sha256.Sum256([]byte(supplied))
	b := sha256.Sum256([]byte(expectedSecret))
	return subtle.ConstantTimeCompare(a[:], b[:]) == 1
}

// Client calls an isolated clone enclave over HTTP(S) and receives opaque archive bytes
// WITHOUT extracting or decoding archive contents in worker memory (P0-05).
type Client struct {
	endpoint     string
	sharedSecret string
	httpClient   *http.Client
}

// NewClient initializes an isolated clone enclave HTTP client.
func NewClient(endpoint, sharedSecret string, httpClient ...*http.Client) *Client {
	hc := &http.Client{Timeout: 2*time.Minute + 15*time.Second}
	if len(httpClient) > 0 && httpClient[0] != nil {
		hc = httpClient[0]
	}
	return &Client{
		endpoint:     strings.TrimRight(strings.TrimSpace(endpoint), "/"),
		sharedSecret: strings.TrimSpace(sharedSecret),
		httpClient:   hc,
	}
}

// IsConfigured reports whether an enclave endpoint and shared bearer secret are set.
func (c *Client) IsConfigured() bool {
	return c != nil && c.endpoint != "" && c.sharedSecret != ""
}

// FetchOpaqueArchive validates req locally first, sends it to the clone enclave, and returns
// opaque compressed tar.gz bytes (<= 16 MiB) or a clean "skipped" status.
func (c *Client) FetchOpaqueArchive(ctx context.Context, req CloneRequest) (*CloneResult, error) {
	if !c.IsConfigured() {
		return nil, errors.New("clone enclave client is not configured")
	}
	if _, err := ValidateCloneRequest(req); err != nil {
		if errors.Is(err, ErrBitbucketForkDiffOnly) {
			return &CloneResult{
				Status:     "skipped",
				SkipReason: "bitbucket_cloud_fork_diff_only",
			}, nil
		}
		return nil, err
	}

	payload, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint+"/v1/clone", bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", enclaveContentJSON)
	httpReq.Header.Set("Authorization", "Bearer "+c.sharedSecret)

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("clone enclave request failed: %w", err)
	}
	defer resp.Body.Close()

	// Never allocate beyond MaxLaunchArchiveBytes + 1 in worker memory.
	body, err := io.ReadAll(io.LimitReader(resp.Body, sandbox.MaxLaunchArchiveBytes+1))
	if err != nil {
		return nil, fmt.Errorf("reading clone enclave response: %w", err)
	}
	if int64(len(body)) > sandbox.MaxLaunchArchiveBytes {
		return &CloneResult{
			Status:     "skipped",
			SkipReason: fmt.Sprintf("compressed_archive_exceeds_%d_bytes", sandbox.MaxLaunchArchiveBytes),
		}, nil
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var errPayload struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(body, &errPayload)
		if errPayload.Error != "" {
			return nil, fmt.Errorf("clone enclave error (HTTP %d): %s", resp.StatusCode, errPayload.Error)
		}
		return nil, fmt.Errorf("clone enclave error (HTTP %d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(ct, "application/json") {
		var skipped CloneResult
		if err := json.Unmarshal(body, &skipped); err != nil {
			return nil, fmt.Errorf("decoding clone enclave JSON verdict: %w", err)
		}
		return &skipped, nil
	}

	fileCount, _ := strconv.Atoi(strings.TrimSpace(resp.Header.Get(headerFileCount)))
	return &CloneResult{
		Status:       "ok",
		ResolvedSHA:  strings.TrimSpace(resp.Header.Get(headerResolvedSHA)),
		FileCount:    fileCount,
		ArchiveBytes: int64(len(body)),
		ArchiveTarGz: body,
	}, nil
}
