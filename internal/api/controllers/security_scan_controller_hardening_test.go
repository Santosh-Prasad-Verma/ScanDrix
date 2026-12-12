package controllers

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/database"
	"github.com/stretchr/testify/require"
)

func TestSecurityScanController_QueueFullAndDrain(t *testing.T) {
	// Use a dummy non-nil *database.Repository so handleStartScan reaches queue/drain gates
	// before performing DB writes whenqueue/draining reject early.
	ctrl := NewSecurityScanController(&database.Repository{}, nil)
	wsID := uuid.New()
	repoID := uuid.New()
	body := `{"repositoryId":"` + repoID.String() + `","mode":"quick"}`

	// 1. Saturate the bounded queue semaphore.
	for i := 0; i < cap(ctrl.queueSem); i++ {
		ctrl.queueSem <- struct{}{}
	}
	req := httptest.NewRequest(http.MethodPost, "/security-scans", bytes.NewBufferString(body))
	req = req.WithContext(auth.WithWorkspaceContext(req.Context(), wsID))
	rec := httptest.NewRecorder()
	ctrl.handleStartScan(rec, req)
	require.Equal(t, http.StatusTooManyRequests, rec.Code)

	for i := 0; i < cap(ctrl.queueSem); i++ {
		<-ctrl.queueSem
	}

	// 2. Drain puts controller into fail-closed 503 state for new scan dispatches.
	require.NoError(t, ctrl.Drain(context.Background()))
	req2 := httptest.NewRequest(http.MethodPost, "/security-scans", bytes.NewBufferString(body))
	req2 = req2.WithContext(auth.WithWorkspaceContext(req2.Context(), wsID))
	rec2 := httptest.NewRecorder()
	ctrl.handleStartScan(rec2, req2)
	require.Equal(t, http.StatusServiceUnavailable, rec2.Code)
}
