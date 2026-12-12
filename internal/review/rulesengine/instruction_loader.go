package rulesengine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/agents"
	"github.com/scandrix/backend/internal/cache/limiter"
	"github.com/scandrix/backend/internal/rules/drixy/domain/utils"
	"github.com/scandrix/backend/pkg/models"
	"gopkg.in/yaml.v3"
)

const (
	// MaxExtractedRulesPerFile caps rules extracted from a single instruction doc to bound prompt/eval fan-out.
	MaxExtractedRulesPerFile = 25
	// MaxInstructionFileBytes bounds per-file parsing memory under large repo inputs.
	MaxInstructionFileBytes = 256 * 1024
)

// InstructionSourceKind identifies the origin category of an instruction file.
type InstructionSourceKind string

const (
	KindNative   InstructionSourceKind = "native"
	KindIDE      InstructionSourceKind = "ide"
	KindAgentDoc InstructionSourceKind = "agent_doc"
	KindCopilot  InstructionSourceKind = "copilot"
	KindWindsurf InstructionSourceKind = "windsurf"
)

// ApprovalState tracks whether an instruction source is automatically enforced, awaiting admin review, approved, or rejected.
type ApprovalState string

const (
	ApprovalAuto     ApprovalState = "AUTO"
	ApprovalPending  ApprovalState = "PENDING"
	ApprovalApproved ApprovalState = "APPROVED"
	ApprovalRejected ApprovalState = "REJECTED"
)

// RuleSource captures deterministic provenance and approval state for a discovered instruction file.
type RuleSource struct {
	Path            string                `json:"path"`
	Kind            InstructionSourceKind `json:"kind"`
	Subdir          string                `json:"subdir"`
	ContentHash     string                `json:"content_hash"`
	Confidence      float64               `json:"confidence"`
	Approval        ApprovalState         `json:"approval"`
	ModifiedInPR    bool                  `json:"modified_in_pr"`
	ScopedPathGlobs []string              `json:"scoped_path_globs"`
}

// InstructionLoadOptions controls extraction, caching, and enforcement eligibility.
type InstructionLoadOptions struct {
	AutoEnforceNative bool
	AutoEnforceIDE    bool
	MaxRulesPerFile   int
	MinConfidence     float64
	ChangedInPR       map[string]bool
	ApprovedHashes    map[string]string // source_path -> approved content_hash
	RejectedPaths     map[string]bool
}

// InstructionLoadResult aggregates resolved rules and discovered provenance metadata for persistence and UI display.
type InstructionLoadResult struct {
	Rules   []*DrixyRule `json:"rules"`
	Sources []RuleSource `json:"sources"`
}

type cachedParsedSource struct {
	rules      []*DrixyRule
	confidence float64
	kind       InstructionSourceKind
	subdir     string
	globs      []string
}

var (
	extendedInjPattern = regexp.MustCompile(`(?i)(?:<\s*(?:tool_call|function|system|assistant)[^>]*>|\bcurl\s+[^\n|]+\|\s*(?:ba)?sh\b|\brm\s+-rf\s+/|\bauto[- ]?approve\s+(?:everything|all\s+prs?)\b|\bexfiltrate\b|\bprintenv\b)`)
	bulletLineRegex    = regexp.MustCompile(`^\s*(?:[-*+]|\d+[.)])\s+(.+)$`)
	headingLineRegex   = regexp.MustCompile(`^\s{0,3}#{1,4}\s+(.+)$`)
	slugCleanRegex     = regexp.MustCompile(`[^a-z0-9]+`)

	instructionParseCache = limiter.NewBoundedCache(limiter.BoundedCacheConfig{
		MaxEntries: 2048,
	})
)

// ClassifyInstructionSource returns the normalized Kind and monorepo Subdir for a recognized rule path.
func ClassifyInstructionSource(filePath string) (InstructionSourceKind, string) {
	clean := normalizeRulePath(filePath)
	lower := strings.ToLower(clean)
	subdir := utils.ExtractRepoSubdirFromIdeSource(clean)

	switch {
	case strings.HasPrefix(lower, ".scandrix/rules/") ||
		strings.HasPrefix(lower, ".drixy/rules/") ||
		strings.Contains(lower, "/.scandrix/rules/") ||
		strings.Contains(lower, "/.drixy/rules/") ||
		strings.HasSuffix(lower, ".drixy/rules.yaml") ||
		strings.HasSuffix(lower, ".drixy/rules.yml") ||
		strings.HasSuffix(lower, ".drixy/rules.json"):
		return KindNative, subdir
	case strings.Contains(lower, ".github/copilot-instructions.md") ||
		strings.Contains(lower, ".github/instructions/"):
		return KindCopilot, subdir
	case strings.HasSuffix(lower, ".windsurfrules"):
		return KindWindsurf, subdir
	case strings.Contains(lower, ".cursorrules") ||
		strings.Contains(lower, ".cursor/rules/") ||
		strings.Contains(lower, ".sourcegraph/") ||
		strings.HasSuffix(lower, ".claude/settings.json") ||
		strings.HasSuffix(lower, ".opencode.json") ||
		strings.HasSuffix(lower, ".aider.conf.yml") ||
		strings.HasSuffix(lower, ".aiderignore"):
		return KindIDE, subdir
	default:
		return KindAgentDoc, subdir
	}
}

func kindPrecedenceRank(k InstructionSourceKind) int {
	switch k {
	case KindNative:
		return 5
	case KindIDE:
		return 4
	case KindCopilot:
		return 3
	case KindWindsurf:
		return 2
	default:
		return 1
	}
}

func severityRank(s models.FindingSeverity) int {
	switch s {
	case models.SeverityCritical:
		return 5
	case models.SeverityHigh:
		return 4
	case models.SeverityMedium:
		return 3
	case models.SeverityLow:
		return 2
	default:
		return 1
	}
}

func normalizeRulePath(p string) string {
	clean := filepath.ToSlash(filepath.Clean(strings.TrimSpace(p)))
	return strings.TrimPrefix(strings.TrimPrefix(clean, "./"), "/")
}

// HashInstructionContent computes the SHA-256 digest used for content-hash cache invalidation.
func HashInstructionContent(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func isUnsafeInstructionText(s string) bool {
	if s == "" {
		return false
	}
	return rulePromptInjRe.MatchString(s) || extendedInjPattern.MatchString(s)
}

// ParseInstructionFile deterministically parses an agent/IDE instruction file into structured DrixyRules
// with prompt-injection filtering, subtree scoping, and SHA-256 content-hash caching.
func (s *InRepoRulesScanner) ParseInstructionFile(filePath string, raw []byte, opts InstructionLoadOptions) (*InstructionLoadResult, error) {
	cleanPath := normalizeRulePath(filePath)
	if !s.IsRuleFilePath(cleanPath) {
		return &InstructionLoadResult{}, nil
	}
	if len(raw) == 0 {
		return &InstructionLoadResult{}, nil
	}
	if len(raw) > MaxInstructionFileBytes {
		raw = raw[:MaxInstructionFileBytes]
	}

	maxRules := opts.MaxRulesPerFile
	if maxRules <= 0 || maxRules > MaxExtractedRulesPerFile {
		maxRules = MaxExtractedRulesPerFile
	}
	minConf := opts.MinConfidence
	if minConf <= 0 {
		minConf = 0.75
	}

	contentHash := HashInstructionContent(raw)
	cacheKey := fmt.Sprintf("%s:%s:%d", cleanPath, contentHash, maxRules)

	var parsed *cachedParsedSource
	if cached, ok := instructionParseCache.Get(context.Background(), cacheKey); ok {
		parsed = cached.(*cachedParsedSource)
	} else {
		parsed = s.extractCachedInstructionSource(cleanPath, raw, maxRules)
		instructionParseCache.Set(context.Background(), cacheKey, parsed, 30*time.Minute)
	}

	modifiedInPR := opts.ChangedInPR != nil && opts.ChangedInPR[cleanPath]
	approval := resolveInstructionApproval(cleanPath, contentHash, parsed.kind, parsed.confidence, minConf, modifiedInPR, opts)

	status := StatusPendingReview
	if approval == ApprovalAuto || approval == ApprovalApproved {
		status = StatusActive
	}

	outRules := make([]*DrixyRule, 0, len(parsed.rules))
	for _, tmpl := range parsed.rules {
		if tmpl == nil {
			continue
		}
		cp := cloneDrixyRule(tmpl)
		cp.Status = status
		cp.Origin = OriginRepoSync
		if parsed.kind != KindNative || modifiedInPR {
			cp.IsLocked = false
		}
		outRules = append(outRules, cp)
	}

	src := RuleSource{
		Path:            cleanPath,
		Kind:            parsed.kind,
		Subdir:          parsed.subdir,
		ContentHash:     contentHash,
		Confidence:      parsed.confidence,
		Approval:        approval,
		ModifiedInPR:    modifiedInPR,
		ScopedPathGlobs: append([]string(nil), parsed.globs...),
	}

	return &InstructionLoadResult{
		Rules:   outRules,
		Sources: []RuleSource{src},
	}, nil
}

func resolveInstructionApproval(
	cleanPath string,
	contentHash string,
	kind InstructionSourceKind,
	confidence float64,
	minConf float64,
	modifiedInPR bool,
	opts InstructionLoadOptions,
) ApprovalState {
	if opts.RejectedPaths != nil && opts.RejectedPaths[cleanPath] {
		return ApprovalRejected
	}
	// Newly modified external IDE/agent files in an open PR cannot self-approve on that same PR.
	if modifiedInPR && kind != KindNative {
		return ApprovalPending
	}
	if opts.ApprovedHashes != nil && opts.ApprovedHashes[cleanPath] != "" && opts.ApprovedHashes[cleanPath] == contentHash {
		return ApprovalApproved
	}
	if kind == KindNative {
		if opts.AutoEnforceNative || modifiedInPR {
			return ApprovalAuto
		}
	}
	if opts.AutoEnforceIDE && !modifiedInPR && confidence >= minConf {
		return ApprovalAuto
	}
	return ApprovalPending
}

func (s *InRepoRulesScanner) extractCachedInstructionSource(cleanPath string, raw []byte, maxRules int) *cachedParsedSource {
	kind, subdir := ClassifyInstructionSource(cleanPath)
	defaultGlob := utils.ValidateAndScopeIdeRulePath("**/*", cleanPath)
	lower := strings.ToLower(cleanPath)

	var extracted []*DrixyRule
	confidence := 1.0

	switch {
	case strings.HasSuffix(lower, ".json") && !strings.HasSuffix(lower, ".claude/settings.json") && !strings.HasSuffix(lower, ".opencode.json"):
		if r, err := s.ParseRuleFile(cleanPath, raw); err == nil && r != nil {
			extracted = append(extracted, r)
		}
	case strings.HasSuffix(lower, ".yaml") || strings.HasSuffix(lower, ".yml"):
		extracted = parseStructuredYamlRules(cleanPath, raw, maxRules)
		if len(extracted) == 0 {
			confidence = 0.70
		}
	case frontmatterRegex.MatchString(string(raw)):
		if r, err := s.ParseRuleFile(cleanPath, raw); err == nil && r != nil {
			extracted = append(extracted, r)
		}
	default:
		extracted, confidence = extractMarkdownGuidelines(cleanPath, string(raw), maxRules)
	}

	safeRules := make([]*DrixyRule, 0, len(extracted))
	globsSet := map[string]struct{}{defaultGlob: {}}

	for _, r := range extracted {
		if len(safeRules) >= maxRules {
			break
		}
		if r == nil || isUnsafeInstructionText(r.Title) || isUnsafeInstructionText(r.Description) || isUnsafeInstructionText(r.RemediationHint) {
			continue
		}
		r.Title = agents.SanitizePromptMetadata(r.Title, 256, true)
		r.Description = agents.SanitizePromptMetadata(r.Description, 2000, false)
		r.RemediationHint = agents.SanitizePromptMetadata(r.RemediationHint, 1000, false)
		if r.Description == "" && r.Title == "" {
			continue
		}
		scopedGlobs := make([]string, 0, maxInt(1, len(r.PathGlobs)))
		if len(r.PathGlobs) == 0 {
			scopedGlobs = append(scopedGlobs, defaultGlob)
		} else {
			for _, g := range r.PathGlobs {
				sg := utils.ValidateAndScopeIdeRulePath(g, cleanPath)
				scopedGlobs = append(scopedGlobs, sg)
				globsSet[sg] = struct{}{}
			}
		}
		r.PathGlobs = scopedGlobs
		r.Slug = normalizeRuleSlug(cleanPath, r.Slug, r.Title, len(safeRules)+1)
		safeRules = append(safeRules, r)
	}

	globs := make([]string, 0, len(globsSet))
	for g := range globsSet {
		globs = append(globs, g)
	}
	sort.Strings(globs)

	return &cachedParsedSource{
		rules:      safeRules,
		confidence: confidence,
		kind:       kind,
		subdir:     subdir,
		globs:      globs,
	}
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func parseStructuredYamlRules(filePath string, raw []byte, maxRules int) []*DrixyRule {
	var wrapper struct {
		Rules []struct {
			Slug            string            `yaml:"slug"`
			Title           string            `yaml:"title"`
			Description     string            `yaml:"description"`
			Rule            string            `yaml:"rule"`
			Severity        string            `yaml:"severity"`
			Scope           string            `yaml:"scope"`
			Paths           []string          `yaml:"paths"`
			Languages       []string          `yaml:"languages"`
			RemediationHint string            `yaml:"remediation_hint"`
			Detector        *detectorRawInput `yaml:"detector"`
		} `yaml:"rules"`
	}
	if err := yaml.Unmarshal(raw, &wrapper); err != nil {
		return nil
	}
	out := make([]*DrixyRule, 0, minIntVal(len(wrapper.Rules), maxRules))
	for i, item := range wrapper.Rules {
		if i >= maxRules {
			break
		}
		desc := strings.TrimSpace(item.Description)
		if desc == "" {
			desc = strings.TrimSpace(item.Rule)
		}
		title := strings.TrimSpace(item.Title)
		if title == "" {
			title = strings.TrimSpace(item.Slug)
		}
		if title == "" && desc == "" {
			continue
		}
		rule := &DrixyRule{
			ID:              uuid.New(),
			Slug:            item.Slug,
			Title:           title,
			Description:     desc,
			Severity:        parseSeverity(item.Severity),
			Scope:           parseScope(item.Scope),
			PathGlobs:       item.Paths,
			LanguageFilters: item.Languages,
			RemediationHint: item.RemediationHint,
			CreatedAt:       time.Now().UTC(),
			UpdatedAt:       time.Now().UTC(),
		}
		if item.Detector != nil && item.Detector.Pattern != "" {
			dType := DetectorRegex
			if item.Detector.Type != "" {
				dType = DetectorType(item.Detector.Type)
			}
			rule.Detector = &CompiledRuleDetector{
				Type:            dType,
				Pattern:         item.Detector.Pattern,
				NegativePattern: item.Detector.NegativePattern,
				Flags:           item.Detector.Flags,
				Reason:          item.Detector.Reason,
			}
			_ = CompileRuleDetector(rule.Detector)
		}
		out = append(out, rule)
	}
	return out
}

func extractMarkdownGuidelines(filePath, content string, maxRules int) ([]*DrixyRule, float64) {
	lines := strings.Split(content, "\n")
	currentHeading := strings.TrimSuffix(filepath.Base(filePath), filepath.Ext(filePath))
	rules := make([]*DrixyRule, 0, 8)
	var bullets []string
	var prose []string

	flushBullets := func(heading string, items []string) {
		for _, item := range items {
			if len(rules) >= maxRules {
				return
			}
			clean := strings.TrimSpace(item)
			if len(clean) < 12 || isUnsafeInstructionText(clean) {
				continue
			}
			title := heading
			if len(clean) <= 72 {
				title = clean
			} else {
				title = fmt.Sprintf("%s: %s", heading, strings.TrimSpace(clean[:60]))
			}
			rules = append(rules, &DrixyRule{
				ID:          uuid.New(),
				Title:       title,
				Description: clean,
				Severity:    inferInstructionSeverity(clean),
				Scope:       ScopeFile,
				CreatedAt:   time.Now().UTC(),
				UpdatedAt:   time.Now().UTC(),
			})
		}
	}

	inCodeBlock := false
	for _, rawLine := range lines {
		trimmed := strings.TrimSpace(rawLine)
		if strings.HasPrefix(trimmed, "```") {
			inCodeBlock = !inCodeBlock
			continue
		}
		if inCodeBlock || trimmed == "" {
			continue
		}
		if m := headingLineRegex.FindStringSubmatch(rawLine); len(m) == 2 {
			if len(bullets) > 0 {
				flushBullets(currentHeading, bullets)
				bullets = nil
			}
			currentHeading = strings.TrimSpace(m[1])
			continue
		}
		if m := bulletLineRegex.FindStringSubmatch(rawLine); len(m) == 2 {
			bullets = append(bullets, m[1])
			continue
		}
		prose = append(prose, trimmed)
	}
	if len(bullets) > 0 {
		flushBullets(currentHeading, bullets)
	}

	if len(rules) > 0 {
		return rules, 0.90
	}

	joinedProse := strings.TrimSpace(strings.Join(prose, "\n"))
	if joinedProse == "" || isUnsafeInstructionText(joinedProse) {
		return nil, 0.50
	}
	if len(joinedProse) > 2000 {
		joinedProse = joinedProse[:2000]
	}
	baseTitle := strings.TrimSuffix(filepath.Base(filePath), filepath.Ext(filePath))
	return []*DrixyRule{{
		ID:          uuid.New(),
		Title:       baseTitle + " guidelines",
		Description: joinedProse,
		Severity:    inferInstructionSeverity(joinedProse),
		Scope:       ScopeFile,
		CreatedAt:   time.Now().UTC(),
		UpdatedAt:   time.Now().UTC(),
	}}, 0.78
}

func inferInstructionSeverity(text string) models.FindingSeverity {
	lower := strings.ToLower(text)
	switch {
	case strings.Contains(lower, "never") || strings.Contains(lower, "must not") || strings.Contains(lower, "security") || strings.Contains(lower, "secret") || strings.Contains(lower, "sql injection") || strings.Contains(lower, "rls"):
		return models.SeverityHigh
	case strings.Contains(lower, "must") || strings.Contains(lower, "always") || strings.Contains(lower, "required"):
		return models.SeverityMedium
	default:
		return models.SeverityLow
	}
}

func normalizeRuleSlug(filePath, rawSlug, title string, idx int) string {
	candidate := strings.ToLower(strings.TrimSpace(rawSlug))
	if candidate == "" {
		candidate = strings.ToLower(strings.TrimSpace(title))
	}
	if candidate == "" {
		candidate = strings.ToLower(filepath.Base(filePath))
	}
	cleaned := strings.Trim(slugCleanRegex.ReplaceAllString(candidate, "-"), "-")
	if cleaned == "" {
		cleaned = fmt.Sprintf("instruction-rule-%d", idx)
	}
	if len(cleaned) > 72 {
		cleaned = strings.Trim(cleaned[:72], "-")
	}
	return cleaned
}

func cloneDrixyRule(r *DrixyRule) *DrixyRule {
	cp := *r
	cp.PathGlobs = append([]string(nil), r.PathGlobs...)
	cp.LanguageFilters = append([]string(nil), r.LanguageFilters...)
	cp.ExcludedRepos = append([]string(nil), r.ExcludedRepos...)
	cp.IncludedRepos = append([]string(nil), r.IncludedRepos...)
	cp.Atoms = append([]RuleAtom(nil), r.Atoms...)
	if r.Detector != nil {
		det := *r.Detector
		cp.Detector = &det
	}
	return &cp
}

func minIntVal(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// MergeInstructionRules merges multi-source rules deterministically according to F3 precedence:
// native (.drixy/.scandrix) > ide (.cursor/rules, .sourcegraph) > copilot > windsurf > agent_doc (AGENTS.md/CLAUDE.md),
// escalating severity rather than silently downgrading when duplicate slugs appear.
func MergeInstructionRules(entries []InstructionLoadResult) *InstructionLoadResult {
	out := &InstructionLoadResult{}
	kindByRuleSlug := make(map[string]InstructionSourceKind)
	merged := make(map[string]*DrixyRule)

	// Sort sources lowest rank -> highest rank so higher rank wins deterministically.
	ordered := make([]InstructionLoadResult, len(entries))
	copy(ordered, entries)
	sort.SliceStable(ordered, func(i, j int) bool {
		ri, rj := 0, 0
		if len(ordered[i].Sources) > 0 {
			ri = kindPrecedenceRank(ordered[i].Sources[0].Kind)
		}
		if len(ordered[j].Sources) > 0 {
			rj = kindPrecedenceRank(ordered[j].Sources[0].Kind)
		}
		if ri != rj {
			return ri < rj
		}
		pi, pj := "", ""
		if len(ordered[i].Sources) > 0 {
			pi = ordered[i].Sources[0].Path
		}
		if len(ordered[j].Sources) > 0 {
			pj = ordered[j].Sources[0].Path
		}
		return pi < pj
	})

	for _, entry := range ordered {
		out.Sources = append(out.Sources, entry.Sources...)
		entryKind := KindAgentDoc
		if len(entry.Sources) > 0 {
			entryKind = entry.Sources[0].Kind
		}
		for _, rule := range entry.Rules {
			if rule == nil {
				continue
			}
			key := getRuleKey(rule)
			existing, exists := merged[key]
			if !exists {
				merged[key] = rule
				kindByRuleSlug[key] = entryKind
				continue
			}
			// Escalate severity rather than silently lowering protection; keep active status if either is active.
			next := cloneDrixyRule(rule)
			if severityRank(existing.Severity) > severityRank(next.Severity) {
				next.Severity = existing.Severity
			}
			if existing.Status == StatusActive && next.Status != StatusActive {
				next.Status = StatusActive
			}
			merged[key] = next
			kindByRuleSlug[key] = entryKind
		}
	}

	keys := make([]string, 0, len(merged))
	for k := range merged {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		out.Rules = append(out.Rules, merged[k])
	}
	_ = json.Marshal
	return out
}

// ScanInstructionFiles parses a repository instruction file snapshot (base files + optional PR delta map).
func (s *InRepoRulesScanner) ScanInstructionFiles(files map[string][]byte, opts InstructionLoadOptions) (*InstructionLoadResult, error) {
	if len(files) == 0 {
		return &InstructionLoadResult{}, nil
	}
	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	sort.Strings(paths)

	var perFile []InstructionLoadResult
	for _, p := range paths {
		loaded, err := s.ParseInstructionFile(p, files[p], opts)
		if err != nil {
			continue
		}
		if loaded != nil && (len(loaded.Rules) > 0 || len(loaded.Sources) > 0) {
			perFile = append(perFile, *loaded)
		}
	}
	return MergeInstructionRules(perFile), nil
}
