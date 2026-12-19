package configengine_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scandrix/backend/internal/review/configengine"
	"github.com/scandrix/backend/internal/review/domain"
)

type sevenStepStubProvider struct {
	*mockConfigPersistenceProvider
	lock      *configengine.LockedPolicySettings
	central   *configengine.InRepoConfiguration
	uiPatch   *configengine.SparseUIConfigPatch
	snapshots []configengine.ConfigSnapshotRecord
}

func (s *sevenStepStubProvider) GetWorkspaceLockConfig(ctx context.Context, orgID uuid.UUID) (*configengine.LockedPolicySettings, error) {
	return s.lock, nil
}
func (s *sevenStepStubProvider) GetCentralRepoConfig(ctx context.Context, orgID uuid.UUID) (*configengine.InRepoConfiguration, error) {
	return s.central, nil
}
func (s *sevenStepStubProvider) GetRepoSparseUIConfig(ctx context.Context, orgID, repoID uuid.UUID) (*configengine.SparseUIConfigPatch, error) {
	return s.uiPatch, nil
}
func (s *sevenStepStubProvider) SaveConfigSnapshot(ctx context.Context, snap configengine.ConfigSnapshotRecord) error {
	s.snapshots = append(s.snapshots, snap)
	return nil
}

func TestSevenStepConfigEngine_HierarchyAndSparseUIPreservation(t *testing.T) {
	ctx := context.Background()
	orgID := uuid.New()
	repoID := uuid.New()
	reviewID := uuid.New()

	deep := configengine.ModeDeep
	fast := configengine.ModeFast
	strict := configengine.SensitivityStrict
	max12 := 12

	// Sparse UI dirty save updates ONLY max_comments_per_review without clobbering sensitivity or review_mode
	initialUI := configengine.SparseUIConfigPatch{
		DirtyKeys:            map[string]bool{"max_comments_per_review": true},
		MaxCommentsPerReview: &max12,
	}
	requireTickets := true
	secondSave := configengine.SparseUIConfigPatch{
		DirtyKeys:            map[string]bool{"require_ticket_context": true},
		MaxCommentsPerReview: intPtr(99), // NOT dirty -> must be ignored!
		RequireTicketContext: &requireTickets,
	}
	mergedUI := configengine.ApplySparseUIPatch(&initialUI, secondSave)
	require.NotNil(t, mergedUI.MaxCommentsPerReview)
	assert.Equal(t, 12, *mergedUI.MaxCommentsPerReview)
	assert.True(t, *mergedUI.RequireTicketContext)

	stub := &sevenStepStubProvider{
		mockConfigPersistenceProvider: newMockPersistence(),
		central: &configengine.InRepoConfiguration{
			ReviewMode:          &deep,
			Sensitivity:         &strict,
			IgnoredFilePatterns: []string{"central-ignore/**"},
		},
		uiPatch: &mergedUI,
		lock: &configengine.LockedPolicySettings{
			LockedKeys:             []string{"sensitivity"},
			EnforceProtectedBranch: true,
			ProtectedBranch:        "main",
			Config: domain.CodeReviewConfig{
				Sensitivity: "PEDANTIC",
				IgnorePaths: []string{"lock-secrets/**"},
			},
		},
	}

	resolver := configengine.NewCascadeResolver(stub, nil)
	res, err := resolver.ResolveSevenStep(ctx, configengine.SevenStepResolveInput{
		WorkspaceID:  orgID,
		RepositoryID: repoID,
		ReviewID:     &reviewID,
		SourceBranch: "feature/test",
		InRepoConfig: &configengine.InRepoConfiguration{
			ReviewMode:          &fast,
			Sensitivity:         lenientPtr(), // overridden by Workspace Lock
			IgnoredFilePatterns: []string{"feature-ignore/**"},
		},
		ProtectedInRepoConfig: &configengine.InRepoConfiguration{
			Sensitivity: &strict,
		},
		PersistSnapshot: true,
	})
	require.NoError(t, err)

	// Workspace Lock wins for sensitivity
	assert.Equal(t, "PEDANTIC", res.Config.Sensitivity)
	assert.Equal(t, configengine.ScopeWorkspaceLock, res.AuditTrail.Sensitivity.Scope)
	// Repo UI dirty key wins over Repo YAML on max_suggestions & require_ticket_context
	assert.Equal(t, 12, res.Config.MaxSuggestions)
	assert.Equal(t, configengine.ScopeRepoUI, res.AuditTrail.MaxCommentsPerReview.Scope)
	assert.True(t, res.Config.RequireTicketContext)
	// Repo YAML wins over Central Config on review_mode
	assert.Equal(t, "fast", res.Config.ReviewMode)
	assert.Equal(t, configengine.ScopeInRepo, res.AuditTrail.ReviewMode.Scope)
	// Snapshot persisted with hash
	require.Len(t, stub.snapshots, 1)
	assert.Equal(t, res.SnapshotHash, stub.snapshots[0].ConfigHash)
	assert.NotEmpty(t, res.SnapshotHash)
}

func TestSubdirRuleScoping_AndTSRemoteConfig(t *testing.T) {
	parser := configengine.NewInRepoConfigParser()

	scopeRoot, ok := parser.IsSubdirRulePath(".scandrix/rules/global.md")
	require.True(t, ok)
	assert.Equal(t, ".", scopeRoot)

	scopeAPI, ok := parser.IsSubdirRulePath("services/payments/.scandrix/rules/pci.yaml")
	require.True(t, ok)
	assert.Equal(t, "services/payments", scopeAPI)

	matched := configengine.ResolveScopedRulesForPath([]configengine.ScopedRuleFile{
		{ScopeDir: "services/payments", FilePath: "services/payments/.scandrix/rules/pci.yaml", ApplyToGlobs: []string{"**/*.go"}},
		{ScopeDir: ".", FilePath: ".scandrix/rules/global.md"},
		{ScopeDir: "apps/web", FilePath: "apps/web/.scandrix/rules/react.md"},
	}, "services/payments/handler.go")
	require.Len(t, matched, 2)
	assert.Equal(t, ".", matched[0].ScopeDir)
	assert.Equal(t, "services/payments", matched[1].ScopeDir)

	// TS config static evaluation rejects dangerous runtime gadgets and accepts clean exported config
	_, _, badErr := parser.EvaluateTSConfig(context.Background(), ".scandrix/config.ts", []byte(`
		const x = require('child_process');
		export default { review_mode: "deep" };
	`), nil)
	require.Error(t, badErr)

	tsCfg, _, okErr := parser.EvaluateTSConfig(context.Background(), ".scandrix/config.ts", []byte(`
		export default {
			"review_mode": "deep",
			"max_comments_per_review": 10,
		} as const;
	`), nil)
	require.NoError(t, okErr)
	require.NotNil(t, tsCfg.ReviewMode)
	assert.Equal(t, configengine.ModeDeep, *tsCfg.ReviewMode)

	// Remote config fetch works over local test server and rejects remote HTTP
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("review_mode: fast\nmax_comments_per_review: 7\n"))
	}))
	defer srv.Close()
	remoteCfg, _, err := parser.FetchRemoteConfig(context.Background(), srv.URL+"/org-base.yaml", srv.Client())
	require.NoError(t, err)
	assert.Equal(t, configengine.ModeFast, *remoteCfg.ReviewMode)

	_, _, err = parser.FetchRemoteConfig(context.Background(), "http://example.com/scandrix.yaml", nil)
	require.Error(t, err)
}

func intPtr(v int) *int { return &v }
func lenientPtr() *configengine.ReviewSensitivity {
	v := configengine.SensitivityLenient
	return &v
}
