// Copyright (c) ScanDrix Authors. All rights reserved.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package threatmodel

import (
	"bufio"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"
)

const (
	minThreatAmendmentChars = 20
	maxThreatAmendments     = 40
)

// SeverityCalibrationEntry defines target-specific severity thresholds.
type SeverityCalibrationEntry struct {
	Level    string `json:"level"`
	Criteria string `json:"criteria"`
	Example  string `json:"example,omitempty"`
}

// ThreatModelAmendment records an incremental evidence-backed update to a repo threat model.
type ThreatModelAmendment struct {
	Author    string    `json:"author"`
	Summary   string    `json:"summary"`
	CreatedAt time.Time `json:"created_at"`
}

// PathRiskProfile captures deterministic tree-level attack surface ranking before fetching file contents.
type PathRiskProfile struct {
	Path       string `json:"path"`
	Score      int    `json:"score"`
	Tier       string `json:"tier"` // critical | high | standard | test
	SurfaceTag string `json:"surface_tag"`
}

var (
	ssrfClientPattern = regexp.MustCompile(`(?i)(http\.(Get|Post|NewRequest|NewRequestWithContext)|fetch\s*\(|axios\.|requests\.(get|post|request)|urllib\.request)`)
	aiPromptPattern   = regexp.MustCompile(`(?i)(ChatMessage|SystemPrompt|RunStructured|RunSpecialistPrompt|openai\.|anthropic\.|genai\.)`)
	rlsPolicyPattern  = regexp.MustCompile(`(?i)(ENABLE\s+ROW\s+LEVEL\s+SECURITY|CREATE\s+POLICY|ExecWithTenant|ExecAsSystem)`)
	multiRoutePattern = regexp.MustCompile(`(?i)(@(app|router)\.(get|post|put|delete|patch|route)|fastify\.(get|post|put|delete)|http\.Handle\()`)
	scpRemotePattern  = regexp.MustCompile(`^(?:[^@/]+@)?([^:/]+):(.+)$`)
)

type pathRiskRule struct {
	score      int
	surfaceTag string
	keywords   []string
}

var pathRiskRules = []pathRiskRule{
	{score: 95, surfaceTag: "auth_boundary", keywords: []string{"auth", "sso", "saml", "oidc", "oauth", "jwt", "session", "rbac", "permission", "mfa", "totp"}},
	{score: 90, surfaceTag: "webhook_or_billing", keywords: []string{"webhook", "billing", "stripe", "razorpay", "checkout", "payment", "license", "seat", "credit"}},
	{score: 85, surfaceTag: "api_ingress", keywords: []string{"controller", "handler", "router", "route", "graphql", "grpc", "middleware", "proxy", "gateway", "ingress", "/api/"}},
	{score: 80, surfaceTag: "data_and_crypto", keywords: []string{"database", "/db/", "db/", "sql", "query", "migration", "repository", "repo_", "_repo", "warehouse", "pgx", "tenant", "kms", "crypto", "secret", "token"}},
	{score: 75, surfaceTag: "execution_or_iac", keywords: []string{"sandbox", "exec", "worker", "queue", "runner", "docker", "terraform", "k8s", "helm", ".github/workflows"}},
	{score: 70, surfaceTag: "agentic_ai", keywords: []string{"llm", "agent", "prompt", "mcp", "skill", "rag", "chat", "orchestrator"}},
	{score: 60, surfaceTag: "config_and_deps", keywords: []string{"config", "env", "settings", "go.mod", "package.json", "requirements.txt", "pyproject.toml"}},
}

// NormalizeTargetIdentity canonicalizes repository full names, git SSH/HTTPS URLs,
// and local checkout paths onto one deterministic identifier string.
func NormalizeTargetIdentity(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if !strings.Contains(trimmed, "://") {
		if m := scpRemotePattern.FindStringSubmatch(trimmed); len(m) == 3 && !strings.Contains(m[1], `\`) {
			trimmed = "https://" + m[1] + "/" + strings.TrimLeft(m[2], "/")
		}
	}
	if strings.Contains(trimmed, "://") {
		u, err := url.Parse(trimmed)
		if err == nil && u.Host != "" {
			host := strings.ToLower(u.Hostname())
			port := u.Port()
			if port == "80" || port == "443" || port == "22" {
				port = ""
			}
			authority := host
			if port != "" {
				authority += ":" + port
			}
			p := strings.TrimSuffix(strings.TrimRight(u.Path, "/"), ".git")
			return authority + strings.ToLower(p)
		}
	}
	cleaned := strings.ReplaceAll(trimmed, `\`, "/")
	cleaned = strings.TrimSuffix(strings.Trim(cleaned, "/"), ".git")
	return strings.ToLower(cleaned)
}

// ScoreRepoPath ranks a repository file path by security relevance so Deep Scan
// prioritizes entry points, authorization, persistence, and execution surfaces first.
func ScoreRepoPath(path string) PathRiskProfile {
	lower := strings.ToLower(strings.ReplaceAll(path, `\`, "/"))

	isTestOrDoc := strings.HasSuffix(lower, "_test.go") ||
		strings.Contains(lower, ".test.") ||
		strings.Contains(lower, ".spec.") ||
		strings.Contains(lower, "/fixtures/") ||
		strings.Contains(lower, "/testdata/") ||
		strings.Contains(lower, "/mocks/") ||
		strings.Contains(lower, "/docs/")
	if isTestOrDoc && !strings.Contains(lower, "tests/security") {
		return PathRiskProfile{
			Path:       path,
			Score:      10,
			Tier:       "test",
			SurfaceTag: "test_or_fixture",
		}
	}

	bestScore := 30
	bestTag := "application_code"
	for _, rule := range pathRiskRules {
		for _, kw := range rule.keywords {
			if strings.Contains(lower, kw) {
				if rule.score > bestScore {
					bestScore = rule.score
					bestTag = rule.surfaceTag
				}
				break
			}
		}
	}

	tier := "standard"
	if bestScore >= 80 {
		tier = "critical"
	} else if bestScore >= 60 {
		tier = "high"
	}

	return PathRiskProfile{
		Path:       path,
		Score:      bestScore,
		Tier:       tier,
		SurfaceTag: bestTag,
	}
}

// PrioritizeRepoPaths sorts file paths by descending security risk score (tie-broken lexicographically).
func PrioritizeRepoPaths(paths []string) []PathRiskProfile {
	profiles := make([]PathRiskProfile, 0, len(paths))
	for _, p := range paths {
		if strings.TrimSpace(p) == "" {
			continue
		}
		profiles = append(profiles, ScoreRepoPath(p))
	}
	sort.Slice(profiles, func(i, j int) bool {
		if profiles[i].Score != profiles[j].Score {
			return profiles[i].Score > profiles[j].Score
		}
		return profiles[i].Path < profiles[j].Path
	})
	return profiles
}

// AnalyzeDeepScanSignals extends core threat detection with SSRF HTTP client,
// multi-framework routes, LLM prompt, and database RLS boundary signals for whole-repo audits.
func AnalyzeDeepScanSignals(filePath, content string) []AttackSurfaceEntry {
	entries := AnalyzeFileThreats(filePath, content)
	scanner := bufio.NewScanner(strings.NewReader(content))
	lineNum := 0

	for scanner.Scan() {
		lineNum++
		trimmed := strings.TrimSpace(scanner.Text())
		if trimmed == "" || strings.HasPrefix(trimmed, "//") || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, "/*") {
			continue
		}
		if m := multiRoutePattern.FindStringSubmatch(trimmed); len(m) > 0 && !routePattern.MatchString(trimmed) {
			entries = append(entries, AttackSurfaceEntry{
				ID:              fmt.Sprintf("entry-route-%d", lineNum),
				Type:            "HTTP_ENDPOINT",
				Location:        fmt.Sprintf("%s:%d", filePath, lineNum),
				Handler:         trimmed,
				UntrustedInputs: []string{"request payload", "query", "headers"},
				RiskCategory:    StrideElevationOfPrivilege,
				Severity:        "HIGH",
				Mitigation:      "Verify authentication, rate limits, and server-side RBAC enforcement.",
			})
		}
		if ssrfClientPattern.MatchString(trimmed) {
			entries = append(entries, AttackSurfaceEntry{
				ID:              fmt.Sprintf("sink-ssrf-%d", lineNum),
				Type:            "SSRF_FETCH_SINK",
				Location:        fmt.Sprintf("%s:%d", filePath, lineNum),
				Handler:         trimmed,
				UntrustedInputs: []string{"outbound target URL", "redirect location"},
				RiskCategory:    StrideInfoDisclosure,
				Severity:        "HIGH",
				Mitigation:      "Restrict URL schemes and block loopback/metadata/private CIDRs at dial time.",
			})
		}
		if aiPromptPattern.MatchString(trimmed) {
			entries = append(entries, AttackSurfaceEntry{
				ID:              fmt.Sprintf("sink-llm-%d", lineNum),
				Type:            "AI_PROMPT_SINK",
				Location:        fmt.Sprintf("%s:%d", filePath, lineNum),
				Handler:         trimmed,
				UntrustedInputs: []string{"repo content", "PR description", "tool output"},
				RiskCategory:    StrideTampering,
				Severity:        "MEDIUM",
				Mitigation:      "Separate untrusted content with explicit boundary tags and enforce tool auth server-side.",
			})
		}
		if rlsPolicyPattern.MatchString(trimmed) {
			entries = append(entries, AttackSurfaceEntry{
				ID:              fmt.Sprintf("boundary-rls-%d", lineNum),
				Type:            "TENANT_RLS_BOUNDARY",
				Location:        fmt.Sprintf("%s:%d", filePath, lineNum),
				Handler:         trimmed,
				UntrustedInputs: []string{"workspace_id", "tenant session variable"},
				RiskCategory:    StrideElevationOfPrivilege,
				Severity:        "HIGH",
				Mitigation:      "Enforce FORCE ROW LEVEL SECURITY and parameterized tenant context per transaction.",
			})
		}
	}
	return entries
}

// BuildDeepScanThreatModel constructs a target-normalized, severity-calibrated ThreatModelReport
// tailored for Deep Security Scans across a repository snapshot.
func BuildDeepScanThreatModel(targetKey string, files map[string]string) *ThreatModelReport {
	base := DeriveThreatModel(map[string]string{})
	base.TargetKey = NormalizeTargetIdentity(targetKey)
	base.GeneratedAt = time.Now().UTC()

	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	sort.Strings(paths)

	for _, p := range paths {
		base.AttackSurface = append(base.AttackSurface, AnalyzeDeepScanSignals(p, files[p])...)
	}

	base.DAG = BuildThreatDAG(base.AttackSurface)
	base.SeverityCalibration = defaultSeverityCalibration(base.AttackSurface)
	base.Overview = fmt.Sprintf(
		"Target %s: analyzed %d prioritized file(s), mapped %d attack surface entry point(s)/sink(s) across %d high-risk data-flow path(s).",
		fallbackTargetLabel(base.TargetKey, targetKey),
		len(files),
		len(base.AttackSurface),
		base.DAG.HighRiskPaths,
	)
	return base
}

func defaultSeverityCalibration(entries []AttackSurfaceEntry) []SeverityCalibrationEntry {
	hasWebhook := false
	hasSSRF := false
	hasAI := false
	for _, e := range entries {
		switch e.Type {
		case "WEBHOOK_RECEIVER":
			hasWebhook = true
		case "SSRF_FETCH_SINK":
			hasSSRF = true
		case "AI_PROMPT_SINK":
			hasAI = true
		}
	}
	calib := []SeverityCalibrationEntry{
		{
			Level:    "CRITICAL",
			Criteria: "Unauthenticated RCE, SQL/command injection, cross-tenant RLS/IDOR bypass, or exposed production credentials.",
			Example:  "Tenant workspace_id omitted from repository query or raw shell interpolation on HTTP/webhook input.",
		},
		{
			Level:    "HIGH",
			Criteria: "Authenticated privilege escalation (BFLA), SSRF into internal metadata/services, or broken signature checks.",
			Example:  "Missing RBAC role check on admin/billing endpoint or unsigned webhook triggering state transition.",
		},
		{
			Level:    "MEDIUM",
			Criteria: "Partial defense-in-depth gaps requiring specific preconditions (rate-limit bypass, non-atomic counter updates, indirect prompt leakage).",
			Example:  "Optimistic race window or missing strict egress validation on semi-trusted integration URLs.",
		},
		{
			Level:    "LOW",
			Criteria: "Hardening gaps without direct exploit path (missing security headers, noisy debug metadata).",
			Example:  "Non-sensitive log verbosity or deprecated algorithm in non-security path.",
		},
	}
	if hasWebhook {
		calib[1].Example = "Unverified webhook HMAC signature allowing forged PR or billing events."
	} else if hasSSRF {
		calib[1].Example = "Unvalidated outbound HTTP fetch reachable with user-supplied URL."
	} else if hasAI {
		calib[2].Example = "Untrusted repository/issue text injected directly into tool-enabled LLM prompt."
	}
	return calib
}

func fallbackTargetLabel(norm, raw string) string {
	if norm != "" {
		return norm
	}
	if strings.TrimSpace(raw) != "" {
		return strings.TrimSpace(raw)
	}
	return "repository"
}

// Amend appends a grounded incremental correction to the threat model without discarding prior context.
func (r *ThreatModelReport) Amend(author, summary string) error {
	if r == nil {
		return fmt.Errorf("threat model report is nil")
	}
	cleanSummary := strings.TrimSpace(summary)
	if len(cleanSummary) < minThreatAmendmentChars {
		return fmt.Errorf("amendment must be at least %d characters with concrete file/control evidence", minThreatAmendmentChars)
	}
	cleanAuthor := strings.TrimSpace(author)
	if cleanAuthor == "" {
		cleanAuthor = "deep-scan-auditor"
	}
	if len(r.Amendments) >= maxThreatAmendments {
		r.Amendments = append(r.Amendments[1:], ThreatModelAmendment{
			Author:    cleanAuthor,
			Summary:   cleanSummary,
			CreatedAt: time.Now().UTC(),
		})
		return nil
	}
	r.Amendments = append(r.Amendments, ThreatModelAmendment{
		Author:    cleanAuthor,
		Summary:   cleanSummary,
		CreatedAt: time.Now().UTC(),
	})
	return nil
}

// FormatPromptDigest renders a bounded markdown threat model context block for Deep Scan LLM batches.
func (r *ThreatModelReport) FormatPromptDigest(maxChars int) string {
	if r == nil {
		return ""
	}
	if maxChars <= 0 {
		maxChars = 3500
	}
	var sb strings.Builder
	sb.WriteString("## Repository Threat Model\n")
	if r.Overview != "" {
		sb.WriteString(r.Overview + "\n\n")
	}
	if len(r.TrustBoundaries) > 0 {
		sb.WriteString("### Trust Boundaries\n")
		for _, tb := range r.TrustBoundaries {
			fmt.Fprintf(&sb, "- %s -> %s | Control: %s\n", tb.FromDomain, tb.ToDomain, tb.Barrier)
		}
		sb.WriteByte('\n')
	}
	if len(r.AttackSurface) > 0 {
		sb.WriteString("### Prioritized Attack Surface & Sinks\n")
		limit := len(r.AttackSurface)
		if limit > 18 {
			limit = 18
		}
		for i := 0; i < limit; i++ {
			e := r.AttackSurface[i]
			fmt.Fprintf(&sb, "- [%s][%s] %s (%s): control expectation: %s\n",
				e.Severity, e.Type, e.Location, e.RiskCategory, e.Mitigation)
		}
		if len(r.AttackSurface) > limit {
			fmt.Fprintf(&sb, "- ... +%d additional entries tracked\n", len(r.AttackSurface)-limit)
		}
		sb.WriteByte('\n')
	}
	if len(r.SeverityCalibration) > 0 {
		sb.WriteString("### Severity Calibration\n")
		for _, sc := range r.SeverityCalibration {
			fmt.Fprintf(&sb, "- **%s**: %s\n", sc.Level, sc.Criteria)
		}
		sb.WriteByte('\n')
	}
	if len(r.Amendments) > 0 {
		sb.WriteString("### Recent Amendments\n")
		start := 0
		if len(r.Amendments) > 5 {
			start = len(r.Amendments) - 5
		}
		for _, am := range r.Amendments[start:] {
			fmt.Fprintf(&sb, "- (%s): %s\n", am.Author, am.Summary)
		}
	}
	out := strings.TrimSpace(sb.String())
	if len(out) > maxChars {
		out = out[:maxChars] + "\n... [truncated]"
	}
	return out
}
