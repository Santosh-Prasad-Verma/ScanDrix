package controllers

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/pkg/models"
)

func TestSanitizeDiscordTextNeutralizesMentionsLinksAndControls(t *testing.T) {
	raw := "hello\n@everyone and @here check <@12345> <#999> <&777> [phish](https://evil.test)\x00 ```bash\nrm -rf /```"
	clean := sanitizeDiscordText(raw, 1500)

	for _, forbidden := range []string{"@everyone", "@here", "<@12345>", "<#999>", "<&777>", "https://evil.test", "\x00", "```", "\n"} {
		if strings.Contains(clean, forbidden) {
			t.Fatalf("expected sanitized Discord text to neutralize %q, got %q", forbidden, clean)
		}
	}
}

func TestHandleTrialExtensionRequestEnforcesWorkspaceCooldown(t *testing.T) {
	ctrl := NewLicenseController(nil)
	wsID := uuid.New()
	userID := uuid.New()

	ctx := auth.WithAccountContext(
		auth.WithWorkspaceContext(context.Background(), wsID),
		&models.AccountProfile{
			ID:          userID,
			WorkspaceID: wsID,
			Role:        models.RoleAdmin,
		},
	)
	body := `{"teamId":"team-alpha","teamSize":25,"message":"Please extend trial"}`

	req1 := httptest.NewRequest(http.MethodPost, "/trial-extension-request", bytes.NewBufferString(body)).WithContext(ctx)
	rec1 := httptest.NewRecorder()
	ctrl.Routes().ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusOK {
		t.Fatalf("expected 1st trial extension request status 200, got %d: %s", rec1.Code, rec1.Body.String())
	}
	var payload1 map[string]any
	if err := json.NewDecoder(rec1.Body).Decode(&payload1); err != nil {
		t.Fatalf("decode response 1 failed: %v", err)
	}
	if payload1["success"] != false {
		t.Fatalf("expected unconfigured webhook response, got %+v", payload1)
	}

	req2 := httptest.NewRequest(http.MethodPost, "/trial-extension-request", bytes.NewBufferString(body)).WithContext(ctx)
	rec2 := httptest.NewRecorder()
	ctrl.Routes().ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusTooManyRequests {
		t.Fatalf("expected rapid 2nd trial extension request status 429, got %d: %s", rec2.Code, rec2.Body.String())
	}
	if rec2.Header().Get("Retry-After") == "" {
		t.Fatal("expected Retry-After header on cooldown 429 response")
	}
}
