package warehouse

import "github.com/scandrix/backend/pkg/models"

// WarehouseSecretMask masks encrypted warehouse credentials when returning configurations via HTTP.
const WarehouseSecretMask = models.WarehouseSecretMask

// WarehouseType distinguishes between enterprise analytics data warehouse targets.
type WarehouseType = models.WarehouseType

const (
	WarehouseTypeSnowflake = models.WarehouseTypeSnowflake
	WarehouseTypeBigQuery  = models.WarehouseTypeBigQuery
)

// Type aliases preserve existing warehouse package APIs while sharing domain models with internal/database.
type (
	WarehouseConfig  = models.WarehouseConfig
	IngestionRun     = models.IngestionRun
	PRRecord         = models.PRRecord
	FindingRecord    = models.FindingRecord
	DORARecord       = models.DORARecord
	TokenUsageRecord = models.WarehouseTokenUsageRecord
	WarehouseBatch   = models.WarehouseBatch
)
