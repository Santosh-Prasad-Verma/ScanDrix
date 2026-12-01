// ═══════════════════════════════════════════════════════════════
// ScanDrix AI - Enterprise Fine-Tuning Subsystem
// Copyright (c) 2026 ScanDrix AI.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).
// ═══════════════════════════════════════════════════════════════

package enums

// FineTuningType indicates the scope of fine-tuning analysis.
type FineTuningType string

const (
	FineTuningTypeGlobal     FineTuningType = "global"
	FineTuningTypeRepository FineTuningType = "repository"
)
