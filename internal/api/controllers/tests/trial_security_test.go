package controllers_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/api/controllers"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/database"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubTrialSecurityStore struct {
	verifiedBYOK       bool
	startedWithBYOK    bool
	startCalled        bool
	recalcFromDBCalled bool
	recalcState        *database.WorkspaceTrialState
}

func (s *stubTrialSecurityStore) StartWorkspaceTrial(_ context.Context, _ uuid.UUID, planTier string, _ int, baseCredits float64, byok bool) (*database.WorkspaceTrialState, error) {
	s.startCalled = true
	s.startedWithBYOK = byok
	return &database.WorkspaceTrialState{
		Valid:                       true,
		SubscriptionStatus:          "trial",
		PlanType:                    planTier,
		BYOK:                        byok,
		TrialReviewCreditsTotal:     baseCredits,
		TrialReviewCreditsRemaining: baseCredits,
	}, nil
}

func (s *stubTrialSecurityStore) RecalculateWorkspaceTrialUnlocksFromDB(_ context.Context, _ uuid.UUID) (*database.WorkspaceTrialState, error) {
	s.recalcFromDBCalled = true
	if s.recalcState != nil {
		return s.recalcState, nil
	}
	return &database.WorkspaceTrialState{
		Valid:                       true,
		SubscriptionStatus:          "trial",
		BYOK:                        false,
		TrialReviewCreditsTotal:     5,
		TrialReviewCreditsRemaining: 5,
	}, nil
}

func (s *stubTrialSecurityStore) HasWorkspaceVerifiedBYOK(_ context.Context, _ uuid.UUID) (bool, error) {
	return s.verifiedBYOK, nil
}

func (s *stubTrialSecurityStore) GetWorkspaceTrialState(_ context.Context, _ uuid.UUID) (*database.WorkspaceTrialState, error) {
	return s.recalcState, nil
}

func (s *stubTrialSecurityStore) ConsumeTrialReviewCredit(_ context.Context, _ uuid.UUID, _ string) (bool, string, float64, error) {
	return true, "", 4, nil
}

func (s *stubTrialSecurityStore) MarkWorkspaceTrialStartedEmailSent(_ context.Context, _ uuid.UUID) (bool, error) {
	return false, nil
}

func TestTrialStartAndUnlockRecalculateIgnoreClientSignals(t *testing.T) {
	wsID := uuid.New()
	store := &stubTrialSecurityStore{verifiedBYOK: false}
	ctrl := controllers.NewBillingController(nil, nil, nil).WithTrialStore(store)
	routes := ctrl.ProtectedRoutes()

	// 1. Client attempts to spoof byok=true on /trial/start when DB has no BYOK key.
	startBody := []byte(`{"teamId":"team-1","byok":true}`)
	startReq := httptest.NewRequest(http.MethodPost, "/trial/start", bytes.NewReader(startBody))
	startReq = startReq.WithContext(auth.WithWorkspaceContext(startReq.Context(), wsID))
	startRec := httptest.NewRecorder()
	routes.ServeHTTP(startRec, startReq)

	require.Equal(t, http.StatusOK, startRec.Code)
	require.True(t, store.startCalled)
	assert.False(t, store.startedWithBYOK, "StartWorkspaceTrial must use DB-verified BYOK status, never client payload")

	var startResp database.WorkspaceTrialState
	require.NoError(t, json.NewDecoder(startRec.Body).Decode(&startResp))
	assert.False(t, startResp.BYOK)

	// 2. Client attempts to spoof all unlock signals + byok=true on /trial/unlocks/recalculate.
	recalcBody := []byte(`{"signals":{"companyEmailVerified":true,"workspaceMembersCount":99,"codeHostMembersCount":500,"byok":true}}`)
	recalcReq := httptest.NewRequest(http.MethodPost, "/trial/unlocks/recalculate", bytes.NewReader(recalcBody))
	recalcReq = recalcReq.WithContext(auth.WithWorkspaceContext(recalcReq.Context(), wsID))
	recalcRec := httptest.NewRecorder()
	routes.ServeHTTP(recalcRec, recalcReq)

	require.Equal(t, http.StatusOK, recalcRec.Code)
	require.True(t, store.recalcFromDBCalled, "recalculate must execute DB-derived computation")

	var recalcResp database.WorkspaceTrialState
	require.NoError(t, json.NewDecoder(recalcRec.Body).Decode(&recalcResp))
	assert.Equal(t, float64(5), recalcResp.TrialReviewCreditsTotal)
	assert.False(t, recalcResp.BYOK)
}
