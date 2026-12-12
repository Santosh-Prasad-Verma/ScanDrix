package controllers_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/api/controllers"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/provenance/intoto"
	"github.com/scandrix/backend/internal/queue/consumer"
	"github.com/scandrix/backend/pkg/models"
)

func TestReviewControllerAttestationEndpoints(t *testing.T) {
	ctrl := controllers.NewReviewController(nil, nil, nil)
	wsID := uuid.New()
	reviewID := uuid.New()

	router := ctrl.Routes()

	// 1. Test Get Attestations for Review (nil repo returns empty list)
	req := httptest.NewRequest(http.MethodGet, "/"+reviewID.String()+"/attestation", nil)
	ctx := context.WithValue(req.Context(), auth.WorkspaceContextKey, wsID)
	req = req.WithContext(ctx)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK for get attestation, got: %d", rec.Code)
	}

	// 2. Test Cryptographic Verification Endpoint with Real Signed DSSE Envelope
	masterSecret := os.Getenv("SCANDRIX_ENCRYPTION_KEY")
	if masterSecret == "" {
		masterSecret = os.Getenv("KMS_MASTER_KEY")
	}
	privKey, pubKey, keyID := intoto.DeriveTenantKeypair(wsID, masterSecret)
	attestor := intoto.NewProvenanceAttestor(keyID, privKey, pubKey)

	pred := intoto.ReviewAttestationPredicate{
		WorkspaceID:           wsID,
		RepoNamespace:         "acme/service",
		CommitSHA:             "1234567890abcdef1234567890abcdef12345678",
		PullRequestNumber:     10,
		Decision:              intoto.DecisionApproved,
		AttestedAt:            time.Now().UTC(),
		ReviewerAgentIdentity: "scandrix-agent-consensus-v1",
	}
	env, err := attestor.AttestAndSign(pred)
	if err != nil {
		t.Fatalf("failed signing envelope: %v", err)
	}

	verifyBody, _ := json.Marshal(map[string]any{
		"envelope": env,
	})
	req = httptest.NewRequest(http.MethodPost, "/"+reviewID.String()+"/attestation/verify", bytes.NewReader(verifyBody))
	req = req.WithContext(ctx)

	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK for verify attestation, got %d: %s", rec.Code, rec.Body.String())
	}

	var verifyResp struct {
		Valid bool `json:"valid"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&verifyResp); err != nil || !verifyResp.Valid {
		t.Fatalf("expected valid verification outcome, got: %+v", verifyResp)
	}
}

func TestReviewControllerStreamAuth(t *testing.T) {
	ctrl := controllers.NewReviewController(nil, nil, nil)
	router := ctrl.Routes()
	reviewID := uuid.New()

	// 1. Without workspace context -> 401 Unauthorized
	req := httptest.NewRequest(http.MethodGet, "/"+reviewID.String()+"/stream", nil)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 Unauthorized without workspace context, got: %d", rec.Code)
	}
}

func TestReviewControllerTriggerReviewViewerForbidden(t *testing.T) {
	ctrl := controllers.NewReviewController(nil, nil, nil)
	router := ctrl.Routes()
	wsID := uuid.New()

	// Viewer role cannot trigger review -> 403 Forbidden
	req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader([]byte(`{"pull_number":1,"title":"feat: test"}`)))
	ctx := context.WithValue(req.Context(), auth.WorkspaceContextKey, wsID)
	ctx = auth.WithAccountContext(ctx, &models.AccountProfile{
		ID:          uuid.New(),
		WorkspaceID: wsID,
		Email:       "viewer@scandrix.dev",
		Role:        models.RoleViewer,
	})
	req = req.WithContext(ctx)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden for viewer role, got: %d", rec.Code)
	}
}

func TestReviewControllerTriggerReviewMemberAccepted(t *testing.T) {
	ctrl := controllers.NewReviewController(nil, nil, nil)
	router := ctrl.Routes()
	wsID := uuid.New()

	// Member role can trigger review -> 202 Accepted
	req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader([]byte(`{"pull_number":1,"title":"feat: test"}`)))
	ctx := context.WithValue(req.Context(), auth.WorkspaceContextKey, wsID)
	ctx = auth.WithAccountContext(ctx, &models.AccountProfile{
		ID:          uuid.New(),
		WorkspaceID: wsID,
		Email:       "member@scandrix.dev",
		Role:        models.RoleMember,
	})
	req = req.WithContext(ctx)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusAccepted {
		t.Fatalf("expected 202 Accepted for member role, got: %d (%s)", rec.Code, rec.Body.String())
	}
}

type mockReviewTriggerRepo struct {
	controllers.ReviewRepository
	wsID          uuid.UUID
	repo          models.TrackedRepository
	conn          *models.IntegrationConnection
	decryptedTok  string
	savedReview   *models.PullRequestReview
	savedOutbox   *models.OutboxRecord
	auditLogged   int
}

func (m *mockReviewTriggerRepo) GetWorkspacePlanDetails(ctx context.Context, wsID uuid.UUID) (*models.WorkspacePlanDetails, error) {
	return &models.WorkspacePlanDetails{PlanTier: "TEAM", MonthlyTokenLimit: 100000}, nil
}

func (m *mockReviewTriggerRepo) CountActiveReviews(ctx context.Context, wsID uuid.UUID) (int, error) {
	return 0, nil
}

func (m *mockReviewTriggerRepo) ListTrackedRepositories(ctx context.Context, wsID uuid.UUID) ([]models.TrackedRepository, error) {
	return []models.TrackedRepository{m.repo}, nil
}

func (m *mockReviewTriggerRepo) TrackRepository(ctx context.Context, wsID uuid.UUID, provider models.SCMProvider, externalID, namespacePath, defaultBranch string) (*models.TrackedRepository, error) {
	return &m.repo, nil
}

func (m *mockReviewTriggerRepo) GetIntegrationConnection(ctx context.Context, wsID uuid.UUID, provider models.SCMProvider) (*models.IntegrationConnection, error) {
	return m.conn, nil
}

func (m *mockReviewTriggerRepo) GetDecryptedIntegrationToken(ctx context.Context, wsID uuid.UUID, provider models.SCMProvider) (string, error) {
	return m.decryptedTok, nil
}

func (m *mockReviewTriggerRepo) IngestWebhookEventTx(ctx context.Context, rev *models.PullRequestReview, event *models.OutboxRecord) error {
	m.savedReview = rev
	m.savedOutbox = event
	return nil
}

func (m *mockReviewTriggerRepo) InsertAuditLog(ctx context.Context, wsID uuid.UUID, actorID, actorEmail, ipAddress, action, targetType, targetID string, metadata []byte) error {
	m.auditLogged++
	return nil
}

func TestReviewControllerTriggerReviewEmitsCanonicalOutboxAndDecryptsToken(t *testing.T) {
	wsID := uuid.New()
	repoID := uuid.New()
	mockRepo := &mockReviewTriggerRepo{
		wsID: wsID,
		repo: models.TrackedRepository{
			ID:            repoID,
			WorkspaceID:   wsID,
			Provider:      models.ProviderGitHub,
			ExternalID:    "101",
			NamespacePath: "acme/core",
		},
		conn: &models.IntegrationConnection{
			WorkspaceID:    wsID,
			Provider:       models.ProviderGitHub,
			IsConnected:    true,
			AuthType:       "oauth",
			AccessTokenEnc: "enc:v1:ciphertext-must-not-be-sent",
		},
		decryptedTok: "gho_real_decrypted_token",
	}

	var gotAuthHeader string
	ghServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuthHeader = r.Header.Get("Authorization")
		if r.URL.Path != "/repos/acme/core/pulls/16" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Accept") == "application/vnd.github.v3.diff" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("diff --git a/main.go b/main.go\n--- a/main.go\n+++ b/main.go\n@@ -1 +1 @@\n-old\n+new\n"))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"title": "PR #16 Real Check",
			"user":  map[string]any{"login": "tarun"},
			"head":  map[string]any{"sha": "headsha16"},
			"base":  map[string]any{"sha": "basesha16"},
		})
	}))
	defer ghServer.Close()

	ctrl := controllers.NewReviewController(mockRepo, nil, nil)
	ctrl.SetSCMEndpoints(ghServer.URL, "")
	ctrl.SetHTTPClient(ghServer.Client())

	req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader([]byte(`{"repository_external_id":"101","repo_namespace":"acme/core","pull_number":16}`)))
	ctx := context.WithValue(req.Context(), auth.WorkspaceContextKey, wsID)
	ctx = auth.WithAccountContext(ctx, &models.AccountProfile{
		ID:          uuid.New(),
		WorkspaceID: wsID,
		Email:       "member@scandrix.dev",
		Role:        models.RoleMember,
	})
	req = req.WithContext(ctx)

	rec := httptest.NewRecorder()
	ctrl.Routes().ServeHTTP(rec, req)

	if rec.Code != http.StatusAccepted {
		t.Fatalf("expected 202 Accepted, got %d: %s", rec.Code, rec.Body.String())
	}
	if gotAuthHeader != "Bearer gho_real_decrypted_token" {
		t.Fatalf("expected decrypted OAuth token in GitHub request, got %q", gotAuthHeader)
	}
	if mockRepo.savedOutbox == nil || mockRepo.savedReview == nil {
		t.Fatalf("expected review and outbox record to be persisted")
	}
	if mockRepo.savedOutbox.ID != mockRepo.savedReview.ID {
		t.Fatalf("expected outbox ID (%s) to match review ID (%s)", mockRepo.savedOutbox.ID, mockRepo.savedReview.ID)
	}

	var decoded consumer.ReviewTaskPayload
	if err := json.Unmarshal(mockRepo.savedOutbox.Payload, &decoded); err != nil {
		t.Fatalf("failed unmarshaling outbox payload into ReviewTaskPayload: %v", err)
	}
	if decoded.TaskID != mockRepo.savedReview.ID || decoded.PullRequestNumber != 16 || decoded.RawDiff == "" || decoded.HeadSHA != "headsha16" {
		t.Fatalf("unexpected decoded outbox ReviewTaskPayload: %+v", decoded)
	}
}

func TestReviewControllerTriggerReviewFailsClosedWhenGitHubDiffFails(t *testing.T) {
	wsID := uuid.New()
	repoID := uuid.New()
	mockRepo := &mockReviewTriggerRepo{
		wsID: wsID,
		repo: models.TrackedRepository{
			ID:            repoID,
			WorkspaceID:   wsID,
			Provider:      models.ProviderGitHub,
			ExternalID:    "101",
			NamespacePath: "acme/core",
		},
		conn: &models.IntegrationConnection{
			WorkspaceID: wsID,
			Provider:    models.ProviderGitHub,
			IsConnected: true,
			AuthType:    "oauth",
		},
		decryptedTok: "gho_valid_tok",
	}

	ghServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "Not Found", http.StatusNotFound)
	}))
	defer ghServer.Close()

	ctrl := controllers.NewReviewController(mockRepo, nil, nil)
	ctrl.SetSCMEndpoints(ghServer.URL, "")
	ctrl.SetHTTPClient(ghServer.Client())

	req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader([]byte(`{"repository_external_id":"101","repo_namespace":"acme/core","pull_number":99}`)))
	ctx := context.WithValue(req.Context(), auth.WorkspaceContextKey, wsID)
	ctx = auth.WithAccountContext(ctx, &models.AccountProfile{
		ID:          uuid.New(),
		WorkspaceID: wsID,
		Email:       "member@scandrix.dev",
		Role:        models.RoleMember,
	})
	req = req.WithContext(ctx)

	rec := httptest.NewRecorder()
	ctrl.Routes().ServeHTTP(rec, req)

	if rec.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 Bad Gateway when PR enrichment fails, got %d: %s", rec.Code, rec.Body.String())
	}
	if mockRepo.savedOutbox != nil || mockRepo.savedReview != nil {
		t.Fatalf("expected no outbox/review persistence when PR diff fetch fails")
	}
}
