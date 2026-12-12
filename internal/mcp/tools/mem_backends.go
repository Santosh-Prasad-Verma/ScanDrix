package tools

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// MemoryLiveBackends provides an isolated in-memory implementation of CodeBackend,
// IssuesBackend, and RulesAndMemoryBackend strictly for standalone unit tests.
// Production servers bind PostgreSQL + SCM backends via WithLiveBackends.
type MemoryLiveBackends struct {
	mu       sync.RWMutex
	Repos    map[string]RepositoryRecord
	PRs      map[string]PullRequestRecord
	RepoTree map[string]map[string]string // wsID:repoID -> filePath -> content
	Diffs    map[string]string            // wsID:repoID:prNum -> diff
	SCMIss   map[string][]SCMIssueRecord  // wsID:repoID -> issues
	Issues   map[string]*ScanDrixIssueRecord
	Rules    map[string]*DrixyRuleRecord
	Memories map[string]*MemoryRecord
}

// NewMemoryLiveBackends instantiates isolated in-memory stores wrapped in LiveBackends for tests.
func NewMemoryLiveBackends() (*MemoryLiveBackends, *LiveBackends) {
	m := &MemoryLiveBackends{
		Repos:    make(map[string]RepositoryRecord),
		PRs:      make(map[string]PullRequestRecord),
		RepoTree: make(map[string]map[string]string),
		Diffs:    make(map[string]string),
		SCMIss:   make(map[string][]SCMIssueRecord),
		Issues:   make(map[string]*ScanDrixIssueRecord),
		Rules:    make(map[string]*DrixyRuleRecord),
		Memories: make(map[string]*MemoryRecord),
	}
	b := &LiveBackends{}
	b.Set(m, m, m)
	return m, b
}

func (m *MemoryLiveBackends) ListRepositories(_ context.Context, wsID uuid.UUID) ([]RepositoryRecord, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]RepositoryRecord, 0)
	for _, r := range m.Repos {
		if r.WorkspaceID == wsID.String() {
			out = append(out, r)
		}
	}
	return out, nil
}

func (m *MemoryLiveBackends) ListPullRequests(_ context.Context, wsID uuid.UUID, repoID string) ([]PullRequestRecord, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]PullRequestRecord, 0)
	for _, pr := range m.PRs {
		if pr.OrganizationID == wsID.String() && (repoID == "" || fmt.Sprint(pr.RepositoryData["id"]) == repoID) {
			out = append(out, pr)
		}
	}
	return out, nil
}

func (m *MemoryLiveBackends) GetPullRequest(_ context.Context, wsID uuid.UUID, _, prID string, prNumber int) (*PullRequestRecord, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, pr := range m.PRs {
		if pr.OrganizationID != wsID.String() {
			continue
		}
		if (prID != "" && pr.ID == prID) || (prNumber > 0 && pr.Number == prNumber) {
			cp := pr
			return &cp, nil
		}
	}
	return nil, nil
}

func (m *MemoryLiveBackends) ListCommits(_ context.Context, _ uuid.UUID, _, _ string) ([]CommitRecord, error) {
	return []CommitRecord{}, nil
}

func (m *MemoryLiveBackends) ListRepositoryFiles(_ context.Context, wsID uuid.UUID, repoID, _, pathFilter, extFilter string) ([]string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	files := m.RepoTree[wsID.String()+":"+repoID]
	out := make([]string, 0, len(files))
	for p := range files {
		if IsSensitiveRepoRelativePath(p) {
			continue
		}
		if pathFilter != "" && !strings.HasPrefix(p, strings.TrimPrefix(pathFilter, "./")) {
			continue
		}
		if extFilter != "" && !strings.HasSuffix(p, extFilter) {
			continue
		}
		out = append(out, p)
	}
	return out, nil
}

func (m *MemoryLiveBackends) GetRepositoryFileContent(_ context.Context, wsID uuid.UUID, repoID, filePath, _ string) (string, error) {
	clean, err := NormalizeRepoRelativePath(filePath)
	if err != nil {
		return "", err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if files := m.RepoTree[wsID.String()+":"+repoID]; files != nil {
		if content, ok := files[clean]; ok {
			return content, nil
		}
	}
	return "", fmt.Errorf("file %s not found in repository %s", clean, repoID)
}

func (m *MemoryLiveBackends) GetRepositoryLanguages(_ context.Context, wsID uuid.UUID, repoID string) (map[string]int, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, r := range m.Repos {
		if r.WorkspaceID == wsID.String() && (repoID == "" || r.ID == repoID) && r.Project != nil {
			if lang, ok := r.Project["language"].(string); ok && lang != "" {
				return map[string]int{lang: 100}, nil
			}
		}
	}
	return map[string]int{}, nil
}

func (m *MemoryLiveBackends) GetPullRequestDiff(_ context.Context, wsID uuid.UUID, repoID string, prNumber int, _ string) (string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.Diffs[fmt.Sprintf("%s:%s:%d", wsID.String(), repoID, prNumber)], nil
}

func (m *MemoryLiveBackends) ListSCMIssues(_ context.Context, wsID uuid.UUID, repoID string) ([]SCMIssueRecord, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if list := m.SCMIss[wsID.String()+":"+repoID]; list != nil {
		return append([]SCMIssueRecord(nil), list...), nil
	}
	return []SCMIssueRecord{}, nil
}

func (m *MemoryLiveBackends) GetSCMIssue(_ context.Context, wsID uuid.UUID, repoID string, issueNumber int) (*SCMIssueRecord, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, iss := range m.SCMIss[wsID.String()+":"+repoID] {
		if iss.Number == issueNumber {
			cp := iss
			return &cp, nil
		}
	}
	return nil, nil
}

func (m *MemoryLiveBackends) CreateIssue(_ context.Context, wsID uuid.UUID, rec ScanDrixIssueRecord) (*ScanDrixIssueRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec.ID = uuid.New().String()
	rec.OrganizationID = wsID.String()
	now := time.Now().UTC()
	rec.CreatedAt = now
	rec.UpdatedAt = now
	cp := rec
	m.Issues[rec.ID] = &cp
	return &cp, nil
}

func (m *MemoryLiveBackends) ListIssues(_ context.Context, wsID uuid.UUID, status, severity string) ([]ScanDrixIssueRecord, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]ScanDrixIssueRecord, 0)
	for _, iss := range m.Issues {
		if iss.OrganizationID != wsID.String() {
			continue
		}
		if status != "" && iss.Status != status {
			continue
		}
		if severity != "" && iss.Severity != severity {
			continue
		}
		out = append(out, *iss)
	}
	return out, nil
}

func (m *MemoryLiveBackends) GetIssue(_ context.Context, wsID uuid.UUID, issueID string) (*ScanDrixIssueRecord, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if iss, ok := m.Issues[issueID]; ok && iss.OrganizationID == wsID.String() {
		cp := *iss
		return &cp, nil
	}
	return nil, nil
}

func (m *MemoryLiveBackends) UpdateIssueStatus(_ context.Context, wsID uuid.UUID, issueID, status string) (*ScanDrixIssueRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if iss, ok := m.Issues[issueID]; ok && iss.OrganizationID == wsID.String() {
		iss.Status = status
		iss.UpdatedAt = time.Now().UTC()
		cp := *iss
		return &cp, nil
	}
	return nil, nil
}

func (m *MemoryLiveBackends) UpdateIssueCategory(_ context.Context, wsID uuid.UUID, issueID, category string) (*ScanDrixIssueRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if iss, ok := m.Issues[issueID]; ok && iss.OrganizationID == wsID.String() {
		iss.Category = category
		iss.UpdatedAt = time.Now().UTC()
		cp := *iss
		return &cp, nil
	}
	return nil, nil
}

func (m *MemoryLiveBackends) DeleteIssue(_ context.Context, wsID uuid.UUID, issueID string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if iss, ok := m.Issues[issueID]; ok && iss.OrganizationID == wsID.String() {
		delete(m.Issues, issueID)
		return true, nil
	}
	return false, nil
}

func (m *MemoryLiveBackends) ListRules(_ context.Context, wsID uuid.UUID, repoID string) ([]*DrixyRuleRecord, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]*DrixyRuleRecord, 0)
	for _, r := range m.Rules {
		if r.OrganizationID == wsID.String() && (repoID == "" || r.RepositoryID == repoID || r.Scope == "ORGANIZATION") {
			cp := *r
			out = append(out, &cp)
		}
	}
	return out, nil
}

func (m *MemoryLiveBackends) CreateRule(_ context.Context, wsID uuid.UUID, rec DrixyRuleRecord) (*DrixyRuleRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	id := uuid.New().String()
	now := time.Now().UTC()
	rec.UUID = id
	rec.ID = id
	rec.OrganizationID = wsID.String()
	rec.CreatedAt = now
	rec.UpdatedAt = now
	cp := rec
	m.Rules[id] = &cp
	return &cp, nil
}

func (m *MemoryLiveBackends) UpdateRule(_ context.Context, wsID uuid.UUID, ruleID string, title, prompt, severity *string, active *bool) (*DrixyRuleRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.Rules[ruleID]
	if !ok || r.OrganizationID != wsID.String() {
		return nil, nil
	}
	if title != nil && *title != "" {
		r.Title = *title
		r.Name = *title
	}
	if prompt != nil && *prompt != "" {
		r.Prompt = *prompt
	}
	if severity != nil && *severity != "" {
		r.Severity = *severity
	}
	if active != nil {
		r.Active = *active
		if *active {
			r.Status = "ACTIVE"
		} else {
			r.Status = "INACTIVE"
		}
	}
	r.UpdatedAt = time.Now().UTC()
	cp := *r
	return &cp, nil
}

func (m *MemoryLiveBackends) DeleteRule(_ context.Context, wsID uuid.UUID, ruleID string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r, ok := m.Rules[ruleID]; ok && r.OrganizationID == wsID.String() {
		delete(m.Rules, ruleID)
		return true, nil
	}
	return false, nil
}

func (m *MemoryLiveBackends) CreateMemory(_ context.Context, wsID uuid.UUID, rec MemoryRecord) (*MemoryRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec.UUID = uuid.New().String()
	rec.OrganizationID = wsID.String()
	now := time.Now().UTC()
	rec.CreatedAt = now
	rec.UpdatedAt = now
	cp := rec
	m.Memories[rec.UUID] = &cp
	return &cp, nil
}

func (m *MemoryLiveBackends) FindMemories(_ context.Context, wsID uuid.UUID, query string) ([]*MemoryRecord, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]*MemoryRecord, 0)
	lq := strings.ToLower(query)
	for _, mem := range m.Memories {
		if mem.OrganizationID == wsID.String() && (query == "" || strings.Contains(strings.ToLower(mem.Content), lq)) {
			cp := *mem
			out = append(out, &cp)
		}
	}
	return out, nil
}
