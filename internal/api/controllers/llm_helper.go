package controllers

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/llm"
	"github.com/scandrix/backend/internal/llm/byok"
	"github.com/scandrix/backend/internal/platform/domain/types"
	"github.com/scandrix/backend/pkg/models"
)

// resolveWorkspaceModelSlot loads workspace BYOK parameters and resolves an executable LLM slot.
func resolveWorkspaceModelSlot(
	ctx context.Context,
	repo *database.Repository,
	gw *llm.Gateway,
	wsID uuid.UUID,
	repoNamespace, requestedModel string,
) (*byok.NormalizedModel, error) {
	if gw == nil || gw.Engine() == nil {
		return nil, fmt.Errorf("LLM gateway engine is not configured on this server")
	}
	revReq := llm.ReviewRequest{
		WorkspaceID:   wsID,
		RepoNamespace: repoNamespace,
		Model:         strings.TrimSpace(requestedModel),
	}
	if repo != nil && wsID != uuid.Nil {
		if param, err := repo.GetOrganizationParameter(ctx, wsID, models.OrgParamKeyBYOKConfig); err == nil && param != nil && len(param.ConfigValue) > 0 {
			if cfg, mErr := byok.MigrateLegacyToV2(param.ConfigValue); mErr == nil && cfg != nil {
				revReq.BYOKConfig = cfg
			}
		}
	}
	slot, err := gw.ResolveReviewSlot(revReq)
	if err != nil {
		return nil, err
	}
	if slot == nil || strings.TrimSpace(slot.Model) == "" {
		return nil, fmt.Errorf("no active model configured in workspace BYOK or managed defaults")
	}
	return slot, nil
}

func matchGlobPattern(pattern, filePath string) bool {
	p := filepath.ToSlash(strings.TrimPrefix(strings.TrimSpace(pattern), "/"))
	f := filepath.ToSlash(strings.TrimPrefix(strings.TrimSpace(filePath), "/"))
	if p == "" || f == "" {
		return false
	}
	if matched, _ := filepath.Match(p, f); matched {
		return true
	}
	if matched, _ := filepath.Match(p, filepath.Base(f)); matched {
		return true
	}
	if strings.Contains(p, "**") {
		prefix := strings.TrimSuffix(strings.Split(p, "**")[0], "/")
		if prefix == "" || strings.HasPrefix(f, prefix+"/") || f == prefix {
			return true
		}
	}
	if strings.HasSuffix(p, "/*") || strings.HasSuffix(p, "/") {
		dir := strings.TrimSuffix(strings.TrimSuffix(p, "*"), "/")
		return strings.HasPrefix(f, dir+"/") || f == dir
	}
	return strings.HasPrefix(f, p)
}

func matchesAgentScope(filePath string, includes, excludes []string) bool {
	for _, ex := range excludes {
		if matchGlobPattern(ex, filePath) {
			return false
		}
	}
	if len(includes) == 0 {
		return true
	}
	for _, inc := range includes {
		if matchGlobPattern(inc, filePath) {
			return true
		}
	}
	return false
}

func buildBoundedPRContext(files []*types.PullRequestFile, maxChars int) (string, []*types.PullRequestFile) {
	if maxChars <= 0 {
		maxChars = 28000
	}
	var sb strings.Builder
	included := make([]*types.PullRequestFile, 0, len(files))
	for _, f := range files {
		if f == nil || strings.TrimSpace(f.Filename) == "" {
			continue
		}
		block := fmt.Sprintf("### File: %s (%s, +%d/-%d)\n", f.Filename, f.Status, f.Additions, f.Deletions)
		if strings.TrimSpace(f.Patch) != "" {
			patch := f.Patch
			if len(patch) > 6000 {
				patch = patch[:6000] + "\n... [truncated]"
			}
			block += "```diff\n" + patch + "\n```\n\n"
		} else {
			block += "(no patch diff text available)\n\n"
		}
		if sb.Len()+len(block) > maxChars && len(included) > 0 {
			break
		}
		sb.WriteString(block)
		included = append(included, f)
	}
	return sb.String(), included
}
