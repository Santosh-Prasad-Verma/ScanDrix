package scan

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/llm"
	"github.com/scandrix/backend/pkg/models"
)

// EngineStatus records real execution telemetry for each deterministic scanner engine.
type EngineStatus struct {
	Engine       string `json:"engine"` // semgrep | gitleaks | trivy | taint_agent | native_rules
	Status       string `json:"status"` // completed | unavailable | failed
	Reason       string `json:"reason,omitempty"`
	FindingCount int    `json:"findingCount"`
	DurationMs   int64  `json:"durationMs"`
}

// CommandRunner abstracts argv execution for deterministic security scanners.
type CommandRunner func(ctx context.Context, name string, args ...string) ([]byte, error)

func defaultCommandRunner(ctx context.Context, name string, args ...string) ([]byte, error) {
	if _, err := exec.LookPath(name); err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + os.TempDir(),
		"NO_COLOR=1",
	}
	return cmd.Output()
}

// RunDeterministicEngines materializes scanned files inside an isolated temporary workspace,
// invokes available deterministic scanners (Semgrep, Gitleaks, Trivy) via strict argv calls,
// runs inter-procedural taint analysis, and reports honest EngineStatus telemetry when binaries
// are absent or fail (never fabricating tool findings).
func RunDeterministicEngines(
	ctx context.Context,
	files []ScannedFile,
	mode ScanMode,
	runner CommandRunner,
) ([]ScanFinding, []EngineStatus) {
	if runner == nil {
		runner = defaultCommandRunner
	}

	var allFindings []ScanFinding
	var statuses []EngineStatus

	// 1. Native deterministic rules (always available)
	nativeStart := time.Now()
	nativeScanner := NewRepositoryScanner()
	nativeFindings := nativeScanner.AnalyzeScannedFiles(files, mode)
	allFindings = append(allFindings, nativeFindings...)
	statuses = append(statuses, EngineStatus{
		Engine:       "native_rules",
		Status:       "completed",
		FindingCount: len(nativeFindings),
		DurationMs:   time.Since(nativeStart).Milliseconds(),
	})

	// 2. Entry-point-to-sink taint analyzer
	taintStart := time.Now()
	taintFindings := AnalyzeTaintFlows(files)
	allFindings = append(allFindings, taintFindings...)
	statuses = append(statuses, EngineStatus{
		Engine:       "taint_agent",
		Status:       "completed",
		FindingCount: len(taintFindings),
		DurationMs:   time.Since(taintStart).Milliseconds(),
	})

	if len(files) == 0 {
		return allFindings, statuses
	}

	workDir, err := os.MkdirTemp("", "scandrix-det-scan-*")
	if err != nil {
		for _, eng := range []string{"semgrep", "gitleaks", "trivy"} {
			statuses = append(statuses, EngineStatus{
				Engine: eng,
				Status: "unavailable",
				Reason: "workspace_tempdir_failed",
			})
		}
		return allFindings, statuses
	}
	defer func() { _ = os.RemoveAll(workDir) }()

	if err := materializeFilesSafely(workDir, files); err != nil {
		for _, eng := range []string{"semgrep", "gitleaks", "trivy"} {
			statuses = append(statuses, EngineStatus{
				Engine: eng,
				Status: "failed",
				Reason: "file_materialization_failed",
			})
		}
		return allFindings, statuses
	}

	// 3. Semgrep
	sgStart := time.Now()
	sgCtx, sgCancel := context.WithTimeout(ctx, 25*time.Second)
	sgOut, sgErr := runner(sgCtx, "semgrep", "--json", "--quiet", "--metrics=off", workDir)
	sgCancel()
	sgFindings, sgStatus := evalEngineOutput("semgrep", workDir, sgOut, sgErr, time.Since(sgStart), parseSemgrepJSON)
	allFindings = append(allFindings, sgFindings...)
	statuses = append(statuses, sgStatus)

	// 4. Gitleaks (always redact matched values; ignore untrusted repo scanner configs skipped at materialization)
	glStart := time.Now()
	glReportPath := filepath.Join(workDir, ".scandrix-gitleaks.json")
	glCtx, glCancel := context.WithTimeout(ctx, 20*time.Second)
	glOut, glErr := runner(glCtx, "gitleaks", "detect", "--no-git", "--redact", "--source", workDir, "--report-format", "json", "--report-path", glReportPath)
	glCancel()
	if _, rErr := os.Stat(glReportPath); rErr == nil {
		if rawReport, readErr := os.ReadFile(glReportPath); readErr == nil && len(rawReport) > 0 {
			glOut = rawReport
		}
	}
	glFindings, glStatus := evalEngineOutput("gitleaks", workDir, glOut, glErr, time.Since(glStart), parseGitleaksJSON)
	allFindings = append(allFindings, glFindings...)
	statuses = append(statuses, glStatus)

	// 5. Trivy filesystem
	trStart := time.Now()
	trCtx, trCancel := context.WithTimeout(ctx, 25*time.Second)
	trOut, trErr := runner(trCtx, "trivy", "fs", "--format", "json", "--quiet", "--scanners", "vuln,secret,misconfig", workDir)
	trCancel()
	trFindings, trStatus := evalEngineOutput("trivy", workDir, trOut, trErr, time.Since(trStart), parseTrivyJSON)
	allFindings = append(allFindings, trFindings...)
	statuses = append(statuses, trStatus)

	return allFindings, statuses
}

func materializeFilesSafely(root string, files []ScannedFile) error {
	cleanRoot := filepath.Clean(root)
	for _, f := range files {
		rel := filepath.Clean(filepath.FromSlash(strings.TrimLeft(f.RelativePath, "/")))
		if rel == "" || rel == "." || strings.HasPrefix(rel, "..") {
			continue
		}
		// Never materialize untrusted PR scanner overrides so PR heads cannot silence Gitleaks/Semgrep (P0-07).
		baseName := strings.ToLower(filepath.Base(rel))
		if baseName == ".gitleaks.toml" || baseName == ".semgrep.yml" || baseName == ".semgrep.yaml" || baseName == "sgconfig.yml" {
			continue
		}
		target := filepath.Join(cleanRoot, rel)
		if !strings.HasPrefix(target, cleanRoot+string(os.PathSeparator)) {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
			return err
		}
		if err := os.WriteFile(target, []byte(f.Content), 0o600); err != nil {
			return err
		}
	}
	return nil
}

func evalEngineOutput(
	engine string,
	workDir string,
	out []byte,
	execErr error,
	elapsed time.Duration,
	parser func(workDir string, raw []byte) ([]ScanFinding, error),
) ([]ScanFinding, EngineStatus) {
	st := EngineStatus{
		Engine:     engine,
		DurationMs: elapsed.Milliseconds(),
	}
	if execErr != nil {
		var ee *exec.Error
		if errors.As(execErr, &ee) || errors.Is(execErr, exec.ErrNotFound) {
			st.Status = "unavailable"
			st.Reason = "binary_not_installed_on_runner"
			return nil, st
		}
		// Some tools (e.g. gitleaks exit code 1) exit non-zero when findings exist and still produce valid JSON.
		if len(strings.TrimSpace(string(out))) == 0 {
			st.Status = "failed"
			st.Reason = fmt.Sprintf("engine_exec_error: %v", execErr)
			return nil, st
		}
	}
	findings, err := parser(workDir, out)
	if err != nil {
		st.Status = "failed"
		st.Reason = fmt.Sprintf("json_parse_error: %v", err)
		return nil, st
	}
	st.Status = "completed"
	st.FindingCount = len(findings)
	return findings, st
}

func stripWorkDir(workDir, target string) string {
	cleaned := filepath.Clean(target)
	rel, err := filepath.Rel(workDir, cleaned)
	if err == nil && !strings.HasPrefix(rel, "..") {
		return filepath.ToSlash(rel)
	}
	return filepath.ToSlash(cleaned)
}

func parseSemgrepJSON(workDir string, raw []byte) ([]ScanFinding, error) {
	if len(strings.TrimSpace(string(raw))) == 0 {
		return nil, nil
	}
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
				Fix      string `json:"fix"`
				Metadata struct {
					CWE        any    `json:"cwe"`
					Confidence string `json:"confidence"`
				} `json:"metadata"`
			} `json:"extra"`
		} `json:"results"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, err
	}
	out := make([]ScanFinding, 0, len(payload.Results))
	for _, r := range payload.Results {
		sev := mapScannerSeverity(r.Extra.Severity)
		endL := r.End.Line
		if endL < r.Start.Line {
			endL = r.Start.Line
		}
		out = append(out, ScanFinding{
			ID:            uuid.NewString(),
			FilePath:      stripWorkDir(workDir, r.Path),
			StartLine:     maxInt(r.Start.Line, 1),
			EndLine:       maxInt(endL, 1),
			Category:      "security",
			Severity:      sev,
			Title:         fmt.Sprintf("Semgrep: %s", r.CheckID),
			Description:   llm.RedactSecrets(strings.TrimSpace(r.Extra.Message)),
			SuggestedDiff: llm.RedactSecrets(r.Extra.Fix),
			RuleID:        r.CheckID,
			Confidence:    0.9,
		})
	}
	return out, nil
}

func parseGitleaksJSON(workDir string, raw []byte) ([]ScanFinding, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil, nil
	}
	var entries []struct {
		RuleID      string `json:"RuleID"`
		Description string `json:"Description"`
		File        string `json:"File"`
		StartLine   int    `json:"StartLine"`
		EndLine     int    `json:"EndLine"`
	}
	if err := json.Unmarshal([]byte(trimmed), &entries); err != nil {
		return nil, err
	}
	out := make([]ScanFinding, 0, len(entries))
	for _, e := range entries {
		endL := e.EndLine
		if endL < e.StartLine {
			endL = e.StartLine
		}
		out = append(out, ScanFinding{
			ID:          uuid.NewString(),
			FilePath:    stripWorkDir(workDir, e.File),
			StartLine:   maxInt(e.StartLine, 1),
			EndLine:     maxInt(endL, 1),
			Category:    "security",
			Severity:    models.SeverityCritical,
			Title:       fmt.Sprintf("Secret detected (%s)", e.RuleID),
			Description: fmt.Sprintf("%s — secret value omitted cleanly from logs/output.", strings.TrimSpace(e.Description)),
			Remediation: "Revoke the credential immediately and inject via runtime environment variables / secret manager.",
			RuleID:      "gitleaks." + e.RuleID,
			Confidence:  0.96,
		})
	}
	return out, nil
}

func parseTrivyJSON(workDir string, raw []byte) ([]ScanFinding, error) {
	if len(strings.TrimSpace(string(raw))) == 0 {
		return nil, nil
	}
	var report struct {
		Results []struct {
			Target          string `json:"Target"`
			Vulnerabilities []struct {
				VulnerabilityID  string `json:"VulnerabilityID"`
				PkgName          string `json:"PkgName"`
				InstalledVersion string `json:"InstalledVersion"`
				FixedVersion     string `json:"FixedVersion"`
				Severity         string `json:"Severity"`
				Title            string `json:"Title"`
				Description      string `json:"Description"`
			} `json:"Vulnerabilities"`
			Misconfigurations []struct {
				ID          string `json:"ID"`
				Title       string `json:"Title"`
				Description string `json:"Description"`
				Resolution  string `json:"Resolution"`
				Severity    string `json:"Severity"`
			} `json:"Misconfigurations"`
		} `json:"Results"`
	}
	if err := json.Unmarshal(raw, &report); err != nil {
		return nil, err
	}
	var out []ScanFinding
	for _, res := range report.Results {
		target := stripWorkDir(workDir, res.Target)
		for _, v := range res.Vulnerabilities {
			rem := "Monitor upstream advisory for patch"
			if strings.TrimSpace(v.FixedVersion) != "" {
				rem = fmt.Sprintf("Upgrade %s from %s to %s", v.PkgName, v.InstalledVersion, v.FixedVersion)
			}
			out = append(out, ScanFinding{
				ID:          uuid.NewString(),
				FilePath:    target,
				StartLine:   1,
				EndLine:     1,
				Category:    "security",
				Severity:    mapScannerSeverity(v.Severity),
				Title:       fmt.Sprintf("%s in %s (%s)", v.VulnerabilityID, v.PkgName, v.InstalledVersion),
				Description: strings.TrimSpace(v.Title + " " + v.Description),
				Remediation: rem,
				RuleID:      "trivy." + v.VulnerabilityID,
				Confidence:  0.94,
			})
		}
		for _, m := range res.Misconfigurations {
			out = append(out, ScanFinding{
				ID:          uuid.NewString(),
				FilePath:    target,
				StartLine:   1,
				EndLine:     1,
				Category:    "security",
				Severity:    mapScannerSeverity(m.Severity),
				Title:       fmt.Sprintf("Misconfiguration %s: %s", m.ID, m.Title),
				Description: strings.TrimSpace(m.Description),
				Remediation: strings.TrimSpace(m.Resolution),
				RuleID:      "trivy." + m.ID,
				Confidence:  0.88,
			})
		}
	}
	return out, nil
}

func mapScannerSeverity(raw string) models.FindingSeverity {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "CRITICAL":
		return models.SeverityCritical
	case "HIGH", "ERROR":
		return models.SeverityHigh
	case "MEDIUM", "WARNING":
		return models.SeverityMedium
	case "LOW":
		return models.SeverityLow
	default:
		return models.SeverityInfo
	}
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
