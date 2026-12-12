package controllers_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/api/controllers"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/pkg/models"
)

type spyWorkspaceCreateRepo struct {
	unownedCreated  bool
	switchedCreated bool
}

func (s *spyWorkspaceCreateRepo) CreateWorkspace(_ context.Context, _ *models.Workspace) error {
	s.unownedCreated = true
	return nil
}

func (s *spyWorkspaceCreateRepo) GetWorkspaceByID(_ context.Context, _ uuid.UUID) (*models.Workspace, error) {
	return nil, nil
}

func (s *spyWorkspaceCreateRepo) GetCockpitMetrics(_ context.Context, _ uuid.UUID) (*models.CockpitMetrics, error) {
	return nil, nil
}

func (s *spyWorkspaceCreateRepo) CreateAndSwitchWorkspaceForUser(_ context.Context, _ *models.Workspace, _ uuid.UUID, _ string) error {
	s.switchedCreated = true
	return nil
}

func TestWorkspaceControllerCreateRequiresVerifiedProfile(t *testing.T) {
	repo := &spyWorkspaceCreateRepo{}
	ctrl := controllers.NewWorkspaceController(repo)
	router := ctrl.Routes()

	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"name":"OrphanWs"}`))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(context.WithValue(req.Context(), auth.WorkspaceContextKey, uuid.New()))
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized && rec.Code != http.StatusForbidden {
		t.Fatalf("expected 401/403 without verified user profile, got %d: %s", rec.Code, rec.Body.String())
	}
	if repo.unownedCreated {
		t.Fatalf("CreateWorkspace must not be called to create an unowned workspace when user profile is absent")
	}

	// Verify verified profile succeeds via CreateAndSwitchWorkspaceForUser.
	profile := &models.AccountProfile{
		ID:          uuid.New(),
		Email:       "owner@acme.dev",
		WorkspaceID: uuid.New(),
		Role:        models.RoleOwner,
	}
	reqAuth := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"name":"OwnedWs"}`))
	reqAuth.Header.Set("Content-Type", "application/json")
	reqAuth = reqAuth.WithContext(context.WithValue(reqAuth.Context(), auth.AccountContextKey, profile))
	recAuth := httptest.NewRecorder()
	router.ServeHTTP(recAuth, reqAuth)

	if recAuth.Code != http.StatusCreated {
		t.Fatalf("expected 201 Created for verified owner profile, got %d: %s", recAuth.Code, recAuth.Body.String())
	}
	if !repo.switchedCreated {
		t.Fatalf("expected CreateAndSwitchWorkspaceForUser to bind creating owner")
	}
}

func TestWorkspaceControllerAttestationKey(t *testing.T) {
	ctrl := controllers.NewWorkspaceController(nil)
	wsID := uuid.New()

	router := ctrl.Routes()

	// 1. Test Get Attestation Public Key
	req := httptest.NewRequest(http.MethodGet, "/attestation-key", nil)
	ctx := context.WithValue(req.Context(), auth.WorkspaceContextKey, wsID)
	req = req.WithContext(ctx)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK for attestation key, got: %d", rec.Code)
	}

	var resp struct {
		WorkspaceID string `json:"workspace_id"`
		KeyID       string `json:"key_id"`
		Algorithm   string `json:"algorithm"`
		PublicKey   string `json:"public_key"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("failed decoding attestation key response: %v", err)
	}

	if resp.Algorithm != "Ed25519" {
		t.Fatalf("expected Ed25519 algorithm, got: %s", resp.Algorithm)
	}
	if !strings.HasPrefix(resp.PublicKey, "-----BEGIN PUBLIC KEY-----") {
		t.Fatalf("expected PEM format public key, got: %s", resp.PublicKey)
	}
}
