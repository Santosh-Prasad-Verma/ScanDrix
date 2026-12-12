package warehouse

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type persistentMemWarehouseStore struct {
	mu      sync.RWMutex
	configs map[uuid.UUID]*WarehouseConfig
	runs    map[uuid.UUID][]IngestionRun
	batches map[uuid.UUID]*WarehouseBatch
	extractErr error
}

func newPersistentMemWarehouseStore() *persistentMemWarehouseStore {
	return &persistentMemWarehouseStore{
		configs: make(map[uuid.UUID]*WarehouseConfig),
		runs:    make(map[uuid.UUID][]IngestionRun),
		batches: make(map[uuid.UUID]*WarehouseBatch),
	}
}

func (m *persistentMemWarehouseStore) GetWarehouseConfig(_ context.Context, wsID uuid.UUID) (*WarehouseConfig, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	cfg, ok := m.configs[wsID]
	if !ok {
		return nil, nil
	}
	clone := *cfg
	if clone.SnowflakePassword != "" {
		clone.SnowflakePassword = WarehouseSecretMask
	}
	if clone.BigQueryServiceAccountJSON != "" {
		clone.BigQueryServiceAccountJSON = WarehouseSecretMask
	}
	return &clone, nil
}

func (m *persistentMemWarehouseStore) GetDecryptedWarehouseConfig(_ context.Context, wsID uuid.UUID) (*WarehouseConfig, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	cfg, ok := m.configs[wsID]
	if !ok {
		return nil, nil
	}
	clone := *cfg
	return &clone, nil
}

func (m *persistentMemWarehouseStore) UpsertWarehouseConfig(_ context.Context, cfg *WarehouseConfig) (*WarehouseConfig, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now().UTC()
	stored := *cfg
	if existing, ok := m.configs[cfg.WorkspaceID]; ok {
		if stored.SnowflakePassword == "" || stored.SnowflakePassword == WarehouseSecretMask {
			stored.SnowflakePassword = existing.SnowflakePassword
		}
		if stored.BigQueryServiceAccountJSON == "" || stored.BigQueryServiceAccountJSON == WarehouseSecretMask {
			stored.BigQueryServiceAccountJSON = existing.BigQueryServiceAccountJSON
		}
		stored.CreatedAt = existing.CreatedAt
		stored.LastSyncAt = existing.LastSyncAt
		stored.LastWatermark = existing.LastWatermark
	} else {
		stored.CreatedAt = now
	}
	stored.UpdatedAt = now
	m.configs[cfg.WorkspaceID] = &stored

	masked := stored
	if masked.SnowflakePassword != "" {
		masked.SnowflakePassword = WarehouseSecretMask
	}
	if masked.BigQueryServiceAccountJSON != "" {
		masked.BigQueryServiceAccountJSON = WarehouseSecretMask
	}
	return &masked, nil
}

func (m *persistentMemWarehouseStore) UpdateWarehouseSyncWatermarks(_ context.Context, wsID uuid.UUID, syncedAt time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if cfg, ok := m.configs[wsID]; ok {
		cfg.LastSyncAt = &syncedAt
		cfg.LastWatermark = &syncedAt
	}
	return nil
}

func (m *persistentMemWarehouseStore) RecordWarehouseIngestionRun(_ context.Context, run IngestionRun) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.runs[run.WorkspaceID] = append([]IngestionRun{run}, m.runs[run.WorkspaceID]...)
	return nil
}

func (m *persistentMemWarehouseStore) ListWarehouseIngestionRuns(_ context.Context, wsID uuid.UUID, limit int) ([]IngestionRun, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	runs := m.runs[wsID]
	if limit > 0 && len(runs) > limit {
		return runs[:limit], nil
	}
	out := make([]IngestionRun, len(runs))
	copy(out, runs)
	return out, nil
}

func (m *persistentMemWarehouseStore) ExtractWarehouseBatch(_ context.Context, wsID uuid.UUID) (*WarehouseBatch, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.extractErr != nil {
		return nil, m.extractErr
	}
	if b, ok := m.batches[wsID]; ok {
		return b, nil
	}
	return &WarehouseBatch{
		WorkspaceID: wsID,
		PRs:         []PRRecord{},
		Findings:    []FindingRecord{},
		DORAMetrics: []DORARecord{},
		TokenUsage:  []TokenUsageRecord{},
		GeneratedAt: time.Now().UTC(),
	}, nil
}

func TestWarehouseSyncer_ExtractBatch_FailClosedWithoutSyntheticData(t *testing.T) {
	syncer := NewWarehouseSyncer(nil)
	wsID := uuid.New()

	batch, err := syncer.ExtractBatch(context.Background(), wsID)
	require.ErrorIs(t, err, ErrStoreUnavailable)
	assert.Nil(t, batch)
}

func TestWarehouseSyncer_PersistsAcrossSyncerInstances(t *testing.T) {
	sharedStore := newPersistentMemWarehouseStore()
	wsID := uuid.New()
	ctx := context.Background()

	sharedStore.batches[wsID] = &WarehouseBatch{
		WorkspaceID: wsID,
		PRs: []PRRecord{
			{
				ID:          uuid.New().String(),
				WorkspaceID: wsID.String(),
				RepoID:      uuid.New().String(),
				PRNumber:    101,
				Title:       "Real persisted PR",
				Author:      "dev@scandrix.dev",
				State:       "COMPLETED",
				CreatedAt:   time.Now().UTC(),
			},
		},
	}

	syncer1 := NewWarehouseSyncerWithStore(sharedStore)
	saved, err := syncer1.SaveConfig(ctx, &WarehouseConfig{
		WorkspaceID:        wsID,
		Type:               WarehouseTypeSnowflake,
		Enabled:            true,
		SnowflakeAccount:   "acme.snowflakecomputing.com",
		SnowflakeWarehouse: "ANALYTICS_WH",
		SnowflakeDatabase:  "SCANDRIX_DW",
		SnowflakeSchema:    "PUBLIC",
		SnowflakeUsername:  "SCANDRIX_SYNC",
		SnowflakePassword:  "RealSecretPass#2026",
	})
	require.NoError(t, err)
	assert.Equal(t, WarehouseSecretMask, saved.SnowflakePassword)

	// Reload from a completely fresh WarehouseSyncer instance using the same persistence backend.
	syncer2 := NewWarehouseSyncerWithStore(sharedStore)
	reloaded, err := syncer2.GetConfig(ctx, wsID)
	require.NoError(t, err)
	assert.Equal(t, "acme.snowflakecomputing.com", reloaded.SnowflakeAccount)
	assert.Equal(t, WarehouseSecretMask, reloaded.SnowflakePassword)

	// TestConnection must resolve the decrypted secret internally rather than failing on the mask.
	var observedAuth string
	syncer2.RegisterDriver(NewSnowflakeDriver(&http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			observedAuth = r.Header.Get("Authorization")
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{"data":[["8.0"]]}`)),
				Header:     make(http.Header),
			}, nil
		}),
	}))
	res, err := syncer2.TestConnection(ctx, reloaded)
	require.NoError(t, err)
	assert.True(t, res.Success)
	assert.Equal(t, "Bearer RealSecretPass#2026", observedAuth)

	// TriggerSync must persist IngestionRun to shared store so syncer1 sees it too.
	run, err := syncer2.TriggerSync(ctx, wsID, true)
	require.NoError(t, err)
	assert.Equal(t, "SUCCESS", run.Status)
	assert.Equal(t, 1, run.TotalRecords)

	hist, err := syncer1.GetHistory(ctx, wsID, 10)
	require.NoError(t, err)
	require.Len(t, hist, 1)
	assert.Equal(t, run.ID, hist[0].ID)

	// Propagates extraction failure cleanly instead of emitting synthetic data.
	sharedStore.extractErr = errors.New("query failed")
	failedBatch, err := syncer2.ExtractBatch(ctx, wsID)
	require.Error(t, err)
	assert.Nil(t, failedBatch)
}
