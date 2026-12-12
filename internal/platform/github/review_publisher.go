// internal/platform/github/review_publisher.go
package github

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	// MaxInlineCommentsPerReview keeps the single POST payload comfortably below
	// GitHub's undocumented per-review comment ceiling and 64KB body limits.
	MaxInlineCommentsPerReview = 50
	MaxRetryAttempts           = 5
	BaseBackoffDelay           = 2 * time.Second
	MaxBackoffDelay            = 90 * time.Second
)

type ReviewEvent string

const (
	ReviewEventComment        ReviewEvent = "COMMENT"
	ReviewEventApprove        ReviewEvent = "APPROVE"
	ReviewEventRequestChanges ReviewEvent = "REQUEST_CHANGES"
)

// InlineFinding represents a single DRIXY code review finding anchored to a diff line or range.
type InlineFinding struct {
	Path      string `json:"path"`
	Body      string `json:"body"`
	Line      int    `json:"line"`                 // End line of the finding in the diff
	Side      string `json:"side,omitempty"`       // "RIGHT" (default for additions) or "LEFT"
	StartLine int    `json:"start_line,omitempty"` // Optional: only set for multi-line comments
	StartSide string `json:"start_side,omitempty"` // Optional: required if StartLine is set
}

// BatchedReviewRequest holds all data required to publish an atomic PR review.
type BatchedReviewRequest struct {
	InstallationID int64
	Owner          string
	Repo           string
	PullNumber     int
	CommitSHA      string
	Event          ReviewEvent
	SummaryBody    string
	Findings       []InlineFinding
}

// createReviewPayload maps directly to GitHub REST API v3:
// POST /repos/{owner}/{repo}/pulls/{pull_number}/reviews
type createReviewPayload struct {
	CommitID string          `json:"commit_id,omitempty"`
	Body     string          `json:"body"`
	Event    ReviewEvent     `json:"event"`
	Comments []InlineFinding `json:"comments,omitempty"`
}

type ReviewResponse struct {
	ID      int64  `json:"id"`
	HTMLURL string `json:"html_url"`
	State   string `json:"state"`
}

// TokenProvider fetches a valid GitHub App installation token (cached in Redis/memory).
type TokenProvider interface {
	GetInstallationToken(ctx context.Context, installationID int64) (string, error)
}

// StaticTokenProvider provides a fixed personal access token or OAuth token for GitHub API calls.
type StaticTokenProvider struct {
	token string
}

func NewStaticTokenProvider(token string) *StaticTokenProvider {
	return &StaticTokenProvider{token: token}
}

func (s *StaticTokenProvider) GetInstallationToken(ctx context.Context, installationID int64) (string, error) {
	if s == nil || s.token == "" {
		return "", fmt.Errorf("github static token is empty")
	}
	return s.token, nil
}

type ReviewPublisher struct {
	httpClient *http.Client
	baseURL    string
	tokens     TokenProvider
	pacer      *RedisInstallationPacer
	logger     *slog.Logger
}

func NewReviewPublisher(
	httpClient *http.Client,
	tokens TokenProvider,
	pacer *RedisInstallationPacer,
	logger *slog.Logger,
) *ReviewPublisher {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 25 * time.Second}
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &ReviewPublisher{
		httpClient: httpClient,
		baseURL:    "https://api.github.com",
		tokens:     tokens,
		pacer:      pacer,
		logger:     logger,
	}
}

// SetBaseURL overrides the API endpoint base URL (useful for custom enterprise hosts or tests).
func (p *ReviewPublisher) SetBaseURL(url string) {
	p.baseURL = url
}

// PublishBatchedReview submits the summary and all inline comments in a single atomic POST call.
func (p *ReviewPublisher) PublishBatchedReview(
	ctx context.Context,
	req BatchedReviewRequest,
) (*ReviewResponse, error) {
	payload := buildSanitizedPayload(req)

	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal batched review payload: %w", err)
	}

	endpoint := fmt.Sprintf(
		"%s/repos/%s/%s/pulls/%d/reviews",
		strings.TrimRight(p.baseURL, "/"),
		req.Owner,
		req.Repo,
		req.PullNumber,
	)

	var lastErr error
	for attempt := 0; attempt < MaxRetryAttempts; attempt++ {
		// 1. Acquire a distributed 800ms write slot for this installation_id
		if err := p.pacer.Acquire(ctx, req.InstallationID); err != nil {
			return nil, fmt.Errorf("acquire installation rate slot: %w", err)
		}

		token, err := p.tokens.GetInstallationToken(ctx, req.InstallationID)
		if err != nil {
			return nil, fmt.Errorf("fetch installation token: %w", err)
		}

		httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
		if err != nil {
			return nil, fmt.Errorf("create github review request: %w", err)
		}

		httpReq.Header.Set("Authorization", "Bearer "+token)
		httpReq.Header.Set("Accept", "application/vnd.github+json")
		httpReq.Header.Set("X-GitHub-Api-Version", "2022-11-28")
		httpReq.Header.Set("Content-Type", "application/json")
		httpReq.Header.Set("User-Agent", "ScanDrix-DRIXY-Engine/1.25")

		resp, err := p.httpClient.Do(httpReq)
		if err != nil {
			lastErr = fmt.Errorf("http transport error: %w", err)
			backoff := computeFullJitterBackoff(attempt, 0)
			if sleepErr := sleepWithContext(ctx, backoff); sleepErr != nil {
				return nil, sleepErr
			}
			continue
		}

		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
		resp.Body.Close()

		// 2. Success path (200 OK / 201 Created)
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			var parsed ReviewResponse
			if err := json.Unmarshal(respBody, &parsed); err != nil {
				return nil, fmt.Errorf("decode review response: %w", err)
			}
			p.logger.Info("published atomic batched PR review",
				slog.Int64("installation_id", req.InstallationID),
				slog.String("repo", req.Owner+"/"+req.Repo),
				slog.Int("pr", req.PullNumber),
				slog.Int("inline_comments", len(payload.Comments)),
				slog.Int64("review_id", parsed.ID),
			)
			return &parsed, nil
		}

		// 3. Detect Primary/Secondary Rate Limits (403 Forbidden or 429 Too Many Requests)
		if isRateLimitResponse(resp.StatusCode, resp.Header, respBody) {
			serverWait := parseGitHubRateLimitWait(resp.Header, time.Now())
			totalWait := computeFullJitterBackoff(attempt, serverWait)

			// Broadcast the rate-limit window to Redis so concurrent workers pause immediately
			p.pacer.Penalize(ctx, req.InstallationID, totalWait)

			p.logger.Warn("github rate limit encountered; backing off and syncing cluster pacer",
				slog.Int64("installation_id", req.InstallationID),
				slog.Int("status_code", resp.StatusCode),
				slog.Int("attempt", attempt+1),
				slog.Duration("server_retry_after", serverWait),
				slog.Duration("total_backoff", totalWait),
			)

			lastErr = fmt.Errorf("github rate limit (HTTP %d): %s", resp.StatusCode, string(respBody))
			if sleepErr := sleepWithContext(ctx, totalWait); sleepErr != nil {
				return nil, sleepErr
			}
			continue
		}

		// 4. Retry transient upstream 5xx errors (500, 502, 503, 504)
		if resp.StatusCode >= 500 {
			backoff := computeFullJitterBackoff(attempt, 0)
			p.logger.Warn("github 5xx upstream error; retrying",
				slog.Int("status_code", resp.StatusCode),
				slog.Int("attempt", attempt+1),
				slog.Duration("backoff", backoff),
			)
			lastErr = fmt.Errorf("github upstream %d: %s", resp.StatusCode, string(respBody))
			if sleepErr := sleepWithContext(ctx, backoff); sleepErr != nil {
				return nil, sleepErr
			}
			continue
		}

		// 5. Non-retryable 4xx (e.g., 422 Unprocessable Entity if commit_id or diff line is invalid)
		return nil, fmt.Errorf("github review rejected (HTTP %d): %s", resp.StatusCode, string(respBody))
	}

	return nil, fmt.Errorf("exhausted %d retries publishing batched review: %w", MaxRetryAttempts, lastErr)
}

// PublishChunkedReviews posts findings across multiple atomic, paced reviews if they exceed maxPerBatch (default 50).
// The first review includes the primary review event (APPROVE/REQUEST_CHANGES/COMMENT) and summary body.
// Subsequent reviews are posted as COMMENT reviews with enforced GCRA rate-limit pacing.
func (p *ReviewPublisher) PublishChunkedReviews(
	ctx context.Context,
	req BatchedReviewRequest,
	maxPerBatch int,
) ([]*ReviewResponse, error) {
	if maxPerBatch <= 0 || maxPerBatch > MaxInlineCommentsPerReview {
		maxPerBatch = MaxInlineCommentsPerReview
	}

	if len(req.Findings) <= maxPerBatch {
		resp, err := p.PublishBatchedReview(ctx, req)
		if err != nil {
			return nil, err
		}
		return []*ReviewResponse{resp}, nil
	}

	var responses []*ReviewResponse
	totalFindings := len(req.Findings)
	totalParts := (totalFindings + maxPerBatch - 1) / maxPerBatch

	for start := 0; start < totalFindings; start += maxPerBatch {
		end := start + maxPerBatch
		if end > totalFindings {
			end = totalFindings
		}

		batchFindings := req.Findings[start:end]
		batchReq := req
		batchReq.Findings = batchFindings

		partNum := (start / maxPerBatch) + 1
		if start == 0 {
			batchReq.SummaryBody = fmt.Sprintf("%s\n\n*(Review Part 1/%d: Findings 1–%d)*", req.SummaryBody, totalParts, end)
		} else {
			batchReq.Event = ReviewEventComment
			batchReq.SummaryBody = fmt.Sprintf("*(Review Part %d/%d: Findings %d–%d)*", partNum, totalParts, start+1, end)
		}

		resp, err := p.PublishBatchedReview(ctx, batchReq)
		if err != nil {
			return responses, fmt.Errorf("publish chunk %d-%d failed: %w", start+1, end, err)
		}
		responses = append(responses, resp)
	}

	return responses, nil
}


// buildSanitizedPayload normalizes multi-line diff coordinates and rolls overflow comments (>50)
// into a collapsible markdown section inside the summary body.
func buildSanitizedPayload(req BatchedReviewRequest) createReviewPayload {
	event := req.Event
	if event == "" {
		event = ReviewEventComment
	}

	normalized := make([]InlineFinding, 0, min(len(req.Findings), MaxInlineCommentsPerReview))
	var overflow []InlineFinding

	for i, f := range req.Findings {
		if f.Side == "" {
			f.Side = "RIGHT"
		}
		// GitHub API rejects start_line >= line; normalize single-line findings
		if f.StartLine > 0 {
			if f.StartLine >= f.Line {
				f.StartLine = 0
				f.StartSide = ""
			} else if f.StartSide == "" {
				f.StartSide = f.Side
			}
		}

		if i < MaxInlineCommentsPerReview {
			normalized = append(normalized, f)
		} else {
			overflow = append(overflow, f)
		}
	}

	summary := req.SummaryBody
	if len(overflow) > 0 {
		var sb strings.Builder
		sb.WriteString(summary)
		sb.WriteString("\n\n---\n<details>\n<summary><b>Additional Findings (")
		sb.WriteString(strconv.Itoa(len(overflow)))
		sb.WriteString(" items rolled up to preserve review performance)</b></summary>\n\n")
		for _, item := range overflow {
			sb.WriteString(fmt.Sprintf("- **`%s` (Line %d):** %s\n", item.Path, item.Line, item.Body))
		}
		sb.WriteString("\n</details>")
		summary = sb.String()
	}

	return createReviewPayload{
		CommitID: req.CommitSHA,
		Body:     summary,
		Event:    event,
		Comments: normalized,
	}
}

// isRateLimitResponse detects both Primary Rate Limits and Secondary Rate Limits (403 / 429).
func isRateLimitResponse(statusCode int, headers http.Header, body []byte) bool {
	if statusCode == http.StatusTooManyRequests {
		return true
	}
	if statusCode != http.StatusForbidden {
		return false
	}
	if headers.Get("Retry-After") != "" || headers.Get("X-RateLimit-Remaining") == "0" {
		return true
	}
	lowerBody := strings.ToLower(string(body))
	return strings.Contains(lowerBody, "secondary rate limit") ||
		strings.Contains(lowerBody, "abuse detection") ||
		strings.Contains(lowerBody, "rate limit exceeded")
}

// parseGitHubRateLimitWait extracts the exact cooldown requested by GitHub via
// Retry-After (seconds or RFC-7231 HTTP-date) or X-RateLimit-Reset (Unix epoch seconds).
func parseGitHubRateLimitWait(headers http.Header, now time.Time) time.Duration {
	// 1. Prioritize explicit Retry-After header
	if retryAfter := strings.TrimSpace(headers.Get("Retry-After")); retryAfter != "" {
		// Format A: Delta-seconds (e.g., "60")
		if secs, err := strconv.ParseInt(retryAfter, 10, 64); err == nil && secs > 0 {
			return time.Duration(secs) * time.Second
		}
		// Format B: HTTP-date (e.g., "Tue, 20 Oct 2026 06:30:00 GMT")
		if retryTime, err := http.ParseTime(retryAfter); err == nil {
			if delta := retryTime.Sub(now); delta > 0 {
				return delta
			}
		}
	}

	// 2. Fallback to X-RateLimit-Reset (Unix timestamp in seconds)
	if resetStr := strings.TrimSpace(headers.Get("X-RateLimit-Reset")); resetStr != "" {
		if resetEpoch, err := strconv.ParseInt(resetStr, 10, 64); err == nil {
			resetTime := time.Unix(resetEpoch, 0)
			if delta := resetTime.Sub(now); delta > 0 {
				return delta
			}
		}
	}

	// 3. GitHub secondary rate limits without headers default to a 60s minimum cooldown
	return 60 * time.Second
}

// computeFullJitterBackoff combines the server-mandated wait time with an exponential
// full-jitter offset so concurrent retries never synchronize into a thundering herd.
func computeFullJitterBackoff(attempt int, serverWait time.Duration) time.Duration {
	expMultiplier := math.Pow(2, float64(min(attempt, 6)))
	ceiling := time.Duration(float64(BaseBackoffDelay) * expMultiplier)
	if ceiling > MaxBackoffDelay {
		ceiling = MaxBackoffDelay
	}

	// Full jitter between [500ms, ceiling]
	jitterNs := rand.Int64N(int64(ceiling))
	jitter := 500*time.Millisecond + time.Duration(jitterNs)

	if serverWait > 0 {
		// Respect the full server Retry-After/Reset duration plus a 1s–4s desynchronization jitter
		desyncJitter := time.Duration(1000+rand.Int64N(3000)) * time.Millisecond
		return serverWait + desyncJitter
	}

	return min(jitter, MaxBackoffDelay)
}
