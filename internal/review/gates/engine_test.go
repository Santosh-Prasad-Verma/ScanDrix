package gates_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/review/gates"
	"github.com/scandrix/backend/pkg/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubGatePub struct {
	calls     int
	lastInput gates.GateInput
	lastSum   gates.GateEvaluationSummary
}

func (s *stubGatePub) PublishGateCheck(_ context.Context, in gates.GateInput, sum gates.GateEvaluationSummary) error {
	s.calls++
	s.lastInput = in
	s.lastSum = sum
	return nil
}

func intPtr(v int) *int           { return &v }
func floatPtr(v float64) *float64 { return &v }
func boolPtr(v bool) *bool        { return &v }

func TestGateEngine_ModesAndUnmergedPROverrideHardening(t *testing.T) {
	store := gates.NewMemGateStore()
	pub := &stubGatePub{}
	eng := gates.NewEngine(store, pub)

	wsID := uuid.New()
	protected := gates.GatePolicyConfig{
		Enabled:                 true,
		Mode:                    gates.ModeEnforce,
		FromProtectedBranch:     true,
		MaxCritical:             intPtr(0),
		BlockUnresolvedThreads:  true,
		MaxBlastRadiusScore:     floatPtr(0.75),
		RequireLinkedTicket:     true,
		RequireSandboxTestsPass: true,
	}

	// Unmerged PR tries to downgrade enforce -> dry-run and raise max_critical=99 -> blocked!
	maliciousPR := &gates.GatePolicyConfig{
		Enabled:             false,
		Mode:                gates.ModeDryRun,
		FromProtectedBranch: false,
		MaxCritical:         intPtr(99),
	}

	sum, err := eng.EvaluateAndPublish(context.Background(), protected, maliciousPR, gates.GateInput{
		WorkspaceID:            wsID,
		RepositoryID:           "repo-1",
		RepoNamespace:          "acme/app",
		Provider:               models.ProviderGitHub,
		PullNumber:             42,
		HeadSHA:                "deadbeef123",
		Findings:               []models.CodeFinding{{Severity: models.SeverityCritical, Title: "SQLi"}},
		UnresolvedThreadsCount: intPtr(1),
		BlastRadiusImpactScore: floatPtr(0.90),
		LinkedTicketKeys:       nil,
		SandboxTestsExecuted:   true,
		SandboxTestsPassed:     boolPtr(false),
	})
	require.NoError(t, err)
	assert.Equal(t, gates.ModeEnforce, sum.Mode)
	assert.Equal(t, gates.StatusFail, sum.OverallStatus)
	assert.Equal(t, "failure", sum.CheckConclusion)
	assert.True(t, sum.ShouldBlockMerge)
	assert.NotEmpty(t, sum.SecurityWarnings)
	assert.Equal(t, 1, pub.calls)

	persisted, err := store.ListGateEvaluations(context.Background(), wsID, "repo-1", 42)
	require.NoError(t, err)
	assert.Len(t, persisted, 5)
}

func TestGateEngine_WarnAndDryRunNonBlockingWithHonestSkipped(t *testing.T) {
	eng := gates.NewEngine(gates.NewMemGateStore(), nil)
	wsID := uuid.New()

	warnPolicy := gates.GatePolicyConfig{
		Enabled:                true,
		Mode:                   gates.ModeWarn,
		FromProtectedBranch:    true,
		MaxCritical:            intPtr(0),
		MaxBlastRadiusScore:    floatPtr(0.50),
		BlockUnresolvedThreads: true,
	}

	// Absent metrics report StatusSkipped + Unavailable entries (never substituted with 0).
	sum := eng.Evaluate(warnPolicy, gates.GateInput{
		WorkspaceID:  wsID,
		RepositoryID: "repo-1",
		PullNumber:   8,
		Findings:     []models.CodeFinding{{Severity: models.SeverityCritical, Title: "Auth bypass"}},
	})
	assert.False(t, sum.ShouldBlockMerge)
	assert.Equal(t, "neutral", sum.CheckConclusion)
	assert.Contains(t, sum.Unavailable, "unresolved_threads:no_data_source")
	assert.Contains(t, sum.Unavailable, "blast_radius:insufficient_data")
}
