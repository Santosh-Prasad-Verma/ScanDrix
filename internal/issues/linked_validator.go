package issues

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
)

// LinkRole distinguishes requirement-bearing targets from informational context.
type LinkRole string

const (
	LinkRoleDirectTarget      LinkRole = "direct_target"
	LinkRoleBackgroundContext LinkRole = "background_context"
)

// LinkSource records where the issue reference was extracted.
type LinkSource string

const (
	LinkSourcePRTitle        LinkSource = "pr_title"
	LinkSourceBranchName     LinkSource = "branch_name"
	LinkSourceClosingKeyword LinkSource = "closing_keyword"
	LinkSourceProviderLink   LinkSource = "provider_link"
	LinkSourceDescriptionRef LinkSource = "description_ref"
)

// ObjectiveVerdict represents the 3-state verification outcome for a requirement.
type ObjectiveVerdict string

const (
	VerdictAddressed    ObjectiveVerdict = "addressed"
	VerdictNotAddressed ObjectiveVerdict = "not_addressed"
	VerdictUnclear      ObjectiveVerdict = "unclear"
)

// NativeLinkedIssue captures platform-native linked issues (e.g. GitHub closingIssuesReferences).
type NativeLinkedIssue struct {
	Provider string
	Key      string
	Title    string
	Body     string
}

// ExtractedIssueLink is a deterministically classified PR->Issue reference.
type ExtractedIssueLink struct {
	Provider   string     `json:"provider"` // github | gitlab | jira | linear
	Key        string     `json:"key"`
	ProjectKey string     `json:"projectKey,omitempty"`
	Role       LinkRole   `json:"role"`
	Source     LinkSource `json:"source"`
}

// ObjectiveAssessment captures one atomic requirement check against the PR diff.
type ObjectiveAssessment struct {
	Objective     string           `json:"objective"`
	Verdict       ObjectiveVerdict `json:"verdict"`
	Explanation   string           `json:"explanation,omitempty"`
	EvidenceFiles []string         `json:"evidenceFiles,omitempty"`
}

// PRLinkedIssueAssessment persists commit-bound PR-to-issue requirement validation.
type PRLinkedIssueAssessment struct {
	ID               uuid.UUID             `json:"id"`
	WorkspaceID      uuid.UUID             `json:"workspaceId"`
	RepositoryID     uuid.UUID             `json:"repositoryId"`
	PullNumber       int                   `json:"pullNumber"`
	CommitSHA        string                `json:"commitSha"`
	IndexedIssueID   *uuid.UUID            `json:"indexedIssueId,omitempty"`
	ExternalIssueKey string                `json:"externalIssueKey"`
	Provider         string                `json:"provider"`
	LinkRole         LinkRole              `json:"linkRole"`
	LinkSource       LinkSource            `json:"linkSource"`
	GateBlocked      bool                  `json:"gateBlocked"`
	GateReason       string                `json:"gateReason,omitempty"`
	Objectives       []ObjectiveAssessment `json:"objectives"`
	OverallStatus    string                `json:"overallStatus"` // addressed | partial | not_addressed | unclear | context_only | inaccessible
	EvaluatedAt      time.Time             `json:"evaluatedAt"`
}

// IssueTrackerConnection models workspace tracker config including fail-closed public repo gating.
type IssueTrackerConnection struct {
	ID                  uuid.UUID `json:"id"`
	WorkspaceID         uuid.UUID `json:"workspaceId"`
	Provider            string    `json:"provider"` // github | gitlab | azure_devops | jira | linear
	ExternalWorkspaceID string    `json:"externalWorkspaceId"`
	AllowOnPublicRepos  bool      `json:"allowOnPublicRepos"` // Fail-closed default false
	JiraCustomFields    []string  `json:"jiraCustomFields"`
	JiraIssueTemplate   string    `json:"jiraIssueTemplate"`
	ProjectKeyAllowlist []string  `json:"projectKeyAllowlist"`
	Status              string    `json:"status"`
	UpdatedAt           time.Time `json:"updatedAt"`
}

// ScopedIssuePayload is the strict content envelope passed to requirement validation
// (title + description + named Jira custom fields; issue comments excluded by default).
type ScopedIssuePayload struct {
	IndexedIssueID *uuid.UUID
	Provider       string
	Key            string
	Title          string
	BodyText       string
	CustomFields   map[string]string
	Accessible     bool
	InaccessibleMsg string
}

var (
	ghClosingRe = regexp.MustCompile(`(?i)\b(?:close[sd]?|fix(?:e[sd])?|resolve[sd]?)\s+(?:([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+))?#(\d+)\b`)
	ghCasualRe  = regexp.MustCompile(`(?:^|[\s(])(?:[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+)?#(\d+)\b`)

	// Strict Jira/Linear key grammar: 2-20 chars starting with a letter, hyphen, digits.
	trackerClosingRe = regexp.MustCompile(`(?i)\b(?:close[sd]?|fix(?:e[sd])?|resolve[sd]?)\s+([A-Za-z][A-Za-z0-9_]{1,19}-\d+)\b`)
	trackerKeyRe     = regexp.MustCompile(`\b([A-Za-z][A-Za-z0-9_]{1,19}-\d+)\b`)

	// Common technical tokens that look like KEY-123 (utf-8, sha-256, x86-64, etc.) are rejected
	// unless explicitly present in the workspace projectKeyAllowlist.
	technicalFalsePositives = map[string]bool{
		"UTF": true, "SHA": true, "MD": true, "ISO": true, "RFC": true,
		"HTTP": true, "TLS": true, "AES": true, "RSA": true, "ECDSA": true,
		"CVE": true, "CWE": true, "CVSS": true, "BASE": true, "WIN": true,
	}
)

// ExtractPRIssueLinks deterministically separates Direct-Target issue references from Background-Context.
// Enforces branch-name '/' or '-' delimiter rules (rejecting '_' glued prefixes like feature_proj-123)
// and technical token filtering.
func ExtractPRIssueLinks(
	scmProvider string,
	prTitle string,
	sourceBranch string,
	prBody string,
	nativeLinked []NativeLinkedIssue,
	projectKeyAllowlist []string,
) []ExtractedIssueLink {
	if scmProvider == "" {
		scmProvider = "github"
	}
	allowMap := make(map[string]bool, len(projectKeyAllowlist))
	for _, k := range projectKeyAllowlist {
		k = strings.ToUpper(strings.TrimSpace(k))
		if k != "" {
			allowMap[k] = true
		}
	}

	seen := make(map[string]int)
	var out []ExtractedIssueLink
	addOrUpgrade := func(link ExtractedIssueLink) {
		k := link.Provider + "::" + strings.ToUpper(link.Key)
		if idx, exists := seen[k]; exists {
			// Direct target always takes precedence over background context.
			if out[idx].Role == LinkRoleBackgroundContext && link.Role == LinkRoleDirectTarget {
				out[idx] = link
			}
			return
		}
		seen[k] = len(out)
		out = append(out, link)
	}

	// 1. Native linked issues from VCS API
	for _, n := range nativeLinked {
		prov := strings.ToLower(strings.TrimSpace(n.Provider))
		if prov == "" {
			prov = scmProvider
		}
		key := strings.TrimSpace(n.Key)
		if key != "" {
			addOrUpgrade(ExtractedIssueLink{
				Provider: prov,
				Key:      key,
				Role:     LinkRoleDirectTarget,
				Source:   LinkSourceProviderLink,
			})
		}
	}

	// 2. GitHub / GitLab closing keywords vs casual #num references
	for _, m := range ghClosingRe.FindAllStringSubmatch(prBody, -1) {
		num := m[2]
		key := "#" + num
		if m[1] != "" {
			key = m[1] + "#" + num
		}
		addOrUpgrade(ExtractedIssueLink{
			Provider: scmProvider,
			Key:      key,
			Role:     LinkRoleDirectTarget,
			Source:   LinkSourceClosingKeyword,
		})
	}
	for _, m := range ghCasualRe.FindAllStringSubmatch(prBody, -1) {
		addOrUpgrade(ExtractedIssueLink{
			Provider: scmProvider,
			Key:      "#" + m[1],
			Role:     LinkRoleBackgroundContext,
			Source:   LinkSourceDescriptionRef,
		})
	}

	// 3. Jira / Linear keys:
	isValidTrackerKey := func(rawKey string, requireUppercaseIfNoAllowlist bool) (string, string, bool) {
		dash := strings.LastIndexByte(rawKey, '-')
		if dash <= 0 {
			return "", "", false
		}
		proj := rawKey[:dash]
		if len(proj) < 2 || len(proj) > 20 {
			return "", "", false
		}
		upperProj := strings.ToUpper(proj)
		if len(allowMap) > 0 {
			if !allowMap[upperProj] {
				return "", "", false
			}
			return upperProj + rawKey[dash:], upperProj, true
		}
		if technicalFalsePositives[upperProj] {
			return "", "", false
		}
		// Require uppercase project prefix when no allowlist is configured to block utf-8/v2-100 false positives.
		if requireUppercaseIfNoAllowlist && proj != upperProj {
			return "", "", false
		}
		return upperProj + rawKey[dash:], upperProj, true
	}

	// 3a. PR Title -> Direct Target
	for _, m := range trackerKeyRe.FindAllStringSubmatch(prTitle, -1) {
		if norm, proj, ok := isValidTrackerKey(m[1], true); ok {
			addOrUpgrade(ExtractedIssueLink{
				Provider:   "jira_or_linear",
				Key:        norm,
				ProjectKey: proj,
				Role:       LinkRoleDirectTarget,
				Source:     LinkSourcePRTitle,
			})
		}
	}

	// 3b. Branch Name -> Direct Target ONLY when delimited by '/' or '-' (NOT '_')
	for _, m := range trackerKeyRe.FindAllStringSubmatchIndex(sourceBranch, -1) {
		start, end := m[2], m[3]
		// Reject underscore adjacency (e.g. feature_proj-123)
		if start > 0 && sourceBranch[start-1] == '_' {
			continue
		}
		if end < len(sourceBranch) && sourceBranch[end] == '_' {
			continue
		}
		if start > 0 && sourceBranch[start-1] != '/' && sourceBranch[start-1] != '-' {
			continue
		}
		raw := sourceBranch[start:end]
		if norm, proj, ok := isValidTrackerKey(raw, false); ok {
			// Still reject lowercase non-allowlisted tech words like feature/v2-100 or fix/sha-256
			if len(allowMap) == 0 && (strings.HasPrefix(strings.ToLower(proj), "v") && len(proj) <= 3) {
				continue
			}
			addOrUpgrade(ExtractedIssueLink{
				Provider:   "jira_or_linear",
				Key:        norm,
				ProjectKey: proj,
				Role:       LinkRoleDirectTarget,
				Source:     LinkSourceBranchName,
			})
		}
	}

	// 3c. PR Body closing phrase -> Direct Target
	for _, m := range trackerClosingRe.FindAllStringSubmatch(prBody, -1) {
		if norm, proj, ok := isValidTrackerKey(m[1], true); ok {
			addOrUpgrade(ExtractedIssueLink{
				Provider:   "jira_or_linear",
				Key:        norm,
				ProjectKey: proj,
				Role:       LinkRoleDirectTarget,
				Source:     LinkSourceClosingKeyword,
			})
		}
	}

	// 3d. Bare Jira/Linear keys in PR body -> Background Context only
	for _, m := range trackerKeyRe.FindAllStringSubmatch(prBody, -1) {
		if norm, proj, ok := isValidTrackerKey(m[1], true); ok {
			addOrUpgrade(ExtractedIssueLink{
				Provider:   "jira_or_linear",
				Key:        norm,
				ProjectKey: proj,
				Role:       LinkRoleBackgroundContext,
				Source:     LinkSourceDescriptionRef,
			})
		}
	}

	return out
}

// DiffEvidence supplies PR diff context for objective requirement verification.
type DiffEvidence struct {
	ChangedFiles []string
	CombinedDiff string
}

// IssuePayloadFetcher resolves scoped issue payloads (title, description, named Jira custom fields; never comments).
type IssuePayloadFetcher func(ctx context.Context, link ExtractedIssueLink) (*ScopedIssuePayload, error)

// AssessLinkedIssues runs PR-to-Issue validation enforcing the public-repo fail-closed Jira/Linear gate.
func AssessLinkedIssues(
	ctx context.Context,
	wsID, repoID uuid.UUID,
	pullNumber int,
	commitSHA string,
	isPublicRepo bool,
	connections map[string]IssueTrackerConnection,
	links []ExtractedIssueLink,
	diffEv DiffEvidence,
	fetcher IssuePayloadFetcher,
) []PRLinkedIssueAssessment {
	now := time.Now().UTC()
	out := make([]PRLinkedIssueAssessment, 0, len(links))

	for _, link := range links {
		prov := resolveConcreteTrackerProvider(link.Provider, connections)

		rec := PRLinkedIssueAssessment{
			ID:               uuid.New(),
			WorkspaceID:      wsID,
			RepositoryID:     repoID,
			PullNumber:       pullNumber,
			CommitSHA:        commitSHA,
			ExternalIssueKey: link.Key,
			Provider:         prov,
			LinkRole:         link.Role,
			LinkSource:       link.Source,
			Objectives:       []ObjectiveAssessment{},
			EvaluatedAt:      now,
		}

		// Background Context adds zero requirements.
		if link.Role == LinkRoleBackgroundContext {
			rec.OverallStatus = "context_only"
			out = append(out, rec)
			continue
		}

		// Fail-closed gate: Jira & Linear lookups disabled by default on public repositories.
		if isPublicRepo && (prov == "jira" || prov == "linear" || prov == "jira_or_linear") {
			conn, ok := connections[prov]
			if !ok && prov == "jira_or_linear" {
				if jc, jok := connections["jira"]; jok {
					conn, ok = jc, true
				} else if lc, lok := connections["linear"]; lok {
					conn, ok = lc, true
				}
			}
			if !ok || !conn.AllowOnPublicRepos {
				rec.GateBlocked = true
				rec.GateReason = "public_repo_jira_linear_disabled"
				rec.OverallStatus = "inaccessible"
				rec.Objectives = []ObjectiveAssessment{{
					Objective:   fmt.Sprintf("Verify linked %s ticket %s", prov, link.Key),
					Verdict:     VerdictUnclear,
					Explanation: "Jira/Linear lookup is disabled by default on public repositories to prevent private ticket title exfiltration.",
				}}
				out = append(out, rec)
				continue
			}
		}

		if fetcher == nil {
			rec.OverallStatus = "inaccessible"
			rec.GateReason = "issue_tracker_fetcher_unavailable"
			rec.Objectives = []ObjectiveAssessment{{
				Objective:   fmt.Sprintf("Fetch linked issue %s", link.Key),
				Verdict:     VerdictUnclear,
				Explanation: "Linked issue inaccessible — check tracker permissions.",
			}}
			out = append(out, rec)
			continue
		}

		payload, err := fetcher(ctx, link)
		if err != nil || payload == nil || !payload.Accessible {
			rec.OverallStatus = "inaccessible"
			reason := "Linked issue inaccessible — check tracker permissions."
			if payload != nil && payload.InaccessibleMsg != "" {
				reason = payload.InaccessibleMsg
			} else if err != nil {
				reason = err.Error()
			}
			rec.GateReason = reason
			rec.Objectives = []ObjectiveAssessment{{
				Objective:   fmt.Sprintf("Verify linked issue %s", link.Key),
				Verdict:     VerdictUnclear,
				Explanation: reason,
			}}
			out = append(out, rec)
			continue
		}

		if payload.IndexedIssueID != nil {
			rec.IndexedIssueID = payload.IndexedIssueID
		}
		if payload.Provider != "" {
			rec.Provider = payload.Provider
		}

		objectives := decomposeScopedObjectives(payload)
		verified := verifyObjectivesAgainstDiff(objectives, diffEv)
		rec.Objectives = verified
		rec.OverallStatus = summarizeObjectiveStatuses(verified)
		out = append(out, rec)
	}

	return out
}

func resolveConcreteTrackerProvider(raw string, conns map[string]IssueTrackerConnection) string {
	if raw != "jira_or_linear" {
		return raw
	}
	if _, ok := conns["jira"]; ok {
		return "jira"
	}
	if _, ok := conns["linear"]; ok {
		return "linear"
	}
	return "jira"
}

var (
	bulletObjectiveRe = regexp.MustCompile(`^\s*(?:[-*]|\d+[.)]|\[[ xX]\])\s+(.+)$`)
)

// decomposeScopedObjectives extracts atomic requirements exclusively from title, body, and named custom fields.
func decomposeScopedObjectives(p *ScopedIssuePayload) []string {
	var items []string
	seen := make(map[string]bool)
	add := func(s string) {
		s = strings.TrimSpace(s)
		if len(s) < 6 {
			return
		}
		low := strings.ToLower(s)
		if !seen[low] {
			seen[low] = true
			items = append(items, s)
		}
	}

	scanLines := func(txt string) {
		for _, line := range strings.Split(txt, "\n") {
			if m := bulletObjectiveRe.FindStringSubmatch(line); len(m) >= 2 {
				add(m[1])
			}
		}
	}

	scanLines(p.BodyText)
	for _, val := range p.CustomFields {
		scanLines(val)
	}
	if len(items) == 0 {
		if strings.TrimSpace(p.Title) != "" {
			add(p.Title)
		}
		for _, line := range strings.Split(p.BodyText, "\n") {
			trimmed := strings.TrimSpace(line)
			if trimmed != "" && !strings.HasPrefix(trimmed, "#") {
				add(trimmed)
				if len(items) >= 4 {
					break
				}
			}
		}
	}
	if len(items) > 12 {
		items = items[:12]
	}
	return items
}

func verifyObjectivesAgainstDiff(objectives []string, diffEv DiffEvidence) []ObjectiveAssessment {
	lowerDiff := strings.ToLower(diffEv.CombinedDiff)
	lowerFiles := make([]string, len(diffEv.ChangedFiles))
	for i, f := range diffEv.ChangedFiles {
		lowerFiles[i] = strings.ToLower(f)
	}

	out := make([]ObjectiveAssessment, 0, len(objectives))
	for _, obj := range objectives {
		terms := extractSignificantTerms(obj)
		matchedFiles := make([]string, 0)
		fileHits := 0
		diffHits := 0

		for idx, lf := range lowerFiles {
			for _, t := range terms {
				if strings.Contains(lf, t) {
					matchedFiles = append(matchedFiles, diffEv.ChangedFiles[idx])
					fileHits++
					break
				}
			}
		}
		for _, t := range terms {
			if strings.Contains(lowerDiff, t) {
				diffHits++
			}
		}

		// Runtime/external-only requirements without static diff evidence remain Unclear rather than falsely Addressed.
		lowerObj := strings.ToLower(obj)
		isRuntimeDependent := strings.Contains(lowerObj, "staging") ||
			strings.Contains(lowerObj, "production") ||
			strings.Contains(lowerObj, "latency") ||
			strings.Contains(lowerObj, "manual qa")

		var verdict ObjectiveVerdict
		var explanation string
		switch {
		case len(diffEv.ChangedFiles) == 0 && strings.TrimSpace(diffEv.CombinedDiff) == "":
			verdict = VerdictUnclear
			explanation = "Diff content unavailable for static verification."
		case isRuntimeDependent && diffHits == 0:
			verdict = VerdictUnclear
			explanation = "Requires runtime or external environment verification not observable from static diff alone."
		case len(terms) > 0 && (diffHits >= maxInt(1, len(terms)/2) || fileHits > 0):
			verdict = VerdictAddressed
		case diffHits > 0:
			verdict = VerdictUnclear
			explanation = "Partial symbol/keyword overlap found in diff; confirm full acceptance criteria."
		default:
			verdict = VerdictNotAddressed
			explanation = "No supporting changes or tests found for this requirement in the PR diff."
		}

		out = append(out, ObjectiveAssessment{
			Objective:     obj,
			Verdict:       verdict,
			Explanation:   explanation,
			EvidenceFiles: matchedFiles,
		})
	}
	return out
}

func summarizeObjectiveStatuses(objs []ObjectiveAssessment) string {
	if len(objs) == 0 {
		return "unclear"
	}
	addressed, notAddressed, unclear := 0, 0, 0
	for _, o := range objs {
		switch o.Verdict {
		case VerdictAddressed:
			addressed++
		case VerdictNotAddressed:
			notAddressed++
		default:
			unclear++
		}
	}
	if addressed == len(objs) {
		return "addressed"
	}
	if notAddressed == len(objs) {
		return "not_addressed"
	}
	if notAddressed > 0 || (addressed > 0 && unclear > 0) {
		return "partial"
	}
	return "unclear"
}

// RenderLinkedIssuesWalkthroughMarkdown formats the PR-to-Issue 3-state checklist for the Walkthrough comment.
func RenderLinkedIssuesWalkthroughMarkdown(assessments []PRLinkedIssueAssessment) string {
	if len(assessments) == 0 {
		return ""
	}
	var sb strings.Builder
	sb.WriteString("### Linked Issue Assessment\n\n")
	for _, a := range assessments {
		if a.LinkRole == LinkRoleBackgroundContext {
			sb.WriteString(fmt.Sprintf("- **%s** (`%s` — Background Context): Informative reference only; zero acceptance requirements added.\n", a.ExternalIssueKey, a.Provider))
			continue
		}
		if a.GateBlocked {
			sb.WriteString(fmt.Sprintf("- **%s** (`%s`): 🔒 Lookup skipped (%s)\n", a.ExternalIssueKey, a.Provider, a.GateReason))
			continue
		}
		sb.WriteString(fmt.Sprintf("#### %s (`%s`, source: `%s`, overall: `%s`)\n", a.ExternalIssueKey, a.Provider, a.LinkSource, a.OverallStatus))
		for _, o := range a.Objectives {
			icon := "❓ Unclear"
			switch o.Verdict {
			case VerdictAddressed:
				icon = "✅ Addressed"
			case VerdictNotAddressed:
				icon = "❌ Not addressed"
			}
			if o.Explanation != "" {
				sb.WriteString(fmt.Sprintf("- %s — %s _(%s)_\n", icon, o.Objective, o.Explanation))
			} else {
				sb.WriteString(fmt.Sprintf("- %s — %s\n", icon, o.Objective))
			}
		}
		sb.WriteString("\n")
	}
	return sb.String()
}

var stopWords = map[string]bool{
	"the": true, "and": true, "for": true, "with": true, "from": true,
	"that": true, "this": true, "when": true, "must": true, "should": true,
	"into": true, "only": true, "have": true, "been": true, "will": true,
}

func extractSignificantTerms(text string) []string {
	words := strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !((r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_')
	})
	seen := make(map[string]bool)
	var out []string
	for _, w := range words {
		if len(w) < 3 || stopWords[w] || seen[w] {
			continue
		}
		seen[w] = true
		out = append(out, w)
	}
	return out
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
