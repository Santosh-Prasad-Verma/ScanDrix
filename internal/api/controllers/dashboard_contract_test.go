package controllers_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/api/controllers"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/clireview"
	"github.com/scandrix/backend/pkg/models"
)

type contractPRRepo struct{}

func (r *contractPRRepo) ListPullRequestExecutions(_ context.Context, _ uuid.UUID, filter models.PullRequestExecutionFilter) (*models.PaginatedEnrichedPullRequests, error) {
	return &models.PaginatedEnrichedPullRequests{
		Data:       []models.EnrichedPullRequestExecution{},
		Total:      0,
		Page:       filter.Page,
		Limit:      filter.Limit,
		TotalPages: 0,
	}, nil
}

func (r *contractPRRepo) GetPullRequestDailyDigest(_ context.Context, _ uuid.UUID, _ *uuid.UUID) (*models.PullRequestsDailyDigest, error) {
	return &models.PullRequestsDailyDigest{
		ReviewedCount:       12,
		NeedsAttentionCount: 3,
		ErroredCount:        1,
		AwaitingCount:       4,
	}, nil
}

func (r *contractPRRepo) GetPullRequestFacets(_ context.Context, _ uuid.UUID, _ *uuid.UUID, _ string, _ string) (*models.PullRequestsFacets, error) {
	return &models.PullRequestsFacets{
		All:            16,
		NeedsAttention: 3,
		Errored:        1,
		Awaiting:       4,
		Mine:           2,
	}, nil
}

func (r *contractPRRepo) GetPullRequestAuthors(_ context.Context, _ uuid.UUID, _ *uuid.UUID, _ string, _ int) ([]models.PullRequestAuthorSuggestion, error) {
	return []models.PullRequestAuthorSuggestion{{Author: "alice", Count: 5}}, nil
}

func (r *contractPRRepo) GetAwaitingPullRequests(_ context.Context, _ uuid.UUID, _ *uuid.UUID) ([]models.AwaitingPullRequest, error) {
	return []models.AwaitingPullRequest{}, nil
}

func (r *contractPRRepo) GetPullRequestChangedFiles(_ context.Context, _, _ uuid.UUID, _ int) ([]models.PullRequestChangedFile, error) {
	return []models.PullRequestChangedFile{{FilePath: "internal/api/router.go"}}, nil
}

func (r *contractPRRepo) GetReviewFindings(_ context.Context, _ uuid.UUID, _ ...uuid.UUID) ([]models.CodeFinding, error) {
	return []models.CodeFinding{}, nil
}

type contractCockpitRepo struct{}

func (r *contractCockpitRepo) CountActiveReviews(_ context.Context, _ uuid.UUID) (int, error) {
	return 2, nil
}
func (r *contractCockpitRepo) ListTrackedRepositories(_ context.Context, _ uuid.UUID) ([]models.TrackedRepository, error) {
	return []models.TrackedRepository{}, nil
}

type contractAnalyticsRepo struct{}

func (a *contractAnalyticsRepo) GetCockpitOverview(_ context.Context, wsID uuid.UUID) (*models.CockpitOverview, error) {
	mean := 1.8
	return &models.CockpitOverview{
		WorkspaceID:         wsID.String(),
		ActiveReviews:       2,
		ActiveRepositories:  5,
		CompletedReviews:    20,
		FailedReviews:       1,
		MeanTimeToReviewMin: &mean,
		PassRatePercentage:  nil,
		SecurityScore:       nil,
		DeveloperHoursSaved: nil,
		Unavailable: []models.AnalyticsUnavailable{
			{Metric: "passRatePercentage", Reason: models.ReasonNoFormula},
			{Metric: "securityScore", Reason: models.ReasonNoFormula},
			{Metric: "developerHoursSaved", Reason: models.ReasonNoFormula},
		},
	}, nil
}

func (a *contractAnalyticsRepo) GetDoraMetrics(_ context.Context, _ uuid.UUID) (*models.DoraMetrics, error) {
	return &models.DoraMetrics{
		Unavailable: []models.AnalyticsUnavailable{
			{Metric: "deploymentFrequency", Reason: models.ReasonNoDataSource},
		},
	}, nil
}

func (a *contractAnalyticsRepo) GetProductivityMetrics(_ context.Context, _ uuid.UUID) (*models.ProductivityMetrics, error) {
	prs := 18
	return &models.ProductivityMetrics{
		PrsReviewedByScanDrix: &prs,
		Unavailable: []models.AnalyticsUnavailable{
			{Metric: "cycleTimeHours", Reason: models.ReasonNoDataSource},
		},
	}, nil
}

func (a *contractAnalyticsRepo) GetCodeHealthMetrics(_ context.Context, wsID uuid.UUID) (*models.CodeHealthMetrics, error) {
	return &models.CodeHealthMetrics{
		WorkspaceID:   wsID.String(),
		TotalFindings: 14,
		OpenFindings:  6,
		EvaluatedAt:   "2026-12-05T00:00:00Z",
		Unavailable: []models.AnalyticsUnavailable{
			{Metric: "healthScore", Reason: models.ReasonNoDataSource},
		},
	}, nil
}

func (a *contractAnalyticsRepo) ListCodeHotspotFiles(_ context.Context, _ uuid.UUID, _ int) ([]models.CodeHotspotFile, error) {
	return []models.CodeHotspotFile{{FilePath: "cmd/api/main.go", FindingsCount: 3, CriticalCount: 1}}, nil
}

func contractAuthHandler(t *testing.T, next http.Handler, wsID uuid.UUID, role models.UserRole, method, target string) *httptest.ResponseRecorder {
	t.Helper()
	authSvc := auth.NewAuthenticator("dashboard-contract-test-secret-0123456789")
	tok, err := authSvc.GenerateToken(uuid.New(), wsID, role)
	if err != nil {
		t.Fatalf("generate token: %v", err)
	}
	req := httptest.NewRequest(method, target, nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()
	authSvc.Middleware(next).ServeHTTP(rec, req)
	return rec
}

func assertJSONKeysPresent(t *testing.T, body []byte, keys ...string) map[string]any {
	t.Helper()
	var parsed map[string]any
	if err := json.Unmarshal(body, &parsed); err != nil {
		t.Fatalf("decode JSON %s: %v", string(body), err)
	}
	for _, k := range keys {
		if _, ok := parsed[k]; !ok {
			t.Errorf("missing expected JSON contract key %q in %s", k, string(body))
		}
	}
	return parsed
}

func TestDashboardContracts_JSONShapeAndNullHonesty(t *testing.T) {
	wsID := uuid.New()
	repoID := uuid.New()

	t.Run("PullRequest_Digest_Facets_And_DegradedFiles", func(t *testing.T) {
		prCtrl := controllers.NewPullRequestController(&contractPRRepo{}, nil)
		r := prCtrl.Routes()

		recDigest := contractAuthHandler(t, r, wsID, models.RoleMember, http.MethodGet, "/executions/summary")
		if recDigest.Code != http.StatusOK {
			t.Fatalf("summary status=%d body=%s", recDigest.Code, recDigest.Body.String())
		}
		assertJSONKeysPresent(t, recDigest.Body.Bytes(),
			"reviewed_count", "needs_attention_count", "errored_count", "awaiting_count",
		)

		recFacets := contractAuthHandler(t, r, wsID, models.RoleMember, http.MethodGet, "/executions/facets")
		if recFacets.Code != http.StatusOK {
			t.Fatalf("facets status=%d body=%s", recFacets.Code, recFacets.Body.String())
		}
		assertJSONKeysPresent(t, recFacets.Body.Bytes(),
			"all", "needs_attention", "errored", "awaiting", "mine",
		)

		recFiles := contractAuthHandler(t, r, wsID, models.RoleMember, http.MethodGet, "/files?repositoryId="+repoID.String()+"&prNumber=7")
		if recFiles.Code != http.StatusOK {
			t.Fatalf("files status=%d body=%s", recFiles.Code, recFiles.Body.String())
		}
		filesPayload := assertJSONKeysPresent(t, recFiles.Body.Bytes(), "data", "unavailable")
		rows, ok := filesPayload["data"].([]any)
		if !ok || len(rows) != 1 {
			t.Fatalf("expected 1 changed file, got %#v", filesPayload["data"])
		}
		fileObj := rows[0].(map[string]any)
		for _, nullField := range []string{"status", "additions", "deletions", "patch"} {
			val, exists := fileObj[nullField]
			if !exists || val != nil {
				t.Errorf("degraded changed file field %q must serialize explicitly as null, got exists=%v val=%#v", nullField, exists, val)
			}
		}
	})

	t.Run("Cockpit_CodeHealth_And_Productivity_Contracts", func(t *testing.T) {
		cockpit := controllers.NewCockpitController(&contractCockpitRepo{}).WithAnalytics(&contractAnalyticsRepo{})

		recOverview := contractAuthHandler(t, cockpit.Routes(), wsID, models.RoleMember, http.MethodGet, "/overview")
		if recOverview.Code != http.StatusOK {
			t.Fatalf("cockpit overview status=%d", recOverview.Code)
		}
		ov := assertJSONKeysPresent(t, recOverview.Body.Bytes(),
			"workspaceId", "activeReviews", "activeRepositories", "completedReviews", "failedReviews",
			"meanTimeToReviewMin", "passRatePercentage", "securityScore", "developerHoursSaved", "unavailable",
		)
		if ov["passRatePercentage"] != nil || ov["securityScore"] != nil || ov["developerHoursSaved"] != nil {
			t.Errorf("unmeasured cockpit metrics must remain JSON null, got %#v", ov)
		}

		recDora := contractAuthHandler(t, cockpit.ProductivityRoutes(), wsID, models.RoleMember, http.MethodGet, "/dora")
		if recDora.Code != http.StatusOK {
			t.Fatalf("dora status=%d", recDora.Code)
		}
		assertJSONKeysPresent(t, recDora.Body.Bytes(),
			"deploymentFrequency", "leadTimeForChanges", "changeFailureRate", "timeToRestore", "rating", "unavailable",
		)

		recHealth := contractAuthHandler(t, cockpit.CodeHealthRoutes(), wsID, models.RoleMember, http.MethodGet, "/overview")
		if recHealth.Code != http.StatusOK {
			t.Fatalf("code-health overview status=%d", recHealth.Code)
		}
		assertJSONKeysPresent(t, recHealth.Body.Bytes(),
			"workspaceId", "healthScore", "criticalDebtFiles", "complexityHotspots",
			"totalFindings", "openFindings", "trend", "evaluatedAt", "unavailable",
		)
	})

	t.Run("Capabilities_And_Bootstrap_Contracts", func(t *testing.T) {
		capsCtrl := controllers.NewCapabilitiesController(nil)
		recCaps := contractAuthHandler(t, capsCtrl.Routes(), wsID, models.RoleOwner, http.MethodGet, "/")
		if recCaps.Code != http.StatusOK {
			t.Fatalf("capabilities status=%d", recCaps.Code)
		}
		assertJSONKeysPresent(t, recCaps.Body.Bytes(),
			"tier", "valid", "subscriptionStatus", "source", "expiresAt",
			"seats", "repositories", "features", "experimental", "quota", "models",
		)

		bootCtrl := controllers.NewBootstrapController(controllers.BootstrapConfig{
			Capabilities: capsCtrl,
		})
		recBoot := contractAuthHandler(t, bootCtrl.Routes(), wsID, models.RoleMember, http.MethodGet, "/bootstrap")
		if recBoot.Code != http.StatusOK {
			t.Fatalf("bootstrap status=%d body=%s", recBoot.Code, recBoot.Body.String())
		}
		assertJSONKeysPresent(t, recBoot.Body.Bytes(),
			"workspaceId", "teams", "selectedTeamId", "permissions",
			"organizationName", "releaseTrack", "capabilities", "access",
		)
	})

	t.Run("Usage_SpendLimit_And_CliReviews_Contracts", func(t *testing.T) {
		usageCtrl := controllers.NewUsageController(nil)
		recUsage := contractAuthHandler(t, usageCtrl.Routes(), wsID, models.RoleMember, http.MethodGet, "/")
		if recUsage.Code != http.StatusOK {
			t.Fatalf("usage status=%d", recUsage.Code)
		}
		assertJSONKeysPresent(t, recUsage.Body.Bytes(),
			"total_prompt_tokens", "total_completion_tokens", "total_tokens",
			"estimated_cost_usd", "billing_period_start", "billing_period_end",
		)

		recQuota := contractAuthHandler(t, usageCtrl.Routes(), wsID, models.RoleMember, http.MethodGet, "/quota")
		if recQuota.Code != http.StatusOK {
			t.Fatalf("quota status=%d", recQuota.Code)
		}
		assertJSONKeysPresent(t, recQuota.Body.Bytes(),
			"tier", "byok_enabled", "monthly_token_limit", "tokens_used_this_month",
			"tokens_remaining", "percent_used", "burst_limit_per_min", "is_exhausted",
		)

		spendCtrl := controllers.NewSpendLimitController(nil)
		recSpend := contractAuthHandler(t, spendCtrl.ReadRoutes(), wsID, models.RoleMember, http.MethodGet, "/status")
		if recSpend.Code != http.StatusServiceUnavailable {
			t.Fatalf("spend limit without repo should be 503, got %d", recSpend.Code)
		}
		assertJSONKeysPresent(t, recSpend.Body.Bytes(), "configured", "error")

		cliStore := clireview.NewDashboardStore()
		cliCtrl := controllers.NewCliReviewsController(cliStore)
		recCli := contractAuthHandler(t, cliCtrl.Routes(), wsID, models.RoleMember, http.MethodGet, "/executions")
		if recCli.Code != http.StatusOK {
			t.Fatalf("cli reviews status=%d body=%s", recCli.Code, recCli.Body.String())
		}
		assertJSONKeysPresent(t, recCli.Body.Bytes(), "items", "total", "page", "pageSize")
	})
}
