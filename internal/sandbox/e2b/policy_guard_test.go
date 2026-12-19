package e2b

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	sandbox "github.com/scandrix/backend/internal/sandbox/contracts"
	"github.com/scandrix/backend/pkg/models"
)

type stubRoundTripper struct {
	calls int
	last  *http.Request
	resp  func(req *http.Request) (*http.Response, error)
}

func (s *stubRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	s.calls++
	s.last = req
	if s.resp != nil {
		return s.resp(req)
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(`{}`)),
		Header:     make(http.Header),
		Request:    req,
	}, nil
}

func validCreateRequestJSON(t *testing.T) []byte {
	t.Helper()
	req, err := BuildCreateSandboxRequest(
		Config{TemplateID: "scandrix-static-vm", Environment: "staging", DefaultTTL: 10 * time.Minute},
		sandbox.CreateSandboxParams{
			SandboxMetadata: map[string]string{"lease_id": "lease-abc-123"},
		},
		"scandrix-static-vm",
	)
	if err != nil {
		t.Fatalf("BuildCreateSandboxRequest failed: %v", err)
	}
	b, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal CreateSandboxRequest: %v", err)
	}
	return b
}

func TestBuildCreateSandboxRequest_HardenedDefaultsAndSerialization(t *testing.T) {
	req, err := BuildCreateSandboxRequest(
		Config{TemplateID: "scandrix-static-vm"},
		sandbox.CreateSandboxParams{},
		"",
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if req.Timeout != DefaultHardenedTimeoutSec {
		t.Fatalf("expected default timeout=%d, got %d", DefaultHardenedTimeoutSec, req.Timeout)
	}
	if req.AutoPause || !req.Secure || req.AllowInternetAccess {
		t.Fatalf("expected autoPause=false, secure=true, allow_internet_access=false, got %+v", req)
	}
	if req.Network.AllowPublicTraffic || req.Network.ExposeLocalhostPorts {
		t.Fatalf("expected network ingress fields false, got %+v", req.Network)
	}
	if len(req.Network.DenyOut) != 1 || req.Network.DenyOut[0] != "0.0.0.0/0" {
		t.Fatalf("expected network.denyOut=[0.0.0.0/0], got %v", req.Network.DenyOut)
	}
	if req.Metadata["env"] == "" || req.Metadata["lease_id"] == "" {
		t.Fatalf("expected populated metadata.env and metadata.lease_id, got %+v", req.Metadata)
	}

	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal failed: %v", err)
	}
	for _, wantSubstr := range []string{
		`"allow_internet_access":false`,
		`"autoPause":false`,
		`"secure":true`,
		`"allowPublicTraffic":false`,
		`"exposeLocalhostPorts":false`,
		`"denyOut":["0.0.0.0/0"]`,
	} {
		if !strings.Contains(string(raw), wantSubstr) {
			t.Fatalf("expected serialized JSON to explicitly contain %s, got %s", wantSubstr, string(raw))
		}
	}
}

func TestBuildCreateSandboxRequest_RejectsInvalidConfigs(t *testing.T) {
	cases := []struct {
		name   string
		cfg    Config
		params sandbox.CreateSandboxParams
		tmpl   string
		appEnv string
	}{
		{
			name: "missing template",
			cfg:  Config{},
		},
		{
			name: "timeout above ceiling",
			cfg:  Config{TemplateID: "vm-a", DefaultTTL: 16 * time.Minute},
		},
		{
			name: "timeout below minimum",
			cfg:  Config{TemplateID: "vm-a", DefaultTTL: 500 * time.Millisecond},
		},
		{
			name: "non-empty allowOut forbidden",
			cfg:  Config{TemplateID: "vm-a", AllowOut: []string{"1.1.1.1/32"}},
		},
		{
			name: "egress_policy other than deny_all forbidden",
			cfg:  Config{TemplateID: "vm-a"},
			params: sandbox.CreateSandboxParams{
				SandboxMetadata: map[string]string{"egress_policy": "allow_all"},
			},
		},
		{
			name: "metadata env conflicts with cfg environment",
			cfg:  Config{TemplateID: "vm-a", Environment: "staging"},
			params: sandbox.CreateSandboxParams{
				SandboxMetadata: map[string]string{"env": "production"},
			},
		},
		{
			name:   "configured staging conflicts with runtime APP_ENV=production",
			cfg:    Config{TemplateID: "vm-a", Environment: "staging"},
			appEnv: "production",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.appEnv != "" {
				t.Setenv("APP_ENV", tc.appEnv)
			}
			_, err := BuildCreateSandboxRequest(tc.cfg, tc.params, tc.tmpl)
			if !errors.Is(err, ErrPolicyViolation) {
				t.Fatalf("expected ErrPolicyViolation, got %v", err)
			}
		})
	}
}

func TestPolicyGuardTransport_AllowsPinnedRoutesAndRejectsDisallowed(t *testing.T) {
	stub := &stubRoundTripper{}
	guard := NewPolicyGuardTransport(stub, "https://api.e2b.dev")
	guard.RegisterSandbox("sbx-active-1")
	client := &http.Client{Transport: guard}

	t.Run("allowed routes", func(t *testing.T) {
		allowed := []struct {
			name   string
			method string
			url    string
			body   []byte
			hdrs   map[string]string
		}{
			{
				name:   "POST /sandboxes api.e2b.dev",
				method: http.MethodPost,
				url:    "https://api.e2b.dev/sandboxes",
				body:   validCreateRequestJSON(t),
			},
			{
				name:   "POST /sandboxes api.e2b.app",
				method: http.MethodPost,
				url:    "https://api.e2b.app:443/sandboxes",
				body:   validCreateRequestJSON(t),
			},
			{
				name:   "DELETE /sandboxes/{id}",
				method: http.MethodDelete,
				url:    "https://api.e2b.dev/sandboxes/sbx-active-1",
			},
			{
				name:   "GET /sandboxes",
				method: http.MethodGet,
				url:    "https://api.e2b.dev/sandboxes",
			},
			{
				name:   "GET /templates",
				method: http.MethodGet,
				url:    "https://api.e2b.dev/templates",
			},
			{
				name:   "GET /v2/sandboxes empty query",
				method: http.MethodGet,
				url:    "https://api.e2b.dev/v2/sandboxes",
			},
			{
				name:   "GET /v2/sandboxes running",
				method: http.MethodGet,
				url:    "https://api.e2b.dev/v2/sandboxes?state=running",
			},
			{
				name:   "GET /v2/sandboxes paused",
				method: http.MethodGet,
				url:    "https://api.e2b.dev/v2/sandboxes?state=paused",
			},
			{
				name:   "GET /v2/sandboxes running,paused with pagination",
				method: http.MethodGet,
				url:    "https://api.e2b.app/v2/sandboxes?state=running,paused&limit=100&nextToken=tok_1",
			},
			{
				name:   "envd active sandbox POST Process/Start with X-Access-Token only",
				method: http.MethodPost,
				url:    "https://49983-sbx-active-1.e2b.dev/process.Process/Start",
				hdrs:   map[string]string{"X-Access-Token": "envd-tok"},
			},
			{
				name:   "envd active sandbox on e2b.app",
				method: http.MethodPost,
				url:    "https://49983-sbx-active-1.e2b.app/process.Process/Start",
				hdrs:   map[string]string{"X-Access-Token": "envd-tok"},
			},
		}

		for _, tc := range allowed {
			t.Run(tc.name, func(t *testing.T) {
				before := stub.calls
				var bodyReader io.Reader
				if tc.body != nil {
					bodyReader = bytes.NewReader(tc.body)
				}
				req, err := http.NewRequest(tc.method, tc.url, bodyReader)
				if err != nil {
					t.Fatalf("NewRequest: %v", err)
				}
				for k, v := range tc.hdrs {
					req.Header.Set(k, v)
				}
				resp, err := client.Do(req)
				if err != nil {
					t.Fatalf("expected allowed request to succeed, got %v", err)
				}
				_ = resp.Body.Close()
				if stub.calls != before+1 {
					t.Fatalf("expected stub transport call count %d, got %d", before+1, stub.calls)
				}
			})
		}
	})

	t.Run("blocked routes hosts and queries", func(t *testing.T) {
		blocked := []struct {
			name   string
			method string
			url    string
			body   []byte
			hdrs   map[string]string
			host   string
		}{
			{
				name:   "insecure http scheme",
				method: http.MethodGet,
				url:    "http://api.e2b.dev/v2/sandboxes",
			},
			{
				name:   "external attacker host",
				method: http.MethodPost,
				url:    "https://evil.com/sandboxes",
				body:   validCreateRequestJSON(t),
			},
			{
				name:   "unpinned e2b subdomain",
				method: http.MethodGet,
				url:    "https://staging.e2b.dev/v2/sandboxes",
			},
			{
				name:   "cloud metadata IP blocked",
				method: http.MethodGet,
				url:    "https://169.254.169.254/latest/meta-data/",
			},
			{
				name:   "non-443 port rejected",
				method: http.MethodGet,
				url:    "https://api.e2b.dev:8443/v2/sandboxes",
			},
			{
				name:   "unregistered envd sandbox host rejected",
				method: http.MethodPost,
				url:    "https://49983-sbx-other-tenant.e2b.dev/process.Process/Start",
				hdrs:   map[string]string{"X-Access-Token": "tok"},
			},
			{
				name:   "envd without X-Access-Token rejected",
				method: http.MethodPost,
				url:    "https://49983-sbx-active-1.e2b.dev/process.Process/Start",
			},
			{
				name:   "envd leaking X-API-Key rejected",
				method: http.MethodPost,
				url:    "https://49983-sbx-active-1.e2b.dev/process.Process/Start",
				hdrs:   map[string]string{"X-Access-Token": "tok", "X-API-Key": "e2b_secret"},
			},
			{
				name:   "PUT /sandboxes/{id}/network blocked",
				method: http.MethodPut,
				url:    "https://api.e2b.dev/sandboxes/sbx-active-1/network",
			},
			{
				name:   "POST /sandboxes/{id}/pause blocked",
				method: http.MethodPost,
				url:    "https://api.e2b.dev/sandboxes/sbx-active-1/pause",
			},
			{
				name:   "POST /sandboxes/{id}/resume blocked",
				method: http.MethodPost,
				url:    "https://api.e2b.dev/sandboxes/sbx-active-1/resume",
			},
			{
				name:   "POST /sandboxes/{id}/snapshots blocked",
				method: http.MethodPost,
				url:    "https://api.e2b.dev/sandboxes/sbx-active-1/snapshots",
			},
			{
				name:   "exploded state param rejected",
				method: http.MethodGet,
				url:    "https://api.e2b.dev/v2/sandboxes?state=running&state=paused",
			},
			{
				name:   "invalid state param rejected",
				method: http.MethodGet,
				url:    "https://api.e2b.dev/v2/sandboxes?state=paused,running",
			},
			{
				name:   "unexpected query key on /v2/sandboxes rejected",
				method: http.MethodGet,
				url:    "https://api.e2b.dev/v2/sandboxes?state=running&foo=bar",
			},
			{
				name:   "semicolon query smuggling rejected",
				method: http.MethodGet,
				url:    "https://api.e2b.dev/v2/sandboxes?state=running;evil=1",
			},
			{
				name:   "query string on GET /sandboxes rejected",
				method: http.MethodGet,
				url:    "https://api.e2b.dev/sandboxes?state=running",
			},
			{
				name:   "encoded path traversal rejected",
				method: http.MethodDelete,
				url:    "https://api.e2b.dev/sandboxes/%2e%2e/templates",
			},
			{
				name:   "plane separation: envd path on control-plane host rejected",
				method: http.MethodPost,
				url:    "https://api.e2b.dev/process.Process/Start",
				hdrs:   map[string]string{"X-Access-Token": "tok"},
			},
			{
				name:   "plane separation: DELETE on envd host rejected",
				method: http.MethodDelete,
				url:    "https://49983-sbx-active-1.e2b.dev/sandboxes/sbx-active-1",
			},
			{
				name:   "Host header mismatch rejected",
				method: http.MethodGet,
				url:    "https://api.e2b.dev/templates",
				host:   "evil.com",
			},
		}

		for _, tc := range blocked {
			t.Run(tc.name, func(t *testing.T) {
				before := stub.calls
				var bodyReader io.Reader
				if tc.body != nil {
					bodyReader = bytes.NewReader(tc.body)
				}
				req, err := http.NewRequest(tc.method, tc.url, bodyReader)
				if err != nil {
					t.Fatalf("NewRequest: %v", err)
				}
				for k, v := range tc.hdrs {
					req.Header.Set(k, v)
				}
				if tc.host != "" {
					req.Host = tc.host
				}
				resp, err := client.Do(req)
				if resp != nil {
					_ = resp.Body.Close()
				}
				if !errors.Is(err, ErrPolicyViolation) {
					t.Fatalf("expected ErrPolicyViolation, got resp=%v err=%v", resp, err)
				}
				if stub.calls != before {
					t.Fatalf("expected blocked request never to reach underlying transport")
				}
			})
		}
	})

	guard.UnregisterSandbox("sbx-active-1")
	req, _ := http.NewRequest(http.MethodPost, "https://49983-sbx-active-1.e2b.dev/process.Process/Start", nil)
	req.Header.Set("X-Access-Token", "envd-tok")
	if _, err := client.Do(req); !errors.Is(err, ErrPolicyViolation) {
		t.Fatalf("expected unregistered sandbox envd call to fail with ErrPolicyViolation, got %v", err)
	}
}

func TestPolicyGuardTransport_RejectsInsecureCreateBodies(t *testing.T) {
	stub := &stubRoundTripper{}
	guard := NewPolicyGuardTransport(stub, "https://api.e2b.dev")
	client := &http.Client{Transport: guard}

	invalidPayloads := map[string]string{
		"omitted allow_internet_access": `{
			"templateID":"vm","timeout":300,"autoPause":false,"secure":true,
			"network":{"allowPublicTraffic":false,"exposeLocalhostPorts":false,"denyOut":["0.0.0.0/0"]},
			"metadata":{"env":"staging","lease_id":"l1"}
		}`,
		"null allow_internet_access": `{
			"templateID":"vm","timeout":300,"autoPause":false,"secure":true,"allow_internet_access":null,
			"network":{"allowPublicTraffic":false,"exposeLocalhostPorts":false,"denyOut":["0.0.0.0/0"]},
			"metadata":{"env":"staging","lease_id":"l1"}
		}`,
		"allow_internet_access nested inside network": `{
			"templateID":"vm","timeout":300,"autoPause":false,"secure":true,
			"network":{"allow_internet_access":false,"allowPublicTraffic":false,"exposeLocalhostPorts":false,"denyOut":["0.0.0.0/0"]},
			"metadata":{"env":"staging","lease_id":"l1"}
		}`,
		"allow_internet_access true": `{
			"templateID":"vm","timeout":300,"autoPause":false,"secure":true,"allow_internet_access":true,
			"network":{"allowPublicTraffic":false,"exposeLocalhostPorts":false,"denyOut":["0.0.0.0/0"]},
			"metadata":{"env":"staging","lease_id":"l1"}
		}`,
		"autoPause true": `{
			"templateID":"vm","timeout":300,"autoPause":true,"secure":true,"allow_internet_access":false,
			"network":{"allowPublicTraffic":false,"exposeLocalhostPorts":false,"denyOut":["0.0.0.0/0"]},
			"metadata":{"env":"staging","lease_id":"l1"}
		}`,
		"secure false": `{
			"templateID":"vm","timeout":300,"autoPause":false,"secure":false,"allow_internet_access":false,
			"network":{"allowPublicTraffic":false,"exposeLocalhostPorts":false,"denyOut":["0.0.0.0/0"]},
			"metadata":{"env":"staging","lease_id":"l1"}
		}`,
		"timeout above 900": `{
			"templateID":"vm","timeout":901,"autoPause":false,"secure":true,"allow_internet_access":false,
			"network":{"allowPublicTraffic":false,"exposeLocalhostPorts":false,"denyOut":["0.0.0.0/0"]},
			"metadata":{"env":"staging","lease_id":"l1"}
		}`,
		"allowPublicTraffic omitted": `{
			"templateID":"vm","timeout":300,"autoPause":false,"secure":true,"allow_internet_access":false,
			"network":{"exposeLocalhostPorts":false,"denyOut":["0.0.0.0/0"]},
			"metadata":{"env":"staging","lease_id":"l1"}
		}`,
		"exposeLocalhostPorts true": `{
			"templateID":"vm","timeout":300,"autoPause":false,"secure":true,"allow_internet_access":false,
			"network":{"allowPublicTraffic":false,"exposeLocalhostPorts":true,"denyOut":["0.0.0.0/0"]},
			"metadata":{"env":"staging","lease_id":"l1"}
		}`,
		"network allowOut forbidden": `{
			"templateID":"vm","timeout":300,"autoPause":false,"secure":true,"allow_internet_access":false,
			"network":{"allowPublicTraffic":false,"exposeLocalhostPorts":false,"denyOut":["0.0.0.0/0"],"allowOut":["example.com"]},
			"metadata":{"env":"staging","lease_id":"l1"}
		}`,
		"denyOut missing 0.0.0.0/0": `{
			"templateID":"vm","timeout":300,"autoPause":false,"secure":true,"allow_internet_access":false,
			"network":{"allowPublicTraffic":false,"exposeLocalhostPorts":false,"denyOut":["10.0.0.0/8"]},
			"metadata":{"env":"staging","lease_id":"l1"}
		}`,
		"missing metadata.lease_id": `{
			"templateID":"vm","timeout":300,"autoPause":false,"secure":true,"allow_internet_access":false,
			"network":{"allowPublicTraffic":false,"exposeLocalhostPorts":false,"denyOut":["0.0.0.0/0"]},
			"metadata":{"env":"staging"}
		}`,
		"missing metadata.env": `{
			"templateID":"vm","timeout":300,"autoPause":false,"secure":true,"allow_internet_access":false,
			"network":{"allowPublicTraffic":false,"exposeLocalhostPorts":false,"denyOut":["0.0.0.0/0"]},
			"metadata":{"lease_id":"l1"}
		}`,
		"unknown top-level key": `{
			"templateID":"vm","timeout":300,"autoPause":false,"secure":true,"allow_internet_access":false,
			"envVars":{"SECRET":"leak"},
			"network":{"allowPublicTraffic":false,"exposeLocalhostPorts":false,"denyOut":["0.0.0.0/0"]},
			"metadata":{"env":"staging","lease_id":"l1"}
		}`,
		"trailing JSON object": `{
			"templateID":"vm","timeout":300,"autoPause":false,"secure":true,"allow_internet_access":false,
			"network":{"allowPublicTraffic":false,"exposeLocalhostPorts":false,"denyOut":["0.0.0.0/0"]},
			"metadata":{"env":"staging","lease_id":"l1"}
		}{"extra":true}`,
	}

	for name, body := range invalidPayloads {
		t.Run(name, func(t *testing.T) {
			before := stub.calls
			req, err := http.NewRequest(http.MethodPost, "https://api.e2b.dev/sandboxes", strings.NewReader(body))
			if err != nil {
				t.Fatalf("NewRequest: %v", err)
			}
			_, doErr := client.Do(req)
			if !errors.Is(doErr, ErrPolicyViolation) {
				t.Fatalf("expected ErrPolicyViolation for %s, got %v", name, doErr)
			}
			if stub.calls != before {
				t.Fatalf("expected %s never to reach underlying transport", name)
			}
		})
	}
}

func TestPolicyGuardTransport_LoopbackDisabledInProductionLikeEnv(t *testing.T) {
	stub := &stubRoundTripper{}
	guard := NewPolicyGuardTransport(stub, "http://127.0.0.1:45555")
	client := &http.Client{Transport: guard}

	t.Setenv("APP_ENV", "production")
	req, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1:45555/v2/sandboxes", nil)
	if _, err := client.Do(req); !errors.Is(err, ErrPolicyViolation) {
		t.Fatalf("expected loopback endpoint to be blocked under APP_ENV=production, got %v", err)
	}
	if stub.calls != 0 {
		t.Fatalf("expected zero transport calls under production loopback block, got %d", stub.calls)
	}
}

func TestE2BProvider_FailsClosedOnMissingEnvdAccessTokenAndRedirects(t *testing.T) {
	var deletedID string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/sandboxes":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sandboxID": "sbx-no-token",
				"domain":    "e2b.dev",
			})
		case r.Method == http.MethodDelete && r.URL.Path == "/sandboxes/sbx-no-token":
			deletedID = "sbx-no-token"
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	provider := NewE2BProvider(Config{
		APIKey:     "e2b_valid_key",
		Endpoint:   srv.URL,
		TemplateID: "scandrix-sandbox",
		HTTPClient: srv.Client(),
	})

	_, err := provider.CreateSandboxWithRepo(context.Background(), sandbox.CreateSandboxParams{
		CloneURL:   "https://github.com/example/repo.git",
		Branch:     "main",
		Platform:   models.ProviderGitHub,
		BaseBranch: "main",
	})
	if !errors.Is(err, ErrPolicyViolation) {
		t.Fatalf("expected ErrPolicyViolation when envdAccessToken missing on secure create, got %v", err)
	}
	if deletedID != "sbx-no-token" {
		t.Fatalf("expected best-effort cleanup DELETE /sandboxes/sbx-no-token on token failure, got %q", deletedID)
	}

	redirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
	}))
	defer redirectSrv.Close()

	redirectProv := NewE2BProvider(Config{
		APIKey:     "e2b_valid_key",
		Endpoint:   redirectSrv.URL,
		TemplateID: "scandrix-sandbox",
		HTTPClient: redirectSrv.Client(),
	})
	_, redirErr := redirectProv.CreateSandboxWithRepo(context.Background(), sandbox.CreateSandboxParams{
		CloneURL:   "https://github.com/example/repo.git",
		Branch:     "main",
		Platform:   models.ProviderGitHub,
		BaseBranch: "main",
	})
	if !errors.Is(redirErr, ErrPolicyViolation) {
		t.Fatalf("expected ErrPolicyViolation on HTTP redirect, got %v", redirErr)
	}
}
