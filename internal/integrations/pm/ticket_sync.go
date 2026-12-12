package pm

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/google/uuid"
	"github.com/scandrix/backend/pkg/models"
)

// AcceptanceCriterionCheck reports honest verification of linked ticket context against PR changes.
type AcceptanceCriterionCheck struct {
	IssueKey     string     `json:"issueKey"`
	Platform     PMPlatform `json:"platform"`
	Title        string     `json:"title"`
	Status       string     `json:"status"` // "verified" | "needs_attention" | "unavailable"
	Reason       string     `json:"reason"`
	LinkedURL    string     `json:"linkedUrl,omitempty"`
}

// TicketSyncService prevents duplicate ticket creation per finding fingerprint and checks acceptance criteria.
type TicketSyncService struct {
	dispatcher *PMDispatcher
	mu         sync.Mutex
	linked     map[string]*PMIssue // key: wsID:repoID:fingerprint
}

// NewTicketSyncService creates a TicketSyncService wrapping PMDispatcher.
func NewTicketSyncService(dispatcher *PMDispatcher) *TicketSyncService {
	if dispatcher == nil {
		dispatcher = NewPMDispatcher()
	}
	return &TicketSyncService{
		dispatcher: dispatcher,
		linked:     make(map[string]*PMIssue),
	}
}

// CreateTicketFromFinding idempotently creates (or returns existing linked) ticket for a finding fingerprint.
func (s *TicketSyncService) CreateTicketFromFinding(
	ctx context.Context,
	wsID uuid.UUID,
	repoID string,
	platform PMPlatform,
	projectKey string,
	finding models.CodeFinding,
	prURL string,
) (*PMIssue, bool, error) {
	dedupKey := ticketDedupKey(wsID, repoID, finding)
	if dedupKey != "" {
		s.mu.Lock()
		if existing, ok := s.linked[dedupKey]; ok && existing != nil {
			cp := *existing
			s.mu.Unlock()
			return &cp, true, nil
		}
		s.mu.Unlock()
	}

	issue, err := s.dispatcher.ExportFinding(ctx, wsID, platform, projectKey, finding, prURL)
	if err != nil {
		return nil, false, err
	}
	if dedupKey != "" && issue != nil {
		s.mu.Lock()
		s.linked[dedupKey] = issue
		s.mu.Unlock()
	}
	return issue, false, nil
}

// CheckAcceptance verifies whether linked issue tracker tickets exist and align with PR title/body/diff summary.
func (s *TicketSyncService) CheckAcceptance(
	ctx context.Context,
	wsID uuid.UUID,
	platform PMPlatform,
	issueKeys []string,
	prTitle string,
	prBody string,
	changedFiles []string,
) []AcceptanceCriterionCheck {
	results := make([]AcceptanceCriterionCheck, 0, len(issueKeys))
	if len(issueKeys) == 0 {
		return results
	}
	adapter, err := s.dispatcher.GetAdapter(wsID, platform)
	if err != nil || adapter == nil {
		for _, k := range issueKeys {
			results = append(results, AcceptanceCriterionCheck{
				IssueKey: k,
				Platform: platform,
				Status:   "unavailable",
				Reason:   "no active tracker integration configured for workspace",
			})
		}
		return results
	}

	corpus := strings.ToLower(prTitle + "\n" + prBody + "\n" + strings.Join(changedFiles, " "))
	for _, key := range issueKeys {
		cleanKey := strings.TrimSpace(key)
		if cleanKey == "" {
			continue
		}
		issue, fetchErr := adapter.GetIssue(ctx, cleanKey)
		if fetchErr != nil || issue == nil {
			results = append(results, AcceptanceCriterionCheck{
				IssueKey: cleanKey,
				Platform: platform,
				Status:   "unavailable",
				Reason:   "failed fetching issue details from tracker",
			})
			continue
		}

		keywords := extractIssueKeywords(issue.Title)
		matched := 0
		for _, kw := range keywords {
			if strings.Contains(corpus, kw) {
				matched++
			}
		}

		status := "verified"
		reason := fmt.Sprintf("PR context matches %d/%d ticket title keywords (%s)", matched, len(keywords), issue.Status)
		if len(keywords) > 0 && matched == 0 {
			status = "needs_attention"
			reason = fmt.Sprintf("PR title/description/files share 0 terms with ticket %q (%s)", issue.Title, issue.Status)
		}
		results = append(results, AcceptanceCriterionCheck{
			IssueKey:  issue.Key,
			Platform:  platform,
			Title:     issue.Title,
			Status:    status,
			Reason:    reason,
			LinkedURL: issue.URL,
		})
	}
	return results
}

func ticketDedupKey(wsID uuid.UUID, repoID string, finding models.CodeFinding) string {
	fp := strings.TrimSpace(finding.Fingerprint)
	if fp == "" && finding.ID != uuid.Nil {
		fp = finding.ID.String()
	}
	if fp == "" {
		return ""
	}
	return fmt.Sprintf("%s:%s:%s", wsID.String(), strings.TrimSpace(repoID), fp)
}

func extractIssueKeywords(title string) []string {
	words := strings.Fields(strings.ToLower(title))
	var out []string
	seen := make(map[string]struct{})
	for _, w := range words {
		clean := strings.Trim(w, ".,:;!?()[]{}\"'`")
		if len(clean) < 4 {
			continue
		}
		if _, ok := seen[clean]; !ok {
			seen[clean] = struct{}{}
			out = append(out, clean)
		}
	}
	return out
}
