package authsvc

import (
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/pkg/models"
)

func TestBuildSessionResponseShape(t *testing.T) {
	uid := uuid.New()
	wsID := uuid.New()
	payload := BuildSessionResponse(http.StatusOK, "access-jwt", "refresh-hex", 900, uid, wsID, "dev@scandrix.dev", "Dev User", models.RoleOwner)

	if payload["statusCode"] != http.StatusOK {
		t.Fatalf("expected statusCode 200, got %v", payload["statusCode"])
	}
	if payload["accessToken"] != "access-jwt" || payload["refreshToken"] != "refresh-hex" {
		t.Fatalf("unexpected token fields: %+v", payload)
	}
	data, ok := payload["data"].(map[string]any)
	if !ok {
		t.Fatalf("expected nested data object")
	}
	user, ok := data["user"].(map[string]any)
	if !ok || user["id"] != uid || user["organizationId"] != wsID {
		t.Fatalf("unexpected nested user map: %+v", data["user"])
	}
}

func TestVerificationServiceHelpers(t *testing.T) {
	svc := NewVerificationService()

	wsName, dispName, err := svc.NormalizeWorkspaceAndDisplayName("alice@acme.io", "", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if wsName != "Primary Workspace" || dispName != "alice" {
		t.Fatalf("unexpected normalized values: ws=%q disp=%q", wsName, dispName)
	}

	tok, err := auth.CreatePasswordResetToken(uuid.New(), "alice@acme.io", "$2a$10$hash", "reset-secret-32-bytes-minimum!!", 15*time.Minute)
	if err != nil {
		t.Fatalf("create reset token: %v", err)
	}
	email, err := svc.ExtractPasswordResetEmail(tok)
	if err != nil || email != "alice@acme.io" {
		t.Fatalf("expected alice@acme.io, got %q (err=%v)", email, err)
	}
}
