// Copyright (c) ScanDrix Authors. All rights reserved.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package controllers

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/review/fixcommits"
	"github.com/scandrix/backend/pkg/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubSecurityLedgerStore struct {
	rec *database.RepositorySecurityLedgerRecord
}

func (s *stubSecurityLedgerStore) GetRepositorySecurityLedger(_ context.Context, wsID, repoID uuid.UUID) (*database.RepositorySecurityLedgerRecord, error) {
	if s.rec == nil || s.rec.WorkspaceID != wsID || s.rec.RepositoryID != repoID {
		return nil, nil
	}
	return s.rec, nil
}

type stubOrgParamStore struct {
	params map[string]json.RawMessage
}

func (s *stubOrgParamStore) GetOrganizationParameter(_ context.Context, _ uuid.UUID, key string) (*models.OrganizationParameter, error) {
	raw, ok := s.params[key]
	if !ok {
		return nil, nil
	}
	return &models.OrganizationParameter{
		ConfigKey:   key,
		ConfigValue: raw,
	}, nil
}

func (s *stubOrgParamStore) SetOrganizationParameter(_ context.Context, _ uuid.UUID, key string, val []byte, _ string) error {
	if s.params == nil {
		s.params = make(map[string]json.RawMessage)
	}
	s.params[key] = append(json.RawMessage(nil), val...)
	return nil
}

func TestSecurityScanController_LedgerAndDASTConfigEndpoints(t *testing.T) {
	wsID := uuid.New()
	repoID := uuid.New()
	scanID := uuid.New()

	ledgerStore := &stubSecurityLedgerStore{}
	paramStore := &stubOrgParamStore{}

	ctrl := NewSecurityScanController(&database.Repository{}, nil).
		WithSecurityLedgerStore(ledgerStore).
		WithOrgParamStore(paramStore)

	withWS := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(auth.WithWorkspaceContext(r.Context(), wsID)))
		})
	}
	r := chi.NewRouter()
	r.Use(withWS)
	r.Mount("/security-scans", ctrl.Routes())

	t.Run("GET /ledger returns unavailable honestly before first scan", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/security-scans/ledger/"+repoID.String(), nil)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)

		var body map[string]any
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		assert.Equal(t, "unavailable", body["status"])
		assert.Equal(t, "no_ledger_recorded", body["unavailableReason"])
	})

	t.Run("GET /ledger returns threat model and coverage ledger once recorded", func(t *testing.T) {
		ledgerStore.rec = &database.RepositorySecurityLedgerRecord{
			WorkspaceID:    wsID,
			RepositoryID:   repoID,
			TargetKey:      "acme/payments",
			LastScanID:     &scanID,
			ThreatModel:    json.RawMessage(`{"targetKey":"acme/payments","attackSurface":["/webhooks/stripe"]}`),
			CoverageLedger: json.RawMessage(`{"entries":{"pkg/auth.go":{"outcome":"no_issue_found"}}}`),
			UpdatedAt:      time.Now().UTC(),
		}
		req := httptest.NewRequest(http.MethodGet, "/security-scans/ledger/"+repoID.String(), nil)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)

		var body map[string]any
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		assert.Equal(t, "ready", body["status"])
		assert.Equal(t, "acme/payments", body["targetKey"])
		assert.NotNil(t, body["threatModel"])
		assert.NotNil(t, body["coverageLedger"])
	})

	t.Run("PUT /dast-config enforces fail-closed wildcard, SSRF, traversal, and auth checks", func(t *testing.T) {
		badPayloads := []string{
			`{"enabled":true,"authorized":true,"targetUrl":"https://staging.example.com","allowedTargets":["https://*.example.com"]}`,
			`{"enabled":true,"authorized":true,"targetUrl":"http://169.254.169.254","allowedTargets":["http://169.254.169.254"]}`,
			`{"enabled":true,"authorized":false,"targetUrl":"https://staging.example.com","allowedTargets":["https://staging.example.com"]}`,
			`{"enabled":true,"authorized":true,"targetUrl":"https://staging.example.com","allowedTargets":["https://staging.example.com"],"openApiSpecPath":"../../etc/passwd"}`,
		}
		for _, p := range badPayloads {
			req := httptest.NewRequest(http.MethodPut, "/security-scans/dast-config", bytes.NewBufferString(p))
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)
			assert.Equal(t, http.StatusBadRequest, rec.Code, "expected 400 for payload %s", p)
		}

		t.Setenv("SCANDRIX_DAST_ALLOW_LOCAL_PREVIEW", "true")
		good := `{"enabled":true,"authorized":true,"targetUrl":"http://127.0.0.1:8080/preview","allowedTargets":["http://127.0.0.1:8080"],"openApiSpecPath":"docs/openapi.json","scanMode":"standard"}`
		putReq := httptest.NewRequest(http.MethodPut, "/security-scans/dast-config", bytes.NewBufferString(good))
		putRec := httptest.NewRecorder()
		r.ServeHTTP(putRec, putReq)
		require.Equal(t, http.StatusOK, putRec.Code)

		getReq := httptest.NewRequest(http.MethodGet, "/security-scans/dast-config", nil)
		getRec := httptest.NewRecorder()
		r.ServeHTTP(getRec, getReq)
		require.Equal(t, http.StatusOK, getRec.Code)

		var got dastPreviewConfigPayload
		require.NoError(t, json.Unmarshal(getRec.Body.Bytes(), &got))
		assert.True(t, got.Enabled)
		assert.True(t, got.Authorized)
		assert.Equal(t, "http://127.0.0.1:8080/preview", got.TargetURL)
		assert.Equal(t, []string{"http://127.0.0.1:8080"}, got.AllowedTargets)
		assert.Equal(t, "docs/openapi.json", got.OpenAPISpecPath)
		assert.Equal(t, "standard", got.ScanMode)
	})

	t.Run("GET/PUT /review-flags persists per-workspace feature toggles", func(t *testing.T) {
		putReq := httptest.NewRequest(http.MethodPut, "/security-scans/review-flags", bytes.NewBufferString(`{"agenticReview":true,"agentcoreVerifier":true,"behaviorLlm":true,"supplyChainCooldown":false}`))
		putRec := httptest.NewRecorder()
		r.ServeHTTP(putRec, putReq)
		require.Equal(t, http.StatusOK, putRec.Code)

		getReq := httptest.NewRequest(http.MethodGet, "/security-scans/review-flags", nil)
		getRec := httptest.NewRecorder()
		r.ServeHTTP(getRec, getReq)
		require.Equal(t, http.StatusOK, getRec.Code)

		var got reviewFeatureFlagsPayload
		require.NoError(t, json.Unmarshal(getRec.Body.Bytes(), &got))
		assert.True(t, got.AgenticReview)
		assert.True(t, got.AgentcoreVerifier)
		assert.True(t, got.BehaviorLLM)
		assert.False(t, got.SupplyChainCooldown)
	})
}

type stubPRRepoWithBehavior struct {
	PullRequestRepository
	wsID     uuid.UUID
	repoID   uuid.UUID
	prNumber int
	reviewID uuid.UUID
	raw      json.RawMessage
}

func (s *stubPRRepoWithBehavior) GetLatestPullRequestBehaviorAnalysis(_ context.Context, wsID, repoID uuid.UUID, pullNumber int) (uuid.UUID, json.RawMessage, error) {
	if wsID == s.wsID && repoID == s.repoID && pullNumber == s.prNumber {
		return s.reviewID, s.raw, nil
	}
	return uuid.Nil, nil, nil
}

func TestPullRequestController_BehaviorEndpoint(t *testing.T) {
	wsID := uuid.New()
	repoID := uuid.New()
	revID := uuid.New()

	repo := &stubPRRepoWithBehavior{
		wsID:     wsID,
		repoID:   repoID,
		prNumber: 77,
		reviewID: revID,
		raw:      json.RawMessage(`{"status":"completed","executiveSummary":"Signature updated cleanly."}`),
	}
	ctrl := NewPullRequestController(repo, nil)
	r := chi.NewRouter()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			next.ServeHTTP(w, req.WithContext(auth.WithWorkspaceContext(req.Context(), wsID)))
		})
	})
	r.Mount("/pull-requests", ctrl.Routes())

	reqReady := httptest.NewRequest(http.MethodGet, "/pull-requests/behavior?repositoryId="+repoID.String()+"&prNumber=77", nil)
	recReady := httptest.NewRecorder()
	r.ServeHTTP(recReady, reqReady)
	require.Equal(t, http.StatusOK, recReady.Code)

	var readyBody map[string]any
	require.NoError(t, json.Unmarshal(recReady.Body.Bytes(), &readyBody))
	assert.Equal(t, "ready", readyBody["status"])
	assert.Equal(t, revID.String(), readyBody["reviewId"])

	reqMissing := httptest.NewRequest(http.MethodGet, "/pull-requests/behavior?repositoryId="+repoID.String()+"&prNumber=88", nil)
	recMissing := httptest.NewRecorder()
	r.ServeHTTP(recMissing, reqMissing)
	require.Equal(t, http.StatusOK, recMissing.Code)

	var missingBody map[string]any
	require.NoError(t, json.Unmarshal(recMissing.Body.Bytes(), &missingBody))
	assert.Equal(t, "unavailable", missingBody["status"])
	assert.Equal(t, "no_behavior_analysis_recorded", missingBody["unavailableReason"])
}

func TestProofOfBugAndBehaviorPostgresPersistence(t *testing.T) {
	dsn := os.Getenv("SCANDRIX_ANALYTICS_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SCANDRIX_ANALYTICS_TEST_DATABASE_URL is not configured")
	}
	if err := database.ValidateSafeTestDSN(dsn); err != nil {
		t.Skip(err.Error())
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	defer admin.Close()

	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")
	schema, role := "pob_behav_"+suffix, "pob_role_"+suffix
	_, err = admin.Exec(ctx, "CREATE SCHEMA "+schema+"; CREATE ROLE "+role+" NOLOGIN NOSUPERUSER NOBYPASSRLS; GRANT "+role+" TO CURRENT_USER")
	require.NoError(t, err)
	defer func() {
		_, _ = admin.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE; DROP ROLE "+role)
	}()

	cfg, err := pgxpool.ParseConfig(dsn)
	require.NoError(t, err)
	cfg.ConnConfig.RuntimeParams["search_path"] = schema + ", public, extensions"
	cfg.AfterConnect = func(cctx context.Context, conn *pgx.Conn) error {
		_, e := conn.Exec(cctx, "SET search_path = "+schema+", public, extensions")
		return e
	}
	setup, err := pgxpool.NewWithConfig(ctx, cfg.Copy())
	require.NoError(t, err)
	defer setup.Close()

	for _, file := range []string{
		"../../../migrations/001_initial_schema.sql",
		"../../../migrations/089_cmek_bindings_and_fix_commits.sql",
		"../../../migrations/101_proof_of_bug_and_behavior_persistence.sql",
	} {
		raw, rErr := os.ReadFile(file)
		require.NoError(t, rErr)
		sqlText := strings.ReplaceAll(string(raw), "public.", "")
		_, eErr := setup.Exec(ctx, sqlText)
		require.NoError(t, eErr, "migration failed: %s", file)
	}
	_, err = setup.Exec(ctx, "GRANT USAGE ON SCHEMA "+schema+" TO "+role+"; GRANT SELECT,INSERT,UPDATE,DELETE ON ALL TABLES IN SCHEMA "+schema+" TO "+role)
	require.NoError(t, err)

	wsID, foreignWS, repoID := uuid.New(), uuid.New(), uuid.New()
	_, err = setup.Exec(ctx, `INSERT INTO workspaces(id,slug,name) VALUES ($1,'pob-ws','PoB WS'),($2,'pob-foreign','Foreign WS')`, wsID, foreignWS)
	require.NoError(t, err)
	_, err = setup.Exec(ctx, `INSERT INTO tracked_repositories(id,workspace_id,provider,external_id,namespace_path) VALUES ($1,$2,'github','ext-1','acme/pob')`, repoID, wsID)
	require.NoError(t, err)

	cfg.AfterConnect = func(cctx context.Context, conn *pgx.Conn) error {
		if _, e := conn.Exec(cctx, "SET search_path = "+schema+", public, extensions"); e != nil {
			return e
		}
		_, e := conn.Exec(cctx, "SET ROLE "+role)
		return e
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err)
	defer pool.Close()

	client := database.NewClientWithPool(pool)
	repo := database.NewRepository(client)

	// 1. Verify pull_request_reviews.behavior_analysis round-trip + tenant RLS isolation.
	revID := uuid.New()
	require.NoError(t, repo.CreateReview(ctx, &models.PullRequestReview{
		ID:           revID,
		WorkspaceID:  wsID,
		RepositoryID: repoID,
		PullNumber:   91,
		Title:        "Behavior persistence check",
		State:        models.ReviewStateCompleted,
	}))
	payload := []byte(`{"status":"completed","executiveSummary":"Persisted behavior summary"}`)
	require.NoError(t, repo.SaveReviewBehaviorAnalysis(ctx, wsID, revID, payload))

	gotRevID, gotRaw, err := repo.GetLatestPullRequestBehaviorAnalysis(ctx, wsID, repoID, 91)
	require.NoError(t, err)
	assert.Equal(t, revID, gotRevID)
	assert.Contains(t, string(gotRaw), "Persisted behavior summary")

	// Cross-tenant query must return uuid.Nil (FORCE RLS blocks access).
	otherID, otherRaw, err := repo.GetLatestPullRequestBehaviorAnalysis(ctx, foreignWS, repoID, 91)
	require.NoError(t, err)
	assert.Equal(t, uuid.Nil, otherID)
	assert.Empty(t, otherRaw)

	// 2. Verify fix_commits.proof_of_bug_verified + proof_method SQL round-trip under FORCE RLS.
	fixStore := fixcommits.NewPgFixCommitStore(client)
	savedFix, err := fixStore.SaveFixCommit(ctx, fixcommits.FixCommitRecord{
		ID:                 uuid.New(),
		WorkspaceID:        wsID,
		RepositoryID:       repoID.String(),
		PullNumber:         91,
		FindingID:          "CMDI-91",
		Mode:               fixcommits.ModeNewBranch,
		TargetBranch:       "main",
		FilePath:           "cmd/exec.go",
		CommitSHA:          "sha-123",
		Status:             fixcommits.StatusApplied,
		SandboxVerified:    true,
		ProofOfBugVerified: true,
		ProofMethod:        "dynamic_repro",
		Actor:              "dev@acme.io",
	})
	require.NoError(t, err)
	assert.True(t, savedFix.ProofOfBugVerified)
	assert.Equal(t, "dynamic_repro", savedFix.ProofMethod)

	fetchedFix, err := fixStore.GetFixCommit(ctx, wsID, savedFix.ID)
	require.NoError(t, err)
	require.NotNil(t, fetchedFix)
	assert.True(t, fetchedFix.ProofOfBugVerified)
	assert.Equal(t, "dynamic_repro", fetchedFix.ProofMethod)

	// Cross-tenant lookup must return nil.
	foreignFix, err := fixStore.GetFixCommit(ctx, foreignWS, savedFix.ID)
	require.NoError(t, err)
	assert.Nil(t, foreignFix)
}
