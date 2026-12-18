// Copyright (c) ScanDrix Authors. All rights reserved.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package verifier

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSynthesizeGoReproTest_ExecutesRealProofOfBugAndProofOfFix(t *testing.T) {
	dir := t.TempDir()
	sb := &realTempDirSandbox{id: uuid.New(), dir: dir}
	require.NoError(t, sb.WriteFile("go.mod", []byte("module example.com/synthpob\n\ngo 1.22\n")))

	vulnCode := `package proxy

import (
	"errors"
	"strings"
)

func ValidateTarget(raw string) error {
	if !strings.HasPrefix(raw, "http") {
		return errors.New("bad scheme")
	}
	return nil
}
`
	fixedSnippet := `	if !strings.HasPrefix(raw, "https://") || strings.Contains(raw, "169.254.169.254") {
		return errors.New("blocked SSRF target")
	}`
	existingSnippet := `	if !strings.HasPrefix(raw, "http") {
		return errors.New("bad scheme")
	}`

	require.NoError(t, sb.WriteFile("proxy/fetch.go", []byte(vulnCode)))

	patchedFull := ApplyPatchToSource(vulnCode, existingSnippet, fixedSnippet)
	assert.Contains(t, patchedFull, "package proxy")
	assert.Contains(t, patchedFull, "blocked SSRF target")

	finding := ExploitFinding{
		ID:             "synth-ssrf-1",
		Type:           VulnSSRF,
		FilePath:       "proxy/fetch.go",
		LineNumber:     9,
		VulnerableCode: existingSnippet,
		SuggestedFix:   patchedFull,
	}

	reproPath, reproCode, reproCmd, ok := SynthesizeReproTest(context.Background(), sb, finding)
	require.True(t, ok, "expected Go AST repro synthesizer to build isolated Proof-of-Bug test")
	assert.Equal(t, "proxy/scandrix_pob_synth_ssrf_1_test.go", reproPath)
	assert.Contains(t, reproCmd, "./proxy")

	finding.ReproTestPath = reproPath
	finding.ReproTestCode = reproCode
	finding.ReproCommand = reproCmd

	ev := NewExploitVerifier()
	report, err := ev.VerifyExploitAndFix(context.Background(), sb, finding)
	require.NoError(t, err)
	assert.Equal(t, "dynamic_repro", report.ProofMethod)
	assert.True(t, report.PreFixVulnerable)
	assert.True(t, report.CompilerPassed)
	assert.True(t, report.PostFixNeutralized)
	if assert.NotNil(t, report.ConfidenceScore) {
		assert.Equal(t, 1.0, *report.ConfidenceScore)
	}

	// Confirm original vulnerable file restored and generated test file cleaned up.
	origAfter, rErr := os.ReadFile(filepath.Join(dir, "proxy/fetch.go"))
	require.NoError(t, rErr)
	assert.Equal(t, vulnCode, string(origAfter))
	_, statErr := os.Stat(filepath.Join(dir, reproPath))
	assert.True(t, os.IsNotExist(statErr))
}
