// ═══════════════════════════════════════════════════════════════
// ScanDrix AI - Enterprise Code Review Platform
// Copyright (c) 2026 ScanDrix AI.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).
// ═══════════════════════════════════════════════════════════════

package mcp_manager_test

import (
	"crypto/rand"
	"encoding/hex"
)

// generateRandomTestKey generates an ephemeral, cryptographically secure 32-byte key for in-memory testing.
func generateRandomTestKey() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
