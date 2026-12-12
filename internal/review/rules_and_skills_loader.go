// ScanDrix AI - Enterprise Multi-Agent Code Review Platform
// Copyright (c) 2026 ScanDrix Authors. All rights reserved.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package review

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	agentSkills "github.com/scandrix/backend/internal/agents/skills"
	"github.com/scandrix/backend/internal/platform"
	platformgithub "github.com/scandrix/backend/internal/platform/github"
	"github.com/scandrix/backend/internal/review/diff"
	revieworchestrator "github.com/scandrix/backend/internal/review/orchestrator"
	"github.com/scandrix/backend/internal/review/rulesengine"
	drixyEntities "github.com/scandrix/backend/internal/rules/drixy/domain/entities"
	drixyInterfaces "github.com/scandrix/backend/internal/rules/drixy/domain/interfaces"
	"github.com/scandrix/backend/pkg/models"
)

const (
	maxPromptRulesChars  = 12000
	maxSkillsPromptChars = 8000
	repoFetchTimeout     = 5 * time.Second
)

// DrixyRuleReader abstracts organization custom rules persistence for the review orchestrator.
type DrixyRuleReader interface {
	FindByOrganizationID(ctx context.Context, organizationID string) (*drixyEntities.DrixyRulesEntity, error)
}

type resolvedReviewGuidance struct {
	SpecialistRules     []revieworchestrator.DrixyRule
	DetectorRules       []*rulesengine.DrixyRule
	CombinedPromptRules string
	SkillsContext       string
	ActiveRulesCount    int
	ActiveSkillsCount   int
	RejectedSkillsCount int
}

var wellKnownRepoRuleFiles = []string{
	".drixy/rules.yaml",
	".drixy/rules.yml",
	".drixy/rules.json",
	".scandrix/rules.yaml",
	".scandrix/rules.yml",
	".scandrix/rules.json",
	"AGENTS.md",
	"CLAUDE.md",
	".github/copilot-instructions.md",
	".cursorrules",
	".windsurfrules",
}

var wellKnownRepoSkillFiles = []string{
	".scandrix/skills/review/SKILL.md",
	".scandrix/skills/drixy-reviewer/SKILL.md",
	".scandrix/skills/security/SKILL.md",
	".drixy/skills/review/SKILL.md",
}

func (o *Orchestrator) resolveRulesAndSkillsForReview(
	ctx context.Context,
	task ExecutionTask,
	patches []*diff.FilePatch,
) resolvedReviewGuidance {
	var out resolvedReviewGuidance
	if o == nil {
		return out
	}

	changedPaths := collectChangedPaths(patches)
	seenTitles := make(map[string]bool)
	seenDetectorIDs := make(map[string]bool)

	addRule := func(sr revieworchestrator.DrixyRule, det *rulesengine.DrixyRule) {
		key := strings.ToLower(strings.TrimSpace(sr.SourcePath + "::" + sr.Name + "::" + sr.Prompt))
		if key != "::" && seenTitles[key] {
			return
		}
		if key != "::" {
			seenTitles[key] = true
		}
		if sr.IsActive {
			out.SpecialistRules = append(out.SpecialistRules, sr)
			out.ActiveRulesCount++
		}
		if det != nil && det.Detector != nil && det.Detector.CompiledRegex != nil {
			detKey := strings.ToLower(strings.TrimSpace(det.Title + "::" + det.Detector.Pattern))
			if !seenDetectorIDs[detKey] {
				seenDetectorIDs[detKey] = true
				out.DetectorRules = append(out.DetectorRules, det)
			}
		}
	}

	// 1. Load Drixy Rules from PostgreSQL (`drixy_rules` aggregate).
	if o.drixyRulesReader != nil && task.WorkspaceID != uuid.Nil {
		entity, err := o.drixyRulesReader.FindByOrganizationID(ctx, task.WorkspaceID.String())
		if err != nil {
			slog.Warn("Failed loading organization drixy_rules for review",
				"workspace_id", task.WorkspaceID, "review_id", task.ReviewID, "error", err)
		} else if entity != nil {
			for _, dr := range entity.Rules() {
				if !isDrixyRuleApplicableToReview(dr, task, changedPaths) {
					continue
				}
				sr, dets := convertDBRuleForReview(dr, task)
				addRule(sr, nil)
				for _, d := range dets {
					addRule(revieworchestrator.DrixyRule{}, d)
				}
			}
		}
	}

	// 2. Load legacy/SQL custom review rules from `review_rules`.
	if o.repo != nil && task.WorkspaceID != uuid.Nil {
		dbRules, err := o.repo.ListReviewRules(ctx, task.WorkspaceID)
		if err != nil {
			slog.Warn("Failed loading workspace review_rules for review",
				"workspace_id", task.WorkspaceID, "review_id", task.ReviewID, "error", err)
		} else {
			for _, rr := range dbRules {
				if !rr.IsEnabled {
					continue
				}
				if rr.RepositoryID != nil && task.RepositoryID != uuid.Nil && *rr.RepositoryID != task.RepositoryID {
					continue
				}
				globs := splitPathGlobs(rr.PathPattern)
				if !ruleGlobsMatchAnyFile(globs, changedPaths) {
					continue
				}
				prompt := strings.TrimSpace(rr.Description)
				if prompt == "" || !strings.EqualFold(rr.RuleType, "regex") {
					if rr.RuleContent != "" && !strings.EqualFold(rr.RuleType, "regex") {
						if prompt != "" {
							prompt += "\nRule specification: " + strings.TrimSpace(rr.RuleContent)
						} else {
							prompt = strings.TrimSpace(rr.RuleContent)
						}
					}
				}
				if rr.Remediation != "" {
					prompt += "\nRemediation guidance: " + strings.TrimSpace(rr.Remediation)
				}
				sr := revieworchestrator.DrixyRule{
					ID:          rr.ID,
					OrgID:       rr.WorkspaceID,
					RepoID:      rr.RepositoryID,
					Name:        rr.Name,
					Description: rr.Description,
					Prompt:      prompt,
					Severity:    normalizeFindingSeverity(string(rr.Severity)),
					Scope:       "file",
					PathGlobs:   globs,
					IsActive:    true,
					CreatedAt:   rr.CreatedAt,
					UpdatedAt:   rr.UpdatedAt,
				}
				var det *rulesengine.DrixyRule
				if strings.EqualFold(rr.RuleType, "regex") && strings.TrimSpace(rr.RuleContent) != "" {
					if re, err := compileSafeDetectorRegex(rr.RuleContent, ""); err == nil && re != nil {
						det = &rulesengine.DrixyRule{
							ID:              rr.ID,
							OrgID:           rr.WorkspaceID,
							RepoID:          task.RepositoryID.String(),
							Slug:            "review-rule-" + rr.ID.String(),
							Title:           rr.Name,
							Description:     rr.Description,
							Severity:        normalizeFindingSeverity(string(rr.Severity)),
							Scope:           rulesengine.ScopeFile,
							PathGlobs:       globs,
							Status:          rulesengine.StatusActive,
							RemediationHint: rr.Remediation,
							Detector: &rulesengine.CompiledRuleDetector{
								Type:          rulesengine.DetectorRegex,
								Pattern:       rr.RuleContent,
								CompiledRegex: re,
							},
						}
					} else {
						slog.Warn("Skipping unsafe or invalid custom regex review rule",
							"rule_name", rr.Name, "rule_id", rr.ID, "error", err)
					}
				}
				addRule(sr, det)
			}
		}
	}

	// 3. Load in-repo rules and convention files from PR patches & repository head.
	scanner := rulesengine.NewInRepoRulesScanner()
	inRepoRules := make([]*rulesengine.DrixyRule, 0)
	if len(patches) > 0 {
		if patchRules, err := scanner.ScanPatches(patches); err == nil {
			inRepoRules = append(inRepoRules, patchRules...)
		}
	}

	inRepoSkills, patchRejectedSkills := extractInRepoSkillsFromPatches(patches)
	out.RejectedSkillsCount += patchRejectedSkills

	fetchedRepoFiles := o.fetchWellKnownRepoFiles(ctx, task, patches)
	if len(fetchedRepoFiles) > 0 {
		changedSet := make(map[string]bool, len(changedPaths))
		for _, cp := range changedPaths {
			changedSet[strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(cp)), "/")] = true
		}
		for relPath, content := range fetchedRepoFiles {
			if strings.HasSuffix(relPath, "/SKILL.md") || strings.EqualFold(filepath.Base(relPath), "SKILL.md") {
				manifest, err := agentSkills.ParseSkillManifest(string(content))
				if err != nil {
					slog.Warn("Skipping malformed in-repo skill", "path", relPath, "error", err)
					continue
				}
				manifest.RawPath = relPath
				if err := agentSkills.ValidateSkillManifestSafety(manifest); err != nil {
					out.RejectedSkillsCount++
					slog.Warn("Blocked unsafe in-repo skill during review resolution", "path", relPath, "error", err)
					continue
				}
				inRepoSkills = append(inRepoSkills, manifest)
				continue
			}

			lower := strings.ToLower(relPath)
			if strings.HasSuffix(lower, ".yaml") || strings.HasSuffix(lower, ".yml") || strings.HasSuffix(lower, ".json") {
				if parsed, err := scanner.ParseRuleFile(relPath, content); err == nil && parsed != nil {
					inRepoRules = append(inRepoRules, parsed)
					continue
				}
			}
			if res, err := scanner.ParseInstructionFile(relPath, content, rulesengine.InstructionLoadOptions{
				AutoEnforceNative: true,
				AutoEnforceIDE:    true,
				ChangedInPR:       changedSet,
			}); err == nil && res != nil {
				inRepoRules = append(inRepoRules, res.Rules...)
			}
		}
	}

	for _, ir := range inRepoRules {
		if ir == nil || (ir.Status != "" && ir.Status != rulesengine.StatusActive) {
			continue
		}
		if !ruleGlobsMatchAnyFile(ir.PathGlobs, changedPaths) {
			continue
		}
		sr := convertEngineRuleToSpecialist(ir, task)
		var det *rulesengine.DrixyRule
		if ir.Detector != nil && ir.Detector.CompiledRegex != nil {
			det = ir
		}
		addRule(sr, det)
	}

	// 4. Resolve & security-audit relevant Agent Skills (bundled + disk + in-repo).
	safeSkills, rejectedSkills := o.resolveAuditedSkillsForReview(changedPaths, inRepoSkills)
	out.RejectedSkillsCount += rejectedSkills
	out.ActiveSkillsCount = len(safeSkills)

	nonce := randomFenceNonce()
	if len(out.SpecialistRules) > 0 {
		rulesText := formatDrixyRulesPrompt(out.SpecialistRules)
		if rulesText != "" {
			out.CombinedPromptRules = wrapNonceFencedSection("custom_drixy_rules", nonce, rulesText)
		}
	}
	if len(safeSkills) > 0 {
		skillsText := formatAgentSkillsPrompt(safeSkills)
		if skillsText != "" {
			fencedSkills := wrapNonceFencedSection("agent_skills", nonce, skillsText)
			out.SkillsContext = fencedSkills
			if out.CombinedPromptRules != "" {
				out.CombinedPromptRules += "\n\n" + fencedSkills
			} else {
				out.CombinedPromptRules = fencedSkills
			}
		}
	}

	if out.ActiveRulesCount > 0 || len(out.DetectorRules) > 0 || out.ActiveSkillsCount > 0 || out.RejectedSkillsCount > 0 {
		slog.Info("Resolved review rules and agent skills",
			"review_id", task.ReviewID,
			"active_rules", out.ActiveRulesCount,
			"deterministic_detectors", len(out.DetectorRules),
			"active_skills", out.ActiveSkillsCount,
			"rejected_skills", out.RejectedSkillsCount,
		)
	}
	return out
}

func collectChangedPaths(patches []*diff.FilePatch) []string {
	paths := make([]string, 0, len(patches))
	for _, p := range patches {
		if p == nil {
			continue
		}
		target := p.NewPath
		if target == "" {
			target = p.OldPath
		}
		if target != "" {
			paths = append(paths, strings.TrimPrefix(filepath.ToSlash(target), "/"))
		}
	}
	return paths
}

func isDrixyRuleApplicableToReview(dr drixyInterfaces.DrixyRule, task ExecutionTask, changedPaths []string) bool {
	if dr.Status != drixyInterfaces.DrixyRulesStatusActive {
		return false
	}
	repoIDStr := task.RepositoryID.String()
	ruleRepo := strings.TrimSpace(dr.RepositoryID)
	matchesRepo := ruleRepo == "" || strings.EqualFold(ruleRepo, "global") ||
		(task.RepositoryID != uuid.Nil && strings.EqualFold(ruleRepo, repoIDStr))

	if !matchesRepo {
		if dr.Inheritance == nil || !dr.Inheritance.Inheritable {
			return false
		}
		if repoMatchesSelectorList(dr.Inheritance.Exclude, task.RepositoryID, task.RepoNamespace) {
			return false
		}
		if len(dr.Inheritance.Include) > 0 && !repoMatchesSelectorList(dr.Inheritance.Include, task.RepositoryID, task.RepoNamespace) {
			return false
		}
	}

	if dr.Scope == drixyInterfaces.DrixyRulesScopePullRequest {
		return true
	}
	globs := splitPathGlobs(dr.Path)
	return ruleGlobsMatchAnyFile(globs, changedPaths)
}

func repoMatchesSelectorList(items []string, repoID uuid.UUID, repoNS string) bool {
	idStr := repoID.String()
	for _, item := range items {
		trimmed := strings.TrimSpace(item)
		if trimmed == "" {
			continue
		}
		if trimmed == "*" || (repoID != uuid.Nil && strings.EqualFold(trimmed, idStr)) ||
			(repoNS != "" && strings.EqualFold(trimmed, repoNS)) {
			return true
		}
	}
	return false
}

func splitPathGlobs(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func ruleGlobsMatchAnyFile(globs []string, changedPaths []string) bool {
	if len(globs) == 0 || len(changedPaths) == 0 {
		return true
	}
	for _, cp := range changedPaths {
		for _, g := range globs {
			if revieworchestrator.RuleAppliesToFile(cp, g) {
				return true
			}
		}
	}
	return false
}

func convertDBRuleForReview(dr drixyInterfaces.DrixyRule, task ExecutionTask) (revieworchestrator.DrixyRule, []*rulesengine.DrixyRule) {
	var ruleUUID uuid.UUID
	if parsed, err := uuid.Parse(strings.TrimSpace(dr.UUID)); err == nil {
		ruleUUID = parsed
	} else {
		ruleUUID = uuid.NewSHA1(uuid.NameSpaceOID, []byte(dr.Title+":"+dr.Rule))
	}
	var repoUUID *uuid.UUID
	if parsedRepo, err := uuid.Parse(strings.TrimSpace(dr.RepositoryID)); err == nil {
		repoUUID = &parsedRepo
	}

	prompt := strings.TrimSpace(dr.Rule)
	if dr.Summary != nil && strings.TrimSpace(dr.Summary.Content) != "" {
		prompt = strings.TrimSpace(dr.Summary.Content) + "\n" + prompt
	}
	examples := make([]revieworchestrator.DrixyRuleExample, 0, len(dr.Examples))
	for _, ex := range dr.Examples {
		examples = append(examples, revieworchestrator.DrixyRuleExample{
			IsCorrect: ex.IsCorrect,
			Snippet:   ex.Snippet,
		})
	}
	scope := "file"
	if dr.Scope == drixyInterfaces.DrixyRulesScopePullRequest {
		scope = "pull_request"
	}
	globs := splitPathGlobs(dr.Path)
	sr := revieworchestrator.DrixyRule{
		ID:                 ruleUUID,
		OrgID:              task.WorkspaceID,
		RepoID:             repoUUID,
		Name:               dr.Title,
		Description:        dr.Rule,
		Prompt:             prompt,
		Severity:           normalizeFindingSeverity(dr.Severity),
		Scope:              scope,
		PathGlobs:          globs,
		IsActive:           true,
		Examples:           examples,
		SourcePath:         dr.SourcePath,
		SourceAnchor:       dr.SourceAnchor,
		ContextReferenceID: dr.ContextReferenceID,
	}

	var detectors []*rulesengine.DrixyRule
	if dr.Detector != nil && strings.TrimSpace(dr.Detector.Pattern) != "" &&
		(dr.Detector.Type == "" || strings.EqualFold(dr.Detector.Type, "regex")) {
		if re, err := compileSafeDetectorRegex(dr.Detector.Pattern, dr.Detector.Flags); err == nil && re != nil {
			detectors = append(detectors, &rulesengine.DrixyRule{
				ID:          ruleUUID,
				OrgID:       task.WorkspaceID,
				RepoID:      task.RepositoryID.String(),
				Slug:        "drixy-rule-" + ruleUUID.String(),
				Title:       dr.Title,
				Description: dr.Rule,
				Severity:    sr.Severity,
				Scope:       rulesengine.ScopeFile,
				PathGlobs:   globs,
				Status:      rulesengine.StatusActive,
				Detector: &rulesengine.CompiledRuleDetector{
					Type:          rulesengine.DetectorRegex,
					Pattern:       dr.Detector.Pattern,
					Flags:         dr.Detector.Flags,
					CompiledRegex: re,
					Reason:        dr.Detector.Reason,
					CompiledBy:    dr.Detector.CompiledBy,
				},
			})
		} else {
			slog.Warn("Skipping unsafe or invalid Drixy rule regex detector",
				"rule_title", dr.Title, "error", err)
		}
	}
	if dr.Atoms != nil {
		for _, atom := range dr.Atoms.Items {
			if atom.Detector == nil || strings.TrimSpace(atom.Detector.Pattern) == "" {
				continue
			}
			if re, err := compileSafeDetectorRegex(atom.Detector.Pattern, atom.Detector.Flags); err == nil && re != nil {
				title := strings.TrimSpace(dr.Title)
				if strings.TrimSpace(atom.Title) != "" {
					title = fmt.Sprintf("%s (%s)", dr.Title, atom.Title)
				}
				detectors = append(detectors, &rulesengine.DrixyRule{
					ID:          uuid.NewSHA1(ruleUUID, []byte(atom.ID+":"+atom.Detector.Pattern)),
					OrgID:       task.WorkspaceID,
					RepoID:      task.RepositoryID.String(),
					Slug:        "drixy-atom-" + atom.ID,
					Title:       title,
					Description: atom.Spec,
					Severity:    sr.Severity,
					Scope:       rulesengine.ScopeFile,
					PathGlobs:   globs,
					Status:      rulesengine.StatusActive,
					Detector: &rulesengine.CompiledRuleDetector{
						Type:          rulesengine.DetectorRegex,
						Pattern:       atom.Detector.Pattern,
						Flags:         atom.Detector.Flags,
						CompiledRegex: re,
					},
				})
			}
		}
	}
	return sr, detectors
}

func convertEngineRuleToSpecialist(ir *rulesengine.DrixyRule, task ExecutionTask) revieworchestrator.DrixyRule {
	prompt := strings.TrimSpace(ir.Description)
	if ir.Summary != "" {
		prompt = strings.TrimSpace(ir.Summary) + "\n" + prompt
	}
	if ir.RemediationHint != "" {
		prompt += "\nRemediation hint: " + strings.TrimSpace(ir.RemediationHint)
	}
	scope := "file"
	if ir.Scope == rulesengine.ScopePullRequest {
		scope = "pull_request"
	}
	id := ir.ID
	if id == uuid.Nil {
		id = uuid.NewSHA1(uuid.NameSpaceOID, []byte(ir.Slug+":"+ir.Title+":"+ir.Description))
	}
	var repoPtr *uuid.UUID
	if task.RepositoryID != uuid.Nil {
		rid := task.RepositoryID
		repoPtr = &rid
	}
	return revieworchestrator.DrixyRule{
		ID:          id,
		OrgID:       task.WorkspaceID,
		RepoID:      repoPtr,
		Name:        ir.Title,
		Description: ir.Description,
		Prompt:      prompt,
		Severity:    ir.Severity,
		Scope:       scope,
		PathGlobs:   ir.PathGlobs,
		IsActive:    true,
		SourcePath:  ir.Slug,
		CreatedAt:   ir.CreatedAt,
		UpdatedAt:   ir.UpdatedAt,
	}
}

func compileSafeDetectorRegex(pattern, flags string) (*regexp.Regexp, error) {
	trimmed := strings.TrimSpace(pattern)
	if trimmed == "" || len(trimmed) > 1000 {
		return nil, fmt.Errorf("regex pattern empty or exceeds 1000 chars")
	}
	if !rulesengine.IsDetectorRegexSafe(trimmed) {
		return nil, fmt.Errorf("regex pattern rejected by ReDoS safety check")
	}
	expr := trimmed
	if strings.Contains(strings.ToLower(flags), "i") && !strings.HasPrefix(expr, "(?") {
		expr = "(?i)" + expr
	}
	return regexp.Compile(expr)
}

func normalizeFindingSeverity(raw string) models.FindingSeverity {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case string(models.SeverityCritical):
		return models.SeverityCritical
	case string(models.SeverityHigh):
		return models.SeverityHigh
	case string(models.SeverityMedium):
		return models.SeverityMedium
	case string(models.SeverityLow):
		return models.SeverityLow
	case string(models.SeverityInfo):
		return models.SeverityInfo
	default:
		return models.SeverityMedium
	}
}

func extractInRepoSkillsFromPatches(patches []*diff.FilePatch) ([]*agentSkills.SkillManifest, int) {
	var manifests []*agentSkills.SkillManifest
	rejected := 0
	for _, p := range patches {
		if p == nil || p.IsDeleted {
			continue
		}
		path := strings.TrimPrefix(filepath.ToSlash(p.NewPath), "/")
		lower := strings.ToLower(path)
		if !(strings.HasPrefix(lower, ".scandrix/skills/") || strings.HasPrefix(lower, ".drixy/skills/")) ||
			!strings.HasSuffix(lower, "/skill.md") {
			continue
		}
		var sb strings.Builder
		for _, h := range p.Hunks {
			for _, l := range h.Lines {
				if l.Type == diff.LineAddition || l.Type == diff.LineContext {
					sb.WriteString(l.Content)
					sb.WriteByte('\n')
				}
			}
		}
		manifest, err := agentSkills.ParseSkillManifest(sb.String())
		if err != nil {
			slog.Warn("Skipping malformed in-repo skill patch", "path", path, "error", err)
			continue
		}
		manifest.RawPath = path
		if err := agentSkills.ValidateSkillManifestSafety(manifest); err != nil {
			rejected++
			slog.Warn("Blocked unsafe in-repo skill in PR diff", "path", path, "error", err)
			continue
		}
		manifests = append(manifests, manifest)
	}
	return manifests, rejected
}

func (o *Orchestrator) fetchWellKnownRepoFiles(
	ctx context.Context,
	task ExecutionTask,
	patches []*diff.FilePatch,
) map[string][]byte {
	if task.RepoNamespace == "" || task.HeadSHA == "" {
		return nil
	}

	adapter := o.resolveFileFetchAdapter(ctx, task)
	if adapter == nil {
		return nil
	}

	alreadyInPatch := make(map[string]bool, len(patches))
	for _, p := range patches {
		if p != nil && p.NewPath != "" {
			alreadyInPatch[strings.TrimPrefix(filepath.ToSlash(p.NewPath), "/")] = true
		}
	}

	fetchCtx, cancel := context.WithTimeout(ctx, repoFetchTimeout)
	defer cancel()

	candidates := append(append([]string(nil), wellKnownRepoRuleFiles...), wellKnownRepoSkillFiles...)
	results := make(map[string][]byte)
	for _, relPath := range candidates {
		if alreadyInPatch[relPath] {
			continue
		}
		raw, err := adapter.GetFileContent(fetchCtx, task.RepoNamespace, task.HeadSHA, relPath)
		if err != nil || len(raw) == 0 {
			continue
		}
		if len(raw) > rulesengine.MaxInstructionFileBytes {
			raw = raw[:rulesengine.MaxInstructionFileBytes]
		}
		results[relPath] = raw
	}
	return results
}

func (o *Orchestrator) resolveFileFetchAdapter(ctx context.Context, task ExecutionTask) platform.SCMAdapter {
	if task.SCMAdapter != nil {
		return task.SCMAdapter
	}
	if o.platformAdapter != nil {
		return o.platformAdapter
	}
	if task.Provider == "" || task.Provider == models.ProviderGitHub {
		if tok := o.resolveSandboxAuthToken(ctx, task); tok != "" {
			baseURL := o.githubAPIBaseURL
			if baseURL == "" {
				baseURL = "https://api.github.com"
			}
			adapter := platformgithub.NewAdapter(baseURL, tok)
			if o.githubHTTPClient != nil {
				adapter.SetHTTPClient(o.githubHTTPClient)
			}
			return adapter
		}
	}
	return nil
}

func (o *Orchestrator) resolveAuditedSkillsForReview(
	changedPaths []string,
	inRepoSkills []*agentSkills.SkillManifest,
) ([]*agentSkills.SkillManifest, int) {
	byName := make(map[string]*agentSkills.SkillManifest)
	rejected := 0

	consider := func(m *agentSkills.SkillManifest) {
		if m == nil {
			return
		}
		if err := agentSkills.ValidateSkillManifestSafety(m); err != nil {
			rejected++
			slog.Warn("Skill rejected by security audit during review resolution",
				"skill", m.Name, "path", m.RawPath, "error", err)
			return
		}
		key := strings.ToLower(strings.TrimSpace(m.Name))
		if key != "" {
			byName[key] = m
		}
	}

	// 1. Bundled catalog fallback first (disk & in-repo override).
	for _, b := range agentSkills.BundledSkillsCatalog() {
		m, err := agentSkills.ParseSkillManifest(b.Content)
		if err != nil {
			continue
		}
		if m.Name == "" {
			m.Name = b.Name
		}
		if m.Description == "" {
			m.Description = b.Description
		}
		consider(m)
	}

	// 2. Disk skills directory (`SCANDRIX_SKILLS_DIR` / o.skillsDir / ancestor "skills").
	skillsDir := agentSkills.ResolveSkillsDir(o.skillsDir)
	if entries, err := os.ReadDir(skillsDir); err == nil {
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			skillPath := filepath.Join(skillsDir, e.Name(), "SKILL.md")
			m, loadErr := agentSkills.LoadSkillFromFile(skillPath)
			if loadErr == nil && m != nil {
				consider(m)
			}
		}
	}

	// 3. In-repo custom skills take highest precedence after passing safety validation.
	inRepoNames := make(map[string]bool)
	for _, m := range inRepoSkills {
		if m == nil {
			continue
		}
		consider(m)
		if key := strings.ToLower(strings.TrimSpace(m.Name)); key != "" {
			if _, ok := byName[key]; ok {
				inRepoNames[key] = true
			}
		}
	}

	// 4. Select core review skills + path-matched domain skills within token budget.
	selectedNames := selectSkillNamesForChangedFiles(changedPaths)
	selected := make([]*agentSkills.SkillManifest, 0, len(selectedNames)+len(inRepoNames))
	seenSelected := make(map[string]bool)

	for _, name := range selectedNames {
		if m, ok := byName[name]; ok && !seenSelected[name] {
			seenSelected[name] = true
			selected = append(selected, m)
		}
	}
	var extraRepoNames []string
	for name := range inRepoNames {
		if !seenSelected[name] {
			extraRepoNames = append(extraRepoNames, name)
		}
	}
	sort.Strings(extraRepoNames)
	for _, name := range extraRepoNames {
		selected = append(selected, byName[name])
	}
	return selected, rejected
}

func selectSkillNamesForChangedFiles(changedPaths []string) []string {
	ordered := []string{
		"drixy-reviewer",
		"scandrix-review",
		"scandrix-owasp",
		"scandrix-ast",
		"scandrix-rules",
		"scandrix-business-rules-validation",
		"scandrix-pr-suggestions",
		"scandrix-security-core",
	}

	hasAuthSSO := false
	hasWebInput := false
	hasCrypto := false
	hasSupplyChain := false
	hasInfraConfig := false

	for _, p := range changedPaths {
		lower := strings.ToLower(p)
		if strings.Contains(lower, "auth") || strings.Contains(lower, "sso") ||
			strings.Contains(lower, "saml") || strings.Contains(lower, "oidc") ||
			strings.Contains(lower, "oauth") || strings.Contains(lower, "mfa") ||
			strings.Contains(lower, "totp") || strings.Contains(lower, "jwt") ||
			strings.Contains(lower, "session") {
			hasAuthSSO = true
		}
		if strings.Contains(lower, "controller") || strings.Contains(lower, "handler") ||
			strings.Contains(lower, "router") || strings.Contains(lower, "proxy") ||
			strings.Contains(lower, "/api/") || strings.Contains(lower, "middleware") {
			hasWebInput = true
		}
		if strings.Contains(lower, "crypto") || strings.Contains(lower, "encrypt") ||
			strings.Contains(lower, "webhook") || strings.Contains(lower, "signature") ||
			strings.Contains(lower, "token") || strings.Contains(lower, "secret") {
			hasCrypto = true
		}
		if strings.HasSuffix(lower, "go.mod") || strings.HasSuffix(lower, "package.json") ||
			strings.HasSuffix(lower, "dockerfile") || strings.Contains(lower, "docker-compose") ||
			strings.Contains(lower, ".github/workflows") || strings.HasSuffix(lower, "requirements.txt") {
			hasSupplyChain = true
		}
		if strings.Contains(lower, ".drixy/") || strings.Contains(lower, ".scandrix/") ||
			strings.Contains(lower, "terraform") || strings.Contains(lower, "nginx") {
			hasInfraConfig = true
		}
	}

	if hasAuthSSO {
		ordered = append(ordered, "scandrix-sso-e2e", "scandrix-sec-crypto")
	}
	if hasCrypto {
		ordered = append(ordered, "scandrix-sec-crypto")
	}
	if hasWebInput {
		ordered = append(ordered, "scandrix-sec-input-web")
	}
	if hasSupplyChain {
		ordered = append(ordered, "scandrix-sec-supplychain", "scandrix-sec-infra")
	}
	if hasInfraConfig {
		ordered = append(ordered, "scandrix-centralized-config", "scandrix-sec-infra")
	}
	ordered = append(ordered, agentSkills.SelectPlaybookNamesForPaths(changedPaths, false)...)
	return ordered
}

func formatDrixyRulesPrompt(rules []revieworchestrator.DrixyRule) string {
	var sb strings.Builder
	sb.WriteString("Active custom organization and repository Drixy rules (evaluate PR diff strictly against each applicable rule):\n")
	for i, r := range rules {
		if !r.IsActive {
			continue
		}
		entry := fmt.Sprintf("\n[%d] %s (severity=%s, scope=%s", i+1, sanitizePromptLine(r.Name), r.Severity, r.Scope)
		if len(r.PathGlobs) > 0 {
			entry += ", paths=" + sanitizePromptLine(strings.Join(r.PathGlobs, ","))
		}
		entry += ")\n"
		if strings.TrimSpace(r.Prompt) != "" {
			entry += strings.TrimSpace(r.Prompt) + "\n"
		} else if strings.TrimSpace(r.Description) != "" {
			entry += strings.TrimSpace(r.Description) + "\n"
		}
		if sb.Len()+len(entry) > maxPromptRulesChars {
			sb.WriteString("\n[... additional custom rules omitted to fit context budget ...]\n")
			break
		}
		sb.WriteString(entry)
	}
	return strings.TrimSpace(sb.String())
}

func formatAgentSkillsPrompt(manifests []*agentSkills.SkillManifest) string {
	var sb strings.Builder
	sb.WriteString("Security-audited active ScanDrix Agent Skills guidance for this review:\n")
	for _, m := range manifests {
		if m == nil {
			continue
		}
		inst := strings.TrimSpace(m.Instructions)
		if len(inst) > 1500 {
			inst = inst[:1500] + "\n..."
		}
		entry := fmt.Sprintf("\n### Skill: %s\n%s\n%s\n", sanitizePromptLine(m.Name), sanitizePromptLine(m.Description), inst)
		if sb.Len()+len(entry) > maxSkillsPromptChars {
			break
		}
		sb.WriteString(entry)
	}
	return strings.TrimSpace(sb.String())
}

func sanitizePromptLine(s string) string {
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	return strings.TrimSpace(s)
}

func randomFenceNonce() string {
	var buf [6]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf[:])
}

func wrapNonceFencedSection(tag, nonce, content string) string {
	trimmed := strings.TrimSpace(content)
	if trimmed == "" {
		return ""
	}
	// Strip any closing tag attempts inside untrusted text before wrapping.
	safeContent := strings.ReplaceAll(trimmed, "</"+tag+"_"+nonce+">", "")
	return fmt.Sprintf("<%s_%s>\n%s\n</%s_%s>", tag, nonce, safeContent, tag, nonce)
}
