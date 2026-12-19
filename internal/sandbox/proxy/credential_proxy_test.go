package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestCredentialBroker_HidesSecretsInSandboxAndSwapsHostSide(t *testing.T) {
	realGitToken := "ghp_realHostOnlySecretToken1234567890"
	realLLMKey := "sk-ant-realHostOnlyLLMKey1234567890"

	llmServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != realLLMKey {
			http.Error(w, "missing upstream LLM key", http.StatusUnauthorized)
			return
		}
		if strings.Contains(r.Header.Get("Authorization"), "sdx_proxy_") {
			t.Fatal("opaque handle leaked to upstream LLM")
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer llmServer.Close()

	gitServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if !ok || user != "x-access-token" || pass != realGitToken {
			http.Error(w, "missing upstream git token", http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte("git-pack-ok"))
	}))
	defer gitServer.Close()
	gitHost := strings.TrimPrefix(gitServer.URL, "http://")

	broker := NewCredentialBroker(nil)
	proxyBase, err := broker.Start("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = broker.Close() }()

	handle, err := broker.IssueHandle(SessionGrant{
		WorkspaceID:     "ws-1",
		SandboxID:       "sb-1",
		AllowedGitHosts: []string{gitHost},
		GitToken:        realGitToken,
		LLMUpstreamURL:  llmServer.URL,
		LLMAPIKey:       realLLMKey,
		LLMHeaderName:   "x-api-key",
		ExpiresAt:       time.Now().UTC().Add(5 * time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}

	// Verify sandbox env NEVER contains real secrets
	env := handle.SandboxEnv()
	for k, v := range env {
		if strings.Contains(v, realGitToken) || strings.Contains(v, realLLMKey) {
			t.Fatalf("real secret leaked in sandbox env var %s=%q", k, v)
		}
	}

	// LLM proxy swaps opaque handle -> upstream x-api-key
	req, _ := http.NewRequest(http.MethodPost, proxyBase+"/llm/v1/messages", strings.NewReader(`{"msg":"hi"}`))
	req.Header.Set("Authorization", "Bearer "+handle.Handle)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"ok":true`) {
		t.Fatalf("unexpected LLM proxy response: status=%d body=%s", resp.StatusCode, string(body))
	}

	// Git proxy allows allowlisted host with scheme override for local test server
	gReq, _ := http.NewRequest(http.MethodGet, proxyBase+"/git/"+gitHost+"/org/repo.git/info/refs", nil)
	gReq.Header.Set("X-ScanDrix-Proxy-Handle", handle.Handle)
	gReq.Header.Set("X-ScanDrix-Test-Scheme", "http")
	gResp, err := http.DefaultClient.Do(gReq)
	if err != nil {
		t.Fatal(err)
	}
	gBody, _ := io.ReadAll(gResp.Body)
	_ = gResp.Body.Close()
	if gResp.StatusCode != http.StatusOK || string(gBody) != "git-pack-ok" {
		t.Fatalf("unexpected Git proxy response: status=%d body=%s", gResp.StatusCode, string(gBody))
	}

	// Unlisted git host / metadata SSRF is rejected
	badReq, _ := http.NewRequest(http.MethodGet, proxyBase+"/git/169.254.169.254/latest/meta-data/", nil)
	badReq.Header.Set("X-ScanDrix-Proxy-Handle", handle.Handle)
	badResp, err := http.DefaultClient.Do(badReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for disallowed/metadata host, got %d", badResp.StatusCode)
	}

	// Revocation blocks further calls immediately
	broker.RevokeHandle(handle.Handle)
	revReq, _ := http.NewRequest(http.MethodPost, proxyBase+"/llm/v1/messages", nil)
	revReq.Header.Set("Authorization", "Bearer "+handle.Handle)
	revResp, err := http.DefaultClient.Do(revReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = revResp.Body.Close()
	if revResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 after revocation, got %d", revResp.StatusCode)
	}
}
