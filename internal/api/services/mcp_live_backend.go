package services

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/analytics/olap"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/explain"
	"github.com/scandrix/backend/internal/issues"
	mcptools "github.com/scandrix/backend/internal/mcp/tools"
	"github.com/scandrix/backend/internal/planning"
	"github.com/scandrix/backend/internal/platform/domain/types"
	drixycontracts "github.com/scandrix/backend/internal/rules/drixy/domain/contracts"
	"github.com/scandrix/backend/internal/rules/drixy/domain/entities"
	"github.com/scandrix/backend/internal/rules/drixy/domain/interfaces"
	"github.com/scandrix/backend/internal/triage"
	"github.com/scandrix/backend/internal/verify"
	"github.com/scandrix/backend/pkg/models"
)

// MCPLiveBackend adapts tenant-scoped PostgreSQL repositories and live SCM adapters
// for multi-tenant HTTP MCP tool calls (never reading server CWD or RAM globals).
type MCPLiveBackend struct {
	repo           *database.Repository
	scmResolver    *SCMContextResolver
	drixyRepo      drixycontracts.IDrixyRulesRepository
	scanDispatcher *DeepScanDispatcher
}

// SetScanDispatcher attaches the bounded deep-scan execution queue for MCP-triggered scans.
func (b *MCPLiveBackend) SetScanDispatcher(d *DeepScanDispatcher) *MCPLiveBackend {
	if b != nil {
		b.scanDispatcher = d
	}
	return b
}

// NewMCPLiveBackend constructs the live multi-tenant MCP backend bridge.
func NewMCPLiveBackend(
	repo *database.Repository,
	scmResolver *SCMContextResolver,
	drixyRepo drixycontracts.IDrixyRulesRepository,
) *MCPLiveBackend {
	return &MCPLiveBackend{
		repo:        repo,
		scmResolver: scmResolver,
		drixyRepo:   drixyRepo,
	}
}

func (b *MCPLiveBackend) resolveSCMRepo(ctx context.Context, wsID uuid.UUID, repoID string) (*ResolvedSCMContext, error) {
	if b == nil || b.scmResolver == nil {
		return nil, errors.New("SCM resolver unavailable")
	}
	repoUUID, err := uuid.Parse(strings.TrimSpace(repoID))
	if err != nil || repoUUID == uuid.Nil {
		return nil, fmt.Errorf("valid repositoryId UUID required")
	}
	return b.scmResolver.Resolve(ctx, wsID, repoUUID)
}

func (b *MCPLiveBackend) ListRepositories(ctx context.Context, wsID uuid.UUID) ([]mcptools.RepositoryRecord, error) {
	if b == nil || b.repo == nil {
		return nil, errors.New("database repository unavailable")
	}
	repos, err := b.repo.ListTrackedRepositories(ctx, wsID)
	if err != nil {
		return nil, err
	}
	out := make([]mcptools.RepositoryRecord, 0, len(repos))
	for _, r := range repos {
		out = append(out, mcptools.RepositoryRecord{
			ID:            r.ID.String(),
			Name:          r.NamespacePath,
			Selected:      r.IsActive,
			DefaultBranch: r.DefaultBranch,
			WorkspaceID:   r.WorkspaceID.String(),
			Project: map[string]any{
				"provider":    string(r.Provider),
				"external_id": r.ExternalID,
			},
		})
	}
	return out, nil
}

func (b *MCPLiveBackend) ListPullRequests(ctx context.Context, wsID uuid.UUID, repoID string) ([]mcptools.PullRequestRecord, error) {
	if b == nil || b.repo == nil {
		return nil, errors.New("database repository unavailable")
	}
	filter := models.PullRequestExecutionFilter{Page: 1, Limit: 50}
	if strings.TrimSpace(repoID) != "" {
		if id, err := uuid.Parse(strings.TrimSpace(repoID)); err == nil && id != uuid.Nil {
			filter.RepositoryID = &id
		}
	}
	page, err := b.repo.ListPullRequestExecutions(ctx, wsID, filter)
	if err != nil {
		return nil, err
	}
	if page == nil {
		return []mcptools.PullRequestRecord{}, nil
	}
	out := make([]mcptools.PullRequestRecord, 0, len(page.Data))
	for _, item := range page.Data {
		out = append(out, enrichedPRToMCPRecord(wsID, item))
	}
	return out, nil
}

func (b *MCPLiveBackend) GetPullRequest(ctx context.Context, wsID uuid.UUID, repoID, prID string, prNumber int) (*mcptools.PullRequestRecord, error) {
	if b == nil || b.repo == nil {
		return nil, errors.New("database repository unavailable")
	}
	filter := models.PullRequestExecutionFilter{Page: 1, Limit: 50}
	if strings.TrimSpace(repoID) != "" {
		if id, err := uuid.Parse(strings.TrimSpace(repoID)); err == nil && id != uuid.Nil {
			filter.RepositoryID = &id
		}
	}
	if prNumber > 0 {
		filter.PullRequestNumber = &prNumber
	}
	page, err := b.repo.ListPullRequestExecutions(ctx, wsID, filter)
	if err != nil {
		return nil, err
	}
	if page == nil {
		return nil, nil
	}
	for _, item := range page.Data {
		if (prID != "" && item.UUID.String() == prID) || (prNumber > 0 && item.PullRequestNumber == prNumber) {
			rec := enrichedPRToMCPRecord(wsID, item)
			return &rec, nil
		}
	}
	return nil, nil
}

func enrichedPRToMCPRecord(wsID uuid.UUID, item models.EnrichedPullRequestExecution) mcptools.PullRequestRecord {
	return mcptools.PullRequestRecord{
		ID:             item.UUID.String(),
		Number:         item.PullRequestNumber,
		Title:          item.PullRequestTitle,
		State:          item.Status,
		OrganizationID: wsID.String(),
		PRURL:          item.URL,
		CreatedAt:      item.CreatedAt.UTC().Format(time.RFC3339),
		RepositoryData: map[string]any{
			"id":   item.RepositoryID,
			"name": item.RepositoryName,
		},
		Head: map[string]any{"ref": item.HeadBranchRef, "sha": item.HeadSHA},
		Base: map[string]any{"ref": item.BaseBranchRef, "sha": item.BaseSHA},
		User: map[string]any{"login": item.Author},
	}
}

func (b *MCPLiveBackend) ListCommits(ctx context.Context, wsID uuid.UUID, repoID, branch string) ([]mcptools.CommitRecord, error) {
	resolved, err := b.resolveSCMRepo(ctx, wsID, repoID)
	if err != nil {
		return nil, err
	}
	targetBranch := strings.TrimSpace(branch)
	if targetBranch == "" && resolved.Tracked != nil {
		targetBranch = resolved.Tracked.DefaultBranch
	}
	commits, err := resolved.Adapter.GetCommits(ctx, resolved.OrgData, &resolved.Descriptor, targetBranch, "")
	if err != nil {
		return nil, err
	}
	out := make([]mcptools.CommitRecord, 0, len(commits))
	for _, c := range commits {
		if c == nil {
			continue
		}
		out = append(out, mcptools.CommitRecord{
			SHA:         c.SHA,
			Message:     c.Message,
			CommittedAt: c.Date.UTC().Format(time.RFC3339),
			URL:         c.URL,
			Author: map[string]any{
				"name":  c.AuthorName,
				"email": c.AuthorEmail,
				"login": c.AuthorLogin,
			},
		})
	}
	return out, nil
}

func (b *MCPLiveBackend) ListRepositoryFiles(ctx context.Context, wsID uuid.UUID, repoID, branch, pathFilter, extFilter string) ([]string, error) {
	resolved, err := b.resolveSCMRepo(ctx, wsID, repoID)
	if err != nil {
		return nil, err
	}
	targetBranch := strings.TrimSpace(branch)
	if targetBranch == "" && resolved.Tracked != nil {
		targetBranch = resolved.Tracked.DefaultBranch
	}
	var filePatterns []string
	if strings.TrimSpace(extFilter) != "" {
		filePatterns = append(filePatterns, "*"+strings.TrimSpace(extFilter))
	}
	files, err := resolved.Adapter.GetRepositoryAllFiles(ctx, resolved.OrgData, resolved.Descriptor, targetBranch, filePatterns, nil, 500)
	if err != nil {
		return nil, err
	}
	cleanPrefix := strings.TrimPrefix(strings.TrimSpace(pathFilter), "./")
	cleanPrefix = strings.TrimPrefix(cleanPrefix, "/")
	out := make([]string, 0, len(files))
	for _, f := range files {
		if f == nil {
			continue
		}
		rel := strings.TrimPrefix(strings.TrimSpace(f.Path), "/")
		if mcptools.IsSensitiveRepoRelativePath(rel) {
			continue
		}
		if cleanPrefix != "" && cleanPrefix != "." && !strings.HasPrefix(rel, cleanPrefix) {
			continue
		}
		if extFilter != "" && !strings.HasSuffix(rel, extFilter) {
			continue
		}
		out = append(out, rel)
	}
	return out, nil
}

func (b *MCPLiveBackend) GetRepositoryFileContent(ctx context.Context, wsID uuid.UUID, repoID, filePath, ref string) (string, error) {
	cleanRel, err := mcptools.NormalizeRepoRelativePath(filePath)
	if err != nil {
		return "", err
	}
	resolved, err := b.resolveSCMRepo(ctx, wsID, repoID)
	if err != nil {
		return "", err
	}
	targetRef := strings.TrimSpace(ref)
	if targetRef == "" && resolved.Tracked != nil {
		targetRef = resolved.Tracked.DefaultBranch
	}
	file, err := resolved.Adapter.GetRepositoryContentFile(ctx, resolved.OrgData, &resolved.Descriptor, cleanRel, targetRef)
	if err != nil {
		return "", err
	}
	if file == nil {
		return "", fmt.Errorf("file %s not found", cleanRel)
	}
	return file.Content, nil
}

func (b *MCPLiveBackend) GetRepositoryLanguages(ctx context.Context, wsID uuid.UUID, repoID string) (map[string]int, error) {
	resolved, err := b.resolveSCMRepo(ctx, wsID, repoID)
	if err != nil {
		return nil, err
	}
	langs, err := resolved.Adapter.GetLanguageRepository(ctx, resolved.OrgData, &resolved.Descriptor)
	if err != nil {
		return nil, err
	}
	if langs == nil {
		langs = map[string]int{}
	}
	return langs, nil
}

func (b *MCPLiveBackend) GetPullRequestDiff(ctx context.Context, wsID uuid.UUID, repoID string, prNumber int, filePath string) (string, error) {
	resolved, err := b.resolveSCMRepo(ctx, wsID, repoID)
	if err != nil {
		return "", err
	}
	files, err := resolved.Adapter.GetFilesByPullRequestId(ctx, resolved.OrgData, &resolved.Descriptor, prNumber)
	if err != nil {
		return "", err
	}
	var targetClean string
	if strings.TrimSpace(filePath) != "" {
		clean, nErr := mcptools.NormalizeRepoRelativePath(filePath)
		if nErr != nil {
			return "", nErr
		}
		targetClean = clean
	}
	var sb strings.Builder
	for _, f := range files {
		if f == nil || mcptools.IsSensitiveRepoRelativePath(f.Filename) {
			continue
		}
		if targetClean != "" && strings.TrimPrefix(f.Filename, "/") != targetClean {
			continue
		}
		if f.Patch != "" {
			if targetClean == "" {
				fmt.Fprintf(&sb, "diff --git a/%s b/%s\n%s\n", f.Filename, f.Filename, f.Patch)
			} else {
				return f.Patch, nil
			}
		}
	}
	return strings.TrimSpace(sb.String()), nil
}

func (b *MCPLiveBackend) ListSCMIssues(ctx context.Context, wsID uuid.UUID, repoID string) ([]mcptools.SCMIssueRecord, error) {
	resolved, err := b.resolveSCMRepo(ctx, wsID, repoID)
	if err != nil {
		return nil, err
	}
	items, err := resolved.Adapter.ListIssues(ctx, types.ListIssuesParams{
		OrganizationAndTeamData: resolved.OrgData,
		Repository: types.RepoOwnerName{
			Owner: resolved.Descriptor.Owner,
			Name:  resolved.Descriptor.Name,
		},
	})
	if err != nil {
		return nil, err
	}
	out := make([]mcptools.SCMIssueRecord, 0, len(items))
	for _, it := range items {
		out = append(out, scmIssueToMCPRecord(wsID, it))
	}
	return out, nil
}

func (b *MCPLiveBackend) GetSCMIssue(ctx context.Context, wsID uuid.UUID, repoID string, issueNumber int) (*mcptools.SCMIssueRecord, error) {
	resolved, err := b.resolveSCMRepo(ctx, wsID, repoID)
	if err != nil {
		return nil, err
	}
	it, err := resolved.Adapter.GetIssue(ctx, types.GetIssueParams{
		OrganizationAndTeamData: resolved.OrgData,
		Repository: types.RepoOwnerName{
			Owner: resolved.Descriptor.Owner,
			Name:  resolved.Descriptor.Name,
		},
		IssueNumber: issueNumber,
	})
	if err != nil || it == nil {
		return nil, err
	}
	rec := scmIssueToMCPRecord(wsID, *it)
	return &rec, nil
}

func scmIssueToMCPRecord(wsID uuid.UUID, it types.CodeManagementIssue) mcptools.SCMIssueRecord {
	var body string
	if it.Body != nil {
		body = *it.Body
	} else {
		body = it.Description
	}
	var closedAt string
	if it.ClosedAt != nil {
		closedAt = *it.ClosedAt
	}
	author := map[string]any{}
	if it.Author != nil {
		author["username"] = it.Author.Username
	}
	return mcptools.SCMIssueRecord{
		ID:             it.ID,
		OrganizationID: wsID.String(),
		Number:         it.Number,
		Title:          it.Title,
		Body:           body,
		State:          it.State,
		URL:            it.URL,
		Labels:         it.Labels,
		Assignees:      it.Assignees,
		Author:         author,
		CreatedAt:      it.CreatedAt,
		UpdatedAt:      it.UpdatedAt,
		ClosedAt:       closedAt,
		Platform:       string(it.Platform),
	}
}

func (b *MCPLiveBackend) CreateIssue(ctx context.Context, wsID uuid.UUID, rec mcptools.ScanDrixIssueRecord) (*mcptools.ScanDrixIssueRecord, error) {
	if b == nil || b.repo == nil {
		return nil, errors.New("database repository unavailable")
	}
	repoUUID := uuid.Nil
	if strings.TrimSpace(rec.RepositoryID) != "" {
		parsed, err := uuid.Parse(strings.TrimSpace(rec.RepositoryID))
		if err == nil {
			repoUUID = parsed
		}
	}
	ti := &issues.TrackedIssue{
		ID:           uuid.New(),
		WorkspaceID:  wsID,
		RepositoryID: repoUUID,
		Title:        rec.Title,
		Description:  rec.Description,
		FilePath:     rec.FilePath,
		StartLine:    rec.Line,
		EndLine:      rec.Line,
		Severity:     models.FindingSeverity(strings.ToUpper(strings.TrimSpace(rec.Severity))),
		Category:     strings.TrimSpace(rec.Category),
		Status:       issues.StatusOpen,
	}
	if err := b.repo.CreateTrackedIssue(ctx, ti); err != nil {
		return nil, err
	}
	out := trackedIssueToMCPRecord(*ti)
	return &out, nil
}

func (b *MCPLiveBackend) ListIssues(ctx context.Context, wsID uuid.UUID, status, severity string) ([]mcptools.ScanDrixIssueRecord, error) {
	if b == nil || b.repo == nil {
		return nil, errors.New("database repository unavailable")
	}
	items, _, err := b.repo.ListTrackedIssues(ctx, wsID, issues.IssueStatus(strings.TrimSpace(status)), 100, 0)
	if err != nil {
		return nil, err
	}
	out := make([]mcptools.ScanDrixIssueRecord, 0, len(items))
	for _, it := range items {
		if severity != "" && !strings.EqualFold(string(it.Severity), strings.TrimSpace(severity)) {
			continue
		}
		out = append(out, trackedIssueToMCPRecord(it))
	}
	return out, nil
}

func (b *MCPLiveBackend) GetIssue(ctx context.Context, wsID uuid.UUID, issueID string) (*mcptools.ScanDrixIssueRecord, error) {
	if b == nil || b.repo == nil {
		return nil, errors.New("database repository unavailable")
	}
	id, err := uuid.Parse(strings.TrimSpace(issueID))
	if err != nil || id == uuid.Nil {
		return nil, nil
	}
	it, err := b.repo.GetTrackedIssue(ctx, wsID, id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	if it == nil {
		return nil, nil
	}
	out := trackedIssueToMCPRecord(*it)
	return &out, nil
}

func (b *MCPLiveBackend) UpdateIssueStatus(ctx context.Context, wsID uuid.UUID, issueID, status string) (*mcptools.ScanDrixIssueRecord, error) {
	if b == nil || b.repo == nil {
		return nil, errors.New("database repository unavailable")
	}
	id, err := uuid.Parse(strings.TrimSpace(issueID))
	if err != nil || id == uuid.Nil {
		return nil, nil
	}
	if err := b.repo.UpdateTrackedIssueStatus(ctx, wsID, id, issues.IssueStatus(status)); err != nil {
		return nil, err
	}
	return b.GetIssue(ctx, wsID, issueID)
}

func (b *MCPLiveBackend) UpdateIssueCategory(ctx context.Context, wsID uuid.UUID, issueID, category string) (*mcptools.ScanDrixIssueRecord, error) {
	if b == nil || b.repo == nil {
		return nil, errors.New("database repository unavailable")
	}
	id, err := uuid.Parse(strings.TrimSpace(issueID))
	if err != nil || id == uuid.Nil {
		return nil, nil
	}
	if err := b.repo.UpdateTrackedIssueCategory(ctx, wsID, id, category); err != nil {
		return nil, err
	}
	return b.GetIssue(ctx, wsID, issueID)
}

func (b *MCPLiveBackend) DeleteIssue(ctx context.Context, wsID uuid.UUID, issueID string) (bool, error) {
	if b == nil || b.repo == nil {
		return false, errors.New("database repository unavailable")
	}
	id, err := uuid.Parse(strings.TrimSpace(issueID))
	if err != nil || id == uuid.Nil {
		return false, nil
	}
	return b.repo.DeleteTrackedIssue(ctx, wsID, id)
}

func trackedIssueToMCPRecord(it issues.TrackedIssue) mcptools.ScanDrixIssueRecord {
	repoStr := ""
	if it.RepositoryID != uuid.Nil {
		repoStr = it.RepositoryID.String()
	}
	return mcptools.ScanDrixIssueRecord{
		ID:             it.ID.String(),
		OrganizationID: it.WorkspaceID.String(),
		RepositoryID:   repoStr,
		Title:          it.Title,
		Description:    it.Description,
		Severity:       string(it.Severity),
		Category:       it.Category,
		Status:         string(it.Status),
		FilePath:       it.FilePath,
		Line:           it.StartLine,
		CreatedAt:      it.CreatedAt,
		UpdatedAt:      it.UpdatedAt,
	}
}

func (b *MCPLiveBackend) ListRules(ctx context.Context, wsID uuid.UUID, repoID string) ([]*mcptools.DrixyRuleRecord, error) {
	if b == nil || b.drixyRepo == nil {
		return nil, errors.New("rules repository unavailable")
	}
	entity, err := b.drixyRepo.FindByOrganizationID(ctx, wsID.String())
	if err != nil {
		return nil, err
	}
	if entity == nil {
		return []*mcptools.DrixyRuleRecord{}, nil
	}
	out := make([]*mcptools.DrixyRuleRecord, 0)
	for _, r := range entity.Rules() {
		if repoID != "" && r.RepositoryID != "" && r.RepositoryID != repoID {
			continue
		}
		out = append(out, drixyRuleToMCPRecord(wsID, r))
	}
	return out, nil
}

func (b *MCPLiveBackend) CreateRule(ctx context.Context, wsID uuid.UUID, rec mcptools.DrixyRuleRecord) (*mcptools.DrixyRuleRecord, error) {
	if b == nil || b.drixyRepo == nil {
		return nil, errors.New("rules repository unavailable")
	}
	now := time.Now().UTC()
	newRule := interfaces.DrixyRule{
		UUID:         uuid.New().String(),
		Title:        rec.Title,
		Rule:         rec.Prompt,
		Status:       interfaces.DrixyRulesStatusActive,
		Severity:     rec.Severity,
		Label:        rec.Category,
		Type:         interfaces.DrixyRulesTypeStandard,
		RepositoryID: rec.RepositoryID,
		Origin:       interfaces.DrixyRulesOriginMCPAgent,
		Scope:        interfaces.DrixyRulesScopePullRequest,
		CreatedAt:    &now,
		UpdatedAt:    &now,
	}
	entity, err := b.drixyRepo.FindByOrganizationID(ctx, wsID.String())
	if err != nil {
		return nil, err
	}
	if entity == nil {
		_, err = b.drixyRepo.Create(ctx, &interfaces.DrixyRules{
			OrganizationID: wsID.String(),
			Rules:          []interfaces.DrixyRule{newRule},
		})
	} else {
		rules := append(entity.Rules(), newRule)
		updated := entities.NewDrixyRulesEntity(interfaces.DrixyRules{
			UUID:           entity.UUID(),
			OrganizationID: entity.OrganizationID(),
			Rules:          rules,
			CreatedAt:      entity.CreatedAt(),
		})
		err = b.drixyRepo.Save(ctx, updated)
	}
	if err != nil {
		return nil, err
	}
	return drixyRuleToMCPRecord(wsID, newRule), nil
}

func (b *MCPLiveBackend) UpdateRule(ctx context.Context, wsID uuid.UUID, ruleID string, title, prompt, severity *string, active *bool) (*mcptools.DrixyRuleRecord, error) {
	if b == nil || b.drixyRepo == nil {
		return nil, errors.New("rules repository unavailable")
	}
	entity, err := b.drixyRepo.FindByOrganizationID(ctx, wsID.String())
	if err != nil || entity == nil {
		return nil, err
	}
	rules := entity.Rules()
	var updatedRule *interfaces.DrixyRule
	now := time.Now().UTC()
	for i := range rules {
		if rules[i].UUID == ruleID {
			if title != nil {
				rules[i].Title = *title
			}
			if prompt != nil {
				rules[i].Rule = *prompt
			}
			if severity != nil {
				rules[i].Severity = *severity
			}
			if active != nil {
				if *active {
					rules[i].Status = interfaces.DrixyRulesStatusActive
				} else {
					rules[i].Status = interfaces.DrixyRulesStatusPaused
				}
			}
			rules[i].UpdatedAt = &now
			cp := rules[i]
			updatedRule = &cp
			break
		}
	}
	if updatedRule == nil {
		return nil, nil
	}
	nextEntity := entities.NewDrixyRulesEntity(interfaces.DrixyRules{
		UUID:           entity.UUID(),
		OrganizationID: entity.OrganizationID(),
		Rules:          rules,
		CreatedAt:      entity.CreatedAt(),
	})
	if err := b.drixyRepo.Save(ctx, nextEntity); err != nil {
		return nil, err
	}
	return drixyRuleToMCPRecord(wsID, *updatedRule), nil
}

func (b *MCPLiveBackend) DeleteRule(ctx context.Context, wsID uuid.UUID, ruleID string) (bool, error) {
	if b == nil || b.drixyRepo == nil {
		return false, errors.New("rules repository unavailable")
	}
	entity, err := b.drixyRepo.FindByOrganizationID(ctx, wsID.String())
	if err != nil || entity == nil {
		return false, err
	}
	found := false
	for _, r := range entity.Rules() {
		if r.UUID == ruleID {
			found = true
			break
		}
	}
	if !found {
		return false, nil
	}
	if err := b.drixyRepo.DeleteRule(ctx, wsID.String(), ruleID); err != nil {
		return false, err
	}
	return true, nil
}

func drixyRuleToMCPRecord(wsID uuid.UUID, r interfaces.DrixyRule) *mcptools.DrixyRuleRecord {
	var createdAt, updatedAt time.Time
	if r.CreatedAt != nil {
		createdAt = *r.CreatedAt
	}
	if r.UpdatedAt != nil {
		updatedAt = *r.UpdatedAt
	}
	scope := "ORGANIZATION"
	if strings.TrimSpace(r.RepositoryID) != "" {
		scope = "REPOSITORY"
	}
	active := r.Status == interfaces.DrixyRulesStatusActive || r.Status == ""
	statusStr := strings.ToUpper(string(r.Status))
	if statusStr == "" {
		statusStr = "ACTIVE"
	}
	return &mcptools.DrixyRuleRecord{
		UUID:           r.UUID,
		ID:             r.UUID,
		OrganizationID: wsID.String(),
		RepositoryID:   r.RepositoryID,
		Title:          r.Title,
		Name:           r.Title,
		Description:    r.Rule,
		Prompt:         r.Rule,
		Severity:       r.Severity,
		Category:       r.Label,
		Scope:          scope,
		Status:         statusStr,
		Active:         active,
		CreatedAt:      createdAt,
		UpdatedAt:      updatedAt,
	}
}

func (b *MCPLiveBackend) CreateMemory(ctx context.Context, wsID uuid.UUID, rec mcptools.MemoryRecord) (*mcptools.MemoryRecord, error) {
	if b == nil || b.repo == nil {
		return nil, errors.New("database repository unavailable")
	}
	sum := sha256.Sum256([]byte(wsID.String() + ":" + rec.Category + ":" + rec.Content))
	mem := &database.SecurityMemoryRecord{
		ID:                 uuid.New(),
		WorkspaceID:        wsID,
		FindingFingerprint: "mcp:" + hex.EncodeToString(sum[:16]),
		Category:           rec.Category,
		RuleID:             rec.RepositoryID,
		CodeSnippet:        rec.Content,
		Justification:      rec.Content,
	}
	if err := b.repo.SaveSecurityMemory(ctx, wsID, mem); err != nil {
		return nil, err
	}
	return &mcptools.MemoryRecord{
		UUID:           mem.ID.String(),
		OrganizationID: wsID.String(),
		RepositoryID:   mem.RuleID,
		Content:        rec.Content,
		Category:       mem.Category,
		CreatedAt:      mem.CreatedAt,
		UpdatedAt:      mem.CreatedAt,
	}, nil
}

func (b *MCPLiveBackend) FindMemories(ctx context.Context, wsID uuid.UUID, query string) ([]*mcptools.MemoryRecord, error) {
	if b == nil || b.repo == nil {
		return nil, errors.New("database repository unavailable")
	}
	rows, err := b.repo.SearchSecurityMemoriesText(ctx, wsID, query, 50)
	if err != nil {
		return nil, err
	}
	out := make([]*mcptools.MemoryRecord, 0, len(rows))
	for _, r := range rows {
		content := r.Justification
		if strings.TrimSpace(content) == "" {
			content = r.CodeSnippet
		}
		out = append(out, &mcptools.MemoryRecord{
			UUID:           r.ID.String(),
			OrganizationID: r.WorkspaceID.String(),
			RepositoryID:   r.RuleID,
			Content:        content,
			Category:       r.Category,
			CreatedAt:      r.CreatedAt,
			UpdatedAt:      r.CreatedAt,
		})
	}
	return out, nil
}

func (b *MCPLiveBackend) ListSecurityFindings(ctx context.Context, wsID uuid.UUID, repoID *uuid.UUID, statusFilter string, focusMode bool, limit int) ([]mcptools.SecurityFindingSummary, error) {
	if b == nil || b.repo == nil {
		return nil, errors.New("database repository unavailable")
	}
	items, err := b.repo.ListSecurityFindings(ctx, wsID, repoID, statusFilter, focusMode, limit)
	if err != nil {
		return nil, err
	}
	out := make([]mcptools.SecurityFindingSummary, 0, len(items))
	for _, it := range items {
		out = append(out, mcptools.SecurityFindingSummary{
			ID:                 it.ID,
			RepositoryID:       it.RepositoryID,
			SecurityScanID:     it.SecurityScanID,
			Title:              it.Title,
			Description:        it.Description,
			FilePath:           it.FilePath,
			StartLine:          it.StartLine,
			EndLine:            it.EndLine,
			Severity:           it.Severity,
			Status:             it.Status,
			Remediation:        it.Remediation,
			VulnerabilityClass: it.VulnerabilityClass,
			CWE:                it.CWE,
			VEXStatus:          it.VEXStatus,
			Fingerprint:        it.Fingerprint,
		})
	}
	return out, nil
}

func (b *MCPLiveBackend) UpdateSecurityFinding(ctx context.Context, wsID, findingID uuid.UUID, status, vexStatus, note string) (*mcptools.SecurityFindingSummary, error) {
	if b == nil || b.repo == nil {
		return nil, errors.New("database repository unavailable")
	}
	it, err := b.repo.UpdateSecurityFindingStatus(ctx, wsID, findingID, status, vexStatus, note)
	if err != nil {
		return nil, err
	}
	return &mcptools.SecurityFindingSummary{
		ID:                 it.ID,
		RepositoryID:       it.RepositoryID,
		SecurityScanID:     it.SecurityScanID,
		Title:              it.Title,
		Description:        it.Description,
		FilePath:           it.FilePath,
		StartLine:          it.StartLine,
		EndLine:            it.EndLine,
		Severity:           it.Severity,
		Status:             it.Status,
		Remediation:        it.Remediation,
		VulnerabilityClass: it.VulnerabilityClass,
		CWE:                it.CWE,
		VEXStatus:          it.VEXStatus,
		Fingerprint:        it.Fingerprint,
	}, nil
}

func (b *MCPLiveBackend) ListSecurityScans(ctx context.Context, wsID uuid.UUID, limit int) ([]mcptools.SecurityScanSummary, error) {
	if b == nil || b.repo == nil {
		return nil, errors.New("database repository unavailable")
	}
	items, err := b.repo.ListSecurityScans(ctx, wsID, limit)
	if err != nil {
		return nil, err
	}
	out := make([]mcptools.SecurityScanSummary, 0, len(items))
	for _, s := range items {
		out = append(out, mcptools.SecurityScanSummary{
			UUID:         s.UUID,
			RepositoryID: s.Repository.ID,
			Repository:   s.Repository.FullName,
			Status:       s.Status,
			Mode:         s.Mode,
			MaxUsd:       s.Budget.MaxUsd,
			MaxTokens:    s.Budget.MaxTokens,
			SpendUsd:     s.Spend.Usd,
			CreatedAt:    s.CreatedAt,
		})
	}
	return out, nil
}

func (b *MCPLiveBackend) StartSecurityScan(ctx context.Context, wsID, repoID uuid.UUID, mode string, maxUsd *float64, maxTokens *int64) (*mcptools.SecurityScanSummary, error) {
	if b == nil || b.repo == nil {
		return nil, errors.New("database repository unavailable")
	}
	rec, err := b.repo.CreateSecurityScan(ctx, wsID, nil, repoID, mode, nil, maxUsd, maxTokens)
	if err != nil {
		return nil, err
	}
	if b.scmResolver != nil {
		scanUUID, _ := uuid.Parse(rec.UUID)
		if b.scanDispatcher != nil {
			if submitErr := b.scanDispatcher.Submit(wsID, repoID, scanUUID, rec.Mode, nil, maxUsd, maxTokens); submitErr != nil {
				return nil, submitErr
			}
		} else {
			_ = EnqueueDeepSecurityScan(ctx, b.repo, b.scmResolver, nil, wsID, repoID, scanUUID, rec.Mode, nil, maxUsd, maxTokens)
		}
	}
	return &mcptools.SecurityScanSummary{
		UUID:         rec.UUID,
		RepositoryID: rec.Repository.ID,
		Repository:   rec.Repository.FullName,
		Status:       rec.Status,
		Mode:         rec.Mode,
		MaxUsd:       rec.Budget.MaxUsd,
		MaxTokens:    rec.Budget.MaxTokens,
		SpendUsd:     rec.Spend.Usd,
		CreatedAt:    rec.CreatedAt,
	}, nil
}

func (b *MCPLiveBackend) ListCodingPlans(ctx context.Context, wsID uuid.UUID, limit int) ([]mcptools.CodingPlanSummary, error) {
	if b == nil || b.repo == nil || b.repo.Client() == nil {
		return nil, errors.New("database repository unavailable")
	}
	pStore := planning.NewPostgresStore(b.repo.Client())
	plans, err := pStore.ListPlans(ctx, wsID, limit)
	if err != nil {
		return nil, err
	}
	out := make([]mcptools.CodingPlanSummary, 0, len(plans))
	for _, p := range plans {
		var repoIDStr, actVerStr *string
		if p.RepositoryID != nil {
			s := p.RepositoryID.String()
			repoIDStr = &s
		}
		if p.ActiveVersionID != nil {
			s := p.ActiveVersionID.String()
			actVerStr = &s
		}
		out = append(out, mcptools.CodingPlanSummary{
			ID:              p.ID.String(),
			RepositoryID:    repoIDStr,
			SourceKind:      p.SourceKind,
			Title:           p.Title,
			Status:          string(p.Status),
			ActiveVersionID: actVerStr,
			UpdatedAt:       p.UpdatedAt.UTC().Format(time.RFC3339),
		})
	}
	return out, nil
}

func (b *MCPLiveBackend) GetCodingPlan(ctx context.Context, wsID, planID uuid.UUID) (*mcptools.CodingPlanDetail, error) {
	if b == nil || b.repo == nil || b.repo.Client() == nil {
		return nil, errors.New("database repository unavailable")
	}
	pStore := planning.NewPostgresStore(b.repo.Client())
	plan, versions, _, err := pStore.GetPlanBundle(ctx, wsID, planID)
	if err != nil {
		return nil, err
	}
	var repoIDStr, actVerStr *string
	if plan.RepositoryID != nil {
		s := plan.RepositoryID.String()
		repoIDStr = &s
	}
	if plan.ActiveVersionID != nil {
		s := plan.ActiveVersionID.String()
		actVerStr = &s
	}
	detail := &mcptools.CodingPlanDetail{
		Plan: mcptools.CodingPlanSummary{
			ID:              plan.ID.String(),
			RepositoryID:    repoIDStr,
			SourceKind:      plan.SourceKind,
			Title:           plan.Title,
			Status:          string(plan.Status),
			ActiveVersionID: actVerStr,
			UpdatedAt:       plan.UpdatedAt.UTC().Format(time.RFC3339),
		},
	}
	var activeVer *planning.CodingPlanVersion
	for i := range versions {
		if plan.ActiveVersionID != nil && versions[i].ID == *plan.ActiveVersionID {
			activeVer = &versions[i]
			break
		}
	}
	if activeVer == nil && len(versions) > 0 {
		activeVer = &versions[len(versions)-1]
	}
	if activeVer != nil {
		detail.ActiveVersionID = activeVer.ID.String()
		detail.VersionNum = activeVer.VersionNum
		detail.BaseCommitSHA = activeVer.BaseCommitSHA
		detail.ContentMarkdown = activeVer.SummaryMD + "\n\n" + activeVer.CombinedAgentPrompt
		detail.PhasesJSON = activeVer.Phases
	}
	return detail, nil
}

func (b *MCPLiveBackend) ListTriagePRsMCP(ctx context.Context, wsID uuid.UUID, stateFilter string, limit int) (any, error) {
	if b == nil || b.repo == nil || b.repo.Client() == nil {
		return nil, errors.New("database repository unavailable")
	}
	ts := triage.NewPostgresStore(b.repo.Client())
	prs, err := ts.ListPRs(ctx, wsID, uuid.Nil, triage.ListPRFilter{State: stateFilter, Limit: limit})
	if err != nil {
		return nil, err
	}
	return map[string]any{"pull_requests": prs}, nil
}

func (b *MCPLiveBackend) GetTriageFocusMCP(ctx context.Context, wsID, userID uuid.UUID) (any, error) {
	if b == nil || b.repo == nil || b.repo.Client() == nil {
		return nil, errors.New("database repository unavailable")
	}
	return triage.NewPostgresStore(b.repo.Client()).GetFocusView(ctx, wsID, userID, nil)
}

func (b *MCPLiveBackend) ListExplainSnapshotsMCP(ctx context.Context, wsID, repoID uuid.UUID, pullNumber int) (any, error) {
	if b == nil || b.repo == nil || b.repo.Client() == nil {
		return nil, errors.New("database repository unavailable")
	}
	snaps, err := explain.NewPostgresStore(b.repo.Client()).ListSnapshots(ctx, wsID, repoID, pullNumber)
	if err != nil {
		return nil, err
	}
	return map[string]any{"snapshots": snaps}, nil
}

func (b *MCPLiveBackend) ListVerifyRunsMCP(ctx context.Context, wsID uuid.UUID, limit int) (any, error) {
	if b == nil || b.repo == nil || b.repo.Client() == nil {
		return nil, errors.New("database repository unavailable")
	}
	runs, err := verify.NewPostgresStore(b.repo.Client()).ListRuns(ctx, wsID, nil, nil, limit)
	if err != nil {
		return nil, err
	}
	return map[string]any{"runs": runs}, nil
}

func (b *MCPLiveBackend) RunNLReportMCP(ctx context.Context, wsID uuid.UUID, nlPrompt string) (any, error) {
	if b == nil || b.repo == nil || b.repo.Client() == nil {
		return nil, errors.New("database repository unavailable")
	}
	gb, sb, win := olap.CompileNLPrompt(nlPrompt)
	run, csvOut, err := olap.NewReportsStore(b.repo.Client()).ExecuteNLReportQueryWithWindow(ctx, wsID, nil, gb, sb, win, "")
	if err != nil {
		return nil, err
	}
	return map[string]any{"run": run, "csv": csvOut}, nil
}
