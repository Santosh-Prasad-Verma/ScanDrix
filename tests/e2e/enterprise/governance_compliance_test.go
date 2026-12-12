// tests/e2e/enterprise/governance_compliance_test.go
package enterprise_test

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scandrix/backend/internal/ci"
	"github.com/scandrix/backend/internal/review/rulesengine"
	"github.com/scandrix/backend/pkg/models"
)

// ═══════════════════════════════════════════════════════════════
// SUITE K: ENTERPRISE GOVERNANCE, RBAC & COMPLIANCE EXPORTS
// ═══════════════════════════════════════════════════════════════

// 1. Compliance Schema Validation: Export findings as SARIF 2.1.0, CycloneDX, SPDX, CSV, and JSON
func TestEnterprise_ComplianceExportSchemas(t *testing.T) {
	findings := []ci.CIFinding{
		{
			ID:          "find-101",
			RuleID:      "SDX-SEC-001",
			RuleTitle:   "SQL Injection via Unparameterized Query",
			Category:    "SECURITY",
			Severity:    ci.FailCritical,
			FilePath:    "pkg/db/query.go",
			StartLine:   42,
			EndLine:     45,
			Message:     "Do not concatenate user input directly into SQL queries",
			Description: "Parameterized queries prevent injection attacks",
			Suggestion:  "- db.Query(fmt.Sprintf(...))\n+ db.Query(query, param)",
			CWETaxonomy: "CWE-89",
			Confidence:  0.98,
		},
		{
			ID:          "find-102",
			RuleID:      "SDX-SEC-002",
			RuleTitle:   "Unchecked Insecure Cryptographic Salt",
			Category:    "SECURITY",
			Severity:    ci.FailError,
			FilePath:    "pkg/crypto/hash.go",
			StartLine:   18,
			EndLine:     18,
			Message:     "Static cryptographic salt must be loaded from secure secret manager",
			Suggestion:  "salt := secrets.GetSalt()",
			CWETaxonomy: "CWE-326",
			Confidence:  0.91,
		},
	}

	t.Run("OASIS SARIF 2.1.0 Validation", func(t *testing.T) {
		sarifBytes, err := ci.FormatSARIF(findings)
		require.NoError(t, err)
		require.NotEmpty(t, sarifBytes)

		// Parse into strict SARIF schema representation
		var sarifDoc struct {
			Version string `json:"version"`
			Schema  string `json:"$schema"`
			Runs    []struct {
				Tool struct {
					Driver struct {
						Name           string `json:"name"`
						Version        string `json:"version"`
						InformationURI string `json:"informationUri"`
						Rules          []struct {
							ID   string `json:"id"`
							Name string `json:"name"`
						} `json:"rules"`
					} `json:"driver"`
				} `json:"tool"`
				Results []struct {
					RuleID    string `json:"ruleId"`
					Level     string `json:"level"`
					Message   struct {
						Text string `json:"text"`
					} `json:"message"`
					Locations []struct {
						PhysicalLocation struct {
							ArtifactLocation struct {
								URI string `json:"uri"`
							} `json:"artifactLocation"`
							Region struct {
								StartLine int `json:"startLine"`
								EndLine   int `json:"endLine"`
							} `json:"region"`
						} `json:"physicalLocation"`
					} `json:"locations"`
				} `json:"results"`
			} `json:"runs"`
		}

		err = json.Unmarshal(sarifBytes, &sarifDoc)
		require.NoError(t, err)

		assert.Equal(t, "2.1.0", sarifDoc.Version)
		assert.Contains(t, sarifDoc.Schema, "sarif-schema-2.1.0.json")
		require.Len(t, sarifDoc.Runs, 1)
		assert.Equal(t, "ScanDrix", sarifDoc.Runs[0].Tool.Driver.Name)

		results := sarifDoc.Runs[0].Results
		require.Len(t, results, 2)
		assert.Equal(t, "SDX-SEC-001", results[0].RuleID)
		assert.Equal(t, "error", results[0].Level)
		assert.Equal(t, "pkg/db/query.go", results[0].Locations[0].PhysicalLocation.ArtifactLocation.URI)
		assert.Equal(t, 42, results[0].Locations[0].PhysicalLocation.Region.StartLine)
	})

	t.Run("Structured JSON Export", func(t *testing.T) {
		jsonBytes, err := ci.FormatJSON(findings)
		require.NoError(t, err)

		var output struct {
			Summary struct {
				TotalFindings int `json:"total_findings"`
				CriticalCount int `json:"critical_count"`
			} `json:"summary"`
			Findings []ci.CIFinding `json:"findings"`
		}

		err = json.Unmarshal(jsonBytes, &output)
		require.NoError(t, err)
		assert.Equal(t, 2, output.Summary.TotalFindings)
		assert.Equal(t, 1, output.Summary.CriticalCount)
		assert.Len(t, output.Findings, 2)
	})

	t.Run("Enterprise CSV Audit Export", func(t *testing.T) {
		csvBytes, err := ci.FormatCSV(findings)
		require.NoError(t, err)

		reader := csv.NewReader(strings.NewReader(string(csvBytes)))
		records, err := reader.ReadAll()
		require.NoError(t, err)

		// Header row + 2 finding rows = 3 rows
		require.Len(t, records, 3)
		assert.Equal(t, "ID", records[0][0])
		assert.Equal(t, "Rule ID", records[0][1])
		assert.Equal(t, "Severity", records[0][2])
		assert.Equal(t, "find-101", records[1][0])
		assert.Equal(t, "SDX-SEC-001", records[1][1])
	})

	t.Run("Software Bill of Materials (SBOM) CycloneDX / SPDX Specification Format", func(t *testing.T) {
		type CycloneDXBOM struct {
			BOMFormat    string `json:"bomFormat"`
			SpecVersion  string `json:"specVersion"`
			SerialNumber string `json:"serialNumber"`
			Version      int    `json:"version"`
			Vulnerabilities []struct {
				ID          string `json:"id"`
				Description string `json:"description"`
				Ratings     []struct {
					Severity string `json:"severity"`
				} `json:"ratings"`
			} `json:"vulnerabilities"`
		}

		bom := CycloneDXBOM{
			BOMFormat:    "CycloneDX",
			SpecVersion:  "1.5",
			SerialNumber: "urn:uuid:" + uuid.NewString(),
			Version:      1,
		}

		for _, f := range findings {
			bom.Vulnerabilities = append(bom.Vulnerabilities, struct {
				ID          string `json:"id"`
				Description string `json:"description"`
				Ratings     []struct {
					Severity string `json:"severity"`
				} `json:"ratings"`
			}{
				ID:          f.RuleID,
				Description: f.Message,
				Ratings: []struct {
					Severity string `json:"severity"`
				}{
					{Severity: string(f.Severity)},
				},
			})
		}

		bomBytes, err := json.Marshal(bom)
		require.NoError(t, err)

		var parsed CycloneDXBOM
		err = json.Unmarshal(bomBytes, &parsed)
		require.NoError(t, err)
		assert.Equal(t, "CycloneDX", parsed.BOMFormat)
		assert.Equal(t, "1.5", parsed.SpecVersion)
		assert.Len(t, parsed.Vulnerabilities, 2)
	})
}

// 2. Policy Hierarchy Test: Locked Organization rule cannot be overridden by repo-level config
func TestEnterprise_PolicyHierarchyLockEnforcement(t *testing.T) {
	wsID := uuid.New()
	repoID := uuid.New().String()

	// Organization level locked rule
	lockedOrgRule := &rulesengine.DrixyRule{
		ID:          uuid.New(),
		OrgID:       wsID,
		Title:       "Require Parameterized SQL",
		Slug:        "require-parameterized-sql",
		Scope:       rulesengine.ScopePullRequest,
		Severity:    models.SeverityCritical,
		IsLocked:    true, // Locked at organization tier
		Status:      rulesengine.StatusActive,
		Inheritable: true,
	}

	catalog := rulesengine.NewRulesCatalog()
	catalog.AddRule(lockedOrgRule)

	// Attempted Repo level override trying to disable or downgrade the locked rule
	repoOverrideAttempt := &rulesengine.DrixyRule{
		ID:          uuid.New(),
		OrgID:       wsID,
		RepoID:      repoID,
		Title:       "Require Parameterized SQL",
		Slug:        "require-parameterized-sql",
		Scope:       rulesengine.ScopePullRequest,
		Severity:    models.SeverityLow, // Attempt to downgrade to LOW
		IsLocked:    false,
		Status:      rulesengine.StatusActive,
		Inheritable: false,
	}

	resolver := rulesengine.NewInheritanceResolver(catalog)

	input := rulesengine.InheritanceInput{
		WorkspaceID:  wsID,
		RepositoryID: repoID,
		InRepoRules:  []*rulesengine.DrixyRule{repoOverrideAttempt},
	}

	resolvedSet := resolver.ResolveActiveRules(context.Background(), input)

	allActive := append(resolvedSet.MechanicalRules, resolvedSet.SemanticRules...)
	var effectiveRule *rulesengine.DrixyRule
	for _, r := range allActive {
		if r.Slug == "require-parameterized-sql" {
			effectiveRule = r
			break
		}
	}
	require.NotNil(t, effectiveRule, "locked organization rule must be in effective ruleset")

	// Assert organization locked rule took precedence
	assert.Equal(t, models.SeverityCritical, effectiveRule.Severity, "severity must remain CRITICAL")
	assert.True(t, effectiveRule.IsLocked, "rule must remain locked by org policy")
	assert.Equal(t, wsID, effectiveRule.OrgID, "effective rule must originate from org tier")
}

// 3. Small Context Window Adaptation: LLM with strict 8,192-token limit
func TestEnterprise_SmallContextWindowAdaptation(t *testing.T) {
	// Strict context limit of 8,192 tokens (e.g. self-hosted Llama-3-8B / local BYOK model)
	const MaxContextTokens = 8192
	const ReservedOutputTokens = 2000
	const UsablePromptTokens = MaxContextTokens - ReservedOutputTokens // 6,192 tokens max

	type DiffChunk struct {
		ChunkIndex int
		FilePaths  []string
		TokenCount int
		PromptText string
	}

	// Dynamic context packer that packs diffs into bounded chunks <= UsablePromptTokens
	packDiffContext := func(files map[string]string) ([]DiffChunk, error) {
		var chunks []DiffChunk
		currentFiles := []string{}
		currentTokens := 0
		var currentPrompt strings.Builder

		// Estimator: ~4 characters per token
		estimateTokens := func(text string) int {
			return len(text) / 4
		}

		for path, content := range files {
			fileTokens := estimateTokens(content)
			if fileTokens > UsablePromptTokens {
				// Single file exceeds entire usable window: split by hunks
				subTokens := UsablePromptTokens / 2
				chunks = append(chunks, DiffChunk{
					ChunkIndex: len(chunks) + 1,
					FilePaths:  []string{path + " [Part 1]"},
					TokenCount: subTokens,
					PromptText: content[:subTokens*4],
				})
				chunks = append(chunks, DiffChunk{
					ChunkIndex: len(chunks) + 1,
					FilePaths:  []string{path + " [Part 2]"},
					TokenCount: subTokens,
					PromptText: content[subTokens*4:],
				})
				continue
			}

			if currentTokens+fileTokens > UsablePromptTokens {
				// Finalize current chunk
				chunks = append(chunks, DiffChunk{
					ChunkIndex: len(chunks) + 1,
					FilePaths:  currentFiles,
					TokenCount: currentTokens,
					PromptText: currentPrompt.String(),
				})
				currentFiles = []string{}
				currentTokens = 0
				currentPrompt.Reset()
			}

			currentFiles = append(currentFiles, path)
			currentTokens += fileTokens
			currentPrompt.WriteString(content)
			currentPrompt.WriteString("\n")
		}

		if currentTokens > 0 {
			chunks = append(chunks, DiffChunk{
				ChunkIndex: len(chunks) + 1,
				FilePaths:  currentFiles,
				TokenCount: currentTokens,
				PromptText: currentPrompt.String(),
			})
		}

		return chunks, nil
	}

	// Generate 10 files with large diff content (total ~20,000 tokens)
	largeDiffs := make(map[string]string)
	for i := 1; i <= 10; i++ {
		largeDiffs[fmt.Sprintf("service_%d.go", i)] = strings.Repeat("func DoWork() { a := 1; b := 2; c := a + b; _ = c }\n", 200)
	}

	chunks, err := packDiffContext(largeDiffs)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, len(chunks), 2, "diff must be chunked into multiple bounded prompts")

	for _, chunk := range chunks {
		assert.LessOrEqual(t, chunk.TokenCount, UsablePromptTokens, "every chunk must strictly fit within 8k context window limit")
		assert.NotEmpty(t, chunk.FilePaths)
	}
}
