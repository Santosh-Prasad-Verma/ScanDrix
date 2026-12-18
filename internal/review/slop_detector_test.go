package review

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/review/diff"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type spyPRLabels struct {
	added   []string
	removed []string
}

func (s *spyPRLabels) AddPRLabels(_ context.Context, _, _ string, _ int, labels []string) error {
	s.added = append(s.added, labels...)
	return nil
}

func (s *spyPRLabels) RemovePRLabel(_ context.Context, _, _ string, _ int, label string) error {
	s.removed = append(s.removed, label)
	return nil
}

type fakeSlopStore struct {
	latest *SlopAssessment
}

func (f *fakeSlopStore) SaveAssessment(_ context.Context, a SlopAssessment) (*SlopAssessment, error) {
	cp := a
	f.latest = &cp
	return &cp, nil
}

func (f *fakeSlopStore) GetLatestForPR(_ context.Context, _ uuid.UUID, _ string, _ int) (*SlopAssessment, error) {
	return f.latest, nil
}

func TestEvaluateSlop_DetectsLowSignalDiffAndAutoClearsLabelOnCleanup(t *testing.T) {
	ctx := context.Background()
	store := &fakeSlopStore{}
	labels := &spyPRLabels{}

	badLines := make([]diff.DiffLine, 0, 35)
	badLines = append(badLines,
		diff.DiffLine{Type: diff.LineAddition, Content: `panic("unimplemented")`},
		diff.DiffLine{Type: diff.LineAddition, Content: `// TODO: implement retry loop`},
	)
	for i := 0; i < 6; i++ {
		badLines = append(badLines, diff.DiffLine{Type: diff.LineAddition, Content: `return errors.New("boilerplate generated duplicate error path")`})
	}
	for i := 0; i < 20; i++ {
		badLines = append(badLines, diff.DiffLine{Type: diff.LineAddition, Content: `// synthetic filler doc comment explaining trivial assignment`})
	}

	patches := []*diff.FilePatch{
		{NewPath: "payments/ledger.go", Hunks: []diff.Hunk{{Lines: badLines}}},
		{NewPath: "billing/stripe_sync.go", Hunks: []diff.Hunk{{Lines: []diff.DiffLine{{Type: diff.LineAddition, Content: `throw new Error("not implemented")`}}}}},
		{NewPath: "auth/saml_sso.go", Hunks: []diff.Hunk{{Lines: []diff.DiffLine{{Type: diff.LineAddition, Content: `func syncWorkspaceSeats() {}`}}}}},
	}

	task := ExecutionTask{
		WorkspaceID:   uuid.New(),
		RepoNamespace: "acme/core",
		PullNumber:    18,
		HeadSHA:       "sha-slop-1",
		Author:        "contributor1",
		Title:         "Fix small header alignment CSS spacing footer margin",
	}
	cfg := SlopDetectionConfig{Enabled: true, Threshold: 0.60, LabelName: "needs-human-review", EnableLabelSync: true}

	res1, err := EvaluateSlop(ctx, task, patches, cfg, store, labels, nil)
	require.NoError(t, err)
	require.True(t, res1.SlopDetected)
	require.NotNil(t, res1.Confidence)
	assert.Contains(t, res1.BannerMarkdown, "Non-Blocking")
	assert.True(t, res1.LabelApplied)
	assert.Equal(t, []string{"needs-human-review"}, labels.added)

	// Push clean follow-up commit -> auto-clears label automatically!
	task.HeadSHA = "sha-clean-2"
	task.Title = "Fix payment ledger retry synchronization"
	cleanPatches := []*diff.FilePatch{
		{NewPath: "payments/ledger.go", Hunks: []diff.Hunk{{Lines: []diff.DiffLine{
			{Type: diff.LineAddition, Content: "func retryLedgerSync(id string) error {"},
			{Type: diff.LineAddition, Content: "  return commitLedgerEntry(id)"},
			{Type: diff.LineAddition, Content: "}"},
		}}}},
	}
	res2, err := EvaluateSlop(ctx, task, cleanPatches, cfg, store, labels, nil)
	require.NoError(t, err)
	assert.False(t, res2.SlopDetected)
	assert.False(t, res2.LabelApplied)
	assert.Equal(t, []string{"needs-human-review"}, labels.removed)
}

func TestEvaluateSlop_ExemptsBotsAndMaintainers(t *testing.T) {
	ctx := context.Background()
	resBot, err := EvaluateSlop(ctx, ExecutionTask{Author: "dependabot[bot]"}, nil, SlopDetectionConfig{Enabled: true}, nil, nil, nil)
	require.NoError(t, err)
	assert.Equal(t, "bot_exempt", resBot.ExemptReason)
	assert.False(t, resBot.SlopDetected)
	assert.Nil(t, resBot.Confidence)

	resMaint, err := EvaluateSlop(ctx, ExecutionTask{Author: "alice"}, nil, SlopDetectionConfig{Enabled: true, MaintainerExempt: true}, nil, nil, nil)
	require.NoError(t, err)
	assert.Equal(t, "maintainer_exempt", resMaint.ExemptReason)
	assert.Nil(t, resMaint.Confidence)
}
