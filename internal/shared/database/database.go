// ═══════════════════════════════════════════════════════════════
// ScanDrix AI - Enterprise Shared Database Module
// Copyright (c) 2026 ScanDrix AI.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).
// ═══════════════════════════════════════════════════════════════

package database

import (
	"context"
	"log/slog"
	"sync"
)

// DatabaseHealthStatus represents health check results.
type DatabaseHealthStatus struct {
	PostgresHealthy bool   `json:"postgres_healthy"`
	PostgresError   string `json:"postgres_error,omitempty"`
}

// SharedDatabaseManager coordinates PostgreSQL (pgvector) resources.
type SharedDatabaseManager struct {
	postgres *SharedPostgresPool
	logger   *slog.Logger
	mu       sync.RWMutex
}

// NewSharedDatabaseManager initializes the unified database manager.
func NewSharedDatabaseManager(
	postgres *SharedPostgresPool,
	logger *slog.Logger,
) *SharedDatabaseManager {
	if logger == nil {
		logger = slog.Default()
	}
	return &SharedDatabaseManager{
		postgres: postgres,
		logger:   logger.With("component", "shared_database_manager"),
	}
}

// Postgres returns the PostgreSQL pool wrapper.
func (m *SharedDatabaseManager) Postgres() *SharedPostgresPool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.postgres
}

// CheckHealth queries connectivity for the configured PostgreSQL database.
func (m *SharedDatabaseManager) CheckHealth(ctx context.Context) DatabaseHealthStatus {
	status := DatabaseHealthStatus{
		PostgresHealthy: true,
	}

	if m.postgres != nil {
		if err := m.postgres.Ping(ctx); err != nil {
			status.PostgresHealthy = false
			status.PostgresError = err.Error()
		}
	} else {
		status.PostgresHealthy = false
		status.PostgresError = "postgres pool not configured"
	}

	return status
}

// Close terminates all active database connections cleanly.
func (m *SharedDatabaseManager) Close() {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.postgres != nil {
		m.postgres.Close()
	}
	m.logger.Info("Shared databases shut down cleanly")
}
