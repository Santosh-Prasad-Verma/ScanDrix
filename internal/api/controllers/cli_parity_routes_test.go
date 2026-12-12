// Copyright (c) ScanDrix Authors. All rights reserved.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package controllers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/pkg/models"
)

func TestIssuesController_FixPromptAvailability(t *testing.T) {
	ctrl := NewIssuesController(nil)
	routes := ctrl.Routes()

	unauthReq := httptest.NewRequest(http.MethodGet, "/fix-prompt", nil)
	unauthRec := httptest.NewRecorder()
	routes.ServeHTTP(unauthRec, unauthReq)
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without workspace, got %d", unauthRec.Code)
	}

	wsID := uuid.New()
	req := httptest.NewRequest(http.MethodGet, "/fix-prompt", nil).WithContext(auth.WithWorkspaceContext(context.Background(), wsID))
	rec := httptest.NewRecorder()
	routes.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	var body struct {
		Enabled bool `json:"enabled"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode failed: %v", err)
	}
	if !body.Enabled {
		t.Fatalf("expected enabled=true, got %+v", body)
	}
}

func TestCockpitController_KodyRulesHealthAliasMounted(t *testing.T) {
	ctrl := NewCockpitController(nil)
	r := chi.NewRouter()
	ctrl.MountExtendedRoutes(r)

	req := httptest.NewRequest(http.MethodGet, "/review-analytics/tables/kody-rules-health", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code == http.StatusNotFound {
		t.Fatalf("expected /review-analytics/tables/kody-rules-health to be mounted, got 404")
	}
}

func TestParametersFormatting_EmitsRevisions(t *testing.T) {
	repoID := uuid.New()
	globalRaw := []byte(`{"customAgents":[{"id":"sec","name":"Security","enabled":true}],"knowledge":[{"path":"docs/sec.md","kind":"doc","linkedTo":["main-review"]}]}`)
	repoRaw := []byte(`{"customAgents":[{"id":"repo-sec","name":"Repo Sec","enabled":true}]}`)
	tracked := []database.TrackedCodeReviewConfig{
		{
			RepositoryID:        repoID,
			NamespacePath:       "acme/api",
			IsActive:            true,
			IsTracked:           true,
			CodeReviewConfigRaw: repoRaw,
		},
	}

	formatted := buildFormattedGlobalCodeReviewConfig(globalRaw, tracked, []models.TrackedRepository{})
	gAgentRev, gKnowledgeRev := findLevelRevisions(formatted, "global", "")
	if gAgentRev == "" || gKnowledgeRev == "" {
		t.Fatalf("expected non-empty global revisions, got agents=%q knowledge=%q", gAgentRev, gKnowledgeRev)
	}

	rAgentRev, rKnowledgeRev := findLevelRevisions(formatted, repoID.String(), "")
	if rAgentRev == "" || rKnowledgeRev == "" {
		t.Fatalf("expected non-empty repo revisions, got agents=%q knowledge=%q", rAgentRev, rKnowledgeRev)
	}
	if rAgentRev == gAgentRev {
		t.Fatalf("expected repo customAgentsRevision to differ from global when overridden")
	}
}

func TestCustomAgentsController_TryParsePRURL(t *testing.T) {
	_, prNum, err := parsePullRequestURL("https://github.com/acme/api/pull/42")
	if err != nil || prNum != 42 {
		t.Fatalf("expected PR #42, got %d, err=%v", prNum, err)
	}

	// Verify invalid repositoryId returns 400 when repo lookup fails cleanly.
	ctrl := NewCustomAgentsController(nil, nil, nil)
	req := httptest.NewRequest(http.MethodPost, "/try", strings.NewReader(`{"repositoryId":"not-a-uuid","prUrl":"https://github.com/acme/api/pull/42","agent":{"id":"sec","name":"Sec"}}`))
	rec := httptest.NewRecorder()
	ctx := auth.WithWorkspaceContext(req.Context(), uuid.New())
	ctrl.handleTryStart(rec, req.WithContext(ctx))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 with nil repo, got %d (%s)", rec.Code, rec.Body.String())
	}
}
