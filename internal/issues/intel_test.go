package issues

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestExtractPRIssueLinks_DirectTargetVsBackgroundContextAndUnderscoreTrap(t *testing.T) {
	links := ExtractPRIssueLinks(
		"github",
		"APP-99 Fix login token validation",
		"feature/PROJ-123-auth-fix",
		"Fixes #42\nRelated to #77 and BACK-55\nAlso check utf-8 and sha-256 and v2-100.",
		nil,
		nil,
	)

	roleByKey := map[string]LinkRole{}
	sourceByKey := map[string]LinkSource{}
	for _, l := range links {
		roleByKey[l.Key] = l.Role
		sourceByKey[l.Key] = l.Source
	}

	if roleByKey["APP-99"] != LinkRoleDirectTarget || sourceByKey["APP-99"] != LinkSourcePRTitle {
		t.Fatalf("expected APP-99 direct_target from pr_title, got %v/%v", roleByKey["APP-99"], sourceByKey["APP-99"])
	}
	if roleByKey["PROJ-123"] != LinkRoleDirectTarget || sourceByKey["PROJ-123"] != LinkSourceBranchName {
		t.Fatalf("expected PROJ-123 direct_target from branch_name, got %v/%v", roleByKey["PROJ-123"], sourceByKey["PROJ-123"])
	}
	if roleByKey["#42"] != LinkRoleDirectTarget || sourceByKey["#42"] != LinkSourceClosingKeyword {
		t.Fatalf("expected #42 direct_target from closing_keyword, got %v/%v", roleByKey["#42"], sourceByKey["#42"])
	}
	if roleByKey["#77"] != LinkRoleBackgroundContext || roleByKey["BACK-55"] != LinkRoleBackgroundContext {
		t.Fatalf("expected #77 and BACK-55 to be background_context, got %+v", roleByKey)
	}
	for _, bogus := range []string{"UTF-8", "utf-8", "SHA-256", "sha-256", "V2-100", "v2-100"} {
		if _, exists := roleByKey[bogus]; exists {
			t.Fatalf("false-positive key %q should not be extracted", bogus)
		}
	}

	// Underscore-glued branch key MUST NOT match (`feature_PROJ-456` has `_` before PROJ)
	underscoreLinks := ExtractPRIssueLinks("github", "Clean title", "feature_PROJ-456", "", nil, []string{"PROJ"})
	for _, l := range underscoreLinks {
		if l.Key == "PROJ-456" {
			t.Fatalf("expected underscore-delimited branch key feature_PROJ-456 to be rejected")
		}
	}
}

func TestAssessLinkedIssues_PublicRepoFailClosedJiraGateAndChecklist(t *testing.T) {
	wsID := uuid.New()
	repoID := uuid.New()
	links := []ExtractedIssueLink{
		{Provider: "jira", Key: "SEC-401", Role: LinkRoleDirectTarget, Source: LinkSourcePRTitle},
		{Provider: "github", Key: "#42", Role: LinkRoleDirectTarget, Source: LinkSourceClosingKeyword},
		{Provider: "github", Key: "#88", Role: LinkRoleBackgroundContext, Source: LinkSourceDescriptionRef},
	}

	conns := map[string]IssueTrackerConnection{
		"jira": {Provider: "jira", AllowOnPublicRepos: false},
	}

	assessments := AssessLinkedIssues(
		context.Background(),
		wsID, repoID, 12, "sha1",
		true, // Public repo!
		conns,
		links,
		DiffEvidence{
			ChangedFiles: []string{"internal/auth/session.go"},
			CombinedDiff: "+func RotateSessionToken() { /* handle token rotation */ }",
		},
		func(ctx context.Context, link ExtractedIssueLink) (*ScopedIssuePayload, error) {
			if link.Provider == "jira" {
				t.Fatalf("Jira fetcher must NEVER be called on public repo when AllowOnPublicRepos is false")
			}
			return &ScopedIssuePayload{
				Provider:   "github",
				Key:        "#42",
				Title:      "Rotate session token on refresh",
				BodyText:   "- Rotate session token on refresh\n- Update billing invoice pdf font",
				Accessible: true,
			}, nil
		},
	)

	if len(assessments) != 3 {
		t.Fatalf("expected 3 assessments, got %d", len(assessments))
	}

	byKey := map[string]PRLinkedIssueAssessment{}
	for _, a := range assessments {
		byKey[a.ExternalIssueKey] = a
	}

	if !byKey["SEC-401"].GateBlocked || byKey["SEC-401"].OverallStatus != "inaccessible" {
		t.Fatalf("expected SEC-401 blocked by public-repo fail-closed gate, got %+v", byKey["SEC-401"])
	}
	if byKey["#88"].OverallStatus != "context_only" {
		t.Fatalf("expected #88 context_only, got %+v", byKey["#88"])
	}
	if byKey["#42"].OverallStatus != "partial" {
		t.Fatalf("expected #42 partial (1 addressed, 1 not_addressed), got %+v", byKey["#42"])
	}
	if byKey["#42"].Objectives[0].Verdict != VerdictAddressed || byKey["#42"].Objectives[1].Verdict != VerdictNotAddressed {
		t.Fatalf("unexpected verdicts: %+v", byKey["#42"].Objectives)
	}
}

func TestEnrichmentHelpers_TaxonomyLabelsNonPingingAndJiraTemplate(t *testing.T) {
	labels := ClassifyExistingTaxonomyLabels(
		"Crash on invalid auth token",
		"Server panics with SQL syntax error when auth fails",
		[]RepoLabelDef{
			{Name: "bug", Description: "Unexpected crash or error"},
			{Name: "security", Description: "Authentication or vulnerability"},
			{Name: "ui"},
		},
	)
	if len(labels) < 2 {
		t.Fatalf("expected existing taxonomy labels bug & security, got %v", labels)
	}
	for _, l := range labels {
		if l != "bug" && l != "security" && l != "ui" {
			t.Fatalf("invented label outside taxonomy: %q", l)
		}
	}

	assignees := BuildNonPingingAssignees(
		[]HybridIssueMatch{{IndexedIssueID: uuid.New(), ExternalIssueKey: "#10"}},
		map[uuid.UUID]string{},
		[]RelatedPRMatch{{PullNumber: 5, Author: "alice"}, {PullNumber: 6, Author: "dependabot[bot]"}},
		map[string]bool{"alice": true},
	)
	if len(assignees) != 1 || assignees[0].DisplayLabel != "`@alice`" {
		t.Fatalf("expected non-pinging `@alice` without bots, got %+v", assignees)
	}

	enr := &IssueEnrichment{
		SuggestedAssignees: assignees,
		AppliedLabels:      labels,
		LastContentSHA256:  ComputeIssueContentSHA256("A", "B"),
	}
	md := RenderEnrichmentLivingComment(enr)
	if !strings.Contains(md, EnrichmentLivingCommentMarker) || !strings.Contains(md, "`@alice`") || !strings.Contains(md, "[ ] **Create Plan**") {
		t.Fatalf("invalid living comment markdown:\n%s", md)
	}
	if !ShouldDebounceEnrichment(enr, ComputeIssueContentSHA256("A", "  B "), time.Now()) {
		t.Fatalf("expected whitespace-only edit to be deduplicated by content_sha256")
	}

	tplRes := RenderSafeJiraDescription(
		"## Summary\nproject_key: SECRET\n## Context\nlabels: admin\n## Acceptance Criteria",
		IssueCreationContext{
			Title:       "Fix leak",
			Summary:     "Close body reader",
			SourcePRURL: "https://github.com/acme/app/pull/12",
			FilePath:    "client.go",
			StartLine:   10,
			EndLine:     20,
		},
	)
	if strings.Contains(tplRes.DescriptionMarkdown, "project_key: SECRET") || len(tplRes.StrippedDirectives) != 2 {
		t.Fatalf("expected template override directives stripped, got %+v", tplRes)
	}
}
