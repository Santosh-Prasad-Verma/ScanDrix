// ═══════════════════════════════════════════════════════════════
// ScanDrix AI - Enterprise Code Review Platform
// Copyright (c) 2026 ScanDrix AI.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).
// ═══════════════════════════════════════════════════════════════

package dtos

import (
	"github.com/google/uuid"
)

// CreateOrUpdateParameterDTO holds payload for generic parameter updates.
type CreateOrUpdateParameterDTO struct {
	Key         string     `json:"key"`
	Value       any        `json:"value"`
	TeamID      *uuid.UUID `json:"teamId,omitempty"`
	Description string     `json:"description,omitempty"`
}

// FindByKeyQueryDTO parses key query.
type FindByKeyQueryDTO struct {
	Key    string     `json:"key"`
	TeamID *uuid.UUID `json:"teamId,omitempty"`
}
