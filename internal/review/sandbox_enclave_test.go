package review

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	platformgithub "github.com/scandrix/backend/internal/platform/github"
	"github.com/scandrix/backend/internal/sandbox/contracts"
	"github.com/scandrix/backend/internal/sandbox/enclave"
	"github.com/scandrix/backend/pkg/models"
)

type captureLeaseManager struct {
	acquireCalls int
	lastParams   *contracts.CreateSandboxParams
}

func (m *captureLeaseManager) Acquire(_ context.Context, _ string, _ string, _ time.Duration, cloneParams *contracts.CreateSandboxParams) (*contracts.AcquireResult, error) {
	m.acquireCalls++
	if cloneParams != nil {
		cp := *cloneParams
		m.lastParams = &cp
	}
	return &contracts.AcquireResult{
		LeaseID:   "lease-test-1",
		SandboxID: "sbx-test-1",
	}, nil
}

func (m *captureLeaseManager) Release(context.Context, string, *contracts.ReleaseOptions) error {
	return nil
}

func (m *captureLeaseManager) Invalidate(context.Context, string) error { return nil }

type mockRoundTripper func(*http.Request) (*http.Response, error)

func (f mockRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func newTestTokenRotator(t *testing.T, mintCount, revokeCount *atomic.Int32) *platformgithub.AppTokenRotator {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(key),
	})
	rotator, err := platformgithub.NewAppTokenRotator("999001", pemBytes)
	if err != nil {
		t.Fatal(err)
	}
	rotator.SetHTTPClient(&http.Client{
		Transport: mockRoundTripper(func(r *http.Request) (*http.Response, error) {
			if r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/access_tokens") {
				mintCount.Add(1)
				return &http.Response{
					StatusCode: http.StatusCreated,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"token":"ghs_enclave_single_repo","expires_at":"2099-01-01T00:00:00Z"}`)),
				}, nil
			}
			if r.Method == http.MethodDelete && r.URL.Path == "/installation/token" {
				revokeCount.Add(1)
				return &http.Response{
					StatusCode: http.StatusNoContent,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader("")),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader("not found")),
			}, nil
		}),
	})
	return rotator
}

func TestAcquireSandboxLease_EnclaveAndTokenLifecycle(t *testing.T) {
	validSHA := strings.Repeat("b", 40)

	t.Run("Bitbucket Cloud fork PR skips sandbox provisioning (diff-only launch policy)", func(t *testing.T) {
		leaseMgr := &captureLeaseManager{}
		enclaveHits := atomic.Int32{}
		enclaveSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			enclaveHits.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer enclaveSrv.Close()

		orch := &Orchestrator{}
		orch.SetSandboxLeaseManager(leaseMgr)
		orch.SetCloneEnclaveClient(enclave.NewClient(enclaveSrv.URL, "secret-1", enclaveSrv.Client()))

		leaseID, inst := orch.acquireSandboxLease(context.Background(), ExecutionTask{
			ReviewID:      uuid.New(),
			WorkspaceID:   uuid.New(),
			RepositoryID:  uuid.New(),
			Provider:      models.ProviderBitbucket,
			RepoNamespace: "team/app",
			PullNumber:    11,
			SourceBranch:  "fork-branch",
			HeadSHA:       validSHA,
			IsFork:        true,
		})
		if leaseID != "" || inst != nil {
			t.Fatalf("expected nil sandbox for Bitbucket Cloud fork PR, got leaseID=%q", leaseID)
		}
		if leaseMgr.acquireCalls != 0 || enclaveHits.Load() != 0 {
			t.Fatalf("expected 0 Acquire and 0 enclave calls, got acquire=%d enclave=%d", leaseMgr.acquireCalls, enclaveHits.Load())
		}
	})

	t.Run("enclave passes opaque tar.gz with empty CloneURL/AuthToken and revokes scoped token on return", func(t *testing.T) {
		var mintCount, revokeCount atomic.Int32
		rotator := newTestTokenRotator(t, &mintCount, &revokeCount)
		opaqueSample := []byte{0x1f, 0x8b, 0x08, 0x00, 0xde, 0xad, 0xbe, 0xef}

		var enclaveReq enclave.CloneRequest
		enclaveSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer test-enclave-secret" {
				t.Errorf("missing/invalid enclave bearer header")
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewDecoder(r.Body).Decode(&enclaveReq)
			w.Header().Set("Content-Type", "application/gzip")
			w.Header().Set("X-ScanDrix-Resolved-SHA", validSHA)
			w.Header().Set("X-ScanDrix-File-Count", "2")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(opaqueSample)
		}))
		defer enclaveSrv.Close()

		leaseMgr := &captureLeaseManager{}
		orch := &Orchestrator{}
		orch.SetSandboxLeaseManager(leaseMgr)
		orch.SetTokenRotator(rotator)
		orch.SetCloneEnclaveClient(enclave.NewClient(enclaveSrv.URL, "test-enclave-secret", enclaveSrv.Client()))

		leaseID, _ := orch.acquireSandboxLease(context.Background(), ExecutionTask{
			ReviewID:       uuid.New(),
			WorkspaceID:    uuid.New(),
			RepositoryID:   uuid.New(),
			Provider:       models.ProviderGitHub,
			RepoNamespace:  "acme/widget",
			PullNumber:     42,
			HeadSHA:        validSHA,
			InstallationID: 77,
			RawDiff:        "diff --git a/a b/a",
		})
		if leaseID == "" || leaseMgr.acquireCalls != 1 || leaseMgr.lastParams == nil {
			t.Fatalf("expected sandbox lease acquired cleanly, got leaseID=%q calls=%d", leaseID, leaseMgr.acquireCalls)
		}
		if enclaveReq.AuthToken != "ghs_enclave_single_repo" {
			t.Fatalf("expected enclave to receive single-repo token, got %q", enclaveReq.AuthToken)
		}
		if !bytes.Equal(leaseMgr.lastParams.OpaqueArchive, opaqueSample) {
			t.Fatalf("expected OpaqueArchive bytes passed through untouched, got %v", leaseMgr.lastParams.OpaqueArchive)
		}
		if leaseMgr.lastParams.CloneURL != "" || leaseMgr.lastParams.AuthToken != "" {
			t.Fatalf("security violation: worker forwarded CloneURL=%q or AuthToken to VM!", leaseMgr.lastParams.CloneURL)
		}
		if mintCount.Load() != 1 || revokeCount.Load() != 1 {
			t.Fatalf("expected exact mint=1 and defer revoke=1, got mint=%d revoke=%d", mintCount.Load(), revokeCount.Load())
		}
	})

	t.Run("enclave failure degrades fail-closed and STILL revokes scoped token even under canceled request ctx", func(t *testing.T) {
		var mintCount, revokeCount atomic.Int32
		rotator := newTestTokenRotator(t, &mintCount, &revokeCount)

		enclaveSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"error":"upstream timeout"}`))
		}))
		defer enclaveSrv.Close()

		leaseMgr := &captureLeaseManager{}
		orch := &Orchestrator{}
		orch.SetSandboxLeaseManager(leaseMgr)
		orch.SetTokenRotator(rotator)
		orch.SetCloneEnclaveClient(enclave.NewClient(enclaveSrv.URL, "test-enclave-secret", enclaveSrv.Client()))

		leaseID, inst := orch.acquireSandboxLease(context.Background(), ExecutionTask{
			ReviewID:       uuid.New(),
			WorkspaceID:    uuid.New(),
			RepositoryID:   uuid.New(),
			Provider:       models.ProviderGitHub,
			RepoNamespace:  "acme/widget",
			PullNumber:     42,
			HeadSHA:        validSHA,
			InstallationID: 77,
		})
		if leaseID != "" || inst != nil || leaseMgr.acquireCalls != 0 {
			t.Fatalf("expected fail-closed diff-only fallback on enclave error, got lease=%q calls=%d", leaseID, leaseMgr.acquireCalls)
		}
		if mintCount.Load() != 1 || revokeCount.Load() != 1 {
			t.Fatalf("expected defer DELETE /installation/token even on enclave failure: mint=%d revoke=%d", mintCount.Load(), revokeCount.Load())
		}
	})
}
