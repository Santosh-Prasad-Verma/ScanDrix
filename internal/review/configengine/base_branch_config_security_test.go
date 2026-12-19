package configengine_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/review/configengine"
	"github.com/scandrix/backend/internal/review/domain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCascadeResolver_ForcesAutoApproveCleanPRsFalseAcrossAllTiers(t *testing.T) {
	yes := true
	stub := &sevenStepStubProvider{
		mockConfigPersistenceProvider: newMockPersistence(),
		central: &configengine.InRepoConfiguration{
			AutoApproveCleanPRs: &yes,
		},
		uiPatch: &configengine.SparseUIConfigPatch{
			DirtyKeys:           map[string]bool{"auto_approve_clean_prs": true},
			AutoApproveCleanPRs: &yes,
		},
	}

	resolver := configengine.NewCascadeResolver(stub, nil)

	basicRes, err := resolver.Resolve(context.Background(), configengine.ResolveInput{
		WorkspaceID:  uuid.New(),
		RepositoryID: uuid.New(),
		InRepoConfig: &configengine.InRepoConfiguration{AutoApproveCleanPRs: &yes},
	})
	require.NoError(t, err)
	assert.False(t, basicRes.AuditTrail.AutoApproveCleanPRs.Value, "Resolve must hard-disable AutoApproveCleanPRs under P0-07")

	sevenRes, err := resolver.ResolveSevenStep(context.Background(), configengine.SevenStepResolveInput{
		WorkspaceID:           uuid.New(),
		RepositoryID:          uuid.New(),
		ProtectedBranch:       "main",
		SourceBranch:          "main",
		InRepoConfig:          &configengine.InRepoConfiguration{AutoApproveCleanPRs: &yes},
		ProtectedInRepoConfig: &configengine.InRepoConfiguration{AutoApproveCleanPRs: &yes},
		OrgOverride:           &domain.CodeReviewConfig{},
	})
	require.NoError(t, err)
	assert.False(t, sevenRes.AuditTrail.AutoApproveCleanPRs.Value, "ResolveSevenStep must hard-disable AutoApproveCleanPRs across every tier")
}
