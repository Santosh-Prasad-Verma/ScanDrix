package try

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/scandrix/backend/internal/netguard"
	"github.com/scandrix/backend/internal/review/diff"
	"github.com/scandrix/backend/internal/rules"
)

var (
	githubPRRegex = regexp.MustCompile(`^https?://github\.com/([A-Za-z0-9._-]+)/([A-Za-z0-9._-]+)/pull/(\d+)(?:[/?#].*)?$`)
)

// PublicReviewService coordinates anonymous public PR reviews.
type PublicReviewService struct {
	mu         sync.RWMutex
	limiter    *RateLimiter
	prLimiter  *RateLimiter
	featured   *FeaturedRegistry
	evaluator  *rules.Evaluator
	rdb        *redis.Client
	jobs       map[uuid.UUID]*ReviewJob
	httpClient *http.Client
	sem        chan struct{}
	stopChan   chan struct{}
	maxLines   int
	maxFiles   int
	maxJobs    int
}

// NewPublicReviewService initializes the public PR review engine.
func NewPublicReviewService(limiter *RateLimiter, featured *FeaturedRegistry, evaluator *rules.Evaluator) *PublicReviewService {
	prCap := 6
	var prWindow = 1 * time.Hour
	if limiter != nil {
		if scaled := limiter.limit * 3; scaled > prCap {
			prCap = scaled
		}
		if limiter.window > 0 {
			prWindow = limiter.window
		}
	}
	httpClient := netguard.NewClient(15, netguard.Options{
		BlockPrivateNetworks: true,
		MaxResponseBytes:     10 * 1024 * 1024,
	})
	svc := &PublicReviewService{
		limiter:    limiter,
		prLimiter:  NewRateLimiter(prCap, prWindow),
		featured:   featured,
		evaluator:  evaluator,
		jobs:       make(map[uuid.UUID]*ReviewJob),
		httpClient: httpClient,
		sem:        make(chan struct{}, 16),
		stopChan:   make(chan struct{}),
		maxLines:   10000,
		maxFiles:   80,
		maxJobs:    10000,
	}
	go svc.reapExpiredJobs()
	return svc
}

// SetCacheClient attaches a shared Redis client to rate limiters and distributed public job storage.
func (s *PublicReviewService) SetCacheClient(rdb *redis.Client) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.rdb = rdb
	s.mu.Unlock()
	if s.limiter != nil {
		s.limiter.SetCacheClient(rdb)
	}
	if s.prLimiter != nil {
		s.prLimiter.SetCacheClient(rdb)
	}
}

func (s *PublicReviewService) persistJob(ctx context.Context, job *ReviewJob) {
	if s == nil || job == nil {
		return
	}
	s.mu.RLock()
	rdb := s.rdb
	s.mu.RUnlock()
	if rdb == nil {
		return
	}
	raw, err := json.Marshal(job)
	if err != nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	pCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_ = rdb.Set(pCtx, "try:review_job:"+job.JobID.String(), raw, 1*time.Hour).Err()
}

// SetHTTPClient sets the outbound HTTP client used to fetch public GitHub PR diffs.
func (s *PublicReviewService) SetHTTPClient(client *http.Client) {
	if s != nil && client != nil {
		s.httpClient = client
	}
}

// Stop halts background maintenance routines.
func (s *PublicReviewService) Stop() {
	select {
	case <-s.stopChan:
	default:
		close(s.stopChan)
	}
}

// ParseGitHubURL extracts owner, repo, and pull number from a GitHub PR URL.
func ParseGitHubURL(rawURL string) (owner, repo string, pullNumber int, err error) {
	matches := githubPRRegex.FindStringSubmatch(strings.TrimSpace(rawURL))
	if len(matches) < 4 {
		return "", "", 0, errors.New("invalid_url: not a parseable public GitHub PR URL")
	}
	if matches[1] == "." || matches[1] == ".." || strings.Contains(matches[1], "..") ||
		matches[2] == "." || matches[2] == ".." || strings.Contains(matches[2], "..") {
		return "", "", 0, errors.New("invalid_url: unsafe repository segment")
	}

	num, err := strconv.Atoi(matches[3])
	if err != nil || num <= 0 {
		return "", "", 0, errors.New("invalid_url: invalid pull request number")
	}

	return matches[1], matches[2], num, nil
}

// EnqueueReview handles validation, rate-limiting, diff scraping, and job registration.
func (s *PublicReviewService) EnqueueReview(ctx context.Context, req EnqueueRequest) (*EnqueueResponse, error) {
	if strings.TrimSpace(req.Fingerprint) == "" {
		return nil, errors.New("missing fingerprint")
	}

	// 1. Parse GitHub PR URL (validate before consuming rate limit)
	owner, repo, prNumber, err := ParseGitHubURL(req.PRURL)
	if err != nil {
		return nil, err
	}

	// 2. Rate Limit Checks (caller IP + target PR repository/number in shared Redis)
	rateRes := s.limiter.CheckAndRecordWithContext(ctx, "ip:"+req.Fingerprint)
	if rateRes.Unavailable {
		return nil, errors.New("rate_limiter_unavailable: public review rate limiter unavailable, please retry shortly")
	}
	if !rateRes.Allowed {
		return nil, fmt.Errorf("rate_limited: %d reviews per hour allowed, resets at %s", rateRes.Limit, rateRes.ResetAt.Format(time.RFC3339))
	}

	if s.prLimiter != nil {
		prKey := fmt.Sprintf("pr:%s/%s#%d", strings.ToLower(owner), strings.ToLower(repo), prNumber)
		prRateRes := s.prLimiter.CheckAndRecordWithContext(ctx, prKey)
		if prRateRes.Unavailable {
			return nil, errors.New("rate_limiter_unavailable: public review rate limiter unavailable, please retry shortly")
		}
		if !prRateRes.Allowed {
			return nil, fmt.Errorf("rate_limited: target pull request quota exceeded (%d reviews/hr), resets at %s", prRateRes.Limit, prRateRes.ResetAt.Format(time.RFC3339))
		}
	}

	// 3. Enforce max concurrent jobs cap
	s.mu.RLock()
	jobCount := len(s.jobs)
	s.mu.RUnlock()
	if jobCount >= s.maxJobs {
		return nil, errors.New("service_busy: too many concurrent reviews, please try again later")
	}

	// 4. Fetch Unified Diff from GitHub
	diffURL := fmt.Sprintf("https://github.com/%s/%s/pull/%d.diff", owner, repo, prNumber)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, diffURL, nil)
	if err != nil {
		return nil, fmt.Errorf("upstream_error: %w", err)
	}
	httpReq.Header.Set("User-Agent", "ScanDrix-Public-Review-Bot/1.0")

	resp, err := s.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("upstream_error: failed fetching github diff: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return nil, errors.New("requires_auth: PR is private or not found")
	} else if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("upstream_error: github returned HTTP %d", resp.StatusCode)
	}

	rawDiffBytes, err := netguard.ReadBodyBounded(resp.Body, 10*1024*1024)
	if err != nil {
		if errors.Is(err, netguard.ErrPayloadTooLarge) {
			return nil, errors.New("too_large: diff payload exceeded 10 MiB cap")
		}
		return nil, fmt.Errorf("upstream_error: error reading diff payload: %w", err)
	}
	rawDiff := string(rawDiffBytes)

	// 5. Parse diff and enforce size caps
	patches, err := diff.ParseUnifiedDiff(strings.NewReader(rawDiff))
	if err != nil {
		return nil, fmt.Errorf("invalid_diff: %w", err)
	}

	var totalAdditions, totalDeletions int
	for _, p := range patches {
		totalAdditions += p.Additions
		totalDeletions += p.Deletions
	}
	totalLines := totalAdditions + totalDeletions

	if len(patches) > s.maxFiles || totalLines > s.maxLines {
		return nil, fmt.Errorf("too_large: PR has %d files and %d lines (cap: %d files, %d lines)", len(patches), totalLines, s.maxFiles, s.maxLines)
	}

	// 6. Create Job
	jobID := uuid.New()
	prInfo := PrInfo{
		Owner:        owner,
		Repo:         repo,
		PRNumber:     prNumber,
		Title:        fmt.Sprintf("%s/%s PR #%d", owner, repo, prNumber),
		ChangedFiles: len(patches),
		Additions:    totalAdditions,
		Deletions:    totalDeletions,
		HTMLURL:      req.PRURL,
	}

	now := time.Now().UTC()
	job := &ReviewJob{
		JobID:       jobID,
		Status:      JobStatusPending,
		Fingerprint: req.Fingerprint,
		PR:          prInfo,
		Diff:        rawDiff,
		CreatedAt:   now,
	}

	s.mu.Lock()
	if len(s.jobs) >= s.maxJobs {
		cutoff := time.Now().UTC().Add(-1 * time.Hour)
		for id, existing := range s.jobs {
			if (existing.Status == JobStatusCompleted || existing.Status == JobStatusFailed) && existing.CompletedAt != nil && existing.CompletedAt.Before(cutoff) {
				delete(s.jobs, id)
			}
		}
	}
	if len(s.jobs) >= s.maxJobs {
		s.mu.Unlock()
		return nil, errors.New("service_busy: too many concurrent reviews, please try again later")
	}
	s.jobs[jobID] = job
	s.mu.Unlock()
	s.persistJob(ctx, job)

	// Launch async review worker for public job with bounded context and worker slot
	jobCtx, jobCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Minute)
	go s.processJob(jobCtx, jobCancel, jobID, patches, rawDiff)

	return &EnqueueResponse{
		JobID:     jobID,
		Status:    JobStatusPending,
		StatusURL: fmt.Sprintf("/public/review/jobs/%s", jobID),
		PR:        prInfo,
		Diff:      rawDiff,
	}, nil
}

func (s *PublicReviewService) processJob(ctx context.Context, cancel context.CancelFunc, jobID uuid.UUID, patches []*diff.FilePatch, rawDiff string) {
	defer cancel()

	select {
	case s.sem <- struct{}{}:
		defer func() { <-s.sem }()
	case <-ctx.Done():
		s.mu.Lock()
		j, ok := s.jobs[jobID]
		if ok {
			nowFail := time.Now().UTC()
			j.Status = JobStatusFailed
			j.CompletedAt = &nowFail
			j.Error = "timeout waiting for review worker slot"
		}
		s.mu.Unlock()
		if ok {
			s.persistJob(context.Background(), j)
		}
		return
	}

	// Recover from evaluator panics so the job never stays in PROCESSING forever.
	defer func() {
		if r := recover(); r != nil {
			nowFail := time.Now().UTC()
			s.mu.Lock()
			j, ok := s.jobs[jobID]
			if ok {
				j.Status = JobStatusFailed
				j.CompletedAt = &nowFail
				j.Error = fmt.Sprintf("internal error: review engine panic: %v", r)
			}
			s.mu.Unlock()
			if ok {
				s.persistJob(context.Background(), j)
			}
		}
	}()

	s.mu.Lock()
	job, ok := s.jobs[jobID]
	if !ok {
		s.mu.Unlock()
		return
	}
	job.Status = JobStatusProcessing
	now := time.Now().UTC()
	job.StartedAt = &now
	s.mu.Unlock()
	s.persistJob(ctx, job)

	start := time.Now()
	// Run deterministic rule evaluation
	findings := s.evaluator.EvaluatePatches(jobID, uuid.Nil, patches)

	var issues []ReviewIssue
	for _, f := range findings {
		issues = append(issues, ReviewIssue{
			File:           f.FilePath,
			Line:           f.StartLine,
			EndLine:        f.EndLine,
			Severity:       string(f.Severity),
			Category:       f.Category,
			Message:        f.Description,
			Suggestion:     f.SuggestedDiff,
			Recommendation: f.Remediation,
		})
	}

	summary := fmt.Sprintf("ScanDrix analyzed %d modified files and detected %d findings.", len(patches), len(issues))
	completedAt := time.Now().UTC()

	s.mu.Lock()
	job.Status = JobStatusCompleted
	job.CompletedAt = &completedAt
	job.Result = &ReviewResult{
		Summary:       summary,
		Issues:        issues,
		FilesAnalyzed: len(patches),
		Duration:      time.Since(start).Milliseconds(),
	}
	s.mu.Unlock()
	s.persistJob(ctx, job)
}

// reapExpiredJobs periodically removes completed/failed jobs older than 1 hour
// to prevent unbounded memory growth on the anonymous public endpoint.
func (s *PublicReviewService) reapExpiredJobs() {
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()

	for {
		select {
		case <-s.stopChan:
			return
		case <-ticker.C:
			cutoff := time.Now().UTC().Add(-1 * time.Hour)
			s.mu.Lock()
			for id, job := range s.jobs {
				if (job.Status == JobStatusCompleted || job.Status == JobStatusFailed) && job.CompletedAt != nil && job.CompletedAt.Before(cutoff) {
					delete(s.jobs, id)
				}
			}
			s.mu.Unlock()
		}
	}
}

// GetJob retrieves job status and optional payload for polling across replicas when Redis is attached.
func (s *PublicReviewService) GetJob(jobID uuid.UUID, omitPayload bool) (*ReviewJob, bool) {
	s.mu.RLock()
	job, ok := s.jobs[jobID]
	rdb := s.rdb
	if ok && job != nil {
		jobCopy := *job
		s.mu.RUnlock()
		if omitPayload {
			jobCopy.Diff = ""
		}
		return &jobCopy, true
	}
	s.mu.RUnlock()

	if rdb == nil {
		return nil, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	raw, err := rdb.Get(ctx, "try:review_job:"+jobID.String()).Bytes()
	cancel()
	if err != nil {
		return nil, false
	}
	var fetched ReviewJob
	if err := json.Unmarshal(raw, &fetched); err != nil {
		return nil, false
	}
	if omitPayload {
		fetched.Diff = ""
	}
	return &fetched, true
}
