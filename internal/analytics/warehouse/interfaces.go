package warehouse

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
)

// ErrStoreUnavailable indicates no backing database store is configured for warehouse persistence.
var ErrStoreUnavailable = errors.New("warehouse store unavailable")

// ErrNotConfigured indicates the workspace has not saved a warehouse destination yet.
var ErrNotConfigured = errors.New("warehouse destination not configured for workspace")

// WarehouseStore persists encrypted warehouse configs, ELT run history, and tenant batch queries.
type WarehouseStore interface {
	GetWarehouseConfig(ctx context.Context, wsID uuid.UUID) (*WarehouseConfig, error)
	GetDecryptedWarehouseConfig(ctx context.Context, wsID uuid.UUID) (*WarehouseConfig, error)
	UpsertWarehouseConfig(ctx context.Context, cfg *WarehouseConfig) (*WarehouseConfig, error)
	UpdateWarehouseSyncWatermarks(ctx context.Context, wsID uuid.UUID, syncedAt time.Time) error
	RecordWarehouseIngestionRun(ctx context.Context, run IngestionRun) error
	ListWarehouseIngestionRuns(ctx context.Context, wsID uuid.UUID, limit int) ([]IngestionRun, error)
	ExtractWarehouseBatch(ctx context.Context, wsID uuid.UUID) (*WarehouseBatch, error)
}

// ConnectionTestResult reports warehouse validation metrics and schema discovery.
type ConnectionTestResult struct {
	Success          bool      `json:"success"`
	WarehouseType    string    `json:"warehouse_type"`
	LatencyMs        int64     `json:"latency_ms"`
	Message          string    `json:"message"`
	DiscoveredTables []string  `json:"discovered_tables"`
	MissingTables    []string  `json:"missing_tables"`
	TestedAt         time.Time `json:"tested_at"`
}

// ExportResult contains execution metrics and diagnostics for an ELT export cycle.
type ExportResult struct {
	Success           bool          `json:"success"`
	DryRun            bool          `json:"dry_run,omitempty"`
	WarehouseType     WarehouseType `json:"warehouse_type"`
	RecordsWritten    int           `json:"records_written"`
	PayloadBytes      int64         `json:"payload_bytes"`
	ExecutionDuration time.Duration `json:"execution_duration"`
	ExecutionLog      []string      `json:"execution_log"`
	ExecutedAt        time.Time     `json:"executed_at"`
}

// WarehouseDriver defines the pluggable contract for enterprise cloud data warehouses.
type WarehouseDriver interface {
	// Type returns the warehouse driver discriminator.
	Type() WarehouseType

	// TestConnection performs an authentication and connectivity probe against the target.
	TestConnection(ctx context.Context, cfg *WarehouseConfig) (*ConnectionTestResult, error)

	// ExportBatch translates and ships the aggregated domain batch to the target warehouse.
	ExportBatch(ctx context.Context, cfg *WarehouseConfig, batch *WarehouseBatch) (*ExportResult, error)

	// GenerateSchemaDDL returns the authoritative SQL DDL required to initialize the destination schema.
	GenerateSchemaDDL(cfg *WarehouseConfig) string

	// FormatBatchPayload converts the batch into driver-native idempotent statements or rows for review.
	FormatBatchPayload(batch *WarehouseBatch) (string, error)
}
