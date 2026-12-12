// Copyright (c) ScanDrix Authors. All rights reserved.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package scan

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRepoCoverageLedger_ValidationAndTransitions(t *testing.T) {
	ledger := NewRepoCoverageLedger("https://github.com/acme/repo.git")
	assert.Equal(t, "github.com/acme/repo", ledger.TargetKey)

	// ruled_out requires concrete evidence
	_, err := ledger.Record(CoverageEntry{
		Surface:  "internal/auth/login.go",
		RiskArea: "auth_boundary",
		Outcome:  OutcomeRuledOut,
	})
	require.Error(t, err)

	// Record needs_follow_up with evidence
	id, err := ledger.Record(CoverageEntry{
		Surface:  "internal/auth/login.go",
		RiskArea: "auth_boundary",
		FilePath: "internal/auth/login.go",
		FileSHA:  "sha-1",
		Outcome:  OutcomeNeedsFollowUp,
		Evidence: "LLM budget limit reached before audit",
		ScanID:   "scan-1",
	})
	require.NoError(t, err)
	require.NotEmpty(t, id)

	// Duplicate Record rejects with guidance
	_, err = ledger.Record(CoverageEntry{
		Surface:  "internal/auth/login.go",
		RiskArea: "auth_boundary",
		Outcome:  OutcomeNoIssueFound,
	})
	require.Error(t, err)

	// Update preserves transition history
	require.NoError(t, ledger.Update(id, OutcomeRuledOut, "Verified argon2id + constant-time comparison", "scan-2", "sha-1", 0))
	entry := ledger.Entries[id]
	require.Len(t, entry.History, 1)
	assert.Equal(t, OutcomeNeedsFollowUp, entry.History[0].Outcome)
	assert.Equal(t, OutcomeRuledOut, entry.Outcome)
}

func TestRepoCoverageLedger_IncrementalSelectionPrioritizesRiskAndFollowUp(t *testing.T) {
	ledger := NewRepoCoverageLedger("acme/repo")
	_, err := ledger.RecordOrUpdate(CoverageEntry{
		Surface:  "a_already_clean.go",
		RiskArea: "application_code",
		FilePath: "a_already_clean.go",
		FileSHA:  "sha-clean",
		Outcome:  OutcomeNoIssueFound,
	})
	require.NoError(t, err)

	_, err = ledger.RecordOrUpdate(CoverageEntry{
		Surface:  "b_changed.go",
		RiskArea: "data_and_crypto",
		FilePath: "b_changed.go",
		FileSHA:  "sha-old",
		Outcome:  OutcomeNoIssueFound,
	})
	require.NoError(t, err)

	_, err = ledger.RecordOrUpdate(CoverageEntry{
		Surface:  "z_followup.go",
		RiskArea: "auth_boundary",
		FilePath: "z_followup.go",
		FileSHA:  "sha-f1",
		Outcome:  OutcomeNeedsFollowUp,
		Evidence: "batch timed out",
	})
	require.NoError(t, err)

	tree := []RepoFileCandidate{
		{Path: "a_already_clean.go", BlobSHA: "sha-clean"},
		{Path: "b_changed.go", BlobSHA: "sha-new"},
		{Path: "internal/api/controllers/auth_controller.go", BlobSHA: "sha-new-auth"},
		{Path: "internal/util/helpers_test.go", BlobSHA: "sha-test"},
		{Path: "z_followup.go", BlobSHA: "sha-f1"},
	}

	plan := ledger.SelectNextScanCandidates(tree, 3, false)
	require.Len(t, plan.Selected, 3)
	assert.Equal(t, 5, plan.TotalCodeFiles)
	assert.Equal(t, 1, plan.CoveredBefore)
	assert.Equal(t, 1, plan.FollowUpSelected)
	assert.Equal(t, 1, plan.StaleChangedSelected)
	assert.Equal(t, 1, plan.UncoveredSelected)
	assert.Equal(t, 1, plan.PendingAfterLimit)

	// Selected order: follow_up -> changed SHA -> highest-risk uncovered (auth_controller.go before helpers_test.go)
	assert.Equal(t, "z_followup.go", plan.Selected[0].Path)
	assert.Equal(t, "b_changed.go", plan.Selected[1].Path)
	assert.Equal(t, "internal/api/controllers/auth_controller.go", plan.Selected[2].Path)
}
