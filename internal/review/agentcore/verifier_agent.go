// Package agentcore provides the deep core agent loop and execution components for code reviews.
package agentcore

import (
	"context"
	"encoding/json"
	"fmt"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/scandrix/backend/internal/agentharness/contracts"
	"github.com/scandrix/backend/internal/agentharness/infrastructure/policies"
	"github.com/scandrix/backend/internal/agentharness/infrastructure/tools"
	"github.com/scandrix/backend/internal/agentharness/infrastructure/verify"
)

const (
	VerifyDoneTool = "submitVerdict"
)

// VerdictSchema defines the structured output schema for the verifier agent (prove-to-post).
var VerdictSchema = contracts.JSONSchema{
	Type: "object",
	Properties: map[string]contracts.JSONSchema{
		"keep":       {Type: "boolean", Description: "true ONLY when proven with verbatim code evidence, concrete trigger->outcome trace, and upstream guard verification; false otherwise"},
		"rationale":  {Type: "string", Description: "Technical proof confirming (file:line + trigger->outcome + guard check) or dropping the issue"},
		"evidence":   {Type: "string", Description: "Verbatim code snippet(s) re-fetched from the repository (never a summary)"},
		"confidence":         {Type: "string", Enum: []string{"high", "medium", "low"}},
		"context_sufficient": {Type: "boolean", Description: "false if required manifests (package.json/go.mod/pyproject.toml/Cargo.toml) or callers/consumers needed to prove the claim are missing from the snapshot"},
	},
	Required: []string{"keep", "rationale"},
}

// PreviousReviewDecision represents an outcome from an earlier review round on the same PR
// so subsequent push rounds do not re-nag dismissed, deferred, or already-raised findings.
type PreviousReviewDecision struct {
	FilePath string `json:"filePath"`
	Line     int    `json:"line,omitempty"`
	Title    string `json:"title"`
	Status   string `json:"status"` // "dismissed" | "resolved" | "accepted" | "already_posted"
	Reason   string `json:"reason,omitempty"`
}

// BuildVerifierSpecParams contains parameters to configure the verifier agent spec.
type BuildVerifierSpecParams struct {
	ModelID                 string
	FallbackModel           string
	AgentName               string
	RunName                 string
	Tools                   contracts.ToolRegistry
	MaxSteps                int
	LightMaxSteps           int
	FullMaxSteps            int
	ForceFull               bool
	SystemPrompt            string
	PreviousReviewDecisions []PreviousReviewDecision
	LaneFocus               string
	DisableReadLineGate     bool
	// Optional independent second verifier for 2-of-2 cross-family consensus on CRITICAL/HIGH findings.
	SecondaryVerifier contracts.Verifier[FinderSuggestion]
	SecondaryModelID  string
}

// VerifyUsage tracks token usage across verification runs.
type VerifyUsage struct {
	InputTokens     int64 `json:"inputTokens"`
	OutputTokens    int64 `json:"outputTokens"`
	ReasoningTokens int64 `json:"reasoningTokens"`
	CacheReadTokens int64 `json:"cacheReadTokens"`
}

// BuildVerifierPrompt generates the prove-to-post adversarial verifier prompt.
// A finding survives ONLY when grounded in verbatim code evidence, a concrete
// trigger -> wrong-outcome path, and 1-2 hops of caller/guard inspection.
func BuildVerifierPrompt(evidenceBundle string, index int) (system string, prompt string) {
	system = `You are a strict adversarial code review verifier (prove-to-post gate).

Your job is to protect developers from false positives and noise while preserving real defects.
DEFAULT IS DROP (keep=false) unless the candidate finding is PROVEN by concrete code evidence.

Rules:
- Use tools (readFile with exact startLine/endLine, grep, getCallers) to re-fetch actual code verbatim. Never rely on summaries or the finder's claim.
- You must NOT create a new finding unrelated to the candidate.
- Do NOT rewrite the finding text, summary, severity, or suggested fix.

KEEP (keep=true) ONLY when ALL THREE proofs are satisfied:
1. Exact verbatim file:line evidence fetched from the repository confirms the faulty code exists as claimed.
2. A concrete trigger/input/interleaving produces a real wrong outcome (bug, crash, data corruption, race condition, SSRF, injection, auth/tenant bypass).
3. You checked 1-2 hops of callers, middleware, framework defaults, or upstream guards and confirmed no existing check prevents the failure.

DROP (keep=false) whenever ANY of these holds:
- You cannot verify the cited code or failure path from actual files (missing evidence = DROP).
- An upstream guard, middleware, ORM parameterization, auto-escaping, schema validation, or type constraint prevents it.
- It is style, naming, docs, formatting, refactor preference, or speculative "consider adding X" advice.
- It is a generic "missing validation / rate limit / CSRF / auth" claim with NO concrete reachable path to a wrong outcome.
- The claim is factually wrong, unreachable, or already intended behavior.
- The claim asserts a race/TOCTOU condition against a single runtime/stdlib-atomic operation (e.g., CPython dict.setdefault/get on built-in hashable keys under the GIL, Go sync.Map single-method calls, Java ConcurrentHashMap.computeIfAbsent, atomic primitives) with no multi-step interleaving that corrupts state.
- An error-handler or cleanup complaint assumes state was registered before the failure when upstream assertions/early returns prevent registering that state in the first place.
- Speculative "might break / consider adding / sync-vs-async tradeoff" advice when the diff does not introduce a concrete runtime error, crash, wrong output, or security bypass.
- Fixed/original-code critique: if the PR diff REMOVED or FIXED the flaw on "-" (deleted) lines and the claim critiques "the original code", "previous code", or pre-fix behavior, DROP (keep=false) unless the defect STILL exists on "+" (added/current) lines.
- Pre-existing unchanged code: if the cited issue is strictly in untouched code not introduced or worsened by this PR's "+" lines, DROP (keep=false).
- Unproven security claims: DROP (keep=false) any security finding without a concrete untrusted-source -> sink dataflow trace in the PR's "+" lines (never keep speculative "consider hardening", trusted/static heredocs, or first-run clone/install advice without demonstrated exploitability).
- Missing framework/manifest/consumer context: before asserting ORM/runtime/library/OS defaults (e.g., TypeORM null handling, GC/retain semantics, shell expansion, WinGet fallback) or claiming a symbol/hash is unused or unhandled, check manifests (package.json, go.mod, pyproject.toml, Cargo.toml, *.csproj) and callers via grep/getCallers. If required context is missing or unverifiable, set keep=false, context_sufficient=false, confidence="low" — never guess framework defaults from memory.

Note: genuine cross-file bugs, concurrency races, and security flaws ARE valid when all 3 proofs hold. Do not trust the finder's self-reported confidence.

Return JSON only via submitVerdict.`

	prompt = fmt.Sprintf(`%s

Required verification sequence:
1. Call readFile with exact startLine/endLine for the cited location (and gitDiff when checking whether a finding critiques removed "-" lines vs new "+" lines) and copy the verbatim faulty snippet into evidence.
2. Call getCallers / grep to inspect 1-2 hops of callers, middleware, or sanitization/validation guards.
3. Verify the concrete trigger/input -> wrong outcome path is actually reachable.
4. Submit final verdict via submitVerdict:
   - keep: true | false (true ONLY when all 3 proofs hold)
   - rationale: concrete proof or exact reason dropped
   - evidence: verbatim code snippet(s) copied from tool output
   - confidence: high | medium | low`, evidenceBundle)

	return system, prompt
}

// VerifierPromptFor formats a single candidate finding into an evidence bundle for the verifier.
func VerifierPromptFor(finding FinderSuggestion) string {
	return VerifierPromptForWithHistory(finding, nil, "")
}

// VerifierPromptForWithHistory formats a candidate finding alongside optional prior PR review
// decisions (<PreviousReviewDecisions>) and custom lane focus instructions.
func VerifierPromptForWithHistory(finding FinderSuggestion, previous []PreviousReviewDecision, laneFocus string) string {
	var lines []string
	if strings.TrimSpace(laneFocus) != "" {
		lines = append(lines, fmt.Sprintf("<LaneFocus>\n%s\n</LaneFocus>\n", strings.TrimSpace(laneFocus)))
	}
	lines = append(lines, fmt.Sprintf("File: %s", finding.RelevantFile))
	if finding.RelevantLinesStart > 0 {
		end := finding.RelevantLinesEnd
		if end <= 0 {
			end = finding.RelevantLinesStart
		}
		lines = append(lines, fmt.Sprintf("Lines: %d-%d", finding.RelevantLinesStart, end))
	}
	if finding.Severity != "" {
		lines = append(lines, fmt.Sprintf("Severity: %s", finding.Severity))
	}
	lines = append(lines, fmt.Sprintf("Claim: %s", finding.SuggestionContent))
	if finding.ExistingCode != "" {
		lines = append(lines, fmt.Sprintf("Existing Code:\n```\n%s\n```", finding.ExistingCode))
	}
	if finding.ImprovedCode != "" {
		lines = append(lines, fmt.Sprintf("Proposed Fix:\n```\n%s\n```", finding.ImprovedCode))
	}
	if len(previous) > 0 {
		lines = append(lines, "\n<PreviousReviewDecisions>")
		lines = append(lines, "VERIFIER_REPEAT_RULE: DROP (keep=false) if this candidate repeats an outcome already dismissed, resolved, or posted below — even if line numbers moved or wording changed.")
		for _, prev := range previous {
			loc := prev.FilePath
			if prev.Line > 0 {
				loc = fmt.Sprintf("%s:%d", prev.FilePath, prev.Line)
			}
			entry := fmt.Sprintf("- [%s] %s — %s", prev.Status, loc, prev.Title)
			if strings.TrimSpace(prev.Reason) != "" {
				entry += fmt.Sprintf(" (reason: %s)", strings.TrimSpace(prev.Reason))
			}
			lines = append(lines, entry)
		}
		lines = append(lines, "</PreviousReviewDecisions>")
	}
	return strings.Join(lines, "\n")
}

// BuildVerifierAgentSpec constructs an AgentSpec for the finding verifier.
func BuildVerifierAgentSpec(params BuildVerifierSpecParams) contracts.AgentSpec {
	submitVerdictTool := &BaseAgentTool{
		ToolName: VerifyDoneTool,
		ToolDesc: "Submit your prove-to-post verdict (keep=true ONLY with verbatim code evidence, concrete trigger->outcome path, and caller/guard check).",
		Schema:   VerdictSchema,
		IsStrict: true,
		ExecHandler: func(ctx contracts.ToolContext, input any) (contracts.ToolResult, error) {
			return contracts.ToolResult{Output: "verdict recorded"}, nil
		},
	}

	var toolList []contracts.AgentTool
	if params.Tools != nil {
		toolList = append(toolList, params.Tools.List()...)
	}
	toolList = append(toolList, submitVerdictTool)
	registry := tools.NewInMemoryToolRegistry(toolList...)

	systemPrompt := params.SystemPrompt
	if systemPrompt == "" {
		sys, _ := BuildVerifierPrompt("", 0)
		systemPrompt = sys
	}

	maxSteps := params.MaxSteps
	if maxSteps <= 0 {
		maxSteps = 5
		if val := os.Getenv("SCANDRIX_VERIFIER_MAX_STEPS"); val != "" {
			if parsed, err := strconv.Atoi(val); err == nil && parsed > 0 {
				maxSteps = parsed
			}
		}
	}

	runName := params.RunName
	if runName == "" {
		runName = "code-review-verifier"
	}

	// Enforce step budget guidance + hard final-step verdict tool restriction (noToolsOnLastStep).
	// Prevents verifier timeouts that previously silently dropped valid findings under fail-closed mode.
	activePolicies := []contracts.AgentPolicy{
		policies.NewBudgetPolicy(policies.DefaultBudgetPolicyOptions()),
		policies.NewForceFinalizePolicy(policies.ForceFinalizePolicyOptions{
			DoneToolName:    VerifyDoneTool,
			WithinLastSteps: 2,
		}),
	}

	return contracts.AgentSpec{
		ID:             "verifier",
		RunName:        runName,
		AgentName:      params.AgentName,
		Phase:          "verify",
		SystemPrompt:   systemPrompt,
		Tools:          registry,
		Policies:       activePolicies,
		MaxSteps:       maxSteps,
		ResultToolName: VerifyDoneTool,
	}
}

// SuggestionVerifier adapts the agent harness runner into contracts.Verifier[FinderSuggestion].
// It does NOT trust finder self-reported confidence: every candidate receives full verification.
type SuggestionVerifier struct {
	runner contracts.AgentRunner
	params BuildVerifierSpecParams

	mu    sync.RWMutex
	usage VerifyUsage

	inputTokensAcc     atomic.Int64
	outputTokensAcc    atomic.Int64
	reasoningTokensAcc atomic.Int64
	cacheReadTokensAcc atomic.Int64
}

// NewSuggestionVerifier creates an enterprise prove-to-post verifier for review candidates.
func NewSuggestionVerifier(runner contracts.AgentRunner, params BuildVerifierSpecParams) *SuggestionVerifier {
	if params.LightMaxSteps <= 0 {
		params.LightMaxSteps = 8
	}
	if params.FullMaxSteps <= 0 {
		params.FullMaxSteps = 10
	}

	return &SuggestionVerifier{
		runner: runner,
		params: params,
	}
}

// Usage returns the accumulated token usage across all verify calls.
func (s *SuggestionVerifier) Usage() VerifyUsage {
	return VerifyUsage{
		InputTokens:     s.inputTokensAcc.Load(),
		OutputTokens:    s.outputTokensAcc.Load(),
		ReasoningTokens: s.reasoningTokensAcc.Load(),
		CacheReadTokens: s.cacheReadTokensAcc.Load(),
	}
}

// Verify implements contracts.Verifier[FinderSuggestion].
func (s *SuggestionVerifier) Verify(ctx context.Context, item FinderSuggestion, toolCtx contracts.ToolContext) (contracts.Verdict, error) {
	// Never trust finder self-reported confidence: high-confidence LLM claims frequently
	// reinforce confident wrong assumptions (CIVER). Always run the full verification budget.
	maxSteps := s.params.FullMaxSteps
	if s.params.MaxSteps > 0 && !s.params.ForceFull {
		maxSteps = s.params.MaxSteps
	}

	ledger := NewReadEvidenceLedger()
	streakTracker := NewToolFailureStreakTracker(DefaultToolFailureStreakLimit)
	specParams := s.params
	specParams.MaxSteps = maxSteps
	if specParams.Tools != nil {
		specParams.Tools = WrapRegistryForVerifier(specParams.Tools, ledger, streakTracker)
	}
	spec := BuildVerifierAgentSpec(specParams)

	evidenceBundle := VerifierPromptForWithHistory(item, s.params.PreviousReviewDecisions, s.params.LaneFocus)
	_, userPrompt := BuildVerifierPrompt(evidenceBundle, 0)

	state, err := s.runner.Run(ctx, spec, contracts.AgentRunInput{
		Prompt: userPrompt,
	}, toolCtx)

	if state != nil {
		s.inputTokensAcc.Add(int64(state.Usage.InputTokens))
		s.outputTokensAcc.Add(int64(state.Usage.OutputTokens))
		s.reasoningTokensAcc.Add(int64(state.Usage.ReasoningTokens))
		s.cacheReadTokensAcc.Add(int64(state.Usage.CacheReadTokens))
		ledger.PopulateFromRunState(state)
	}

	if err != nil && state == nil {
		// Fail closed: withhold unverified candidates when verification could not execute.
		return contracts.Verdict{
			Keep:       false,
			Confidence: "unverified",
			Rationale:  fmt.Sprintf("unverified: verification runner error — withheld from inline posting: %v", err),
		}, nil
	}

	enforceLineGate := !s.params.DisableReadLineGate && specParams.Tools != nil
	if enforceLineGate {
		if _, hasReadFile := specParams.Tools.Get("readFile"); !hasReadFile {
			enforceLineGate = false
		}
	}

	contextInsufficient := extractContextInsufficient(state)

	applyReadLineGate := func(verdict contracts.Verdict) contracts.Verdict {
		if !verdict.Keep {
			return verdict
		}
		if contextInsufficient {
			verdict.Keep = false
			verdict.Confidence = "unverified"
			const prefix = "insufficient cross-file/manifest context reported by verifier (withheld from inline posting)"
			if verdict.Rationale != "" {
				verdict.Rationale = prefix + ": " + verdict.Rationale
			} else {
				verdict.Rationale = prefix
			}
			return verdict
		}
		if strings.EqualFold(strings.TrimSpace(verdict.Confidence), "low") {
			verdict.Keep = false
			verdict.Confidence = "low"
			const prefix = "low-confidence verifier verdict withheld from inline posting (prove-to-post gate)"
			if verdict.Rationale != "" {
				verdict.Rationale = prefix + ": " + verdict.Rationale
			} else {
				verdict.Rationale = prefix
			}
			return verdict
		}
		if !enforceLineGate {
			return verdict
		}
		if ok, reason := ledger.VerifyReadRangeGrounding(item.RelevantFile, item.RelevantLinesStart, item.RelevantLinesEnd); !ok {
			verdict.Keep = false
			verdict.Confidence = "unverified"
			if verdict.Rationale != "" {
				verdict.Rationale = reason + " (original verdict claim: " + verdict.Rationale + ")"
			} else {
				verdict.Rationale = reason
			}
			return verdict
		}
		if disproved, reason := disproveSyntaxClaim(ctx, s.params.Tools, toolCtx, item); disproved {
			verdict.Keep = false
			verdict.Confidence = "high"
			verdict.Rationale = reason
		}
		return verdict
	}

	// Reuse verify.ExtractVerdict so flexible payload parsing, verbatim evidence attachment,
	// and fail-closed "unverified" defaults stay consistent across all verifier paths.
	verdict := applyReadLineGate(verify.ExtractVerdict(state))
	if !verdict.Keep || s.params.SecondaryVerifier == nil || !isHighOrCriticalSeverity(item.Severity) {
		return verdict, nil
	}
	if pModel, sModel := strings.TrimSpace(s.params.ModelID), strings.TrimSpace(s.params.SecondaryModelID); pModel != "" && sModel != "" {
		if strings.EqualFold(pModel, sModel) || ModelFamily("", pModel) == ModelFamily("", sModel) {
			return contracts.Verdict{
				Keep:       false,
				Confidence: "unverified",
				Rationale:  fmt.Sprintf("secondary verifier must use a distinct model family (primary=%q, secondary=%q, family=%q)", pModel, sModel, ModelFamily("", pModel)),
			}, nil
		}
	}
	secVerdict, secErr := s.params.SecondaryVerifier.Verify(ctx, item, toolCtx)
	if secErr != nil {
		return contracts.Verdict{
			Keep:       false,
			Confidence: "unverified",
			Rationale:  fmt.Sprintf("secondary cross-family verifier error — withheld from inline posting: %v", secErr),
		}, nil
	}
	if !secVerdict.Keep {
		if strings.EqualFold(strings.TrimSpace(secVerdict.Confidence), "unverified") {
			return contracts.Verdict{
				Keep:       false,
				Confidence: "unverified",
				Rationale:  "secondary cross-family verifier unverified: " + secVerdict.Rationale,
			}, nil
		}
		return contracts.Verdict{
			Keep:       false,
			Confidence: secVerdict.Confidence,
			Rationale:  "secondary cross-family verifier dropped: " + secVerdict.Rationale,
		}, nil
	}
	if sModel := strings.TrimSpace(s.params.SecondaryModelID); sModel != "" {
		if verdict.Rationale != "" {
			verdict.Rationale += fmt.Sprintf("\nSecondary verifier (%s): confirmed", sModel)
		} else {
			verdict.Rationale = fmt.Sprintf("Secondary verifier (%s): confirmed", sModel)
		}
	}
	return verdict, nil
}

func isHighOrCriticalSeverity(sev string) bool {
	switch strings.ToUpper(strings.TrimSpace(sev)) {
	case "CRITICAL", "HIGH":
		return true
	default:
		return false
	}
}

func isOpenAIReasoningModel(bare string) bool {
	for _, prefix := range []string{"o1", "o3", "o4"} {
		if bare == prefix ||
			strings.HasPrefix(bare, prefix+"-") ||
			strings.HasPrefix(bare, prefix+".") ||
			strings.HasPrefix(bare, prefix+"_") {
			return true
		}
	}
	return false
}

func isAggregatorProvider(p string) bool {
	switch p {
	case "openrouter", "bedrock", "azure", "vertex", "together", "fireworks", "groq", "litellm":
		return true
	default:
		return false
	}
}

// ModelFamily normalizes provider and model identifiers (including prefixed/aggregator IDs
// such as "openai/gpt-4.1" or provider="openrouter") into a canonical model family so
// cross-family consensus guards cannot be bypassed by model aliases or routing layers.
func ModelFamily(provider, model string) string {
	p := strings.ToLower(strings.TrimSpace(provider))
	m := strings.ToLower(strings.TrimSpace(model))
	bare := m
	if idx := strings.LastIndexByte(m, '/'); idx >= 0 && idx+1 < len(m) {
		bare = m[idx+1:]
	}
	switch {
	case strings.Contains(m, "claude") || strings.HasPrefix(m, "anthropic/") || strings.Contains(m, "/anthropic/") || strings.Contains(p, "anthropic"):
		return "anthropic"
	case strings.HasPrefix(bare, "gpt-") || strings.HasPrefix(bare, "chatgpt-") || isOpenAIReasoningModel(bare) || strings.HasPrefix(m, "openai/") || strings.Contains(m, "/openai/") || strings.Contains(p, "openai"):
		return "openai"
	case strings.Contains(m, "gemini") || strings.HasPrefix(m, "google/") || strings.Contains(m, "/google/") || strings.Contains(p, "gemini") || strings.Contains(p, "google"):
		return "google"
	case strings.Contains(m, "deepseek") || strings.HasPrefix(m, "deepseek/") || strings.Contains(m, "/deepseek/") || strings.Contains(p, "deepseek"):
		return "deepseek"
	case strings.Contains(m, "mistral") || strings.Contains(m, "codestral") || strings.Contains(m, "pixtral") || strings.Contains(p, "mistral"):
		return "mistral"
	case strings.Contains(m, "llama") || strings.HasPrefix(m, "meta/") || strings.Contains(m, "/meta/"):
		return "meta"
	case strings.Contains(m, "qwen"):
		return "qwen"
	case strings.Contains(m, "cohere") || strings.HasPrefix(bare, "command-"):
		return "cohere"
	case strings.Contains(m, "grok") || strings.HasPrefix(m, "x-ai/") || strings.HasPrefix(m, "xai/"):
		return "xai"
	case p != "" && !isAggregatorProvider(p):
		return p
	case bare != "":
		return bare
	default:
		return m
	}
}

func isSyntaxErrorClaim(claim string) bool {
	lower := strings.ToLower(claim)
	for _, kw := range []string{
		"syntax error",
		"invalid syntax",
		"syntaxerror",
		"parse error",
		"non-default argument",
		"unterminated string",
		"unexpected token",
		"cannot compile",
		"fails to compile",
	} {
		if strings.Contains(lower, kw) {
			return true
		}
	}
	return false
}

// disproveSyntaxClaim reads the full file (never a partial hunk) and runs a real parser
// for .go, .json, and .py files when a claim alleges a syntax/parse error. Any missing
// tool, truncation, or read error returns false so findings are never dropped without proof.
func disproveSyntaxClaim(ctx context.Context, reg contracts.ToolRegistry, toolCtx contracts.ToolContext, item FinderSuggestion) (bool, string) {
	if reg == nil || !isSyntaxErrorClaim(item.SuggestionContent) {
		return false, ""
	}
	ext := strings.ToLower(filepath.Ext(strings.TrimSpace(item.RelevantFile)))
	if ext != ".go" && ext != ".json" && ext != ".py" {
		return false, ""
	}
	readTool, ok := reg.Get("readFile")
	if !ok {
		return false, ""
	}
	res, err := readTool.Execute(toolCtx, map[string]any{"path": item.RelevantFile})
	if err != nil || res.IsError {
		return false, ""
	}
	raw := stripOuterNoncedSandboxWrapper(res.Output)
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.HasPrefix(trimmed, "[OUTLINE-FIRST:") || strings.Contains(trimmed, "... [TRUNCATED:") {
		return false, ""
	}
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	allNumbered := true
	plain := make([]string, 0, len(lines))
	for _, l := range lines {
		if strings.TrimSpace(l) == "" {
			plain = append(plain, "")
			continue
		}
		if m := numberedLinePrefixRe.FindStringSubmatch(l); len(m) == 3 {
			plain = append(plain, m[2])
		} else {
			allNumbered = false
			break
		}
	}
	if allNumbered {
		raw = strings.Join(plain, "\n")
	}

	switch ext {
	case ".go":
		if _, err := parser.ParseFile(token.NewFileSet(), item.RelevantFile, raw, 0); err == nil {
			return true, fmt.Sprintf("execution-grounded gate: go/parser parsed full %s with zero syntax errors", item.RelevantFile)
		}
	case ".json":
		if json.Valid([]byte(raw)) {
			return true, fmt.Sprintf("execution-grounded gate: encoding/json validated full %s cleanly", item.RelevantFile)
		}
	case ".py":
		pyBin, err := exec.LookPath("python3")
		if err != nil {
			return false, ""
		}
		pyCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		cmd := exec.CommandContext(pyCtx, pyBin, "-c", "import ast,sys; ast.parse(sys.stdin.read())")
		cmd.Stdin = strings.NewReader(raw)
		if err := cmd.Run(); err == nil {
			return true, fmt.Sprintf("execution-grounded gate: python3 ast.parse parsed full %s with zero syntax errors", item.RelevantFile)
		}
	}
	return false, ""
}

func extractContextInsufficient(state *contracts.RunState) bool {
	if state == nil {
		return false
	}
	for i := len(state.Artifacts) - 1; i >= 0; i-- {
		art := state.Artifacts[i]
		if art.Type != VerifyDoneTool || art.Payload == nil {
			continue
		}
		b, err := json.Marshal(art.Payload)
		if err != nil {
			continue
		}
		var m map[string]any
		if json.Unmarshal(b, &m) != nil {
			continue
		}
		if raw, ok := m["context_sufficient"]; ok {
			if val, isBool := raw.(bool); isBool {
				return !val
			}
			if s, isStr := raw.(string); isStr && strings.EqualFold(strings.TrimSpace(s), "false") {
				return true
			}
		}
	}
	return false
}
