package clireview

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/rules"
	"github.com/scandrix/backend/internal/try"
)

// ErrRateLimited indicates that the caller's team has reached its concurrency limit.
var ErrRateLimited = errors.New("rate_limited: team maximum concurrent reviews reached")

// JobRecord tracks asynchronous CLI review jobs.
type JobRecord struct {
	ID            uuid.UUID
	CorrelationID string
	Status        string // "PENDING", "PROCESSING", "COMPLETED", "FAILED"
	Result        *CliReviewResponse
	Error         string
	CreatedAt     time.Time
	StartedAt     *time.Time
	CompletedAt   *time.Time
	Input         EnqueueCliReviewInput
}

// Engine coordinates CLI review execution and asynchronous job queues.
type Engine struct {
	rulesEvaluator *rules.Evaluator
	authLimiter    *AuthenticatedRateLimiter
	jobs           map[uuid.UUID]*JobRecord
	mu             sync.RWMutex
	onComplete     func(CliReviewSummary)
}

// SetCompletionRecorder registers a callback invoked whenever an async CLI review finishes.
func (e *Engine) SetCompletionRecorder(fn func(CliReviewSummary)) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.onComplete = fn
}

// NewEngine creates an initialized CLI review engine.
func NewEngine(evaluator *rules.Evaluator, authLimiter *AuthenticatedRateLimiter) *Engine {
	if authLimiter == nil {
		authLimiter = NewAuthenticatedRateLimiter(10)
	}
	return &Engine{
		rulesEvaluator: evaluator,
		authLimiter:    authLimiter,
		jobs:           make(map[uuid.UUID]*JobRecord),
	}
}

// ExecuteReview synchronously processes a CLI review request.
func (e *Engine) ExecuteReview(ctx context.Context, input CliReviewInput) (*CliReviewResponse, error) {
	startTime := time.Now().UTC()

	// 1. Prepare files from diff / file list
	files := PrepareCliFiles(input)
	if len(files) == 0 {
		return &CliReviewResponse{
			Summary:       "ScanDrix: No files or changes detected to review.",
			Issues:        nil,
			FilesAnalyzed: 0,
			Duration:      time.Since(startTime).Milliseconds(),
		}, nil
	}

	// 2. Evaluate AST security & quality rules
	issues := EvaluateRulesAgainstFiles(e.rulesEvaluator, files, input.Config)

	// 3. Format CLI response
	res := FormatCliOutput(issues, len(files), startTime)
	return &res, nil
}

// ExecuteScopedFastReview validates tenant scope and enforces team concurrency
// rate limiting before synchronously executing a fast CLI review.
func (e *Engine) ExecuteScopedFastReview(ctx context.Context, orgID, teamID string, input CliReviewInput) (*CliReviewResponse, error) {
	if strings.TrimSpace(orgID) == "" {
		return nil, errors.New("organization scope required for fast review")
	}
	limitKey := strings.TrimSpace(teamID)
	if limitKey == "" {
		limitKey = "org:" + strings.TrimSpace(orgID)
	}
	if e.authLimiter != nil {
		if !e.authLimiter.Acquire(limitKey) {
			return nil, ErrRateLimited
		}
		defer e.authLimiter.Release(limitKey)
	}
	return e.ExecuteReview(ctx, input)
}

// EnqueueReview submits a CLI review for background execution.
func (e *Engine) EnqueueReview(ctx context.Context, input EnqueueCliReviewInput) (*EnqueueCliReviewResult, error) {
	if !input.IsTrialMode && input.TeamID != "" {
		if !e.authLimiter.Acquire(input.TeamID) {
			return nil, errors.New("rate_limited: team maximum concurrent reviews reached")
		}
	}

	jobID := uuid.New()
	correlationID := input.CorrelationID
	if correlationID == "" {
		correlationID = uuid.New().String()
	}

	record := &JobRecord{
		ID:            jobID,
		CorrelationID: correlationID,
		Status:        "PENDING",
		CreatedAt:     time.Now().UTC(),
		Input:         input,
	}

	e.mu.Lock()
	e.jobs[jobID] = record
	e.mu.Unlock()

	// Execute asynchronously
	go func() {
		defer func() {
			if !input.IsTrialMode && input.TeamID != "" {
				e.authLimiter.Release(input.TeamID)
			}
		}()

		now := time.Now().UTC()
		e.mu.Lock()
		record.Status = "PROCESSING"
		record.StartedAt = &now
		e.mu.Unlock()

		// Execute review
		res, err := e.ExecuteReview(context.Background(), input.Input)

		finishTime := time.Now().UTC()
		e.mu.Lock()
		record.CompletedAt = &finishTime
		if err != nil {
			record.Status = "FAILED"
			record.Error = err.Error()
			e.mu.Unlock()
			return
		}
		record.Status = "COMPLETED"
		record.Result = res
		recorder := e.onComplete
		e.mu.Unlock()

		if recorder != nil && res != nil && !input.IsTrialMode && strings.TrimSpace(input.OrganizationID) != "" {
			branch := ""
			if input.GitContext != nil {
				branch = input.GitContext.Branch
			}
			recorder(CliReviewSummary{
				ID:             jobID.String(),
				OrganizationID: strings.TrimSpace(input.OrganizationID),
				CorrelationID:  correlationID,
				Summary:        res.Summary,
				IssuesCount:    len(res.Issues),
				FilesAnalyzed:  res.FilesAnalyzed,
				Duration:       res.Duration,
				Status:         "COMPLETED",
				CreatedAt:      finishTime,
				UserEmail:      input.UserEmail,
				Branch:         branch,
			})
		}
	}()

	return &EnqueueCliReviewResult{
		JobID:         jobID,
		CorrelationID: correlationID,
	}, nil
}

// GetJobRecord returns the stored record for a job, including its input, so
// callers can enforce an ownership or trial-mode check before returning status
// (AUDIT_REMEDIATION.md F-15d). GetJobStatus alone cannot make that decision:
// JobStatusResponse deliberately carries no organization.
func (e *Engine) GetJobRecord(jobID uuid.UUID) (*JobRecord, bool) {
	e.mu.RLock()
	defer e.mu.RUnlock()

	rec, ok := e.jobs[jobID]
	if !ok || rec == nil {
		return nil, false
	}
	recCopy := *rec
	return &recCopy, true
}

// GetJobStatus retrieves current status and results for a job.
func (e *Engine) GetJobStatus(jobID uuid.UUID) (*try.JobStatusResponse, bool) {
	e.mu.RLock()
	defer e.mu.RUnlock()

	rec, ok := e.jobs[jobID]
	if !ok {
		return nil, false
	}

	resp := &try.JobStatusResponse{
		JobID:     rec.ID.String(),
		Status:    rec.Status,
		Error:     rec.Error,
		CreatedAt: rec.CreatedAt.Format(time.RFC3339),
	}

	if rec.StartedAt != nil {
		s := rec.StartedAt.Format(time.RFC3339)
		resp.StartedAt = &s
	}
	if rec.CompletedAt != nil {
		c := rec.CompletedAt.Format(time.RFC3339)
		resp.CompletedAt = &c
	}

	if rec.Result != nil {
		var mappedIssues []try.ReviewIssue
		for _, i := range rec.Result.Issues {
			endLine := 0
			if i.EndLine != nil {
				endLine = *i.EndLine
			}
			mappedIssues = append(mappedIssues, try.ReviewIssue{
				File:           i.File,
				Line:           i.Line,
				EndLine:        endLine,
				Severity:       i.Severity,
				Category:       i.Category,
				Message:        i.Message,
				Suggestion:     i.Suggestion,
				Recommendation: i.Recommendation,
				RuleID:         i.RuleID,
			})
		}
		resp.Result = &try.ReviewResult{
			Summary:       rec.Result.Summary,
			Issues:        mappedIssues,
			FilesAnalyzed: rec.Result.FilesAnalyzed,
			Duration:      rec.Result.Duration,
		}
	}

	if rec.Input.PublicPR != nil {
		resp.PublicPR = rec.Input.PublicPR
		resp.PublicDiff = rec.Input.PublicDiff
	}

	return resp, true
}

// WaitForJob polls job status until completion, failure, or context cancellation.
func (e *Engine) WaitForJob(ctx context.Context, jobID uuid.UUID, pollInterval time.Duration) (*CliReviewResponse, error) {
	if pollInterval <= 0 {
		pollInterval = 50 * time.Millisecond
	}

	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
			e.mu.RLock()
			rec, ok := e.jobs[jobID]
			if !ok {
				e.mu.RUnlock()
				return nil, errors.New("job not found")
			}
			status := rec.Status
			res := rec.Result
			errMsg := rec.Error
			e.mu.RUnlock()

			if status == "COMPLETED" {
				return res, nil
			}
			if status == "FAILED" {
				return nil, errors.New(errMsg)
			}
		}
	}
}
