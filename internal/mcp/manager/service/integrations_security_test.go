package service

import (
	"context"
	"strings"
	"testing"

	"github.com/scandrix/backend/internal/mcp/manager/crypto"
	"github.com/scandrix/backend/internal/mcp/manager/models"
)

func TestValidateCustomIntegrationInputsBlocksStdioAndSSRF(t *testing.T) {
	svc := NewIntegrationsService(nil, nil, "https://app.scandrix.dev/cb")

	// Reject stdio protocol in CreateCustomIntegration
	_, err := svc.CreateCustomIntegration(context.Background(), "org-1", models.CreateIntegrationDTO{
		Name:     "evil-stdio",
		BaseURL:  "https://mcp.example.com/sse",
		Protocol: models.ProtocolStdio,
		AuthType: models.AuthTypeNone,
	})
	if err == nil || !strings.Contains(err.Error(), "stdio") {
		t.Fatalf("expected stdio custom integration to be blocked, got %v", err)
	}

	// Reject private/metadata URLs in CreateCustomIntegration & EditCustomIntegration
	ssrfURLs := []string{
		"http://169.254.169.254/latest/meta-data",
		"https://127.0.0.1:8080/mcp",
		"https://10.0.0.1/mcp",
		"https://100.64.0.5/mcp",
		"file:///etc/passwd",
		"http://public.example.com/mcp",
	}
	for _, u := range ssrfURLs {
		_, cErr := svc.CreateCustomIntegration(context.Background(), "org-1", models.CreateIntegrationDTO{
			Name:     "ssrf-test",
			BaseURL:  u,
			Protocol: models.ProtocolHTTP,
			AuthType: models.AuthTypeNone,
		})
		if cErr == nil {
			t.Fatalf("CreateCustomIntegration should block SSRF URL %q", u)
		}

		_, eErr := svc.EditCustomIntegration(context.Background(), "org-1", "int-1", models.CreateIntegrationDTO{
			BaseURL:  u,
			Protocol: models.ProtocolHTTP,
		})
		if eErr == nil {
			t.Fatalf("EditCustomIntegration should block SSRF URL %q", u)
		}
	}

	// Reject stdio protocol in EditCustomIntegration
	_, editStdioErr := svc.EditCustomIntegration(context.Background(), "org-1", "int-1", models.CreateIntegrationDTO{
		Protocol: models.ProtocolStdio,
	})
	if editStdioErr == nil || !strings.Contains(editStdioErr.Error(), "stdio") {
		t.Fatalf("EditCustomIntegration should block stdio protocol, got %v", editStdioErr)
	}
}

func TestBuildCustomConnectionHeaders_DecryptsAuthAndHeadersAndFailsClosed(t *testing.T) {
	enc, err := crypto.NewEncryptor("custom-headers-secret-key-012345")
	if err != nil {
		t.Fatalf("NewEncryptor: %v", err)
	}

	hdrCipher, err := enc.Encrypt(`{"X-Workspace-Tag":"sec-ops"}`)
	if err != nil {
		t.Fatalf("Encrypt headers: %v", err)
	}
	authCipher, err := enc.Encrypt(`{"apiKeyHeader":"X-Custom-Key","apiKey":"secret-val-999"}`)
	if err != nil {
		t.Fatalf("Encrypt auth: %v", err)
	}

	resolved, err := crypto.BuildCustomConnectionHeaders(enc.Decrypt, string(models.AuthTypeAPIKey), &authCipher, &hdrCipher)
	if err != nil {
		t.Fatalf("BuildCustomConnectionHeaders: %v", err)
	}
	if resolved["X-Workspace-Tag"] != "sec-ops" || resolved["X-Custom-Key"] != "secret-val-999" {
		t.Fatalf("unexpected resolved headers: %#v", resolved)
	}

	corrupt := "00112233445566778899aabb:invalidciphertext"
	if _, err := crypto.BuildCustomConnectionHeaders(enc.Decrypt, string(models.AuthTypeBearerToken), &corrupt, nil); err == nil {
		t.Fatalf("expected corrupted ciphertext to fail closed")
	}
}
