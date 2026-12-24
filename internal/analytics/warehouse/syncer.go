package warehouse

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/database"
)

// WarehouseSyncer coordinates the ELT synchronization pipeline between ScanDrix databases
// and enterprise cloud data warehouses (Snowflake and Google BigQuery).
type WarehouseSyncer struct {
	mu      sync.RWMutex
	store   WarehouseStore
	drivers map[WarehouseType]WarehouseDriver
}

// NewWarehouseSyncer initializes the ELT orchestrator backed by the PostgreSQL repository.
func NewWarehouseSyncer(repo *database.Repository) *WarehouseSyncer {
	var store WarehouseStore
	if repo != nil && repo.Client() != nil {
		store = repo
	}
	return NewWarehouseSyncerWithStore(store)
}

// NewWarehouseSyncerWithStore initializes the ELT orchestrator with an explicit WarehouseStore.
func NewWarehouseSyncerWithStore(store WarehouseStore) *WarehouseSyncer {
	syncer := &WarehouseSyncer{
		store:   store,
		drivers: make(map[WarehouseType]WarehouseDriver),
	}

	syncer.RegisterDriver(NewSnowflakeDriver(nil))
	syncer.RegisterDriver(NewBigQueryDriver(nil))
	return syncer
}

// RegisterDriver mounts a warehouse driver implementation.
func (s *WarehouseSyncer) RegisterDriver(driver WarehouseDriver) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.drivers[driver.Type()] = driver
}

// GetDriver returns the driver for a given warehouse type.
func (s *WarehouseSyncer) GetDriver(whType WarehouseType) (WarehouseDriver, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	driver, ok := s.drivers[whType]
	if !ok {
		return nil, fmt.Errorf("unsupported warehouse driver: %s", whType)
	}
	return driver, nil
}

// GetConfig returns the masked persisted warehouse parameters for a workspace,
// or initial unconfigured defaults if the workspace has not saved a config yet.
func (s *WarehouseSyncer) GetConfig(ctx context.Context, wsID uuid.UUID) (*WarehouseConfig, error) {
	if s.store == nil {
		return nil, ErrStoreUnavailable
	}
	if wsID == uuid.Nil {
		return nil, fmt.Errorf("workspace ID is required")
	}

	cfg, err := s.store.GetWarehouseConfig(ctx, wsID)
	if err != nil {
		if errors.Is(err, database.ErrWarehouseDBUnavailable) {
			return nil, ErrStoreUnavailable
		}
		return nil, err
	}
	if cfg != nil {
		return s.sanitizeConfig(cfg), nil
	}

	now := time.Now().UTC()
	return &WarehouseConfig{
		WorkspaceID:         wsID,
		Type:                WarehouseTypeSnowflake,
		Enabled:             false,
		AutoSync:            false,
		SyncIntervalMinutes: 60,
		SnowflakeWarehouse:  "COMPUTE_WH",
		SnowflakeDatabase:   "SCANDRIX_ANALYTICS",
		SnowflakeSchema:     "PUBLIC",
		BigQueryLocation:    "US",
		CreatedAt:           now,
		UpdatedAt:           now,
	}, nil
}

// SaveConfig encrypts and persists warehouse settings for a workspace, returning a masked view.
func (s *WarehouseSyncer) SaveConfig(ctx context.Context, cfg *WarehouseConfig) (*WarehouseConfig, error) {
	if s.store == nil {
		return nil, ErrStoreUnavailable
	}
	if cfg == nil {
		return nil, fmt.Errorf("configuration cannot be nil")
	}
	if cfg.WorkspaceID == uuid.Nil {
		return nil, fmt.Errorf("workspace ID is required")
	}

	stored, err := s.store.UpsertWarehouseConfig(ctx, cfg)
	if err != nil {
		if errors.Is(err, database.ErrWarehouseDBUnavailable) {
			return nil, ErrStoreUnavailable
		}
		return nil, err
	}
	return s.sanitizeConfig(stored), nil
}

func (s *WarehouseSyncer) sanitizeConfig(cfg *WarehouseConfig) *WarehouseConfig {
	if cfg == nil {
		return nil
	}
	clone := *cfg
	if clone.SnowflakePassword != "" {
		clone.SnowflakePassword = WarehouseSecretMask
	}
	if clone.BigQueryServiceAccountJSON != "" {
		clone.BigQueryServiceAccountJSON = WarehouseSecretMask
	}
	return &clone
}

// TestConnection verifies connectivity with the provided or persisted warehouse configuration.
// Masked secrets in the request payload are resolved from decrypted persisted workspace credentials.
func (s *WarehouseSyncer) TestConnection(ctx context.Context, cfg *WarehouseConfig) (*ConnectionTestResult, error) {
	if cfg == nil {
		return nil, fmt.Errorf("warehouse configuration required")
	}

	probe := *cfg
	needsSavedSecret := probe.SnowflakePassword == WarehouseSecretMask || probe.SnowflakePassword == "" ||
		probe.BigQueryServiceAccountJSON == WarehouseSecretMask || probe.BigQueryServiceAccountJSON == ""

	if probe.WorkspaceID != uuid.Nil && needsSavedSecret && s.store != nil {
		existing, err := s.store.GetDecryptedWarehouseConfig(ctx, probe.WorkspaceID)
		if err != nil {
			if errors.Is(err, database.ErrWarehouseDBUnavailable) {
				return nil, ErrStoreUnavailable
			}
			return nil, err
		}
		if existing != nil {
			if probe.SnowflakePassword == WarehouseSecretMask || probe.SnowflakePassword == "" {
				probe.SnowflakePassword = existing.SnowflakePassword
			}
			if probe.BigQueryServiceAccountJSON == WarehouseSecretMask || probe.BigQueryServiceAccountJSON == "" {
				probe.BigQueryServiceAccountJSON = existing.BigQueryServiceAccountJSON
			}
		}
	}

	driver, err := s.GetDriver(probe.Type)
	if err != nil {
		return nil, err
	}

	return driver.TestConnection(ctx, &probe)
}

// ExtractBatch queries tenant-isolated records from the backing PostgreSQL repository.
func (s *WarehouseSyncer) ExtractBatch(ctx context.Context, wsID uuid.UUID) (*WarehouseBatch, error) {
	if s.store == nil {
		return nil, ErrStoreUnavailable
	}
	if wsID == uuid.Nil {
		return nil, fmt.Errorf("workspace ID is required")
	}
	batch, err := s.store.ExtractWarehouseBatch(ctx, wsID)
	if err != nil {
		if errors.Is(err, database.ErrWarehouseDBUnavailable) {
			return nil, ErrStoreUnavailable
		}
		return nil, err
	}
	return batch, nil
}

// TriggerSync initiates an ELT export cycle using persisted decrypted workspace credentials.
func (s *WarehouseSyncer) TriggerSync(ctx context.Context, wsID uuid.UUID, dryRun bool) (*IngestionRun, error) {
	if s.store == nil {
		return nil, ErrStoreUnavailable
	}
	if wsID == uuid.Nil {
		return nil, fmt.Errorf("workspace ID is required")
	}

	cfg, err := s.store.GetDecryptedWarehouseConfig(ctx, wsID)
	if err != nil {
		if errors.Is(err, database.ErrWarehouseDBUnavailable) {
			return nil, ErrStoreUnavailable
		}
		return nil, err
	}
	if cfg == nil {
		return nil, ErrNotConfigured
	}

	driver, err := s.GetDriver(cfg.Type)
	if err != nil {
		return nil, err
	}

	startTime := time.Now().UTC()
	run := IngestionRun{
		ID:            uuid.New(),
		WorkspaceID:   wsID,
		WarehouseType: cfg.Type,
		Status:        "RUNNING",
		DryRun:        dryRun,
		StartedAt:     startTime,
	}

	batch, extractErr := s.ExtractBatch(ctx, wsID)
	if extractErr != nil {
		completed := time.Now().UTC()
		run.Status = "FAILED"
		run.ErrorMessage = fmt.Sprintf("Data extraction failed: %v", extractErr)
		run.CompletedAt = &completed
		_ = s.store.RecordWarehouseIngestionRun(ctx, run)
		return &run, extractErr
	}

	run.PRCount = len(batch.PRs)
	run.FindingsCount = len(batch.Findings)
	run.MetricsCount = len(batch.DORAMetrics)
	run.UsageCount = len(batch.TokenUsage)
	run.TotalRecords = batch.TotalRecords()

	if dryRun {
		payload, formatErr := driver.FormatBatchPayload(batch)
		completedTime := time.Now().UTC()
		run.CompletedAt = &completedTime
		if formatErr != nil {
			run.Status = "FAILED"
			run.ErrorMessage = formatErr.Error()
			_ = s.store.RecordWarehouseIngestionRun(ctx, run)
			return &run, formatErr
		}
		run.Status = "SUCCESS"
		run.PayloadBytes = int64(len(payload))
		if err := s.store.RecordWarehouseIngestionRun(ctx, run); err != nil {
			return nil, err
		}
		return &run, nil
	}

	res, exportErr := driver.ExportBatch(ctx, cfg, batch)
	completedTime := time.Now().UTC()
	run.CompletedAt = &completedTime

	if exportErr != nil {
		run.Status = "FAILED"
		run.ErrorMessage = exportErr.Error()
		_ = s.store.RecordWarehouseIngestionRun(ctx, run)
		return &run, exportErr
	}

	run.Status = "SUCCESS"
	run.PayloadBytes = res.PayloadBytes
	// Advance the watermark to the extraction start time (not completedTime) so rows
	// committed while the export was in flight are re-evaluated on the next sync.
	if wmErr := s.store.UpdateWarehouseSyncWatermarks(ctx, wsID, startTime); wmErr != nil {
		slog.Warn("warehouse sync succeeded but failed updating watermark", "workspace_id", wsID, "error", wmErr)
		run.ErrorMessage = fmt.Sprintf("Export succeeded; watermark update failed: %v", wmErr)
	}
	if err := s.store.RecordWarehouseIngestionRun(ctx, run); err != nil {
		return nil, err
	}
	return &run, nil
}

// GetHistory returns persisted ingestion runs strictly scoped to wsID.
func (s *WarehouseSyncer) GetHistory(ctx context.Context, wsID uuid.UUID, limit int) ([]IngestionRun, error) {
	if s.store == nil {
		return nil, ErrStoreUnavailable
	}
	if wsID == uuid.Nil {
		return nil, fmt.Errorf("workspace ID is required")
	}
	runs, err := s.store.ListWarehouseIngestionRuns(ctx, wsID, limit)
	if err != nil {
		if errors.Is(err, database.ErrWarehouseDBUnavailable) {
			return nil, ErrStoreUnavailable
		}
		return nil, err
	}
	return runs, nil
}

// GetSchemaDDL returns the initialization SQL DDL for the specified warehouse.
func (s *WarehouseSyncer) GetSchemaDDL(ctx context.Context, wsID uuid.UUID, whType WarehouseType) (string, error) {
	driver, err := s.GetDriver(whType)
	if err != nil {
		return "", err
	}

	var cfg *WarehouseConfig
	if s.store != nil {
		cfg, err = s.store.GetWarehouseConfig(ctx, wsID)
		if err != nil && !errors.Is(err, database.ErrWarehouseDBUnavailable) {
			return "", err
		}
	}
	return driver.GenerateSchemaDDL(cfg), nil
}

// FormatBatchPayload formats the current extracted batch for preview.
func (s *WarehouseSyncer) FormatBatchPayload(ctx context.Context, wsID uuid.UUID, whType WarehouseType) (string, error) {
	driver, err := s.GetDriver(whType)
	if err != nil {
		return "", err
	}

	batch, err := s.ExtractBatch(ctx, wsID)
	if err != nil {
		return "", err
	}

	return driver.FormatBatchPayload(batch)
}
