// Copyright (c) ScanDrix Authors. All rights reserved.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package behavior

import (
	"fmt"
	"regexp"
	"strings"
	"sync"
)

const (
	// DefaultBehaviorTokenBudget caps the dedicated behavior & caller impact pass.
	DefaultBehaviorTokenBudget int64 = 12000
	// MaxBehaviorReportBytes bounds rendered behavior markdown size.
	MaxBehaviorReportBytes = 128 * 1024
)

var (
	observationCitationRe = regexp.MustCompile(`\[\[(obs-[0-9]+)\]\]`)
	malformedCitationRe   = regexp.MustCompile(`\[\[obs-`)
)

// ExtractCitedObservations returns unique observation IDs referenced via [[obs-NNNNNN]].
func ExtractCitedObservations(markdown string) []string {
	matches := observationCitationRe.FindAllStringSubmatch(markdown, -1)
	seen := make(map[string]bool, len(matches))
	ids := make([]string, 0, len(matches))
	for _, m := range matches {
		id := m[1]
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	return ids
}

// ValidateCitations ensures markdown is non-empty within limits, DeclaredCompletion is canonical,
// and every [[obs-NNNNNN]] citation corresponds to a recorded grounded observation.
func ValidateCitations(markdown, declaredCompletion string, observations []ObservationRecord) ([]string, error) {
	trimmed := strings.TrimSpace(markdown)
	if trimmed == "" || len(trimmed) > MaxBehaviorReportBytes {
		return nil, fmt.Errorf("behavior summary markdown must be non-empty and <= %d bytes", MaxBehaviorReportBytes)
	}
	switch strings.ToLower(strings.TrimSpace(declaredCompletion)) {
	case "", "complete", "partial", "unknown":
	default:
		return nil, fmt.Errorf("declaredCompletion must be complete, partial, or unknown; got %q", declaredCompletion)
	}

	strippedValid := observationCitationRe.ReplaceAllString(trimmed, "")
	if malformedCitationRe.MatchString(strippedValid) {
		return nil, fmt.Errorf("malformed observation citation; expected [[obs-000001]] format")
	}

	validSet := make(map[string]bool, len(observations))
	for _, obs := range observations {
		if obs.ID != "" {
			validSet[obs.ID] = true
		}
	}

	cited := ExtractCitedObservations(trimmed)
	for _, id := range cited {
		if !validSet[id] {
			return nil, fmt.Errorf("cited observation %q does not exist in grounded observation store", id)
		}
	}
	return cited, nil
}

// RequestBudget tracks token expenditure for the behavior pass so it stays independent from defect hunters.
type RequestBudget struct {
	mu    sync.Mutex
	limit int64
	used  int64
}

// NewRequestBudget constructs a bounded token budget; non-positive limits use DefaultBehaviorTokenBudget.
func NewRequestBudget(limit int64) *RequestBudget {
	if limit <= 0 {
		limit = DefaultBehaviorTokenBudget
	}
	return &RequestBudget{limit: limit}
}

// EstimateTokens approximates token count conservatively (1 token ~ 4 bytes).
func EstimateTokens(s string) int64 {
	if len(s) == 0 {
		return 0
	}
	return int64((len(s) + 3) / 4)
}

// CanAfford reports whether an operation estimated at tokens fits inside remaining budget.
func (b *RequestBudget) CanAfford(estimated int64) bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.used+estimated <= b.limit
}

// Consume adds actual token spend against the budget.
func (b *RequestBudget) Consume(inputTokens, outputTokens int64) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if inputTokens > 0 {
		b.used += inputTokens
	}
	if outputTokens > 0 {
		b.used += outputTokens
	}
}

// Used returns total consumed tokens so far.
func (b *RequestBudget) Used() int64 {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.used
}

// Remaining returns remaining token capacity (>= 0).
func (b *RequestBudget) Remaining() int64 {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.used >= b.limit {
		return 0
	}
	return b.limit - b.used
}
