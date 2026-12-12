package controllers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/database"
	mcpapi "github.com/scandrix/backend/internal/mcp/manager/api"
	"github.com/scandrix/backend/pkg/models"
)

func TestRulesController_RejectsReDoSPatterns(t *testing.T) {
	ctrl := NewRulesController(nil)
	wsID := uuid.New()

	ctx := auth.WithWorkspaceContext(context.Background(), wsID)
	ctx = auth.WithAccountContext(ctx, &models.AccountProfile{
		ID:          uuid.New(),
		WorkspaceID: wsID,
		Email:       "sec@acme.test",
		Role:        models.RoleOwner,
	})

	unsafePatterns := []string{
		`(a+)+`,
		`(a|aa)+`,
		`([a-z]+)*`,
		`(a+)\1`,
	}

	for _, pat := range unsafePatterns {
		t.Run("test endpoint/"+pat, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/rules/test", strings.NewReader(`{"regex_rule":`+`"`+strings.ReplaceAll(pat, `\`, `\\`)+`","code_snippet":"aaaa"}`)).WithContext(ctx)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			ctrl.handleTestRule(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("expected 400 for unsafe regex %q, got %d (%s)", pat, rec.Code, rec.Body.String())
			}
		})

		t.Run("create endpoint/"+pat, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/rules", strings.NewReader(`{"name":"redos","regex_rule":`+`"`+strings.ReplaceAll(pat, `\`, `\\`)+`"}`)).WithContext(ctx)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			ctrl.handleCreateRule(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("expected 400 creating rule with unsafe regex %q, got %d (%s)", pat, rec.Code, rec.Body.String())
			}
		})
	}
}

func TestBusinessLogicController_RejectsUnsafeTaskIDPattern(t *testing.T) {
	ctrl := NewBusinessLogicController(&database.Repository{}, nil, nil)
	wsID := uuid.New()
	ctx := auth.WithWorkspaceContext(context.Background(), wsID)
	ctx = auth.WithAccountContext(ctx, &models.AccountProfile{
		ID:          uuid.New(),
		WorkspaceID: wsID,
		Email:       "eng@acme.test",
		Role:        models.RoleMember,
	})

	req := httptest.NewRequest(http.MethodPost, "/business-logic/try", strings.NewReader(`{"task":"PROJ-1","settings":{"taskIdPattern":"(a+)+"}}`)).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	ctrl.handleTryReadTask(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for unsafe taskIdPattern, got %d (%s)", rec.Code, rec.Body.String())
	}
}

func TestVerifyTOTPCodeWithStep_ReturnsDistinctSteps(t *testing.T) {
	secret, err := auth.GenerateTOTPSecret()
	if err != nil {
		t.Fatalf("generate secret: %v", err)
	}
	base := time.Unix(1_700_000_010, 0).UTC()
	curStep := base.Unix() / 30

	prevCode, _ := auth.GenerateTOTPCode(secret, base.Add(-30*time.Second))
	curCode, _ := auth.GenerateTOTPCode(secret, base)
	nextCode, _ := auth.GenerateTOTPCode(secret, base.Add(30*time.Second))

	okPrev, stepPrev, err := auth.VerifyTOTPCodeWithStep(secret, prevCode, base)
	if err != nil || !okPrev || stepPrev != curStep-1 {
		t.Fatalf("prev step mismatch: ok=%v step=%d want=%d err=%v", okPrev, stepPrev, curStep-1, err)
	}
	okCur, stepCur, err := auth.VerifyTOTPCodeWithStep(secret, curCode, base)
	if err != nil || !okCur || stepCur != curStep {
		t.Fatalf("cur step mismatch: ok=%v step=%d want=%d err=%v", okCur, stepCur, curStep, err)
	}
	okNext, stepNext, err := auth.VerifyTOTPCodeWithStep(secret, nextCode, base)
	if err != nil || !okNext || stepNext != curStep+1 {
		t.Fatalf("next step mismatch: ok=%v step=%d want=%d err=%v", okNext, stepNext, curStep+1, err)
	}
}

func TestCanonicalizeEmail_NormalizesUnicodeLookalikes(t *testing.T) {
	a := auth.CanonicalizeEmail("User@ａｃｍｅ.com")
	b := auth.CanonicalizeEmail("user@acme.com")
	if a != b || b != "user@acme.com" {
		t.Fatalf("expected Unicode NFKC domain match: a=%q b=%q", a, b)
	}
	dotGmailA := auth.CanonicalizeEmail("u.s.e.r+tag@gmail.com")
	dotGmailB := auth.CanonicalizeEmail("user@googlemail.com")
	if dotGmailA != dotGmailB {
		t.Fatalf("expected canonical Gmail identity match: %q vs %q", dotGmailA, dotGmailB)
	}
}

func TestBusinessLogicController_FetchMCPHeadersUsesInternalHMAC(t *testing.T) {
	ctrl := NewBusinessLogicController(&database.Repository{}, nil, nil)
	wsID := uuid.New()

	const internalSecret = "biz-logic-internal-secret-32-bytes!!"
	srv := httptest.NewServer(mcpapi.InternalServiceAuthGuard(internalSecret)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		orgID := mcpapi.GetOrgIDFromContext(r.Context())
		if orgID != wsID.String() {
			t.Fatalf("expected verified orgID %s, got %q", wsID.String(), orgID)
		}
		if r.URL.Path != "/internal/mcp/integration/custom/custom-99/connection-config" {
			t.Fatalf("unexpected internal path %q", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"mcpUrl": "https://tasks.acme.test/mcp",
			"headers": map[string]string{
				"Authorization": "Bearer secret-custom-tok",
			},
		})
	})))
	defer srv.Close()

	t.Setenv("SCANDRIX_MCP_MANAGER_URL", srv.URL)
	t.Setenv("INTERNAL_MCP_MANAGER_SECRET", "")

	// Fails closed when INTERNAL_MCP_MANAGER_SECRET is unset
	if _, _, err := ctrl.fetchMCPHeadersFromManager(context.Background(), wsID, "custom-99", "custom"); err == nil {
		t.Fatalf("expected fetchMCPHeadersFromManager to fail closed when INTERNAL_MCP_MANAGER_SECRET is unset")
	}

	// Succeeds cleanly with valid signed HMAC request
	t.Setenv("INTERNAL_MCP_MANAGER_SECRET", internalSecret)
	mcpURL, hdrs, err := ctrl.fetchMCPHeadersFromManager(context.Background(), wsID, "custom-99", "custom")
	if err != nil {
		t.Fatalf("fetchMCPHeadersFromManager: %v", err)
	}
	if mcpURL != "https://tasks.acme.test/mcp" || hdrs["Authorization"] != "Bearer secret-custom-tok" {
		t.Fatalf("unexpected resolved MCP config: url=%q hdrs=%#v", mcpURL, hdrs)
	}
}
