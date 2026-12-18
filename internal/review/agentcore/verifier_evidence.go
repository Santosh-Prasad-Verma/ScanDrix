// ScanDrix AI - Code-Verified Verifier Read Evidence & Auto-Padding
// Copyright (c) 2026 ScanDrix AI.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package agentcore

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/scandrix/backend/internal/agentharness/contracts"
	"github.com/scandrix/backend/internal/agentharness/infrastructure/tools"
)

const (
	// VerifierMinReadSpan triggers automatic context expansion for short readFile windows
	// so the verifier never misses an upstream guard 2-15 lines above the cited line (Kodus pattern).
	VerifierMinReadSpan = 20
	VerifierPadBefore   = 20
	VerifierPadAfter    = 10
)

var numberedLinePrefixRe = regexp.MustCompile(`^\s*(\d+)\s*[:|\t]\s?(.*)$`)

// ReadEvidenceLedger records exact non-empty lines observed via successful readFile tool outputs
// during a single verification run so Go code — not the LLM — enforces grounding.
type ReadEvidenceLedger struct {
	mu    sync.RWMutex
	files map[string]map[int]string
}

// NewReadEvidenceLedger initializes an empty verifier read-evidence ledger.
func NewReadEvidenceLedger() *ReadEvidenceLedger {
	return &ReadEvidenceLedger{
		files: make(map[string]map[int]string),
	}
}

// Record stores line contents from a successful readFile tool output.
// Handles explicit line-numbered output ("42: code", "42| code", "42\tcode") as well as
// unnumbered outputs anchored at startLine (defaulting to line 1).
func (l *ReadEvidenceLedger) Record(path string, startLine int, output string) {
	if l == nil || strings.TrimSpace(path) == "" || strings.TrimSpace(output) == "" {
		return
	}
	output = stripOuterNoncedSandboxWrapper(output)
	if strings.HasPrefix(strings.TrimSpace(output), "[OUTLINE-FIRST:") {
		return
	}

	norm := NormalizeRepoPath(path)
	lines := strings.Split(strings.ReplaceAll(output, "\r\n", "\n"), "\n")

	l.mu.Lock()
	defer l.mu.Unlock()
	lineMap := l.files[norm]
	if lineMap == nil {
		lineMap = make(map[int]string, len(lines))
		l.files[norm] = lineMap
	}

	nextLine := startLine
	if nextLine <= 0 {
		nextLine = 1
	}
	for _, raw := range lines {
		if strings.HasPrefix(strings.TrimSpace(raw), "... [TRUNCATED:") {
			break
		}
		if m := numberedLinePrefixRe.FindStringSubmatch(raw); len(m) == 3 {
			if ln, err := strconv.Atoi(m[1]); err == nil && ln > 0 {
				lineMap[ln] = m[2]
				nextLine = ln + 1
				continue
			}
		}
		lineMap[nextLine] = raw
		nextLine++
	}
}

// PopulateFromRunState ingests non-error readFile tool call records from a completed RunState
// without ever trusting summary text or submitVerdict.evidence prose.
func (l *ReadEvidenceLedger) PopulateFromRunState(state *contracts.RunState) {
	if l == nil || state == nil {
		return
	}
	for _, step := range state.Steps {
		for _, tc := range step.Message.ToolCalls {
			if tc.Name != "readFile" || tc.IsError || strings.TrimSpace(tc.Output) == "" {
				continue
			}
			inputMap, ok := tc.Input.(map[string]any)
			if !ok {
				continue
			}
			path := extractToolPathArg(inputMap)
			if path == "" {
				continue
			}
			startLine := parseJSONInt(inputMap["startLine"])
			l.Record(path, startLine, tc.Output)
		}
	}
}

// ReadContainsLine returns true ONLY when a successful readFile actually returned a non-empty
// line at or matching (filePath, lineNumber). When startLine <= 0, checks that the file was read
// with at least one non-empty line.
func (l *ReadEvidenceLedger) ReadContainsLine(filePath string, lineNumber int) bool {
	if l == nil || strings.TrimSpace(filePath) == "" {
		return false
	}
	target := NormalizeRepoPath(filePath)

	l.mu.RLock()
	defer l.mu.RUnlock()
	for storedPath, lines := range l.files {
		if !PathsMatch(storedPath, target) {
			continue
		}
		if lineNumber <= 0 {
			for _, content := range lines {
				if strings.TrimSpace(content) != "" {
					return true
				}
			}
			continue
		}
		if content, ok := lines[lineNumber]; ok && strings.TrimSpace(content) != "" {
			return true
		}
	}
	return false
}

func stripOuterNoncedSandboxWrapper(raw string) string {
	trimmed := strings.TrimSpace(strings.ReplaceAll(raw, "\r\n", "\n"))
	if !strings.HasPrefix(trimmed, "<sandbox_output nonce=") {
		return raw
	}
	firstNL := strings.IndexByte(trimmed, '\n')
	if firstNL < 0 {
		return raw
	}
	inner := trimmed[firstNL+1:]
	if lastNL := strings.LastIndexByte(inner, '\n'); lastNL >= 0 {
		tail := strings.TrimSpace(inner[lastNL+1:])
		if strings.HasPrefix(tail, "</sandbox_output ") {
			inner = inner[:lastNL]
		}
	} else if strings.HasPrefix(strings.TrimSpace(inner), "</sandbox_output ") {
		return ""
	}
	return inner
}

// HasFileRead reports whether the ledger contains any non-empty read output for filePath.
func (l *ReadEvidenceLedger) HasFileRead(filePath string) bool {
	return l.ReadContainsLine(filePath, 0)
}

// VerifyReadRangeGrounding enforces that a finding citing startLine..endLine has at least one
// non-empty cited line verified verbatim in the read ledger.
func (l *ReadEvidenceLedger) VerifyReadRangeGrounding(filePath string, startLine, endLine int) (bool, string) {
	if l == nil {
		return false, "no read evidence ledger attached"
	}
	if startLine <= 0 && endLine <= 0 {
		if l.HasFileRead(filePath) {
			return true, ""
		}
		return false, fmt.Sprintf("readContainsLine failed: verifier never successfully read %q", filePath)
	}
	lo := startLine
	if lo <= 0 {
		lo = endLine
	}
	hi := endLine
	if hi < lo {
		hi = lo
	}
	for ln := lo; ln <= hi; ln++ {
		if l.ReadContainsLine(filePath, ln) {
			return true, ""
		}
	}
	return false, fmt.Sprintf("readContainsLine failed: verifier did not read a non-empty line in %s:%d-%d", filePath, lo, hi)
}

// PadVerifierReadRange expands short readFile windows (< 20 lines) by -20 / +10 lines
// so upstream guards immediately above the cited line are included automatically.
func PadVerifierReadRange(startLine, endLine int) (int, int) {
	if startLine <= 0 {
		return startLine, endLine
	}
	effEnd := endLine
	if effEnd <= 0 || effEnd < startLine {
		effEnd = startLine
	}
	if effEnd-startLine >= VerifierMinReadSpan {
		return startLine, effEnd
	}
	paddedStart := startLine - VerifierPadBefore
	if paddedStart < 1 {
		paddedStart = 1
	}
	paddedEnd := effEnd + VerifierPadAfter
	return paddedStart, paddedEnd
}

type verifierReadFileTool struct {
	inner  contracts.AgentTool
	ledger *ReadEvidenceLedger
}

func (v *verifierReadFileTool) Name() string                      { return v.inner.Name() }
func (v *verifierReadFileTool) Description() string               { return v.inner.Description() }
func (v *verifierReadFileTool) InputSchema() contracts.JSONSchema { return v.inner.InputSchema() }
func (v *verifierReadFileTool) Strict() bool                      { return v.inner.Strict() }

func (v *verifierReadFileTool) Execute(ctx contracts.ToolContext, input any) (contracts.ToolResult, error) {
	inputMap, ok := input.(map[string]any)
	if !ok {
		return v.inner.Execute(ctx, input)
	}
	cloned := make(map[string]any, len(inputMap))
	for k, val := range inputMap {
		cloned[k] = val
	}

	path := extractToolPathArg(cloned)
	startLine := parseJSONInt(cloned["startLine"])
	endLine := parseJSONInt(cloned["endLine"])
	if startLine > 0 {
		paddedStart, paddedEnd := PadVerifierReadRange(startLine, endLine)
		cloned["startLine"] = paddedStart
		cloned["endLine"] = paddedEnd
		startLine = paddedStart
	}

	res, err := v.inner.Execute(ctx, cloned)
	if err == nil && !res.IsError && path != "" && strings.TrimSpace(res.Output) != "" {
		v.ledger.Record(path, startLine, res.Output)
	}
	return res, err
}

// WrapRegistryForVerifier wraps readFile with -20/+10 context padding and evidence capture,
// and wraps all non-verdict tools with a per-run failure streak breaker (cap = 3).
func WrapRegistryForVerifier(base contracts.ToolRegistry, ledger *ReadEvidenceLedger, tracker *ToolFailureStreakTracker) contracts.ToolRegistry {
	if base == nil {
		return tools.NewInMemoryToolRegistry()
	}
	if tracker == nil {
		tracker = NewToolFailureStreakTracker(DefaultToolFailureStreakLimit)
	}
	baseList := base.List()
	wrapped := make([]contracts.AgentTool, 0, len(baseList))
	for _, t := range baseList {
		cur := t
		if cur.Name() == "readFile" && ledger != nil {
			cur = &verifierReadFileTool{inner: cur, ledger: ledger}
		}
		if cur.Name() != VerifyDoneTool && cur.Name() != FinderDoneTool {
			cur = WrapToolWithFailureStreak(cur, tracker)
		}
		wrapped = append(wrapped, cur)
	}
	return tools.NewInMemoryToolRegistry(wrapped...)
}

func extractToolPathArg(inputMap map[string]any) string {
	for _, key := range []string{"path", "filePath", "file"} {
		if val, ok := inputMap[key].(string); ok && strings.TrimSpace(val) != "" {
			return strings.TrimSpace(val)
		}
	}
	return ""
}
