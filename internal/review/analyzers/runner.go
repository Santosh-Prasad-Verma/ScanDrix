// ScanDrix AI - Unified Deterministic-First Sandbox Analyzer Runner
// Copyright (c) 2026 ScanDrix AI.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package analyzers

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/llm"
	"github.com/scandrix/backend/internal/sandbox/contracts"
	"github.com/scandrix/backend/pkg/crypto"
	"github.com/scandrix/backend/pkg/models"
)

const (
	defaultAnalyzerTimeout = 25 * time.Second
	maxAnalyzerFindings    = 100
)

// AnalyzerReport summarizes structured findings and skipped/absent scanners.
type AnalyzerReport struct {
	Findings      []models.CodeFinding `json:"findings"`
	ToolsExecuted []string             `json:"tools_executed"`
	ToolsSkipped  map[string]string    `json:"tools_skipped,omitempty"`
}

// RunSandboxAnalyzers executes deterministic security/correctness scanners inside an isolated
// sandbox (no secrets injected, no network egress expected). Missing scanner binaries degrade
// cleanly and are reported honestly in ToolsSkipped.
func RunSandboxAnalyzers(
	ctx context.Context,
	sandbox contracts.SandboxInstance,
	reviewID, workspaceID uuid.UUID,
	changedPaths []string,
) AnalyzerReport {
	report := AnalyzerReport{
		ToolsSkipped: make(map[string]string),
	}
	if sandbox == nil || len(changedPaths) == 0 {
		return report
	}

	changedSet := make(map[string]struct{}, len(changedPaths))
	hasGo, hasPy, hasJS, hasTS := false, false, false, false
	for _, p := range changedPaths {
		norm := normalizePath(p)
		if norm == "" {
			continue
		}
		changedSet[norm] = struct{}{}
		switch strings.ToLower(filepath.Ext(norm)) {
		case ".go":
			hasGo = true
		case ".py":
			hasPy = true
		case ".js", ".jsx", ".mjs", ".cjs":
			hasJS = true
		case ".ts", ".tsx", ".mts", ".cts":
			hasTS = true
		}
	}

	// Never forward host secrets into analyzer subprocesses.
	cleanEnv := map[string]string{"NO_COLOR": "1", "SEMGREP_SEND_METRICS": "off", "SEMGREP_ENABLE_VERSION_CHECK": "0"}

	runTool := func(name, bin, cmd string, parse func(stdout string) []models.CodeFinding) {
		if ctx.Err() != nil {
			report.ToolsSkipped[name] = "context_cancelled"
			return
		}
		probe, err := sandbox.Run(ctx, fmt.Sprintf("command -v %s >/dev/null 2>&1", shellQuote(bin)), cleanEnv, 5*time.Second)
		if err != nil || probe == nil || probe.ExitCode != 0 {
			report.ToolsSkipped[name] = "binary_not_installed"
			return
		}
		res, runErr := sandbox.Run(ctx, cmd, cleanEnv, defaultAnalyzerTimeout)
		if runErr != nil || res == nil || res.TimedOut {
			report.ToolsSkipped[name] = "execution_error_or_timeout"
			return
		}
		report.ToolsExecuted = append(report.ToolsExecuted, name)
		cleanStdout := contracts.SanitizeSandboxStdio(res.Stdout, int(contracts.MaxEnvdStreamBytes))
		for _, f := range parse(cleanStdout) {
			if len(report.Findings) >= maxAnalyzerFindings {
				break
			}
			f.FilePath = normalizePath(f.FilePath)
			if len(changedSet) > 0 {
				if _, ok := changedSet[f.FilePath]; !ok {
					continue
				}
			}
			f.Title = llm.RedactSecrets(f.Title)
			f.Description = llm.RedactSecrets(f.Description)
			f.ID = uuid.New()
			f.ReviewID = reviewID
			f.WorkspaceID = workspaceID
			f.Fingerprint = crypto.FingerprintSHA256(fmt.Sprintf("analyzer:%s:%s:%d:%s", name, f.FilePath, f.StartLine, f.Title))
			report.Findings = append(report.Findings, f)
		}
	}

	// Pin curated offline scanner configs outside the untrusted PR working directory so PR heads
	// cannot override `.gitleaks.toml`, `.semgrep.yml`, or `sgconfig.yml` (P0-07).
	runTool("semgrep", "semgrep", "[ -f /opt/scandrix/rules/semgrep.yml ] && semgrep scan --json --quiet --metrics=off --disable-version-check --config=/opt/scandrix/rules/semgrep.yml . 2>/dev/null || true", parseSemgrepJSON)

	runTool("ast-grep", "sg", "[ -f /opt/scandrix/rules/sgconfig.yml ] && sg scan --config=/opt/scandrix/rules/sgconfig.yml --json=compact . 2>/dev/null || true", parseAstGrepJSON)

	runTool("gitleaks", "gitleaks", "[ -f /opt/scandrix/rules/gitleaks.toml ] && gitleaks detect --no-git --redact --config=/opt/scandrix/rules/gitleaks.toml --report-format json --report-path - . 2>/dev/null || gitleaks detect --no-git --redact --no-banner --report-format json --report-path - . 2>/dev/null || true", parseGitleaksJSON)

	// 4. Language-specific checks
	if hasGo {
		runTool("go-vet", "go", "go vet ./... 2>&1 || true", parseGoVetOutput)
	}
	if hasPy {
		runTool("ruff", "ruff", "ruff check --output-format json . 2>/dev/null || true", parseRuffJSON)
	}
	if hasJS || hasTS {
		runTool("eslint", "eslint", "eslint -f json . 2>/dev/null || true", parseESLintJSON)
	}
	if hasTS {
		runTool("tsc", "tsc", "tsc --noEmit --pretty false 2>&1 || true", parseTSCOutput)
	}

	return report
}

func makeAnalyzerEvidence(tool, ruleID string) *models.FindingEvidence {
	rid := strings.TrimSpace(ruleID)
	if rid == "" {
		rid = "default"
	}
	tag := "analyzer:" + tool + ":" + rid
	// High-certainty detectors (secrets, compilers, type/vet checks) stay verified;
	// heuristic AST/pattern scanners (semgrep, ast-grep) enter as unverified candidates
	// so they must pass adversarial verification or stay in the summary tier.
	verdict := "verified"
	switch strings.ToLower(strings.TrimSpace(tool)) {
	case "semgrep", "ast-grep":
		verdict = "unverified"
	}
	return &models.FindingEvidence{
		RuleID:          tag,
		VerifierVerdict: verdict,
		ASTSpans:        []string{tag},
		Unavailable:     []string{"confidence"},
	}
}

func parseSemgrepJSON(stdout string) []models.CodeFinding {
	var payload struct {
		Results []struct {
			CheckID string `json:"check_id"`
			Path    string `json:"path"`
			Start   struct {
				Line int `json:"line"`
			} `json:"start"`
			End struct {
				Line int `json:"line"`
			} `json:"end"`
			Extra struct {
				Message  string `json:"message"`
				Severity string `json:"severity"`
			} `json:"extra"`
		} `json:"results"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &payload); err != nil {
		return nil
	}
	out := make([]models.CodeFinding, 0, len(payload.Results))
	for _, r := range payload.Results {
		sev := models.SeverityMedium
		switch strings.ToUpper(r.Extra.Severity) {
		case "ERROR":
			sev = models.SeverityHigh
		case "INFO":
			sev = models.SeverityLow
		}
		out = append(out, models.CodeFinding{
			FilePath:    r.Path,
			StartLine:   r.Start.Line,
			EndLine:     max(r.End.Line, r.Start.Line),
			Severity:    sev,
			Category:    "security",
			Title:       fmt.Sprintf("[%s] %s", r.CheckID, truncate(r.Extra.Message, 80)),
			Description: r.Extra.Message,
			Remediation: "Remediate the deterministic Semgrep rule violation at the cited line.",
			Evidence:    makeAnalyzerEvidence("semgrep", r.CheckID),
		})
	}
	return out
}

func parseAstGrepJSON(stdout string) []models.CodeFinding {
	var items []struct {
		RuleID  string `json:"ruleId"`
		Message string `json:"message"`
		File    string `json:"file"`
		Range   struct {
			Start struct {
				Line int `json:"line"`
			} `json:"start"`
			End struct {
				Line int `json:"line"`
			} `json:"end"`
		} `json:"range"`
		Severity string `json:"severity"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &items); err != nil {
		return nil
	}
	out := make([]models.CodeFinding, 0, len(items))
	for _, it := range items {
		sev := models.SeverityMedium
		if strings.EqualFold(it.Severity, "error") {
			sev = models.SeverityHigh
		}
		out = append(out, models.CodeFinding{
			FilePath:    it.File,
			StartLine:   it.Range.Start.Line + 1,
			EndLine:     it.Range.End.Line + 1,
			Severity:    sev,
			Category:    "bug",
			Title:       fmt.Sprintf("[%s] %s", it.RuleID, truncate(it.Message, 80)),
			Description: it.Message,
			Remediation: "Fix the AST-grep structural violation.",
			Evidence:    makeAnalyzerEvidence("ast-grep", it.RuleID),
		})
	}
	return out
}

func parseGitleaksJSON(stdout string) []models.CodeFinding {
	var items []struct {
		RuleID      string `json:"RuleID"`
		Description string `json:"Description"`
		File        string `json:"File"`
		StartLine   int    `json:"StartLine"`
		EndLine     int    `json:"EndLine"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &items); err != nil {
		return nil
	}
	out := make([]models.CodeFinding, 0, len(items))
	for _, it := range items {
		// Never copy secret values into finding text.
		out = append(out, models.CodeFinding{
			FilePath:    it.File,
			StartLine:   it.StartLine,
			EndLine:     max(it.EndLine, it.StartLine),
			Severity:    models.SeverityCritical,
			Category:    "security",
			Title:       fmt.Sprintf("Secret detected (%s)", it.RuleID),
			Description: fmt.Sprintf("Gitleaks rule %s flagged a potential hardcoded secret (value redacted).", it.RuleID),
			Remediation: "Remove the secret, move it to a secret manager / environment variable, and rotate it immediately.",
			Evidence:    makeAnalyzerEvidence("gitleaks", it.RuleID),
		})
	}
	return out
}

func parseRuffJSON(stdout string) []models.CodeFinding {
	var items []struct {
		Code     string `json:"code"`
		Message  string `json:"message"`
		Filename string `json:"filename"`
		Location struct {
			Row int `json:"row"`
		} `json:"location"`
		EndLocation struct {
			Row int `json:"row"`
		} `json:"end_location"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &items); err != nil {
		return nil
	}
	out := make([]models.CodeFinding, 0, len(items))
	for _, it := range items {
		sev := models.SeverityMedium
		if strings.HasPrefix(it.Code, "S") || strings.HasPrefix(it.Code, "B") || strings.HasPrefix(it.Code, "F") {
			sev = models.SeverityMedium
		} else {
			sev = models.SeverityLow
		}
		out = append(out, models.CodeFinding{
			FilePath:    it.Filename,
			StartLine:   it.Location.Row,
			EndLine:     max(it.EndLocation.Row, it.Location.Row),
			Severity:    sev,
			Category:    "bug",
			Title:       fmt.Sprintf("[%s] %s", it.Code, truncate(it.Message, 80)),
			Description: it.Message,
			Remediation: "Resolve the Ruff diagnostic.",
			Evidence:    makeAnalyzerEvidence("ruff", it.Code),
		})
	}
	return out
}

func parseESLintJSON(stdout string) []models.CodeFinding {
	var files []struct {
		FilePath string `json:"filePath"`
		Messages []struct {
			RuleID   string `json:"ruleId"`
			Severity int    `json:"severity"`
			Message  string `json:"message"`
			Line     int    `json:"line"`
			EndLine  int    `json:"endLine"`
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &files); err != nil {
		return nil
	}
	var out []models.CodeFinding
	for _, f := range files {
		for _, m := range f.Messages {
			sev := models.SeverityLow
			if m.Severity >= 2 {
				sev = models.SeverityMedium
			}
			out = append(out, models.CodeFinding{
				FilePath:    f.FilePath,
				StartLine:   m.Line,
				EndLine:     max(m.EndLine, m.Line),
				Severity:    sev,
				Category:    "bug",
				Title:       fmt.Sprintf("[%s] %s", m.RuleID, truncate(m.Message, 80)),
				Description: m.Message,
				Remediation: "Resolve the ESLint diagnostic.",
				Evidence:    makeAnalyzerEvidence("eslint", m.RuleID),
			})
		}
	}
	return out
}

var goVetLineRe = regexp.MustCompile(`^([^:\s]+\.go):(\d+):(?:\d+:)?\s*(.+)$`)

func parseGoVetOutput(stdout string) []models.CodeFinding {
	var out []models.CodeFinding
	for _, line := range strings.Split(stdout, "\n") {
		m := goVetLineRe.FindStringSubmatch(strings.TrimSpace(line))
		if len(m) != 4 {
			continue
		}
		ln, _ := strconv.Atoi(m[2])
		out = append(out, models.CodeFinding{
			FilePath:    m[1],
			StartLine:   ln,
			EndLine:     ln,
			Severity:    models.SeverityMedium,
			Category:    "bug",
			Title:       "go vet: " + truncate(m[3], 80),
			Description: m[3],
			Remediation: "Fix the Go vet defect.",
			Evidence:    makeAnalyzerEvidence("go-vet", "vet"),
		})
	}
	return out
}

var tscLineRe = regexp.MustCompile(`^([^\(\s]+)\((\d+),\d+\):\s+error\s+(TS\d+):\s*(.+)$`)

func parseTSCOutput(stdout string) []models.CodeFinding {
	var out []models.CodeFinding
	for _, line := range strings.Split(stdout, "\n") {
		m := tscLineRe.FindStringSubmatch(strings.TrimSpace(line))
		if len(m) != 5 {
			continue
		}
		ln, _ := strconv.Atoi(m[2])
		out = append(out, models.CodeFinding{
			FilePath:    m[1],
			StartLine:   ln,
			EndLine:     ln,
			Severity:    models.SeverityMedium,
			Category:    "bug",
			Title:       fmt.Sprintf("[%s] %s", m[3], truncate(m[4], 80)),
			Description: m[4],
			Remediation: "Fix the TypeScript compiler error.",
			Evidence:    makeAnalyzerEvidence("tsc", m[3]),
		})
	}
	return out
}

func normalizePath(p string) string {
	clean := filepath.ToSlash(strings.TrimSpace(p))
	clean = strings.TrimPrefix(clean, "./")
	clean = strings.TrimPrefix(clean, "/")
	return clean
}

func truncate(s string, maxLen int) string {
	s = strings.TrimSpace(s)
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen-3] + "..."
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}
