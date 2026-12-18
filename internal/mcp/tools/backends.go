package tools

import (
	"context"
	"sync"

	"github.com/google/uuid"
)

// CodeBackend provides tenant-scoped PostgreSQL + SCM operations for code-management MCP tools.
type CodeBackend interface {
	ListRepositories(ctx context.Context, wsID uuid.UUID) ([]RepositoryRecord, error)
	ListPullRequests(ctx context.Context, wsID uuid.UUID, repoID string) ([]PullRequestRecord, error)
	GetPullRequest(ctx context.Context, wsID uuid.UUID, repoID, prID string, prNumber int) (*PullRequestRecord, error)
	ListCommits(ctx context.Context, wsID uuid.UUID, repoID, branch string) ([]CommitRecord, error)
	ListRepositoryFiles(ctx context.Context, wsID uuid.UUID, repoID, branch, pathFilter, extFilter string) ([]string, error)
	GetRepositoryFileContent(ctx context.Context, wsID uuid.UUID, repoID, filePath, ref string) (string, error)
	GetRepositoryLanguages(ctx context.Context, wsID uuid.UUID, repoID string) (map[string]int, error)
	GetPullRequestDiff(ctx context.Context, wsID uuid.UUID, repoID string, prNumber int, filePath string) (string, error)
	ListSCMIssues(ctx context.Context, wsID uuid.UUID, repoID string) ([]SCMIssueRecord, error)
	GetSCMIssue(ctx context.Context, wsID uuid.UUID, repoID string, issueNumber int) (*SCMIssueRecord, error)
}

// IssuesBackend provides tenant-scoped durable issue operations for MCP tools.
type IssuesBackend interface {
	CreateIssue(ctx context.Context, wsID uuid.UUID, rec ScanDrixIssueRecord) (*ScanDrixIssueRecord, error)
	ListIssues(ctx context.Context, wsID uuid.UUID, status, severity string) ([]ScanDrixIssueRecord, error)
	GetIssue(ctx context.Context, wsID uuid.UUID, issueID string) (*ScanDrixIssueRecord, error)
	UpdateIssueStatus(ctx context.Context, wsID uuid.UUID, issueID, status string) (*ScanDrixIssueRecord, error)
	UpdateIssueCategory(ctx context.Context, wsID uuid.UUID, issueID, category string) (*ScanDrixIssueRecord, error)
	DeleteIssue(ctx context.Context, wsID uuid.UUID, issueID string) (bool, error)
}

// RulesAndMemoryBackend provides tenant-scoped durable Drixy rules & memory operations.
type RulesAndMemoryBackend interface {
	ListRules(ctx context.Context, wsID uuid.UUID, repositoryID string) ([]*DrixyRuleRecord, error)
	CreateRule(ctx context.Context, wsID uuid.UUID, rec DrixyRuleRecord) (*DrixyRuleRecord, error)
	UpdateRule(ctx context.Context, wsID uuid.UUID, ruleID string, title, prompt, severity *string, active *bool) (*DrixyRuleRecord, error)
	DeleteRule(ctx context.Context, wsID uuid.UUID, ruleID string) (bool, error)
	CreateMemory(ctx context.Context, wsID uuid.UUID, rec MemoryRecord) (*MemoryRecord, error)
	FindMemories(ctx context.Context, wsID uuid.UUID, query string) ([]*MemoryRecord, error)
}

// LiveBackends bundles durable multi-tenant stores for HTTP MCP mode so handlers never
// fall back to host CWD files or process-global RAM maps.
type LiveBackends struct {
	mu            sync.RWMutex
	Code          CodeBackend
	Issues        IssuesBackend
	RulesMemory   RulesAndMemoryBackend
	Security      SecurityBackend
	Planning      PlanningBackend
	PlatformSuite PlatformSuiteBackend
}

func (b *LiveBackends) Set(code CodeBackend, issues IssuesBackend, rulesMem RulesAndMemoryBackend) {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.Code = code
	b.Issues = issues
	b.RulesMemory = rulesMem
	b.mu.Unlock()
}

func (b *LiveBackends) GetCode() CodeBackend {
	if b == nil {
		return nil
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.Code
}

func (b *LiveBackends) GetIssues() IssuesBackend {
	if b == nil {
		return nil
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.Issues
}

func (b *LiveBackends) GetRulesMemory() RulesAndMemoryBackend {
	if b == nil {
		return nil
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.RulesMemory
}
