package verifier_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/review/diff"
	"github.com/scandrix/backend/internal/review/verifier"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type spySolver struct {
	sleep  time.Duration
	status verifier.FormalStatus
	reason string
}

func (s *spySolver) ExecuteSolver(ctx context.Context, _ verifier.FormalEngine, _ string) (verifier.FormalStatus, string, error) {
	if s.sleep > 0 {
		select {
		case <-time.After(s.sleep):
		case <-ctx.Done():
			return verifier.FormalInconclusive, "solver_timeout_exceeded", ctx.Err()
		}
	}
	return s.status, s.reason, nil
}

func TestFormalVerifier_SelectiveTriggersAndTimeoutInconclusive(t *testing.T) {
	ctx := context.Background()
	wsID := uuid.New()
	revID := uuid.New()

	// 1. Ordinary diff without concurrency/lock/auth trigger -> skipped immediately
	fvSkip := verifier.NewFormalVerifier(nil, &spySolver{status: verifier.FormalProved}, 20*time.Second)
	ordinaryPatches := []*diff.FilePatch{
		{NewPath: "web/button.css", Hunks: []diff.Hunk{{Lines: []diff.DiffLine{
			{Type: diff.LineAddition, Content: ".btn { color: #111; }"},
		}}}},
	}
	runSkip, err := fvSkip.VerifyStage(ctx, wsID, revID, "acme/core", 10, "sha1", ordinaryPatches, nil)
	require.NoError(t, err)
	assert.Equal(t, verifier.FormalSkipped, runSkip.Status)
	assert.Equal(t, verifier.EngineNone, runSkip.VerifierEngine)

	// 2. Distributed lock trigger selects TLA+ and proves cleanly when solver succeeds
	lockPatches := []*diff.FilePatch{
		{NewPath: "internal/lock/coord.go", Hunks: []diff.Hunk{{Lines: []diff.DiffLine{
			{Type: diff.LineAddition, Content: "lease, err := coord.Acquire(ctx, key, owner, ttl)", NewLineNo: 42},
		}}}},
	}
	fvProve := verifier.NewFormalVerifier(nil, &spySolver{status: verifier.FormalProved, reason: "ok"}, 20*time.Second)
	runProved, err := fvProve.VerifyStage(ctx, wsID, revID, "acme/core", 11, "sha2", lockPatches, nil)
	require.NoError(t, err)
	assert.Equal(t, verifier.EngineTLAPlus, runProved.VerifierEngine)
	assert.Equal(t, verifier.FormalProved, runProved.Status)

	// 3. Auth state machine trigger selects Lean 4 & bounded timeout produces inconclusive (never blocks/fakes)
	authPatches := []*diff.FilePatch{
		{NewPath: "internal/auth/guard.go", Hunks: []diff.Hunk{{Lines: []diff.DiffLine{
			{Type: diff.LineAddition, Content: "RequirePolicy(policyEngine, ActionManage, ResourceBilling)", NewLineNo: 18},
		}}}},
	}
	fvTimeout := verifier.NewFormalVerifier(nil, &spySolver{sleep: 250 * time.Millisecond}, 15*time.Second).
		WithSolverTimeoutOverride(40 * time.Millisecond)
	runTO, err := fvTimeout.VerifyStage(ctx, wsID, revID, "acme/core", 12, "sha3", authPatches, nil)
	require.NoError(t, err)
	assert.Equal(t, verifier.EngineLean4, runTO.VerifierEngine)
	assert.Equal(t, verifier.FormalInconclusive, runTO.Status)
	assert.Equal(t, "solver_timeout_exceeded", runTO.Reason)
}
