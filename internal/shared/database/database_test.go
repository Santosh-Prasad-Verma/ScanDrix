// ═══════════════════════════════════════════════════════════════
// ScanDrix AI - Enterprise Shared Database Module
// Copyright (c) 2026 ScanDrix AI.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).
// ═══════════════════════════════════════════════════════════════

package database

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDefaultSharedPostgresOptions(t *testing.T) {
	opts := DefaultSharedPostgresOptions()
	assert.NotEmpty(t, opts.URL)
	assert.Greater(t, opts.PoolSize, 0)
	assert.Greater(t, opts.MinConnections, 0)
	assert.Equal(t, 1*time.Hour, opts.MaxConnLifetime)
	assert.Equal(t, 30*time.Minute, opts.MaxConnIdleTime)
}

func TestSharedDatabaseManager_CheckHealth(t *testing.T) {
	ctx := context.Background()

	dbMgr := NewSharedDatabaseManager(nil, nil)
	require.NotNil(t, dbMgr)

	health := dbMgr.CheckHealth(ctx)
	assert.False(t, health.PostgresHealthy) // Not configured
	assert.Equal(t, "postgres pool not configured", health.PostgresError)

	dbMgr.Close()
}
