// ScanDrix AI - Enterprise Multi-Agent Code Review Platform
// Copyright (c) 2026 ScanDrix Authors. All rights reserved.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).
// Domain: scandrix.dev

package orchestrator

import (
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/pkg/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSemanticDeduplicator_DeduplicateFindings(t *testing.T) {
	dedup := NewSemanticDeduplicator(nil)

	// Two findings reporting the same nil pointer dereference on lines 15-18
	f1 := AgentFinding{
		ID:          uuid.New(),
		AgentName:   "bug",
		FilePath:    "internal/service.go",
		StartLine:   15,
		EndLine:     18,
		Severity:    models.SeverityHigh,
		Title:       "Potential nil pointer dereference on user pointer",
		Description: "The user variable is dereferenced before checking if it is nil.",
		Remediation: "if user == nil { return nil }",
		Blocking:    true,
	}

	f2 := AgentFinding{
		ID:          uuid.New(),
		AgentName:   "security",
		FilePath:    "internal/service.go",
		StartLine:   16,
		EndLine:     19,
		Severity:    models.SeverityCritical, // Security upgraded severity
		Title:       "Unchecked pointer dereference in user handler",
		Description: "Dereferencing user pointer without validation can cause panic DoS.",
		Remediation: "if user == nil { return errors.New(\"unauthorized\") }",
		Blocking:    true,
	}

	// Completely unrelated finding in another file
	f3 := AgentFinding{
		ID:          uuid.New(),
		AgentName:   "performance",
		FilePath:    "internal/query.go",
		StartLine:   50,
		EndLine:     55,
		Severity:    models.SeverityMedium,
		Title:       "N+1 SQL query inside loop",
		Description: "LoadUsers is called on each iteration of the order items loop.",
	}

	findings := []AgentFinding{f1, f2, f3}
	deduped, dropped := dedup.DeduplicateFindings(findings)

	require.Len(t, deduped, 2)
	assert.Equal(t, 1, dropped)

	// Check that the merged finding preserved Critical severity from security agent
	var mergedFinding AgentFinding
	for _, f := range deduped {
		if f.FilePath == "internal/service.go" {
			mergedFinding = f
		}
	}
	assert.Equal(t, models.SeverityCritical, mergedFinding.Severity)
	assert.True(t, mergedFinding.Blocking)
	assert.Equal(t, 15, mergedFinding.StartLine)
	assert.Equal(t, 19, mergedFinding.EndLine)
	assert.Contains(t, mergedFinding.ContributingAgents, "bug")
	assert.Contains(t, mergedFinding.ContributingAgents, "security")
}

type staticEmbedder map[string][]float64

func (e staticEmbedder) Embed(text string) ([]float64, error) {
	for k, v := range e {
		if len(k) > 0 && len(text) >= len(k) && text[:len(k)] == k {
			return v, nil
		}
	}
	return []float64{1, 0}, nil
}

func TestSemanticDeduplicator_CrossStreamAnalyzerAndNarrowestSpan(t *testing.T) {
	ruleID := uuid.New()
	cfg := DefaultSemanticDedupConfig()
	cfg.CrossStream = true
	cfg.PreferSpecific = true

	// Cross-stream: rule/analyzer finding vs LLM prose with overlapping lines must NOT cheap-lexical merge.
	dedup := NewSemanticDeduplicator(nil, cfg)
	res, dropped := dedup.DeduplicateFindings([]AgentFinding{
		{ID: uuid.New(), RuleID: &ruleID, AgentName: "drixy_rules", FilePath: "a.go", StartLine: 10, EndLine: 12, Severity: models.SeverityHigh, Title: "Missing guard check", Description: "Missing guard check on user"},
		{ID: uuid.New(), AgentName: "bug", FilePath: "a.go", StartLine: 10, EndLine: 12, Severity: models.SeverityMedium, Title: "Missing guard check", Description: "Missing guard check on user"},
	})
	assert.Equal(t, 0, dropped)
	assert.Len(t, res, 2)

	// Same stream + PreferSpecific keeps narrowest span (22-24 inside 10-40).
	dedupNarrow := NewSemanticDeduplicator(nil, SemanticDedupConfig{
		ContentThreshold: 0.5,
		LineDistanceMax:  15,
		PreferSpecific:   true,
	})
	narrowRes, narrowDropped := dedupNarrow.DeduplicateFindings([]AgentFinding{
		{ID: uuid.New(), AgentName: "bug", FilePath: "a.go", StartLine: 10, EndLine: 40, Severity: models.SeverityMedium, Title: "Nil deref in handler", Description: "user dereferenced without nil check"},
		{ID: uuid.New(), AgentName: "security", FilePath: "a.go", StartLine: 22, EndLine: 24, Severity: models.SeverityHigh, Title: "Nil deref in handler", Description: "user dereferenced without nil check"},
	})
	require.Len(t, narrowRes, 1)
	assert.Equal(t, 1, narrowDropped)
	assert.Equal(t, 22, narrowRes[0].StartLine)
	assert.Equal(t, 24, narrowRes[0].EndLine)

	// Ambiguous embedding band invokes pairwise LLM tiebreaker, and analyzer always wins merge.
	emb := staticEmbedder{
		"Analyzer rule": {1.0, 0.0},
		"LLM note":      {0.86, 0.51}, // cosine ~ 0.86 in [0.82, 0.92)
	}
	tieCalled := false
	dedupTier3 := NewSemanticDeduplicator(emb, SemanticDedupConfig{
		ContentThreshold: 0.95,
		EmbeddingLow:     0.82,
		EmbeddingHigh:    0.92,
		LineDistanceMax:  10,
		CrossStream:      true,
		PreferSpecific:   true,
	}).WithTiebreaker(func(_, _ AgentFinding) bool {
		tieCalled = true
		return true
	})
	tierRes, tierDrop := dedupTier3.DeduplicateFindings([]AgentFinding{
		{ID: uuid.New(), AgentName: "bug", FilePath: "b.go", StartLine: 5, EndLine: 15, Severity: models.SeverityLow, Title: "LLM note", Description: "something vague"},
		{ID: uuid.New(), RuleID: &ruleID, AgentName: "analyzer:semgrep", FilePath: "b.go", StartLine: 8, EndLine: 9, Severity: models.SeverityHigh, Title: "Analyzer rule", Description: "exact rule finding"},
	})
	assert.True(t, tieCalled)
	require.Len(t, tierRes, 1)
	assert.Equal(t, 1, tierDrop)
	assert.Equal(t, "analyzer:semgrep", tierRes[0].AgentName)
	assert.Equal(t, 8, tierRes[0].StartLine)
	assert.Equal(t, 9, tierRes[0].EndLine)
}
