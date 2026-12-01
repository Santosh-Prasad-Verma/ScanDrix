package service

import (
	"context"
	"strings"
	"testing"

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
