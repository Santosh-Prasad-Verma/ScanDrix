package services

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/pkg/models"
	"github.com/stretchr/testify/require"
)

type stubSCMSourceRepo struct {
	conn *models.IntegrationConnection
}

func (s *stubSCMSourceRepo) GetTrackedRepositoryByID(ctx context.Context, wsID, repositoryID uuid.UUID) (*models.TrackedRepository, error) {
	return nil, nil
}
func (s *stubSCMSourceRepo) GetIntegrationConnection(ctx context.Context, wsID uuid.UUID, provider models.SCMProvider) (*models.IntegrationConnection, error) {
	return s.conn, nil
}

type countingOAuthRefresher struct {
	calls atomic.Int32
}

func (c *countingOAuthRefresher) RefreshProviderToken(ctx context.Context, wsID uuid.UUID, provider models.SCMProvider, conn *models.IntegrationConnection) (string, error) {
	c.calls.Add(1)
	time.Sleep(30 * time.Millisecond)
	return "gl_refreshed_access_token", nil
}

func TestSCMContextResolver_SingleflightOAuthRefreshAcrossConcurrentWorkers(t *testing.T) {
	wsID := uuid.New()
	src := &stubSCMSourceRepo{
		conn: &models.IntegrationConnection{
			WorkspaceID: wsID,
			Provider:    models.ProviderGitLab,
			IsConnected: true,
			AuthType:    "oauth",
		},
	}
	resolver := NewSCMContextResolver(src, nil, nil)
	refresher := &countingOAuthRefresher{}
	resolver.SetOAuthTokenRefresher(refresher)

	const workers = 12
	var wg sync.WaitGroup
	tokens := make([]string, workers)
	errs := make([]error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, tok, err := resolver.resolveConnectionToken(context.Background(), wsID, models.ProviderGitLab)
			tokens[idx] = tok
			errs[idx] = err
		}(i)
	}
	wg.Wait()

	require.Equal(t, int32(1), refresher.calls.Load(), "concurrent GitLab OAuth refreshes must coalesce via singleflight")
	for i := 0; i < workers; i++ {
		require.NoError(t, errs[i])
		require.Equal(t, "gl_refreshed_access_token", tokens[i])
	}
}
