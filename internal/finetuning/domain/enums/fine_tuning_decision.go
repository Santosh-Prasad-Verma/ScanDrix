// ═══════════════════════════════════════════════════════════════
// ScanDrix AI - Enterprise Fine-Tuning Subsystem
// Copyright (c) 2026 ScanDrix AI.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).
// ═══════════════════════════════════════════════════════════════

package enums

// FineTuningDecision represents the retention decision for an AI code suggestion.
type FineTuningDecision string

const (
	DecisionKeep      FineTuningDecision = "KEEP"
	DecisionDiscard   FineTuningDecision = "DISCARD"
	DecisionUncertain FineTuningDecision = "UNCERTAIN"
)
