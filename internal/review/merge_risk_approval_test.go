package review

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/review/gates"
	"github.com/scandrix/backend/pkg/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEvaluateMergeRiskAnd5GateApprovals(t *testing.T) {
	ctx := context.Background()
	wsID := uuid.New()

	policy := MergeRiskPolicyConfig{
		Enabled:            true,
		AutoApproveEnabled: true,
		MaxAutoApproveRisk: RiskMedium,
		Overrides: []MergeRiskOverrideRule{
			{
				Name:             "payments-strict-lock",
				Team:             "backend-payments",
				Paths:            []string{"payments/**"},
				MinimumRisk:      RiskHigh,
				MaxAllowedRisk:   RiskLow,
				BlockAutoApprove: true,
			},
		},
	}

	// 1. Clean low-risk UI change -> P0-00 kill switch + unverified sandbox withhold APPROVE!
	cleanIn := MergeRiskInput{
		WorkspaceID:  wsID,
		HeadSHA:      "sha-ui-1",
		ChangedFiles: []string{"web/components/Button.tsx"},
	}
	cleanRisk, err := EvaluateMergeRisk(ctx, cleanIn, policy, nil, nil)
	require.NoError(t, err)
	assert.Equal(t, RiskLow, cleanRisk.RiskLevel)
	cleanApproval, err := EvaluateAutoApproval5Gates(ctx, cleanIn, policy, cleanRisk, nil)
	require.NoError(t, err)
	assert.Equal(t, ActionWithheld, cleanApproval.Action)
	assert.NotEqual(t, ActionApprove, cleanApproval.Action)
	assert.Contains(t, cleanApproval.WithheldReason, "kill switch")

	// 2. Prior blocking review cleared (even with SandboxTestsPassed=true) -> P0-00 still blocks DISMISS/APPROVE!
	passed := true
	dismissIn := cleanIn
	dismissIn.PriorBlockingRevID = 777
	dismissIn.SandboxTestsPassed = &passed
	dismissApproval, err := EvaluateAutoApproval5Gates(ctx, dismissIn, policy, cleanRisk, nil)
	require.NoError(t, err)
	assert.Equal(t, ActionWithheld, dismissApproval.Action)
	assert.NotEqual(t, ActionDismiss, dismissApproval.Action)
	assert.NotEqual(t, ActionApprove, dismissApproval.Action)

	// 2b. Unverified (SandboxUnavailable=true or SandboxTestsPassed=nil) always fails Gate 3 (fail-closed).
	unverifiedIn := cleanIn
	unverifiedIn.SandboxUnavailable = true
	unverifiedApproval, err := EvaluateAutoApproval5Gates(ctx, unverifiedIn, policy, cleanRisk, nil)
	require.NoError(t, err)
	assert.Equal(t, ActionWithheld, unverifiedApproval.Action)
	require.GreaterOrEqual(t, len(unverifiedApproval.Gates), 3)
	assert.False(t, unverifiedApproval.Gates[2].Passed, "Gate 3 must fail when SandboxUnavailable=true")
	assert.False(t, cleanApproval.Gates[2].Passed, "Gate 3 must fail closed when SandboxTestsPassed=nil")

	// 3. Team + path strictest override matched -> Automatic approval withheld!
	overrideIn := MergeRiskInput{
		WorkspaceID:  wsID,
		HeadSHA:      "sha-pay-1",
		AuthorTeams:  []string{"backend-payments"},
		ChangedFiles: []string{"payments/stripe_webhook.go"},
	}
	ovRisk, err := EvaluateMergeRisk(ctx, overrideIn, policy, nil, nil)
	require.NoError(t, err)
	assert.Equal(t, RiskHigh, ovRisk.RiskLevel)
	assert.True(t, ovRisk.OverrideBlocksAuto)
	ovApproval, err := EvaluateAutoApproval5Gates(ctx, overrideIn, policy, ovRisk, nil)
	require.NoError(t, err)
	assert.Equal(t, ActionWithheld, ovApproval.Action)
	assert.Contains(t, ovApproval.WithheldReason, "Automatic approval withheld")

	// 4. Truncated file list fails closed when overrides exist!
	truncIn := MergeRiskInput{
		WorkspaceID:       wsID,
		HeadSHA:           "sha-trunc-1",
		FileListTruncated: true,
		ChangedFiles:      []string{"README.md"},
	}
	truncRisk, err := EvaluateMergeRisk(ctx, truncIn, policy, nil, nil)
	require.NoError(t, err)
	assert.Equal(t, RiskCritical, truncRisk.RiskLevel)
	assert.Equal(t, "changed_file_list_truncated_override_safety", truncRisk.FailClosedReason)
	truncApproval, err := EvaluateAutoApproval5Gates(ctx, truncIn, policy, truncRisk, nil)
	require.NoError(t, err)
	assert.Equal(t, ActionWithheld, truncApproval.Action)

	// 5. Critical finding -> REQUEST_CHANGES
	critIn := cleanIn
	critIn.Findings = []models.CodeFinding{{Severity: models.SeverityCritical, Title: "SQL Injection"}}
	critRisk, err := EvaluateMergeRisk(ctx, critIn, policy, nil, nil)
	require.NoError(t, err)
	assert.Equal(t, RiskCritical, critRisk.RiskLevel)
	critApproval, err := EvaluateAutoApproval5Gates(ctx, critIn, policy, critRisk, nil)
	require.NoError(t, err)
	assert.Equal(t, ActionRequestChanges, critApproval.Action)

	// 6. Enforced custom check error -> REQUEST_CHANGES
	chkIn := cleanIn
	chkIn.CustomCheckResults = []gates.CustomCheckResult{{Name: "SOC2", CheckRunName: "Check / SOC2", Mode: gates.ModeEnforce, Status: gates.CustomCheckError}}
	chkRisk, err := EvaluateMergeRisk(ctx, chkIn, policy, nil, nil)
	require.NoError(t, err)
	chkApproval, err := EvaluateAutoApproval5Gates(ctx, chkIn, policy, chkRisk, nil)
	require.NoError(t, err)
	assert.Equal(t, ActionRequestChanges, chkApproval.Action)
}
