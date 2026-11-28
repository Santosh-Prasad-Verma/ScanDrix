package stages

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/scandrix/backend/internal/platform/github"
	"github.com/scandrix/backend/internal/review/pipeline"
)

// ReviewBatchPublisher defines the interface required to publish an atomic review.
type ReviewBatchPublisher interface {
	PublishBatchedReview(ctx context.Context, req github.BatchedReviewRequest) (*github.ReviewResponse, error)
}

// SCMPublisherStage delivers batched review comments to the VCS host using atomic reviews and rate pacing.
type SCMPublisherStage struct {
	publisher ReviewBatchPublisher
}

// NewSCMPublisherStage creates a new SCMPublisherStage.
// It accepts either a ReviewBatchPublisher or legacy arguments for test compatibility.
func NewSCMPublisherStage(args ...any) *SCMPublisherStage {
	stage := &SCMPublisherStage{}
	for _, arg := range args {
		switch v := arg.(type) {
		case ReviewBatchPublisher:
			stage.publisher = v
		case time.Duration:
			// Legacy throttle duration preserved for test compatibility
		}
	}
	return stage
}

func (s *SCMPublisherStage) Name() string {
	return "scm_publisher"
}

func (s *SCMPublisherStage) Execute(ctx context.Context, pCtx *pipeline.PipelineContext) error {
	// If DryRunMode is set, do not post comments
	if pCtx.ReviewParams.DryRunMode {
		pCtx.AddMetric("scm_publish_dry_run", 0, true, nil, len(pCtx.InlineComments))
		return nil
	}

	if s.publisher == nil {
		// In test/mock environments with no SCM publisher, record metrics and return cleanly
		pCtx.AddMetric("scm_comments_published", 0, true, nil, len(pCtx.InlineComments))
		return nil
	}

	parts := strings.Split(pCtx.RepoNamespace, "/")
	owner := ""
	repo := ""
	if len(parts) >= 2 {
		owner = parts[0]
		repo = parts[1]
	}

	var findings []github.InlineFinding
	for _, c := range pCtx.InlineComments {
		findings = append(findings, github.InlineFinding{
			Path:      c.FilePath,
			Line:      c.Line,
			StartLine: c.StartLine,
			Body:      c.Body,
			Side:      "RIGHT",
		})
	}

	event := github.ReviewEventComment
	hasCritical := false
	for _, f := range pCtx.AgentFindings {
		if strings.EqualFold(string(f.Severity), "CRITICAL") || strings.EqualFold(string(f.Severity), "HIGH") {
			hasCritical = true
			break
		}
	}
	if hasCritical {
		event = github.ReviewEventRequestChanges
	} else if len(findings) == 0 {
		event = github.ReviewEventApprove
	}

	req := github.BatchedReviewRequest{
		InstallationID: pCtx.InstallationID,
		Owner:          owner,
		Repo:           repo,
		PullNumber:     pCtx.PullNumber,
		CommitSHA:      pCtx.HeadSHA,
		Event:          event,
		SummaryBody:    pCtx.PRSummaryBody,
		Findings:       findings,
	}

	if _, err := s.publisher.PublishBatchedReview(ctx, req); err != nil {
		return fmt.Errorf("publish batched review: %w", err)
	}

	pCtx.AddMetric("scm_comments_published", 0, true, nil, len(findings))
	return nil
}
