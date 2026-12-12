package templates

import (
	"fmt"
	"html"
	"strings"
)

// PRReviewFindingSummary holds sanitized, non-sensitive summary details for a top PR finding.
type PRReviewFindingSummary struct {
	Severity string
	FilePath string
	Line     int
	Title    string
	Category string
}

// PRReviewCompletedDetails captures summary data when Drixy finishes reviewing a pull request.
type PRReviewCompletedDetails struct {
	RecipientName    string
	OrgName          string
	RepoName         string // e.g. "acme/auth-service"
	PRNumber         int    // e.g. 189
	PRTitle          string // e.g. "feat: implement OAuth2 PKCE token exchange"
	Author           string // e.g. "Sarah Chen"
	Verdict          string // "Approved", "Changes Requested", or "Comments Posted"
	CriticalCount    int
	HighCount        int
	MediumCount      int
	LowCount         int
	SuggestionsCount int
	FilesReviewed    int
	HeadSHA          string
	HeadBranch       string
	BaseBranch       string
	DrixyNotes       string // High-level AI review verdict summary
	TopFindings      []PRReviewFindingSummary
	ReviewURL        string // Direct link to PR review comments on GitHub / GitLab
	DashboardURL     string // Direct link to the review inside ScanDrix Dashboard
	PreferencesURL   string
	ZeroRetention    bool
}

// RenderPRReviewCompleted renders a GitHub-style pull request review email when Drixy finishes a PR review.
func RenderPRReviewCompleted(d PRReviewCompletedDetails) (subject, htmlBody string) {
	name := strings.TrimSpace(d.RecipientName)
	if name == "" {
		name = "there"
	}
	safeName := html.EscapeString(name)
	safeRepo := html.EscapeString(strings.TrimSpace(d.RepoName))
	if safeRepo == "" {
		safeRepo = "repository"
	}
	safeTitle := html.EscapeString(strings.TrimSpace(d.PRTitle))
	if safeTitle == "" {
		safeTitle = fmt.Sprintf("Pull Request #%d", d.PRNumber)
	}
	verdict := strings.TrimSpace(d.Verdict)
	if verdict == "" {
		verdict = "Approved"
	}
	verdictUpper := html.EscapeString(strings.ToUpper(verdict))

	subject = sanitizeSubjectHeader(fmt.Sprintf("Drixy Review: %s on %s #%d", verdict, safeRepo, d.PRNumber))
	preview := fmt.Sprintf("[%s] %s (#%d) — %s", safeRepo, safeTitle, d.PRNumber, verdict)

	badgeBg, badgeTxt, badgeBorder := "#064e3b", "#6ee7b7", "#047857"
	switch strings.ToLower(verdict) {
	case "changes requested":
		badgeBg, badgeTxt, badgeBorder = "#7f1d1d", "#fca5a5", "#b91c1c"
	case "comments posted":
		badgeBg, badgeTxt, badgeBorder = "#1e3a8a", "#93c5fd", "#2563eb"
	}

	verdictPill := RenderBadge(verdictUpper, badgeBg, badgeTxt, badgeBorder)

	var reviewCommentBox string
	if !d.ZeroRetention && strings.TrimSpace(d.DrixyNotes) != "" {
		reviewCommentBox = fmt.Sprintf(`
			<div style="margin: 20px 0; padding: 0 0 0 14px; border-left: 2px solid #ef8557;">
				<p style="margin: 0 0 6px; color: #94a3b8; font-size: 12px; font-weight: 600;">Drixy's review</p>
				<p style="margin: 0; color: #e2e8f0; font-size: 14px; line-height: 1.65;">%s</p>
			</div>
		`, html.EscapeString(strings.TrimSpace(d.DrixyNotes)))
	} else if d.ZeroRetention {
		reviewCommentBox = RenderCallout(
			"Zero-Data-Retention is enabled for this workspace. Raw diff notes and file snippets were excluded from this email.",
			"#334155", "#0f172a", "#cbd5e1",
		)
	}

	var findingsHTML string
	if !d.ZeroRetention && len(d.TopFindings) > 0 {
		var rowsHTML strings.Builder
		limit := len(d.TopFindings)
		if limit > 3 {
			limit = 3
		}
		for i := 0; i < limit; i++ {
			f := d.TopFindings[i]
			sev := strings.ToUpper(strings.TrimSpace(f.Severity))
			if sev == "" {
				sev = "INFO"
			}
			sevColor := "#93c5fd"
			switch sev {
			case "CRITICAL":
				sevColor = "#f87171"
			case "HIGH":
				sevColor = "#fb923c"
			case "MEDIUM":
				sevColor = "#facc15"
			}
			loc := strings.TrimSpace(f.FilePath)
			if f.Line > 0 && loc != "" {
				loc = fmt.Sprintf("%s:%d", loc, f.Line)
			}
			rowsHTML.WriteString(fmt.Sprintf(`
				<li style="margin: 0 0 14px; padding: 0 0 12px; border-bottom: 1px solid #1e293b;">
					<p style="margin: 0 0 4px; color: #e2e8f0; font-size: 14px; font-weight: 600; line-height: 1.5;">
						<span style="color: %s; font-size: 11px; letter-spacing: 0.04em;">%s</span>
						&nbsp; %s
					</p>
					%s
				</li>
			`, sevColor, html.EscapeString(sev), html.EscapeString(strings.TrimSpace(f.Title)), findingLocationHTML(loc)))
		}
		findingsHTML = fmt.Sprintf(`
			<div style="margin: 22px 0 8px;">
				<p style="margin: 0 0 14px; color: #f8fafc; font-size: 15px; font-weight: 700;">What needs attention</p>
				<ul style="margin: 0; padding: 0; list-style: none;">%s</ul>
			</div>
		`, rowsHTML.String())
		if len(d.TopFindings) > limit {
			findingsHTML += fmt.Sprintf(`<p style="margin: 0; color: #94a3b8; font-size: 12px;">And %d more finding(s) in the full review.</p>`, len(d.TopFindings)-limit)
		}
	}

	var secondaryDashLink string
	if safeDash := safeActionURL(d.DashboardURL); safeDash != "" {
		secondaryDashLink = fmt.Sprintf(`
			<p style="margin: 10px 0 0; font-size: 13px; color: #94a3b8; line-height: 1.5;">
				Review details are also available in the <a href="%s" target="_blank" style="color: #ef8557; text-decoration: underline;">ScanDrix dashboard</a>.
			</p>
		`, html.EscapeString(safeDash))
	}

	ctaURL := safeActionURL(d.ReviewURL)
	if ctaURL == "" {
		ctaURL = resolveAppBaseURL()
	}
	content := fmt.Sprintf(`
		<p style="margin: 0 0 8px; color: #94a3b8; font-size: 12px; font-weight: 600; letter-spacing: 0.04em;">
			%s &nbsp;·&nbsp; #%d
		</p>
		<p style="margin: 0 0 18px; color: #f8fafc; font-size: 18px; font-weight: 700; line-height: 1.4;">
			%s
		</p>
		<div style="margin: 0 0 18px;">%s</div>
		<p style="margin: 0 0 18px; color: #cbd5e1; font-size: 14px; line-height: 1.6;">
			Hi <strong style="color: #f8fafc;">%s</strong> — Drixy finished reviewing this pull request.
		</p>
		<p style="margin: 0 0 18px; color: #cbd5e1; font-size: 14px; line-height: 1.6;">
			<strong style="color: #f8fafc;">%d Critical</strong>
			&nbsp;·&nbsp; %d High
			&nbsp;·&nbsp; %d Medium
			&nbsp;·&nbsp; %d Suggestions
		</p>
		%s
		%s
		%s
	`,
		safeRepo,
		d.PRNumber,
		safeTitle,
		verdictPill,
		safeName,
		d.CriticalCount,
		d.HighCount,
		d.MediumCount,
		d.SuggestionsCount,
		reviewCommentBox,
		findingsHTML,
		secondaryDashLink,
	)

	footnote := fmt.Sprintf("You received this review summary for %s. Manage per-repository or email notification rules anytime.", strings.TrimSpace(d.OrgName))
	if strings.TrimSpace(d.OrgName) == "" {
		footnote = "You received this review summary because PR review email alerts are enabled for your workspace."
	}

	htmlBody = RenderBrandLayoutWithOptions(
		preview,
		fmt.Sprintf("PR #%d Review Completed", d.PRNumber),
		content,
		"View Review on Pull Request",
		ctaURL,
		footnote,
		EmailLayoutOptions{
			DrixyImage:      DrixyMascotScanningPages,
			DrixyAlt:        "Drixy Code Reviewer",
			ShowUnsubscribe: true,
			PreferencesURL:  d.PreferencesURL,
		},
	)
	return subject, htmlBody
}

func findingLocationHTML(location string) string {
	if location == "" {
		return ""
	}
	return fmt.Sprintf(`<p style="margin: 0; color: #94a3b8; font-size: 12px; font-family: ui-monospace, SFMono-Regular, Menlo, monospace; overflow-wrap: anywhere;">%s</p>`, html.EscapeString(location))
}
