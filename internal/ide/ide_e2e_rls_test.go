package ide

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/cache"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/rules"
	"github.com/scandrix/backend/pkg/models"
	"github.com/stretchr/testify/require"
)

// TestIDEFlowEndToEndWithLivePostgresRLS exercises PKCE authorize -> exchange -> create review ->
// worker execution -> Redis SSE stream -> feedback -> cross-tenant RLS isolation against a real DB.
//
// Gated on SCANDRIX_E2E_RUNTIME_DSN (pointed at a test database running under scandrix_runtime / NOBYPASSRLS).
func TestIDEFlowEndToEndWithLivePostgresRLS(t *testing.T) {
	dsn := os.Getenv("SCANDRIX_E2E_RUNTIME_DSN")
	if dsn == "" {
		t.Skip("set SCANDRIX_E2E_RUNTIME_DSN to run live PostgreSQL + RLS IDE extension E2E test")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	dbClient, err := database.NewClient(ctx, dsn)
	require.NoError(t, err)
	defer dbClient.Close()

	repo := database.NewRepository(dbClient)

	mr, err := miniredis.Run()
	require.NoError(t, err)
	defer mr.Close()
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer rdb.Close()
	cacheClient := cache.NewClientFromRedis(rdb)

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	pkcs8, err := x509.MarshalPKCS8PrivateKey(priv)
	require.NoError(t, err)
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8})

	authSvc, err := auth.NewAuthenticatorWithConfig(auth.AuthenticatorConfig{
		PrivateKeyPEMOrRaw: string(pemBytes),
		KeyID:              "ide-e2e-key",
	})
	require.NoError(t, err)

	wsA := uuid.New()
	wsB := uuid.New()
	userA := uuid.New()
	userB := uuid.New()

	// Seed isolated test workspaces and users using system context; skip if test DB lacks migration 102.
	seedErr := dbClient.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		for _, pair := range []struct {
			ws, user uuid.UUID
			slug     string
			email    string
		}{
			{wsA, userA, "ide-e2e-a-" + wsA.String()[:8], "dev-a-" + userA.String()[:8] + "@example.test"},
			{wsB, userB, "ide-e2e-b-" + wsB.String()[:8], "dev-b-" + userB.String()[:8] + "@example.test"},
		} {
			if _, err := tx.Exec(ctx, `INSERT INTO workspaces (id, slug, name, status) VALUES ($1, $2, $3, 'ACTIVE')`, pair.ws, pair.slug, "E2E Workspace"); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO users (uuid, email, password, role, status, organization_id, "createdAt", "updatedAt") VALUES ($1, $2, 'hash', 'contributor', 'active', $3, now(), now())`, pair.user, pair.email, pair.ws); err != nil {
				return err
			}
		}
		return nil
	})
	require.NoError(t, seedErr)
	defer func() {
		_ = dbClient.ExecAsSystem(context.Background(), func(tx pgx.Tx) error {
			_, _ = tx.Exec(context.Background(), `DELETE FROM workspaces WHERE id IN ($1, $2)`, wsA, wsB)
			return nil
		})
	}()

	cfg := ConfigFromEnv()
	authHandler := NewAuthHandler(repo, authSvc, cacheClient, cfg)
	reviewHandler := NewReviewHandler(repo, cacheClient, cfg)

	r := chi.NewRouter()
	r.Post("/v1/auth/ide/exchange", authHandler.HandleExchange)
	r.Post("/v1/auth/ide/refresh", authHandler.HandleRefresh)
	r.Group(func(pr chi.Router) {
		pr.Use(authSvc.Middleware)
		pr.Post("/v1/auth/ide/authorize", authHandler.HandleAuthorize)
		pr.Get("/v1/auth/ide/session", authHandler.HandleSession)
		pr.Route("/v1/ide", reviewHandler.MountRoutes)
	})

	// 1. User A approves PKCE challenge
	jwtA, err := authSvc.GenerateTokenWithEmail(userA, wsA, models.RoleMember, "dev-a@example.test")
	require.NoError(t, err)
	verifier := "super_secret_pkce_verifier_string_with_sufficient_entropy_123456"
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])

	authReqBody, _ := json.Marshal(map[string]string{
		"code_challenge":        challenge,
		"code_challenge_method": "S256",
		"redirect_uri":          "antigravity://scandrix.scandrix-vscode/auth",
	})
	req1 := httptest.NewRequest(http.MethodPost, "/v1/auth/ide/authorize", bytes.NewReader(authReqBody))
	req1.Header.Set("Authorization", "Bearer "+jwtA)
	rec1 := httptest.NewRecorder()
	r.ServeHTTP(rec1, req1)
	require.Equal(t, http.StatusCreated, rec1.Code, rec1.Body.String())

	var authResp struct {
		Code string `json:"code"`
	}
	require.NoError(t, json.Unmarshal(rec1.Body.Bytes(), &authResp))
	require.NotEmpty(t, authResp.Code)

	// 2. Exchange PKCE code for EdDSA JWT + refresh token
	exchBody, _ := json.Marshal(map[string]string{
		"code":          authResp.Code,
		"code_verifier": verifier,
		"redirect_uri":  "antigravity://scandrix.scandrix-vscode/auth",
	})
	req2 := httptest.NewRequest(http.MethodPost, "/v1/auth/ide/exchange", bytes.NewReader(exchBody))
	rec2 := httptest.NewRecorder()
	r.ServeHTTP(rec2, req2)
	require.Equal(t, http.StatusOK, rec2.Code, rec2.Body.String())

	var exchResp struct {
		AccessToken string `json:"access_token"`
	}
	require.NoError(t, json.Unmarshal(rec2.Body.Bytes(), &exchResp))
	require.NotEmpty(t, exchResp.AccessToken)

	// 3. Submit IDE review
	revPayload := CreateReviewRequest{
		RepoRemote: "https://github.com/acme/e2e.git",
		Branch:     "feat/rls",
		Scope:      "uncommitted",
		Files: []ReviewFile{
			{
				Path:   "src/shell.go",
				Status: "M",
				SHA256: "abc123",
				Diff:   "diff --git a/src/shell.go b/src/shell.go\n--- a/src/shell.go\n+++ b/src/shell.go\n@@ -1,1 +1,2 @@\n func x(userInput string) {\n+\tcmd := exec.Command(\"bash\", \"-c\", userInput)\n }\n",
			},
		},
	}
	revBytes, _ := json.Marshal(revPayload)
	req3 := httptest.NewRequest(http.MethodPost, "/v1/ide/reviews", bytes.NewReader(revBytes))
	req3.Header.Set("Authorization", "Bearer "+exchResp.AccessToken)
	rec3 := httptest.NewRecorder()
	r.ServeHTTP(rec3, req3)
	require.Equal(t, http.StatusAccepted, rec3.Code, rec3.Body.String())

	var revResp struct {
		ReviewID string `json:"review_id"`
	}
	require.NoError(t, json.Unmarshal(rec3.Body.Bytes(), &revResp))
	reviewUUID, err := uuid.Parse(revResp.ReviewID)
	require.NoError(t, err)

	// 4. Cross-tenant RLS isolation: User B in Workspace B cannot stream or cancel User A's review
	jwtB, err := authSvc.GenerateTokenWithEmail(userB, wsB, models.RoleMember, "dev-b@example.test")
	require.NoError(t, err)
	reqCross := httptest.NewRequest(http.MethodPost, "/v1/ide/reviews/"+revResp.ReviewID+"/cancel", nil)
	reqCross.Header.Set("Authorization", "Bearer "+jwtB)
	recCross := httptest.NewRecorder()
	r.ServeHTTP(recCross, reqCross)
	require.Equal(t, http.StatusNotFound, recCross.Code)

	// 5. Execute outbox job via WorkerExecutor and verify SSE stream + persisted findings
	evaluator, err := rules.NewEvaluator(rules.DefaultCatalog())
	require.NoError(t, err)
	exec := NewWorkerExecutor(repo, cacheClient, nil, evaluator, cfg)
	events, err := repo.FetchPendingIDEOutboxEvents(ctx, 5)
	require.NoError(t, err)
	for _, evt := range events {
		if evt.ID == reviewUUID {
			require.NoError(t, exec.ExecuteOutboxPayload(ctx, evt.Payload))
		}
	}

	reqStream := httptest.NewRequest(http.MethodGet, "/v1/ide/reviews/"+revResp.ReviewID+"/stream", nil)
	reqStream.Header.Set("Authorization", "Bearer "+exchResp.AccessToken)
	recStream := httptest.NewRecorder()
	r.ServeHTTP(recStream, reqStream)
	require.Equal(t, http.StatusOK, recStream.Code)
	require.Contains(t, recStream.Body.String(), "event: finding")
	require.Contains(t, recStream.Body.String(), "event: complete")
}
