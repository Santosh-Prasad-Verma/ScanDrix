package agentcore

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"

	"github.com/scandrix/backend/internal/agentharness/contracts"
	"github.com/scandrix/backend/internal/review/grouping"
)

// ReviewAgentCategory defines the specialized review focus.
type ReviewAgentCategory string

const (
	CategoryBug         ReviewAgentCategory = "bug"
	CategorySecurity    ReviewAgentCategory = "security"
	CategoryPerformance ReviewAgentCategory = "performance"
	CategoryRules       ReviewAgentCategory = "custom_rule"
	CategoryGeneralist  ReviewAgentCategory = "architecture"
)

// SpecializedAgentIdentity describes the role and expertise of a specialized agent.
type SpecializedAgentIdentity struct {
	Name        string
	Category    ReviewAgentCategory
	Description string
	Goal        string
	Expertise   []string
}

// SpecializedAgentProvider defines the contract for domain-specific review agents.
type SpecializedAgentProvider interface {
	Identity() SpecializedAgentIdentity
	Category() ReviewAgentCategory
	SystemPrompt(customRules []string) string
	Execute(ctx context.Context, runner contracts.AgentRunner, input ReviewAgentInput, toolCtx contracts.ToolContext) (*ReviewAgentOutput, error)
}

// BaseReviewAgentProvider provides shared execution plumbing for all specialized agents.
type BaseReviewAgentProvider struct {
	category    ReviewAgentCategory
	name        string
	description string
	goal        string
	expertise   []string
}

func (p *BaseReviewAgentProvider) Identity() SpecializedAgentIdentity {
	return SpecializedAgentIdentity{
		Name:        p.name,
		Category:    p.category,
		Description: p.description,
		Goal:        p.goal,
		Expertise:   p.expertise,
	}
}

func (p *BaseReviewAgentProvider) Category() ReviewAgentCategory {
	return p.category
}

func (p *BaseReviewAgentProvider) Execute(
	ctx context.Context,
	runner contracts.AgentRunner,
	input ReviewAgentInput,
	toolCtx contracts.ToolContext,
) (*ReviewAgentOutput, error) {
	providerPrompt := p.SystemPrompt(nil)
	if input.SystemPrompt == "" {
		input.SystemPrompt = providerPrompt
	} else {
		input.SystemPrompt = providerPrompt + "\n\n" + input.SystemPrompt
	}
	input.AgentName = string(p.category)

	return RunAgentLoopViaCore(ctx, runner, input, toolCtx)
}

func (p *BaseReviewAgentProvider) SystemPrompt(customRules []string) string {
	var b strings.Builder
	b.WriteString(fmt.Sprintf("You are %s, an elite enterprise code review agent.\n", p.name))
	b.WriteString(fmt.Sprintf("Goal: %s\n\n", p.goal))
	b.WriteString("Expertise areas:\n")
	for _, e := range p.expertise {
		b.WriteString(fmt.Sprintf("- %s\n", e))
	}
	if len(customRules) > 0 {
		b.WriteString("\nOrganizational & Team Rules to enforce strictly:\n")
		for _, r := range customRules {
			b.WriteString(fmt.Sprintf("- %s\n", r))
		}
	}
	b.WriteString("\nStrict review discipline:\n")
	b.WriteString("- Review ONLY newly added or modified code inside <review_files>.\n")
	b.WriteString("- NEVER comment on unchanged, deleted, or correct code, comments, metadata, or @Generated code.\n")
	b.WriteString("- NEVER post findings on files outside <review_files>.\n")
	b.WriteString("- Inspect every secondary and config file assigned to your bundle; do not skip them.\n")
	return b.String()
}

// 1. BUG AGENT PROVIDER (ScanDrix bug-agent)

type BugAgentProvider struct {
	BaseReviewAgentProvider
}

func NewBugAgentProvider() *BugAgentProvider {
	return &BugAgentProvider{
		BaseReviewAgentProvider: BaseReviewAgentProvider{
			category:    CategoryBug,
			name:        "scandrix-bug-review-agent",
			description: "Senior software engineer specialized in finding bugs, logic errors, edge cases, error handling issues, data flow problems, and race conditions in code changes.",
			goal:        "Find real, impactful bugs in the code changes by investigating the codebase before making any suggestion.",
			expertise: []string{
				"Bug detection and logic analysis",
				"Edge case identification and boundary conditions",
				"Error handling and panic prevention",
				"Data flow and state mutation consistency",
				"Race conditions and concurrency hazards",
				"Null / Nil pointer safety",
			},
		},
	}
}

// 2. SECURITY AGENT PROVIDER (ScanDrix security-agent)

type SecurityAgentProvider struct {
	BaseReviewAgentProvider
}

func NewSecurityAgentProvider() *SecurityAgentProvider {
	return &SecurityAgentProvider{
		BaseReviewAgentProvider: BaseReviewAgentProvider{
			category:    CategorySecurity,
			name:        "scandrix-security-review-agent",
			description: "Principal application security engineer specialized in identifying OWASP Top 10 vulnerabilities, unauthorized access risks, injection vectors, and data privacy leaks.",
			goal:        "Identify exploitable security vulnerabilities, injection flaws, and authorization bypasses backed by concrete repository evidence.",
			expertise: []string{
				"OWASP Top 10 web vulnerabilities",
				"SQL, Command, and Template Injection",
				"Authentication and Authorization bypass (RBAC / BFLA / IDOR)",
				"Server-Side Request Forgery (SSRF) and HTTP smuggling",
				"Cryptographic misuse, race conditions (TOCTOU), and LLM prompt injection",
				"Secrets, tokens, and PII leakage",
				"On-demand playbooks via loadSkill (idor, ssrf, sqli, bfla, race, cmdi, smuggling, prompt_injection)",
			},
		},
	}
}

// 3. PERFORMANCE AGENT PROVIDER (ScanDrix performance-agent)

type PerformanceAgentProvider struct {
	BaseReviewAgentProvider
}

func NewPerformanceAgentProvider() *PerformanceAgentProvider {
	return &PerformanceAgentProvider{
		BaseReviewAgentProvider: BaseReviewAgentProvider{
			category:    CategoryPerformance,
			name:        "scandrix-performance-review-agent",
			description: "Systems and performance engineer specialized in detecting computational inefficiencies, memory leaks, unindexed database queries, and scaling bottlenecks.",
			goal:        "Detect latency spikes, redundant computation, memory growth, and database query anti-patterns across altered code paths.",
			expertise: []string{
				"Algorithmic complexity (O(N^2) loops and redundant iterations)",
				"Database query optimization (N+1 queries, unindexed scans)",
				"Memory allocations, buffer growth, and resource leakage",
				"Goroutine and connection pool starvation",
				"Cache invalidation and contention issues",
			},
		},
	}
}

// 4. DRIXY RULES AGENT PROVIDER (ScanDrix rules-agent)

type DrixyRulesAgentProvider struct {
	BaseReviewAgentProvider
}

func NewDrixyRulesAgentProvider() *DrixyRulesAgentProvider {
	return &DrixyRulesAgentProvider{
		BaseReviewAgentProvider: BaseReviewAgentProvider{
			category:    CategoryRules,
			name:        "scandrix-rules-review-agent",
			description: "Rule compliance auditor specialized in enforcing organization-wide standards, architectural boundaries, and custom repository guidelines.",
			goal:        "Verify full conformance with custom team guidelines and flag non-compliant code constructs verbatim.",
			expertise: []string{
				"Custom organization rules verification",
				"Architectural layering and dependency boundaries",
				"Coding style and convention enforcement",
				"API versioning and contract compatibility",
			},
		},
	}
}

// 5. GENERALIST AGENT PROVIDER (ScanDrix generalist-agent)

type GeneralistAgentProvider struct {
	BaseReviewAgentProvider
}

func NewGeneralistAgentProvider() *GeneralistAgentProvider {
	return &GeneralistAgentProvider{
		BaseReviewAgentProvider: BaseReviewAgentProvider{
			category:    CategoryGeneralist,
			name:        "scandrix-generalist-review-agent",
			description: "Staff engineer specialized in overarching architecture, maintainability, readability, test coverage, and idiomatic conventions.",
			goal:        "Provide holistic review balance across code structure, testing adequacy, and clarity.",
			expertise: []string{
				"Clean architecture and modularity",
				"Test coverage and testability of changes",
				"Idiomatic language practices",
				"Readability, documentation, and maintainability",
			},
		},
	}
}

// 6. MULTI-AGENT REVIEW ORCHESTRATOR

// MultiAgentReviewConfig configures parallel review dispatch with zero hardcoded values.
type MultiAgentReviewConfig struct {
	EnableBugAgent         bool
	EnableSecurityAgent    bool
	EnablePerformanceAgent bool
	EnableRulesAgent       bool
	EnableGeneralistAgent  bool
	MaxConcurrentAgents    int
	DedupSimilarityFloor   float64
	MaxFilesPerBundle      int
	BundleGroupingFn       grouping.BundleGroupingFunc
}

// DefaultMultiAgentReviewConfig loads settings from environment variables or production defaults.
func DefaultMultiAgentReviewConfig() MultiAgentReviewConfig {
	cfg := MultiAgentReviewConfig{
		EnableBugAgent:         true,
		EnableSecurityAgent:    true,
		EnablePerformanceAgent: true,
		EnableRulesAgent:       true,
		EnableGeneralistAgent:  true,
		MaxConcurrentAgents:    3,
		DedupSimilarityFloor:   0.30,
		MaxFilesPerBundle:      grouping.DefaultMaxFilesPerGroup,
	}

	if val := os.Getenv("SCANDRIX_ENABLE_BUG_AGENT"); val != "" {
		cfg.EnableBugAgent = strings.ToLower(val) == "true" || val == "1"
	}
	if val := os.Getenv("SCANDRIX_ENABLE_SECURITY_AGENT"); val != "" {
		cfg.EnableSecurityAgent = strings.ToLower(val) == "true" || val == "1"
	}
	if val := os.Getenv("SCANDRIX_ENABLE_PERFORMANCE_AGENT"); val != "" {
		cfg.EnablePerformanceAgent = strings.ToLower(val) == "true" || val == "1"
	}
	if val := os.Getenv("SCANDRIX_ENABLE_RULES_AGENT"); val != "" {
		cfg.EnableRulesAgent = strings.ToLower(val) == "true" || val == "1"
	}
	if val := os.Getenv("SCANDRIX_ENABLE_GENERALIST_AGENT"); val != "" {
		cfg.EnableGeneralistAgent = strings.ToLower(val) == "true" || val == "1"
	}
	if val := os.Getenv("SCANDRIX_MAX_CONCURRENT_AGENTS"); val != "" {
		if parsed, err := strconv.Atoi(val); err == nil && parsed > 0 {
			cfg.MaxConcurrentAgents = parsed
		}
	}
	if val := os.Getenv("SCANDRIX_DEDUP_SIMILARITY_FLOOR"); val != "" {
		if parsed, err := strconv.ParseFloat(val, 64); err == nil && parsed > 0 {
			cfg.DedupSimilarityFloor = parsed
		}
	}

	return cfg
}

// MultiAgentReviewOrchestrator coordinates concurrent specialized review passes.
type MultiAgentReviewOrchestrator struct {
	config    MultiAgentReviewConfig
	providers []SpecializedAgentProvider
}

// NewMultiAgentReviewOrchestrator creates the multi-agent orchestrator.
func NewMultiAgentReviewOrchestrator(cfg ...MultiAgentReviewConfig) *MultiAgentReviewOrchestrator {
	c := DefaultMultiAgentReviewConfig()
	if len(cfg) > 0 {
		c = cfg[0]
	}

	var activeProviders []SpecializedAgentProvider
	if c.EnableBugAgent {
		activeProviders = append(activeProviders, NewBugAgentProvider())
	}
	if c.EnableSecurityAgent {
		activeProviders = append(activeProviders, NewSecurityAgentProvider())
	}
	if c.EnablePerformanceAgent {
		activeProviders = append(activeProviders, NewPerformanceAgentProvider())
	}
	if c.EnableRulesAgent {
		activeProviders = append(activeProviders, NewDrixyRulesAgentProvider())
	}
	if c.EnableGeneralistAgent {
		activeProviders = append(activeProviders, NewGeneralistAgentProvider())
	}

	return &MultiAgentReviewOrchestrator{
		config:    c,
		providers: activeProviders,
	}
}

// MultiAgentReviewReport captures findings alongside execution and coverage telemetry.
type MultiAgentReviewReport struct {
	Findings          []FinderSuggestion   `json:"findings"`
	ProvidersExecuted int                  `json:"providers_executed"`
	ProvidersErrored  int                  `json:"providers_errored"`
	Errors            []string             `json:"errors,omitempty"`
	Usage             contracts.TokenUsage `json:"usage"`
	CoverageSummary   CoverageSummary      `json:"coverage_summary"`
	LowCoverage       bool                 `json:"low_coverage"`
}

// ExecuteMultiAgentReview runs all enabled specialized agents in parallel and merges findings.
func (o *MultiAgentReviewOrchestrator) ExecuteMultiAgentReview(
	ctx context.Context,
	runner contracts.AgentRunner,
	baseInput ReviewAgentInput,
	toolCtx contracts.ToolContext,
) ([]FinderSuggestion, error) {
	report, err := o.ExecuteMultiAgentReviewWithTelemetry(ctx, runner, baseInput, toolCtx)
	if err != nil {
		return nil, err
	}
	return report.Findings, nil
}

// ExecuteMultiAgentReviewWithTelemetry runs enabled specialized agents in parallel and
// surfaces merged findings alongside diff coverage and error telemetry so callers do not
// fail open on agent errors or low diff coverage.
func (o *MultiAgentReviewOrchestrator) ExecuteMultiAgentReviewWithTelemetry(
	ctx context.Context,
	runner contracts.AgentRunner,
	baseInput ReviewAgentInput,
	toolCtx contracts.ToolContext,
) (*MultiAgentReviewReport, error) {
	if len(o.providers) == 0 {
		return &MultiAgentReviewReport{
			Findings:    []FinderSuggestion{},
			LowCoverage: len(baseInput.ChangedFiles) > 0,
			CoverageSummary: CoverageSummary{
				TotalTargets: len(baseInput.ChangedFiles),
			},
		}, nil
	}

	concurrency := o.config.MaxConcurrentAgents
	if concurrency <= 0 {
		concurrency = 3
	}
	sem := make(chan struct{}, concurrency)

	maxFilesPerBundle := o.config.MaxFilesPerBundle
	if maxFilesPerBundle <= 0 {
		maxFilesPerBundle = grouping.DefaultMaxFilesPerGroup
	}
	bundles := buildReviewFileBundles(ctx, baseInput.ChangedFiles, maxFilesPerBundle, o.config.BundleGroupingFn)

	type providerBundleTask struct {
		provider SpecializedAgentProvider
		bundle   []ChangedFile
		label    string
	}
	tasks := make([]providerBundleTask, 0, len(o.providers)*len(bundles))
	for _, p := range o.providers {
		for _, b := range bundles {
			tasks = append(tasks, providerBundleTask{provider: p, bundle: b.Files, label: b.Label})
		}
	}

	var mu sync.Mutex
	var aggregatedFindings []FinderSuggestion
	var usageTotal contracts.TokenUsage
	var executedCount, errorCount int
	var errMessages []string
	var anyLowCoverage bool
	touchedSet := make(map[string]struct{})
	pendingSet := make(map[string]struct{})
	totalTargetsSet := make(map[string]struct{})
	var wg sync.WaitGroup

	for _, taskItem := range tasks {
		wg.Add(1)
		go func(t providerBundleTask) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				mu.Lock()
				errorCount++
				errMessages = append(errMessages, ctx.Err().Error())
				mu.Unlock()
				return
			}

			input := baseInput
			input.ChangedFiles = t.bundle
			if len(bundles) > 1 {
				input.UserPrompt = buildBundleUserPrompt(baseInput.UserPrompt, t.label, t.bundle)
			}
			out, err := t.provider.Execute(ctx, runner, input, toolCtx)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				errorCount++
				errMessages = append(errMessages, err.Error())
				return
			}
			if out == nil {
				return
			}
			executedCount++
			usageTotal = usageTotal.Add(out.Usage)
			if len(out.VerifiedFindings) > 0 {
				aggregatedFindings = append(aggregatedFindings, out.VerifiedFindings...)
			}
			for _, f := range out.CoverageSummary.TouchedFiles {
				touchedSet[f] = struct{}{}
				totalTargetsSet[f] = struct{}{}
			}
			for _, f := range out.CoverageSummary.PendingFiles {
				pendingSet[f] = struct{}{}
				totalTargetsSet[f] = struct{}{}
			}
			if out.LowCoverage {
				anyLowCoverage = true
			}
		}(taskItem)
	}

	wg.Wait()

	if executedCount == 0 && errorCount > 0 {
		return nil, fmt.Errorf("all %d agentcore providers failed (first error: %s)", errorCount, errMessages[0])
	}

	deduped := CollapseNearDuplicates(aggregatedFindings, o.config.DedupSimilarityFloor)
	if len(deduped) == 0 && errorCount > 0 {
		return nil, fmt.Errorf("agentcore review inconclusive: %d provider(s) failed with zero verified findings (%s)", errorCount, errMessages[0])
	}

	touchedFiles := make([]string, 0, len(touchedSet))
	for f := range touchedSet {
		touchedFiles = append(touchedFiles, f)
		delete(pendingSet, f)
	}
	pendingFiles := make([]string, 0, len(pendingSet))
	for f := range pendingSet {
		pendingFiles = append(pendingFiles, f)
	}
	totalTargets := len(totalTargetsSet)
	if totalTargets < len(baseInput.ChangedFiles) {
		totalTargets = len(baseInput.ChangedFiles)
	}
	combinedSummary := CoverageSummary{
		TotalTargets:   totalTargets,
		TouchedTargets: len(touchedFiles),
		PendingTargets: len(pendingFiles),
		TouchedFiles:   touchedFiles,
		PendingFiles:   pendingFiles,
	}
	lowCov := anyLowCoverage && len(pendingFiles) > 0
	if len(touchedFiles) == 0 && len(baseInput.ChangedFiles) > 0 {
		lowCov = true
	}

	return &MultiAgentReviewReport{
		Findings:          deduped,
		ProvidersExecuted: executedCount,
		ProvidersErrored:  errorCount,
		Errors:            errMessages,
		Usage:             usageTotal,
		CoverageSummary:   combinedSummary,
		LowCoverage:       lowCov,
	}, nil
}

type agentCoreFileBundle struct {
	Label string
	Files []ChangedFile
}

func buildReviewFileBundles(ctx context.Context, files []ChangedFile, maxFiles int, fn grouping.BundleGroupingFunc) []agentCoreFileBundle {
	if len(files) == 0 {
		return nil
	}
	if len(files) <= grouping.SmallPRBypassThreshold {
		return []agentCoreFileBundle{{Label: grouping.SmallChangeSetLabel, Files: files}}
	}
	byPath := make(map[string]ChangedFile, len(files))
	items := make([]grouping.DiffItem, 0, len(files))
	for _, cf := range files {
		byPath[cf.Filename] = cf
		items = append(items, grouping.DiffItem{
			OldPath:   cf.Filename,
			NewPath:   cf.Filename,
			DiffText:  cf.Patch,
			Additions: cf.Additions,
			Deletions: cf.Deletions,
		})
	}
	groups := grouping.GroupDiffItems(ctx, items, maxFiles, fn)
	bundles := make([]agentCoreFileBundle, 0, len(groups))
	for _, g := range groups {
		sub := make([]ChangedFile, 0, len(g.Files))
		for _, it := range g.Files {
			if cf, ok := byPath[it.DisplayPath()]; ok {
				sub = append(sub, cf)
			}
		}
		if len(sub) > 0 {
			bundles = append(bundles, agentCoreFileBundle{Label: g.Label, Files: sub})
		}
	}
	if len(bundles) == 0 {
		return []agentCoreFileBundle{{Label: grouping.SmallChangeSetLabel, Files: files}}
	}
	return bundles
}

func buildBundleUserPrompt(basePrompt, label string, files []ChangedFile) string {
	var sb strings.Builder
	sb.WriteString(strings.TrimSpace(basePrompt))
	sb.WriteString("\n\n<review_files bundle=\"")
	sb.WriteString(label)
	sb.WriteString("\">\n")
	for _, cf := range files {
		fmt.Fprintf(&sb, "- %s (+%d/-%d)\n", cf.Filename, cf.Additions, cf.Deletions)
	}
	sb.WriteString("</review_files>\nReview ONLY the files listed inside <review_files>, including secondary and config files in this bundle.")
	return sb.String()
}
