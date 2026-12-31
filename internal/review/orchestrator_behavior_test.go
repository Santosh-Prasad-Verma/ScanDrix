// Copyright (c) ScanDrix Authors. All rights reserved.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package review

import (
	"context"
	"testing"

	"github.com/google/uuid"
	harnessContracts "github.com/scandrix/backend/internal/agentharness/contracts"
	"github.com/scandrix/backend/internal/agentharness/infrastructure/runner"
	"github.com/scandrix/backend/internal/integrations/github"
	"github.com/scandrix/backend/internal/review/behavior"
	"github.com/scandrix/backend/pkg/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type behaviorNonStickyPublisher struct {
	submittedReviews []github.PullReviewSubmission
}

func (p *behaviorNonStickyPublisher) SubmitPullRequestReview(_ context.Context, _, _ string, _ int, sub github.PullReviewSubmission) error {
	p.submittedReviews = append(p.submittedReviews, sub)
	return nil
}

func (p *behaviorNonStickyPublisher) UpdateCheckRun(_ context.Context, _, _ string, _ int64, _ github.UpdateCheckRunRequest) error {
	return nil
}

func TestOrchestrator_BehaviorPassWiredIntoStickyAndReviewSummaries(t *testing.T) {
	t.Setenv("SCANDRIX_BEHAVIOR_SUMMARY_ENABLED", "true")

	rawDiff := `diff --git a/billing/charge.go b/billing/charge.go
index 1111111..2222222 100644
--- a/billing/charge.go
+++ b/billing/charge.go
@@ -1,4 +1,6 @@
 package billing
 
-func ChargeInvoice(id string) error { return nil }
+func ChargeInvoice(id string, idempotencyKey string) error {
+	return dispatchPayment(id, idempotencyKey)
+}
`

	t.Run("with custom behavior prompt and valid citation under zero defect findings", func(t *testing.T) {
		agentRunner := runner.NewGoAgentRunner(func(_ context.Context, _ runner.ModelTurnRequest) (*runner.ModelTurnResult, error) {
			return &runner.ModelTurnResult{
				ToolCalls: []harnessContracts.ToolCallRecord{
					{
						ID:    "tc-done",
						Name:  "submitResult",
						Input: map[string]any{"suggestions": []any{}},
					},
				},
			}, nil
		})

		orch := NewOrchestrator(nil, nil, nil, nil)
		orch.SetAgentRunner(agentRunner)
		orch.SetBehaviorPromptFunc(func(_ context.Context, _ string, _ string, _ int, out *behavior.LLMStructuredOutput) (int64, int64, error) {
			*out = behavior.LLMStructuredOutput{
				ExecutiveSummary: "ChargeInvoice now requires an explicit idempotencyKey parameter.",
				RuntimeChanges: []behavior.BehaviorDelta{
					{
						Area:                "billing/charge.go",
						Summary:             "Propagates idempotencyKey into dispatchPayment.",
						EntryPoints:         []string{"ChargeInvoice"},
						CitedObservationIDs: []string{"obs-000001", "obs-999999"},
					},
				},
				CallerImpactNotes: []behavior.CallerImpact{
					{
						Symbol:         "ChargeInvoice",
						DefinedIn:      "billing/charge.go",
						Impact:         behavior.ImpactBreaking,
						RiskAssessment: "All upstream callers must pass the new idempotencyKey argument.",
					},
				},
				BreakingRisks:      []string{"Existing two-argument call sites fail compilation until updated."},
				DeclaredCompletion: "complete",
			}
			return 220, 95, nil
		})

		pub := &agentCoreStubPublisher{}
		orch.SetSCMPublisher(pub)

		err := orch.ProcessReview(context.Background(), ExecutionTask{
			ReviewID:      uuid.New(),
			WorkspaceID:   uuid.New(),
			RepositoryID:  uuid.New(),
			RepoNamespace: "acme/billing",
			PullNumber:    19,
			Title:         "Require idempotency key on ChargeInvoice",
			HeadSHA:       "def5678",
			RawDiff:       rawDiff,
			Provider:      models.ProviderGitHub,
		})
		require.NoError(t, err)
		require.NotEmpty(t, pub.updatedComments, "sticky PR summary comment must be posted")
		stickyBody := pub.updatedComments[len(pub.updatedComments)-1]
		assert.Contains(t, stickyBody, "**Runtime Behavior & Caller Impact**")
		assert.Contains(t, stickyBody, "ChargeInvoice now requires an explicit idempotencyKey parameter.")
		assert.Contains(t, stickyBody, "Existing two-argument call sites fail compilation")
		assert.NotContains(t, stickyBody, "Caller & Symbol Impact")
		assert.NotContains(t, stickyBody, "billing/charge.go")
	})

	t.Run("non-sticky publisher still includes deterministic AST behavior pass without LLM", func(t *testing.T) {
		orch := NewOrchestrator(nil, nil, nil, nil)
		nonStickyPub := &behaviorNonStickyPublisher{}
		orch.SetSCMPublisher(nonStickyPub)

		err := orch.ProcessReview(context.Background(), ExecutionTask{
			ReviewID:      uuid.New(),
			WorkspaceID:   uuid.New(),
			RepositoryID:  uuid.New(),
			RepoNamespace: "acme/billing",
			PullNumber:    20,
			Title:         "Update billing signature",
			HeadSHA:       "feed123",
			RawDiff:       rawDiff,
			Provider:      models.ProviderGitHub,
		})
		require.NoError(t, err)
		require.Len(t, nonStickyPub.submittedReviews, 1)
		reviewBody := nonStickyPub.submittedReviews[0].Body
		assert.Contains(t, reviewBody, "**Runtime Behavior & Caller Impact**")
		assert.Contains(t, reviewBody, "Modified 1 file(s)")
		assert.NotContains(t, reviewBody, "billing/charge.go")
		assert.NotContains(t, reviewBody, "Caller & Symbol Impact")
	})
}
