package main

import (
	"fmt"
	"html"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/review"
	"github.com/scandrix/backend/internal/review/diff"
	"github.com/scandrix/backend/pkg/models"
)

type diffLine struct {
	OldNum  string
	NewNum  string
	Kind    string // "context", "add", "del", "hunk"
	Content string
}

type commentCard struct {
	Kind        string // "sticky", "review", "inline"
	Title       string
	Actor       string
	ActorBadge  string
	ActionLabel string
	EventBadge  string // "", "APPROVED", "CHANGES REQUESTED", "COMMENTED"
	FilePath    string
	LineLabel   string
	DiffHunk    []diffLine
	Markdown    string
}

type scenario struct {
	ID              string
	Title           string
	Badge           string
	BadgeTone       string // "success", "neutral", "danger", "warning", "info"
	Subtitle        string
	Repo            string
	PRNumber        int
	PRTitle         string
	PRAuthor        string
	AuthorIsBot     bool
	HeadBranch      string
	BaseBranch      string
	HeadSHA         string
	CheckName       string
	CheckConclusion string
	CheckSummary    string
	Comments        []commentCard
}

func main() {
	outDir := filepath.Join(".", "review_previews")
	if err := os.MkdirAll(filepath.Join(outDir, "assets"), 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "failed to create output directory: %v\n", err)
		os.Exit(1)
	}

	copyBrandAssets(outDir)

	scenarios, err := buildScenarios()
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to build review preview scenarios: %v\n", err)
		os.Exit(1)
	}

	for _, sc := range scenarios {
		htmlDoc := buildScenarioPage(sc)
		htmlPath := filepath.Join(outDir, sc.ID+".html")
		if err := os.WriteFile(htmlPath, []byte(htmlDoc), 0o644); err != nil {
			fmt.Fprintf(os.Stderr, "failed to write %s: %v\n", htmlPath, err)
			os.Exit(1)
		}

		rawDoc := buildRawMarkdownBundle(sc)
		mdPath := filepath.Join(outDir, sc.ID+".md")
		if err := os.WriteFile(mdPath, []byte(rawDoc), 0o644); err != nil {
			fmt.Fprintf(os.Stderr, "failed to write %s: %v\n", mdPath, err)
			os.Exit(1)
		}
		fmt.Printf("Exported: %s (and %s.md)\n", htmlPath, sc.ID)
	}

	indexHTML := buildIndexPage(scenarios)
	indexPath := filepath.Join(outDir, "index.html")
	if err := os.WriteFile(indexPath, []byte(indexHTML), 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "failed to write index.html: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("Exported index gallery: %s\n", indexPath)
}

func copyBrandAssets(outDir string) {
	candidates := []struct {
		src string
		dst string
	}{
		{filepath.Join("email_previews", "assets", "footer_logo.png"), filepath.Join(outDir, "assets", "footer_logo.png")},
		{filepath.Join("assets", "footer_logo.png"), filepath.Join(outDir, "assets", "footer_logo.png")},
		{filepath.Join("ScanDrix-website", "public", "ScanDrix_logo.png"), filepath.Join(outDir, "assets", "ScanDrix_logo.png")},
	}
	for _, c := range candidates {
		copyFileIfExists(c.src, c.dst)
	}

	drixyDstDir := filepath.Join(outDir, "assets", "drixy")
	_ = os.MkdirAll(drixyDstDir, 0o755)
	drixySources := []string{
		filepath.Join("assets", "drixy"),
		filepath.Join("ScanDrix-website", "public", "drixy"),
		filepath.Join("scandrix-dashboard", "public", "drixy"),
	}
	for _, srcDir := range drixySources {
		entries, err := os.ReadDir(srcDir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(strings.ToLower(entry.Name()), ".png") {
				continue
			}
			copyFileIfExists(filepath.Join(srcDir, entry.Name()), filepath.Join(drixyDstDir, entry.Name()))
		}
		break
	}
}

func copyFileIfExists(src, dst string) {
	in, err := os.Open(src)
	if err != nil {
		return
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return
	}
	defer out.Close()
	_, _ = io.Copy(out, in)
}

func buildScenarios() ([]scenario, error) {
	repoID := uuid.MustParse("3f5a9c10-4b78-4f63-91b2-2f001d8f4401")
	wsID := uuid.MustParse("8e2f109a-29c0-4a12-8b99-9142c57e1102")

	cleanDiff := `diff --git a/internal/webhook/stripe_verifier.go b/internal/webhook/stripe_verifier.go
index 8a124ef..d93e1b4 100644
--- a/internal/webhook/stripe_verifier.go
+++ b/internal/webhook/stripe_verifier.go
@@ -24,6 +24,18 @@ func VerifyHeader(payload []byte, header string, secret string) error {
 	if header == "" || secret == "" {
 		return ErrMissingSignature
 	}
+	ts, sigs, err := parseStripeSignature(header)
+	if err != nil {
+		return fmt.Errorf("invalid stripe signature header: %w", err)
+	}
+	if time.Since(ts) > 5*time.Minute || ts.After(time.Now().Add(time.Minute)) {
+		return ErrTimestampToleranceExceeded
+	}
+	return verifyConstantTimeMAC(payload, sigs, secret)
 }
diff --git a/internal/webhook/stripe_verifier_test.go b/internal/webhook/stripe_verifier_test.go
index 4b98a11..f22c910 100644
--- a/internal/webhook/stripe_verifier_test.go
+++ b/internal/webhook/stripe_verifier_test.go
@@ -12,6 +12,15 @@ func TestVerifyHeader(t *testing.T) {
 	t.Run("rejects expired webhook timestamp", func(t *testing.T) {
+		oldHeader := signedHeader(payload, secret, time.Now().Add(-10*time.Minute))
+		err := VerifyHeader(payload, oldHeader, secret)
+		if !errors.Is(err, ErrTimestampToleranceExceeded) {
+			t.Fatalf("expected ErrTimestampToleranceExceeded, got %v", err)
+		}
 	})
 }`
	cleanPatches, err := diff.ParseUnifiedDiff(strings.NewReader(cleanDiff))
	if err != nil {
		return nil, fmt.Errorf("parse cleanDiff: %w", err)
	}

	approvedTask := review.ExecutionTask{
		ReviewID:      uuid.MustParse("d067b8b2-f15a-4f1e-9184-a6c26b22627d"),
		WorkspaceID:   wsID,
		RepositoryID:  repoID,
		RepoNamespace: "acme-org/payments-service",
		PullNumber:    142,
		Title:         "feat(webhook): verify Stripe signature timestamps before dispatching",
		HeadSHA:       "a4f92c8139f7e1c2b84710e48a0d55e1",
		BaseSHA:       "91c40e12d83a",
		BaseBranch:    "main",
		Author:        "tarun-dev",
		RawDiff:       cleanDiff,
		Provider:      models.ProviderGitHub,
	}
	approvedSticky := review.RenderStickySummaryCommentPreview(
		approvedTask,
		cleanPatches,
		"Added replay-window validation (±5m timestamp tolerance) before constant-time HMAC signature checks, paired with unit tests covering expired webhook headers.",
		[]string{
			"Replay protection checks timestamp freshness before downstream dispatch.",
			"Uses constant-time HMAC verification and regression tests for expired signatures.",
		},
		nil,
		false,
		"",
		false,
	)
	approvedVerdict := review.FormatConciseApprovalReviewBody(approvedTask)

	botTask := review.ExecutionTask{
		ReviewID:      uuid.MustParse("b2194f08-9e12-4c71-8c34-55b0f90e881a"),
		WorkspaceID:   wsID,
		RepositoryID:  repoID,
		RepoNamespace: "acme-org/scandrix-worker",
		PullNumber:    38,
		Title:         "build(deps): bump golang from 1.25.3-alpine to 1.27.4-alpine in /docker",
		HeadSHA:       "7c91e04b211a843d",
		BaseBranch:    "main",
		Author:        "dependabot[bot]",
		Provider:      models.ProviderGitHub,
	}
	botSticky := review.RenderBotSkippedCommentPreview(botTask)

	buggyDiff := `diff --git a/internal/auth/oauth/repository.go b/internal/auth/oauth/repository.go
index 12a9bc1..7719f20 100644
--- a/internal/auth/oauth/repository.go
+++ b/internal/auth/oauth/repository.go
@@ -38,3 +38,6 @@ func (r *Repository) FindWorkspaceConnection(ctx context.Context, provider, e
 	var conn Connection
-	return r.db.QueryRow(ctx, "SELECT id, org_id FROM oauth_connections WHERE id = $1", id).Scan(&conn.ID, &conn.OrgID)
+	// Look up workspace OAuth link directly from provider identity
+	query := fmt.Sprintf("SELECT id, org_id FROM oauth_connections WHERE provider = '%s' AND external_id = '%s' LIMIT 1", provider, externalID)
+	return r.db.QueryRow(ctx, query).Scan(&conn.ID, &conn.OrgID)
 }
diff --git a/internal/api/handlers/oauth_callback.go b/internal/api/handlers/oauth_callback.go
index 9f412e0..32ab119 100644
--- a/internal/api/handlers/oauth_callback.go
+++ b/internal/api/handlers/oauth_callback.go
@@ -84,3 +84,6 @@ func (h *OAuthCallbackHandler) ServeHTTP(w http.ResponseWriter, r *http.Reque
 	code := r.URL.Query().Get("code")
-	return
+	session, _ := h.exchangeToken(r.Context(), code)
+	// Dereferencing session.UserID without checking error or nil session risks panic.
+	h.auditLog.RecordLogin(session.UserID)
 }`
	buggyPatches, err := diff.ParseUnifiedDiff(strings.NewReader(buggyDiff))
	if err != nil {
		return nil, fmt.Errorf("parse buggyDiff: %w", err)
	}

	criticalSQLi := models.CodeFinding{
		ID:          uuid.New(),
		FilePath:    "internal/auth/oauth/repository.go",
		StartLine:   42,
		EndLine:     43,
		Severity:    models.SeverityCritical,
		Category:    "security",
		Title:       "SQL injection via fmt.Sprintf interpolation of externalID",
		Description: "`provider` and `externalID` from the OAuth callback response are concatenated directly into the SQL query string via `fmt.Sprintf` instead of parameterized placeholders.",
		Remediation: "Use parameterized query arguments (`$1`, `$2`) with `QueryRow` so untrusted OAuth provider payloads can never alter query structure.",
		SuggestedDiff: "query := \"SELECT id, org_id FROM oauth_connections WHERE provider = $1 AND external_id = $2 LIMIT 1\"\nreturn r.db.QueryRow(ctx, query, provider, externalID).Scan(&conn.ID, &conn.OrgID)",
	}
	highNilPanic := models.CodeFinding{
		ID:          uuid.New(),
		FilePath:    "internal/api/handlers/oauth_callback.go",
		StartLine:   88,
		EndLine:     90,
		Severity:    models.SeverityHigh,
		Category:    "reliability",
		Title:       "Unchecked exchangeToken error causes nil pointer panic",
		Description: "`h.exchangeToken` error return value is discarded (`session, _`), and `session.UserID` is dereferenced unconditionally on the next line.",
		Remediation: "Check `err != nil` (and `session == nil`) immediately after `exchangeToken` and return HTTP 401/502 before accessing `session.UserID`.",
	}
	mediumStateTTL := models.CodeFinding{
		ID:          uuid.New(),
		FilePath:    "internal/api/handlers/oauth_callback.go",
		StartLine:   92,
		EndLine:     92,
		Severity:    models.SeverityMedium,
		Category:    "security",
		Title:       "Missing PKCE / OAuth state age verification",
		Description: "State validation checks signature integrity without enforcing a short max-age window, allowing old state tokens to remain replayable until key rotation.",
		Remediation: "Reject OAuth state tokens older than 10 minutes at callback verification time.",
	}
	findings := []models.CodeFinding{criticalSQLi, highNilPanic, mediumStateTTL}

	changesTask := review.ExecutionTask{
		ReviewID:      uuid.MustParse("c9a42e71-0d82-4b64-a319-74a1f021ce44"),
		WorkspaceID:   wsID,
		RepositoryID:  repoID,
		RepoNamespace: "acme-org/payments-service",
		PullNumber:    147,
		Title:         "feat(oauth): look up workspace connections by provider user ID",
		HeadSHA:       "51d20aa984f3c10b",
		BaseBranch:    "main",
		Author:        "alex-m",
		RawDiff:       buggyDiff,
		Provider:      models.ProviderGitHub,
	}
	changesSticky := review.RenderStickySummaryCommentPreview(
		changesTask,
		buggyPatches,
		"Introduces OAuth external-account workspace lookup and audit logging, but interpolates untrusted query parameters into SQL and discards token-exchange errors before dereferencing the session.",
		nil,
		findings,
		false,
		"",
		false,
	)
	changesVerdict := review.FormatPullRequestReviewBody(
		changesTask,
		buggyPatches,
		"Introduces OAuth external-account workspace lookup and audit logging, but interpolates untrusted query parameters into SQL and discards token-exchange errors before dereferencing the session.",
		nil,
		findings,
		1,
		"REQUEST_CHANGES",
		"",
	)
	inlineBody := review.FormatRichInlineComment(criticalSQLi, true)

	incompleteTask := review.ExecutionTask{
		ReviewID:      uuid.MustParse("f881e21d-67c3-4b90-810e-4410d7aa19e1"),
		WorkspaceID:   wsID,
		RepositoryID:  repoID,
		RepoNamespace: "acme-org/core-engine",
		PullNumber:    205,
		Title:         "refactor(ast): parallelize call-graph edge builder across packages",
		HeadSHA:       "90ef11302bd44a7c",
		BaseBranch:    "main",
		Author:        "priya-k",
		RawDiff:       cleanDiff,
		Provider:      models.ProviderGitHub,
	}
	aiErr := "OpenRouter provider (qwen/qwen3-coder) returned HTTP 429 Too Many Requests after 2 retries.\nCheck workspace BYOK quota or trigger a manual re-run."
	staticOnly := []models.CodeFinding{highNilPanic}
	incompleteSticky := review.RenderStickySummaryCommentPreview(
		incompleteTask,
		cleanPatches,
		"",
		nil,
		staticOnly,
		true,
		aiErr,
		true,
	)
	incompleteVerdict := review.FormatPullRequestReviewBody(
		incompleteTask,
		cleanPatches,
		"",
		nil,
		staticOnly,
		0,
		"COMMENT",
		aiErr,
	)

	inProgressTask := review.ExecutionTask{
		ReviewID:      uuid.MustParse("e51c082a-771b-4231-9129-c0142a1f9f03"),
		WorkspaceID:   wsID,
		RepositoryID:  repoID,
		RepoNamespace: "acme-org/payments-service",
		PullNumber:    149,
		Title:         "perf(queue): batch webhook delivery retries in Redis pipeline",
		HeadSHA:       "18c439aa9102f88b",
		BaseBranch:    "main",
		Author:        "tarun-dev",
		Provider:      models.ProviderGitHub,
	}
	inProgressSticky := review.RenderInitialProgressCommentPreview(inProgressTask)

	return []scenario{
		{
			ID:              "approved-clean",
			Title:           "Approved Clean PR",
			Badge:           "Approved",
			BadgeTone:       "success",
			Subtitle:        "Single primary sticky summary card + ultra-concise 1-line formal GitHub approval review (no duplicate walkthrough).",
			Repo:            approvedTask.RepoNamespace,
			PRNumber:        approvedTask.PullNumber,
			PRTitle:         approvedTask.Title,
			PRAuthor:        approvedTask.Author,
			HeadBranch:      "feat/stripe-timestamp-guard",
			BaseBranch:      approvedTask.BaseBranch,
			HeadSHA:         approvedTask.HeadSHA[:7],
			CheckName:       "ScanDrix Review",
			CheckConclusion: "success",
			CheckSummary:    "Review passed — 0 findings across 2 files",
			Comments: []commentCard{
				{
					Kind:        "sticky",
					Title:       "Primary Sticky PR Comment (Editable Single Card)",
					Actor:       "scandrix-code-review",
					ActorBadge:  "bot",
					ActionLabel: "commented 2 minutes ago • edited",
					Markdown:    approvedSticky,
				},
				{
					Kind:        "review",
					Title:       "Formal GitHub PR Review Event (Zero Redundant Walkthrough)",
					Actor:       "scandrix-code-review",
					ActorBadge:  "bot",
					ActionLabel: "approved these changes 2 minutes ago",
					EventBadge:  "APPROVED",
					Markdown:    approvedVerdict,
				},
			},
		},
		{
			ID:              "bot-skipped",
			Title:           "Bot PR Auto-Skipped",
			Badge:           "Skipped",
			BadgeTone:       "neutral",
			Subtitle:        "Default IgnoreBots=true skips expensive LLM/AST work on bot-authored PRs while keeping `@scandrix review` manual override available.",
			Repo:            botTask.RepoNamespace,
			PRNumber:        botTask.PullNumber,
			PRTitle:         botTask.Title,
			PRAuthor:        botTask.Author,
			AuthorIsBot:     true,
			HeadBranch:      "dependabot/docker/golang-1.27.4-alpine",
			BaseBranch:      botTask.BaseBranch,
			HeadSHA:         botTask.HeadSHA[:7],
			CheckName:       "ScanDrix Review",
			CheckConclusion: "neutral",
			CheckSummary:    "Skipped automatically for bot author dependabot[bot]",
			Comments: []commentCard{
				{
					Kind:        "sticky",
					Title:       "Clean Bot-Skip Notice (Replaces False 'Passed' Review)",
					Actor:       "scandrix-code-review",
					ActorBadge:  "bot",
					ActionLabel: "commented just now",
					Markdown:    botSticky,
				},
			},
		},
		{
			ID:              "changes-requested",
			Title:           "Changes Requested + Inline",
			Badge:           "3 Findings",
			BadgeTone:       "danger",
			Subtitle:        "Single sticky card with collapsible Walkthrough + Actionable Findings table, formal REQUEST_CHANGES verdict, and anchored diff inline card.",
			Repo:            changesTask.RepoNamespace,
			PRNumber:        changesTask.PullNumber,
			PRTitle:         changesTask.Title,
			PRAuthor:        changesTask.Author,
			HeadBranch:      "feat/oauth-workspace-lookup",
			BaseBranch:      changesTask.BaseBranch,
			HeadSHA:         changesTask.HeadSHA[:7],
			CheckName:       "ScanDrix Review",
			CheckConclusion: "action_required",
			CheckSummary:    "1 Critical, 1 High, 1 Medium finding detected",
			Comments: []commentCard{
				{
					Kind:        "sticky",
					Title:       "Primary Sticky PR Comment (Single Source of Truth)",
					Actor:       "scandrix-code-review",
					ActorBadge:  "bot",
					ActionLabel: "commented 1 minute ago • edited",
					Markdown:    changesSticky,
				},
				{
					Kind:        "inline",
					Title:       "Anchored Inline Diff Comment (with Commit Suggestion & AI Agent Prompt)",
					Actor:       "scandrix-code-review",
					ActorBadge:  "bot",
					ActionLabel: "commented on line 43",
					FilePath:    "internal/auth/oauth/repository.go",
					LineLabel:   "Lines 40–43",
					DiffHunk: []diffLine{
						{OldNum: "", NewNum: "", Kind: "hunk", Content: "@@ -38,6 +38,11 @@ func (r *Repository) FindWorkspaceConnection(ctx context.Context, provider, externalID string) (*Connection, error)"},
						{OldNum: "39", NewNum: "39", Kind: "context", Content: "\tvar conn Connection"},
						{OldNum: "", NewNum: "40", Kind: "add", Content: "\t// Look up workspace OAuth link directly from provider identity"},
						{OldNum: "", NewNum: "41", Kind: "add", Content: "\tquery := fmt.Sprintf(\"SELECT id, org_id FROM oauth_connections WHERE provider = '%s' AND external_id = '%s' LIMIT 1\", provider, externalID)"},
						{OldNum: "", NewNum: "42", Kind: "add", Content: "\treturn r.db.QueryRow(ctx, query).Scan(&conn.ID, &conn.OrgID)"},
					},
					Markdown: inlineBody,
				},
				{
					Kind:        "review",
					Title:       "Formal GitHub Review Summary (REQUEST_CHANGES)",
					Actor:       "scandrix-code-review",
					ActorBadge:  "bot",
					ActionLabel: "requested changes 1 minute ago",
					EventBadge:  "CHANGES REQUESTED",
					Markdown:    changesVerdict,
				},
			},
		},
		{
			ID:              "incomplete-diagnostic",
			Title:           "Incomplete / Fail-Closed",
			Badge:           "Incomplete",
			BadgeTone:       "warning",
			Subtitle:        "AI synthesis failure and truncated large diff surface loudly with sanitized diagnostics and static findings — never fake 'Passed'.",
			Repo:            incompleteTask.RepoNamespace,
			PRNumber:        incompleteTask.PullNumber,
			PRTitle:         incompleteTask.Title,
			PRAuthor:        incompleteTask.Author,
			HeadBranch:      "refactor/parallel-callgraph",
			BaseBranch:      incompleteTask.BaseBranch,
			HeadSHA:         incompleteTask.HeadSHA[:7],
			CheckName:       "ScanDrix Review",
			CheckConclusion: "failure",
			CheckSummary:    "Review incomplete: AI synthesis error; diff truncated",
			Comments: []commentCard{
				{
					Kind:        "sticky",
					Title:       "Fail-Closed Sticky Card (Warning Banner + Static Findings)",
					Actor:       "scandrix-code-review",
					ActorBadge:  "bot",
					ActionLabel: "commented 4 minutes ago • edited",
					Markdown:    incompleteSticky,
				},
				{
					Kind:        "review",
					Title:       "Formal GitHub Review Event (COMMENT — Fail-Closed)",
					Actor:       "scandrix-code-review",
					ActorBadge:  "bot",
					ActionLabel: "reviewed 4 minutes ago",
					EventBadge:  "COMMENTED",
					Markdown:    incompleteVerdict,
				},
			},
		},
		{
			ID:              "in-progress",
			Title:           "Live In-Progress Card",
			Badge:           "Running",
			BadgeTone:       "info",
			Subtitle:        "Immediate sticky placeholder comment created at webhook receipt and updated in-place once analysis finishes.",
			Repo:            inProgressTask.RepoNamespace,
			PRNumber:        inProgressTask.PullNumber,
			PRTitle:         inProgressTask.Title,
			PRAuthor:        inProgressTask.Author,
			HeadBranch:      "perf/redis-webhook-pipeline",
			BaseBranch:      inProgressTask.BaseBranch,
			HeadSHA:         inProgressTask.HeadSHA[:7],
			CheckName:       "ScanDrix Review",
			CheckConclusion: "in_progress",
			CheckSummary:    "Analyzing diff, AST call graph, and security rules...",
			Comments: []commentCard{
				{
					Kind:        "sticky",
					Title:       "Initial Sticky Comment (Updated In-Place On Completion)",
					Actor:       "scandrix-code-review",
					ActorBadge:  "bot",
					ActionLabel: "commented 3 seconds ago",
					Markdown:    inProgressSticky,
				},
			},
		},
	}, nil
}

func buildRawMarkdownBundle(sc scenario) string {
	var b strings.Builder
	b.WriteString(fmt.Sprintf("# %s — %s#%d\n\n", sc.Title, sc.Repo, sc.PRNumber))
	for i, c := range sc.Comments {
		if i > 0 {
			b.WriteString("\n\n---\n\n")
		}
		b.WriteString(fmt.Sprintf("<!-- Surface %d: %s -->\n\n", i+1, c.Title))
		b.WriteString(c.Markdown)
	}
	return b.String()
}

func buildScenarioPage(sc scenario) string {
	var cardsHTML strings.Builder
	for idx, c := range sc.Comments {
		cardsHTML.WriteString(renderCommentCardHTML(c, idx))
	}

	rawBundle := html.EscapeString(buildRawMarkdownBundle(sc))
	authorBotHTML := ""
	if sc.AuthorIsBot {
		authorBotHTML = `<span class="gh-label-bot">bot</span>`
	}

	checkBadgeClass := "check-" + sc.CheckConclusion
	return fmt.Sprintf(`<!DOCTYPE html>
<html lang="en" data-theme="dark">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1.0">
<title>%s — ScanDrix PR Review UI Preview</title>
<style>
  :root {
    --bg-canvas: #0d1117;
    --bg-surface: #161b22;
    --bg-inset: #010409;
    --bg-subtle: rgba(110, 118, 129, 0.12);
    --bg-timeline: #161b22;
    --border-default: #30363d;
    --border-muted: #21262d;
    --fg-default: #e6edf3;
    --fg-muted: #8b949e;
    --fg-link: #58a6ff;
    --code-bg: rgba(110, 118, 129, 0.28);
    --alert-note: #2f81f7;
    --alert-tip: #3fb950;
    --alert-important: #a371f7;
    --alert-warning: #d29922;
    --alert-caution: #f85149;
    --diff-add-bg: rgba(46, 160, 67, 0.18);
    --diff-add-num: rgba(63, 185, 80, 0.35);
    --diff-del-bg: rgba(248, 81, 73, 0.18);
    --diff-del-num: rgba(248, 81, 73, 0.35);
    --diff-hunk-bg: rgba(56, 139, 253, 0.15);
    --badge-approved-fg: #3fb950;
    --badge-approved-bg: rgba(46, 160, 67, 0.16);
    --badge-danger-fg: #f85149;
    --badge-danger-bg: rgba(248, 81, 73, 0.16);
    --badge-comment-fg: #8b949e;
    --badge-comment-bg: rgba(110, 118, 129, 0.18);
  }
  html[data-theme="light"] {
    --bg-canvas: #ffffff;
    --bg-surface: #f6f8fa;
    --bg-inset: #f6f8fa;
    --bg-subtle: rgba(175, 184, 193, 0.2);
    --bg-timeline: #f6f8fa;
    --border-default: #d0d7de;
    --border-muted: #d8dee4;
    --fg-default: #1f2328;
    --fg-muted: #656d76;
    --fg-link: #0969da;
    --code-bg: rgba(175, 184, 193, 0.24);
    --alert-note: #0969da;
    --alert-tip: #1a7f37;
    --alert-important: #8250df;
    --alert-warning: #9a6700;
    --alert-caution: #cf222e;
    --diff-add-bg: #dafbe1;
    --diff-add-num: #aceebb;
    --diff-del-bg: #ffebe9;
    --diff-del-num: #ffcecb;
    --diff-hunk-bg: #ddf4ff;
    --badge-approved-fg: #1a7f37;
    --badge-approved-bg: #dafbe1;
    --badge-danger-fg: #cf222e;
    --badge-danger-bg: #ffebe9;
    --badge-comment-fg: #656d76;
    --badge-comment-bg: #eaeef2;
  }
  * { box-sizing: border-box; }
  body {
    margin: 0;
    padding: 24px 20px 64px;
    background: var(--bg-canvas);
    color: var(--fg-default);
    font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", "Noto Sans", Helvetica, Arial, sans-serif;
    font-size: 14px;
    line-height: 1.5;
  }
  .container {
    max-width: 920px;
    margin: 0 auto;
  }
  .pr-header {
    padding-bottom: 16px;
    margin-bottom: 20px;
    border-bottom: 1px solid var(--border-muted);
  }
  .pr-title-row {
    display: flex;
    align-items: baseline;
    gap: 10px;
    flex-wrap: wrap;
    margin-bottom: 8px;
  }
  .pr-title {
    margin: 0;
    font-size: 24px;
    font-weight: 500;
    line-height: 1.25;
  }
  .pr-num {
    font-size: 24px;
    font-weight: 300;
    color: var(--fg-muted);
  }
  .pr-meta {
    display: flex;
    align-items: center;
    gap: 8px;
    flex-wrap: wrap;
    color: var(--fg-muted);
    font-size: 13px;
  }
  .state-open {
    display: inline-flex;
    align-items: center;
    gap: 5px;
    padding: 3px 10px;
    border-radius: 999px;
    background: #238636;
    color: #ffffff;
    font-weight: 600;
    font-size: 12px;
  }
  .branch-pill {
    display: inline-block;
    padding: 1px 7px;
    border-radius: 6px;
    background: rgba(56, 139, 253, 0.14);
    color: var(--fg-link);
    font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace;
    font-size: 12px;
  }
  .check-strip {
    margin-top: 12px;
    padding: 10px 14px;
    border: 1px solid var(--border-default);
    border-radius: 6px;
    background: var(--bg-surface);
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 12px;
    flex-wrap: wrap;
    font-size: 12px;
  }
  .check-left { display: flex; align-items: center; gap: 10px; }
  .check-dot {
    width: 10px; height: 10px; border-radius: 50%%; display: inline-block;
  }
  .check-success .check-dot { background: #3fb950; }
  .check-neutral .check-dot { background: #8b949e; }
  .check-action_required .check-dot { background: #f85149; }
  .check-failure .check-dot { background: #d29922; }
  .check-in_progress .check-dot { background: #2f81f7; box-shadow: 0 0 0 3px rgba(47,129,247,0.25); }
  .surface-label {
    font-size: 11px;
    font-weight: 600;
    text-transform: uppercase;
    letter-spacing: 0.05em;
    color: var(--fg-muted);
    margin: 20px 0 8px;
    display: flex;
    align-items: center;
    gap: 8px;
  }
  .timeline-item {
    display: flex;
    gap: 14px;
    margin-bottom: 18px;
  }
  .avatar {
    width: 38px;
    height: 38px;
    border-radius: 50%%;
    background: linear-gradient(135deg, #161b22 0%%, #262e3d 100%%);
    border: 1px solid var(--border-default);
    display: flex;
    align-items: center;
    justify-content: center;
    flex-shrink: 0;
    overflow: hidden;
  }
  .avatar img {
    width: 24px;
    height: 24px;
    object-fit: contain;
  }
  .comment-box {
    flex: 1;
    min-width: 0;
    border: 1px solid var(--border-default);
    border-radius: 6px;
    background: var(--bg-canvas);
    overflow: hidden;
  }
  .comment-box.kind-review {
    border-color: var(--border-default);
  }
  .comment-header {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 8px;
    padding: 9px 14px;
    background: var(--bg-surface);
    border-bottom: 1px solid var(--border-default);
    font-size: 13px;
    color: var(--fg-muted);
    flex-wrap: wrap;
  }
  .comment-author {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    color: var(--fg-default);
    font-weight: 600;
  }
  .gh-label-bot {
    font-size: 11px;
    font-weight: 500;
    padding: 0 6px;
    line-height: 18px;
    border: 1px solid var(--border-default);
    border-radius: 999px;
    color: var(--fg-muted);
  }
  .review-pill {
    font-size: 11px;
    font-weight: 600;
    padding: 2px 8px;
    border-radius: 999px;
  }
  .review-pill.approved { color: var(--badge-approved-fg); background: var(--badge-approved-bg); }
  .review-pill.changes { color: var(--badge-danger-fg); background: var(--badge-danger-bg); }
  .review-pill.commented { color: var(--badge-comment-fg); background: var(--badge-comment-bg); }
  .comment-body {
    padding: 16px;
    overflow-wrap: break-word;
  }
  .diff-card {
    border-bottom: 1px solid var(--border-default);
    background: var(--bg-inset);
    font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace;
    font-size: 12px;
  }
  .diff-filebar {
    padding: 7px 12px;
    background: var(--bg-surface);
    border-bottom: 1px solid var(--border-default);
    display: flex;
    justify-content: space-between;
    color: var(--fg-default);
    font-weight: 600;
  }
  .diff-line {
    display: grid;
    grid-template-columns: 42px 42px 20px 1fr;
    line-height: 20px;
    white-space: pre-wrap;
    word-break: break-all;
  }
  .diff-line.hunk { background: var(--diff-hunk-bg); color: var(--fg-muted); }
  .diff-line.add { background: var(--diff-add-bg); }
  .diff-line.del { background: var(--diff-del-bg); }
  .diff-num {
    padding: 0 8px;
    text-align: right;
    color: var(--fg-muted);
    user-select: none;
  }
  .diff-line.add .diff-num:nth-child(2) { background: var(--diff-add-num); }
  .diff-sign { text-align: center; user-select: none; color: var(--fg-muted); }
  .diff-code { padding-right: 12px; }

  /* Markdown typography */
  .md h1, .md h2, .md h3, .md h4 {
    margin: 18px 0 10px;
    font-weight: 600;
    line-height: 1.25;
  }
  .md > *:first-child { margin-top: 0 !important; }
  .md > *:last-child { margin-bottom: 0 !important; }
  .md h1 {
    font-size: 1.45em;
    padding-bottom: 0.3em;
    border-bottom: 1px solid var(--border-muted);
  }
  .md h2 {
    font-size: 1.28em;
    padding-bottom: 0.3em;
    border-bottom: 1px solid var(--border-muted);
  }
  .md h3 { font-size: 1.1em; }
  .drixy-inline-mascot {
    border-radius: 10px;
    border: 1px solid var(--border-default);
    background: var(--bg-surface);
    padding: 3px;
    margin: 0 0 8px 14px;
    float: right;
  }
  .md::after {
    content: "";
    display: block;
    clear: both;
  }
  .shield-pill {
    display: inline-flex;
    align-items: stretch;
    border-radius: 4px;
    overflow: hidden;
    font-size: 11px;
    font-weight: 600;
    line-height: 18px;
    vertical-align: middle;
    margin-right: 4px;
    font-family: Verdana, Geneva, DejaVu Sans, sans-serif;
    letter-spacing: 0.01em;
    box-shadow: 0 1px 2px rgba(0,0,0,0.2);
  }
  .shield-label {
    padding: 1px 7px;
    color: #fff;
  }
  .shield-msg {
    padding: 1px 7px;
    color: #fff;
  }
  .md p { margin: 0 0 12px; }
  .md ul, .md ol { margin: 0 0 12px; padding-left: 24px; }
  .md li { margin: 4px 0; }
  .md hr {
    height: 2px;
    padding: 0;
    margin: 16px 0;
    background: var(--border-muted);
    border: 0;
  }
  .md code {
    padding: 0.18em 0.42em;
    font-size: 85%%;
    background: var(--code-bg);
    border-radius: 6px;
    font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace;
  }
  .md pre {
    margin: 0 0 14px;
    padding: 12px 14px;
    background: var(--bg-surface);
    border: 1px solid var(--border-default);
    border-radius: 6px;
    overflow-x: auto;
    font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace;
    font-size: 12px;
    line-height: 1.45;
  }
  .md pre code {
    padding: 0;
    background: transparent;
    font-size: inherit;
  }
  .md a { color: var(--fg-link); text-decoration: none; }
  .md a:hover { text-decoration: underline; }
  .md sub { color: var(--fg-muted); font-size: 12px; }
  .md table {
    border-collapse: collapse;
    border-spacing: 0;
    width: auto;
    max-width: 100%%;
    margin: 0 0 14px;
    display: block;
    overflow-x: auto;
  }
  .md th, .md td {
    padding: 6px 13px;
    border: 1px solid var(--border-default);
  }
  .md th {
    font-weight: 600;
    background: var(--bg-surface);
  }
  .md tr:nth-child(2n) td {
    background: var(--bg-subtle);
  }
  .gh-blockquote {
    margin: 0 0 12px;
    padding: 0 14px;
    color: var(--fg-muted);
    border-left: 0.25em solid var(--border-default);
  }
  .gh-alert {
    margin: 0 0 14px;
    padding: 10px 14px;
    border-left: 0.25em solid var(--alert-note);
    background: rgba(110, 118, 129, 0.06);
    border-radius: 0 6px 6px 0;
  }
  .gh-alert-title {
    display: flex;
    align-items: center;
    gap: 7px;
    font-weight: 600;
    font-size: 13px;
    margin-bottom: 6px;
  }
  .gh-alert-note { border-left-color: var(--alert-note); }
  .gh-alert-note .gh-alert-title { color: var(--alert-note); }
  .gh-alert-tip { border-left-color: var(--alert-tip); }
  .gh-alert-tip .gh-alert-title { color: var(--alert-tip); }
  .gh-alert-important { border-left-color: var(--alert-important); }
  .gh-alert-important .gh-alert-title { color: var(--alert-important); }
  .gh-alert-warning { border-left-color: var(--alert-warning); }
  .gh-alert-warning .gh-alert-title { color: var(--alert-warning); }
  .gh-alert-caution { border-left-color: var(--alert-caution); }
  .gh-alert-caution .gh-alert-title { color: var(--alert-caution); }
  .gh-details {
    margin: 0 0 12px;
    border: 1px solid var(--border-default);
    border-radius: 6px;
    padding: 8px 12px;
    background: var(--bg-surface);
  }
  .gh-details[open] > .gh-summary {
    margin-bottom: 10px;
    padding-bottom: 8px;
    border-bottom: 1px solid var(--border-muted);
  }
  .gh-summary {
    cursor: pointer;
    font-weight: 600;
    user-select: none;
    list-style-position: outside;
  }
  .suggestion-wrap {
    margin: 0 0 14px;
    border: 1px solid var(--border-default);
    border-radius: 6px;
    overflow: hidden;
  }
  .suggestion-head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    padding: 6px 12px;
    background: var(--bg-surface);
    border-bottom: 1px solid var(--border-default);
    font-size: 12px;
    color: var(--fg-muted);
  }
  .suggestion-btn {
    padding: 2px 9px;
    border-radius: 6px;
    border: 1px solid var(--border-default);
    background: var(--bg-canvas);
    color: var(--fg-default);
    font-size: 11px;
    font-weight: 600;
  }
  .suggestion-body {
    margin: 0;
    padding: 10px 12px;
    background: var(--diff-add-bg);
    font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace;
    font-size: 12px;
    white-space: pre-wrap;
  }
  .raw-panel {
    display: none;
    border: 1px solid var(--border-default);
    border-radius: 6px;
    background: var(--bg-surface);
    padding: 16px;
    font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace;
    font-size: 12.5px;
    line-height: 1.55;
    white-space: pre-wrap;
    overflow-x: auto;
  }
  html[data-view="raw"] #rendered-view { display: none; }
  html[data-view="raw"] #raw-view { display: block; }
</style>
</head>
<body>
  <div class="container">
    <div class="pr-header">
      <div class="pr-title-row">
        <h1 class="pr-title">%s</h1>
        <span class="pr-num">#%d</span>
      </div>
      <div class="pr-meta">
        <span class="state-open">Open</span>
        <strong>%s</strong>%s
        <span>wants to merge into</span>
        <span class="branch-pill">%s</span>
        <span>from</span>
        <span class="branch-pill">%s</span>
        <span>•</span>
        <code>%s</code>
      </div>
      <div class="check-strip %s">
        <div class="check-left">
          <span class="check-dot"></span>
          <strong>%s</strong>
          <span style="color: var(--fg-muted);">— %s</span>
        </div>
        <span style="color: var(--fg-muted);">%s</span>
      </div>
    </div>

    <div id="rendered-view">
      %s
    </div>
    <pre id="raw-view" class="raw-panel">%s</pre>
  </div>

  <script>
    function applySettings(theme, view) {
      if (theme === 'light' || theme === 'dark') {
        document.documentElement.setAttribute('data-theme', theme);
      }
      if (view === 'rendered' || view === 'raw') {
        document.documentElement.setAttribute('data-view', view);
      }
    }
    var params = new URLSearchParams(window.location.search);
    applySettings(params.get('theme') || 'dark', params.get('view') || 'rendered');
    window.addEventListener('message', function(ev) {
      if (!ev.data || ev.data.type !== 'scandrix-preview-settings') return;
      applySettings(ev.data.theme, ev.data.view);
    });
  </script>
</body>
</html>`,
		html.EscapeString(sc.Title),
		html.EscapeString(sc.PRTitle),
		sc.PRNumber,
		html.EscapeString(sc.PRAuthor),
		authorBotHTML,
		html.EscapeString(sc.BaseBranch),
		html.EscapeString(sc.HeadBranch),
		html.EscapeString(sc.HeadSHA),
		checkBadgeClass,
		html.EscapeString(sc.CheckName),
		html.EscapeString(sc.CheckSummary),
		html.EscapeString(sc.Repo),
		cardsHTML.String(),
		rawBundle,
	)
}

func renderCommentCardHTML(c commentCard, idx int) string {
	var b strings.Builder
	b.WriteString(fmt.Sprintf(`<div class="surface-label"><span>Surface %d</span><span>•</span><span>%s</span></div>`, idx+1, html.EscapeString(c.Title)))
	b.WriteString(fmt.Sprintf(`<div class="timeline-item">`))
	b.WriteString(`<div class="avatar"><img src="assets/footer_logo.png" alt="ScanDrix" onerror="this.style.display='none'"></div>`)
	b.WriteString(fmt.Sprintf(`<div class="comment-box kind-%s">`, html.EscapeString(c.Kind)))

	eventPill := ""
	switch c.EventBadge {
	case "APPROVED":
		eventPill = `<span class="review-pill approved">Approved</span>`
	case "CHANGES REQUESTED":
		eventPill = `<span class="review-pill changes">Changes requested</span>`
	case "COMMENTED":
		eventPill = `<span class="review-pill commented">Commented</span>`
	}

	b.WriteString(fmt.Sprintf(
		`<div class="comment-header"><div class="comment-author"><span>%s</span><span class="gh-label-bot">%s</span><span style="font-weight:400; color:var(--fg-muted);">%s</span></div><div>%s</div></div>`,
		html.EscapeString(c.Actor),
		html.EscapeString(c.ActorBadge),
		html.EscapeString(c.ActionLabel),
		eventPill,
	))

	if len(c.DiffHunk) > 0 {
		b.WriteString(`<div class="diff-card">`)
		b.WriteString(fmt.Sprintf(`<div class="diff-filebar"><span>%s</span><span style="color:var(--fg-muted); font-weight:400;">%s</span></div>`, html.EscapeString(c.FilePath), html.EscapeString(c.LineLabel)))
		for _, dl := range c.DiffHunk {
			sign := " "
			if dl.Kind == "add" {
				sign = "+"
			} else if dl.Kind == "del" {
				sign = "-"
			}
			if dl.Kind == "hunk" {
				b.WriteString(fmt.Sprintf(`<div class="diff-line hunk"><span class="diff-num">...</span><span class="diff-num">...</span><span class="diff-sign"></span><span class="diff-code">%s</span></div>`, html.EscapeString(dl.Content)))
			} else {
				b.WriteString(fmt.Sprintf(`<div class="diff-line %s"><span class="diff-num">%s</span><span class="diff-num">%s</span><span class="diff-sign">%s</span><span class="diff-code">%s</span></div>`, html.EscapeString(dl.Kind), html.EscapeString(dl.OldNum), html.EscapeString(dl.NewNum), sign, html.EscapeString(dl.Content)))
			}
		}
		b.WriteString(`</div>`)
	}

	b.WriteString(fmt.Sprintf(`<div class="comment-body md">%s</div>`, renderGFMToHTML(c.Markdown)))
	b.WriteString(`</div></div>`)
	return b.String()
}

func buildIndexPage(scenarios []scenario) string {
	var navButtons strings.Builder
	for i, sc := range scenarios {
		activeClass := ""
		if i == 0 {
			activeClass = " active"
		}
		navButtons.WriteString(fmt.Sprintf(`
      <button class="nav-btn%s" onclick="selectScenario('%s', this)" data-id="%s" data-title="%s" data-subtitle="%s" data-raw-href="%s.md">
        <div class="nav-row">
          <span class="nav-title">%s</span>
          <span class="nav-pill tone-%s">%s</span>
        </div>
        <span class="nav-sub">%s#%d • %s</span>
      </button>`,
			activeClass,
			html.EscapeString(sc.ID),
			html.EscapeString(sc.ID),
			html.EscapeString(sc.Title),
			html.EscapeString(sc.Subtitle),
			html.EscapeString(sc.ID),
			html.EscapeString(sc.Title),
			html.EscapeString(sc.BadgeTone),
			html.EscapeString(sc.Badge),
			html.EscapeString(sc.Repo),
			sc.PRNumber,
			html.EscapeString(sc.PRAuthor),
		))
	}

	first := scenarios[0]
	return fmt.Sprintf(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<title>ScanDrix PR Review UI Studio</title>
<style>
  * { box-sizing: border-box; margin: 0; padding: 0; }
  body {
    font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, sans-serif;
    background: #0a0a0f;
    color: #f4f4f5;
    display: flex;
    height: 100vh;
    overflow: hidden;
  }
  .sidebar {
    width: 330px;
    background: #12121a;
    border-right: 1px solid #262634;
    display: flex;
    flex-direction: column;
    flex-shrink: 0;
  }
  .brand {
    padding: 20px;
    border-bottom: 1px solid #262634;
    display: flex;
    align-items: center;
    gap: 12px;
  }
  .brand img { height: 26px; width: auto; }
  .brand-title { font-size: 14px; font-weight: 700; color: #ffffff; }
  .brand-sub { font-size: 11px; color: #71717a; margin-top: 2px; }
  .nav { padding: 12px; overflow-y: auto; flex: 1; }
  .nav-group {
    font-size: 11px;
    font-weight: 700;
    text-transform: uppercase;
    letter-spacing: 0.07em;
    color: #71717a;
    padding: 8px 10px 8px;
  }
  .nav-btn {
    display: block;
    width: 100%%;
    text-align: left;
    background: transparent;
    border: 1px solid transparent;
    color: #d4d4d8;
    padding: 11px 12px;
    border-radius: 10px;
    cursor: pointer;
    margin-bottom: 6px;
    transition: all 0.15s ease;
  }
  .nav-btn:hover { background: #1a1a24; border-color: #272736; }
  .nav-btn.active { background: #1e1e2c; border-color: #3f3f58; color: #ffffff; }
  .nav-row { display: flex; align-items: center; justify-content: space-between; gap: 8px; }
  .nav-title { font-size: 13px; font-weight: 600; }
  .nav-sub { display: block; font-size: 11px; color: #71717a; margin-top: 4px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
  .nav-pill {
    font-size: 10px;
    font-weight: 700;
    padding: 2px 7px;
    border-radius: 999px;
    flex-shrink: 0;
  }
  .tone-success { background: rgba(63, 185, 80, 0.18); color: #3fb950; }
  .tone-neutral { background: rgba(139, 148, 158, 0.2); color: #9ca3af; }
  .tone-danger { background: rgba(248, 81, 73, 0.2); color: #f85149; }
  .tone-warning { background: rgba(210, 153, 34, 0.22); color: #eab308; }
  .tone-info { background: rgba(47, 129, 247, 0.22); color: #60a5fa; }
  .sidebar-footer {
    padding: 14px 16px;
    border-top: 1px solid #262634;
    font-size: 11px;
    color: #71717a;
    line-height: 1.45;
  }
  .sidebar-footer code {
    display: block;
    margin-top: 6px;
    padding: 6px 8px;
    border-radius: 6px;
    background: #0a0a0f;
    border: 1px solid #262634;
    color: #d4d4d8;
    font-size: 11px;
  }
  .main {
    flex: 1;
    display: flex;
    flex-direction: column;
    background: #050508;
    min-width: 0;
  }
  .topbar {
    min-height: 62px;
    border-bottom: 1px solid #262634;
    padding: 10px 20px;
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 14px;
    background: #12121a;
    flex-wrap: wrap;
  }
  .topbar-meta h2 { font-size: 14px; font-weight: 600; color: #fff; }
  .topbar-meta p { font-size: 12px; color: #8e8ea0; margin-top: 2px; }
  .controls { display: flex; gap: 8px; flex-wrap: wrap; align-items: center; }
  .ctrl-group {
    display: inline-flex;
    background: #0a0a0f;
    border: 1px solid #27273a;
    border-radius: 8px;
    padding: 2px;
    gap: 2px;
  }
  .ctrl-btn {
    background: transparent;
    border: none;
    color: #a1a1aa;
    padding: 5px 10px;
    border-radius: 6px;
    cursor: pointer;
    font-size: 12px;
    text-decoration: none;
    display: inline-flex;
    align-items: center;
  }
  .ctrl-btn:hover { color: #ffffff; }
  .ctrl-btn.active { background: #262638; color: #ffffff; font-weight: 600; }
  .ctrl-link {
    background: #1b1b26;
    border: 1px solid #2f2f40;
    color: #e4e4e7;
    padding: 6px 11px;
    border-radius: 8px;
    font-size: 12px;
    text-decoration: none;
  }
  .ctrl-link:hover { background: #262636; }
  .canvas {
    flex: 1;
    display: flex;
    justify-content: center;
    padding: 20px;
    overflow: hidden;
    background: radial-gradient(circle at top, #13131f 0%%, #050508 70%%);
  }
  iframe {
    width: 100%%;
    max-width: 1040px;
    height: 100%%;
    border: 1px solid #262634;
    border-radius: 12px;
    background: #0d1117;
    box-shadow: 0 24px 60px rgba(0,0,0,0.6);
    transition: max-width 0.2s ease;
  }
  iframe.mobile { max-width: 440px; }
</style>
</head>
<body>
  <aside class="sidebar">
    <div class="brand">
      <img src="assets/footer_logo.png" alt="ScanDrix" onerror="this.style.display='none'">
      <div>
        <div class="brand-title">PR Review UI Studio</div>
        <div class="brand-sub">Rendered via internal/review Go code</div>
      </div>
    </div>
    <nav class="nav">
      <div class="nav-group">PR Scenarios (5)</div>
      %s
    </nav>
    <div class="sidebar-footer">
      Regenerate live previews anytime from Go renderer code:
      <code>go run ./cmd/export-review-previews</code>
    </div>
  </aside>

  <main class="main">
    <header class="topbar">
      <div class="topbar-meta">
        <h2 id="current-title">%s</h2>
        <p id="current-subtitle">%s</p>
      </div>
      <div class="controls">
        <div class="ctrl-group">
          <button class="ctrl-btn active" id="view-rendered" onclick="setView('rendered')">Rendered UI</button>
          <button class="ctrl-btn" id="view-raw" onclick="setView('raw')">Raw Markdown</button>
        </div>
        <div class="ctrl-group">
          <button class="ctrl-btn active" id="theme-dark" onclick="setTheme('dark')">GitHub Dark</button>
          <button class="ctrl-btn" id="theme-light" onclick="setTheme('light')">GitHub Light</button>
        </div>
        <div class="ctrl-group">
          <button class="ctrl-btn active" id="vp-desktop" onclick="setViewport('desktop')">Desktop</button>
          <button class="ctrl-btn" id="vp-mobile" onclick="setViewport('mobile')">Mobile</button>
        </div>
        <a id="open-raw" class="ctrl-link" href="%s.md" target="_blank">Open .md ↗</a>
        <a id="open-tab" class="ctrl-link" href="%s.html" target="_blank">Open HTML ↗</a>
      </div>
    </header>
    <div class="canvas">
      <iframe id="preview-frame" src="%s.html?theme=dark&view=rendered"></iframe>
    </div>
  </main>

  <script>
    var currentId = '%s';
    var currentTheme = 'dark';
    var currentView = 'rendered';

    function pushSettings() {
      var frame = document.getElementById('preview-frame');
      if (frame && frame.contentWindow) {
        frame.contentWindow.postMessage({
          type: 'scandrix-preview-settings',
          theme: currentTheme,
          view: currentView
        }, '*');
      }
      document.getElementById('open-tab').href = currentId + '.html?theme=' + currentTheme + '&view=' + currentView;
    }

    function selectScenario(id, btn) {
      currentId = id;
      document.querySelectorAll('.nav-btn').forEach(function(b) { b.classList.remove('active'); });
      btn.classList.add('active');
      document.getElementById('current-title').textContent = btn.dataset.title;
      document.getElementById('current-subtitle').textContent = btn.dataset.subtitle;
      document.getElementById('open-raw').href = btn.dataset.rawHref;
      var frame = document.getElementById('preview-frame');
      frame.src = id + '.html?theme=' + currentTheme + '&view=' + currentView;
      document.getElementById('open-tab').href = id + '.html?theme=' + currentTheme + '&view=' + currentView;
    }

    function setView(view) {
      currentView = view;
      document.getElementById('view-rendered').classList.toggle('active', view === 'rendered');
      document.getElementById('view-raw').classList.toggle('active', view === 'raw');
      pushSettings();
    }

    function setTheme(theme) {
      currentTheme = theme;
      document.getElementById('theme-dark').classList.toggle('active', theme === 'dark');
      document.getElementById('theme-light').classList.toggle('active', theme === 'light');
      pushSettings();
    }

    function setViewport(vp) {
      var frame = document.getElementById('preview-frame');
      frame.classList.toggle('mobile', vp === 'mobile');
      document.getElementById('vp-desktop').classList.toggle('active', vp === 'desktop');
      document.getElementById('vp-mobile').classList.toggle('active', vp === 'mobile');
    }
  </script>
</body>
</html>`,
		navButtons.String(),
		html.EscapeString(first.Title),
		html.EscapeString(first.Subtitle),
		html.EscapeString(first.ID),
		html.EscapeString(first.ID),
		html.EscapeString(first.ID),
		html.EscapeString(first.ID),
	)
}

var (
	headingPattern   = regexp.MustCompile(`^(#{1,4})\s+(.+)$`)
	orderedListItem  = regexp.MustCompile(`^\d+\.\s+(.+)$`)
	tableDividerCell = regexp.MustCompile(`^:?-{3,}:?$`)
	drixyImgPattern  = regexp.MustCompile(`^<img\s+[^>]*src="([^"]+)"[^>]*>$`)
	imgWidthPattern  = regexp.MustCompile(`width="(\d+)"`)
	imgAltPattern    = regexp.MustCompile(`alt="([^"]*)"`)
)

func renderGFMToHTML(markdown string) string {
	lines := strings.Split(strings.ReplaceAll(markdown, "\r\n", "\n"), "\n")
	var out strings.Builder

	inUL := false
	inOL := false
	inOLItem := false
	inSubUL := false
	closeLists := func() {
		if inSubUL {
			out.WriteString("</ul>\n")
			inSubUL = false
		}
		if inOLItem {
			out.WriteString("</li>\n")
			inOLItem = false
		}
		if inUL {
			out.WriteString("</ul>\n")
			inUL = false
		}
		if inOL {
			out.WriteString("</ol>\n")
			inOL = false
		}
	}

	i := 0
	for i < len(lines) {
		raw := lines[i]
		trimmed := strings.TrimSpace(raw)

		if trimmed == "" {
			closeLists()
			i++
			continue
		}

		// HTML comment markers used for sticky upsert (hidden in rendered view)
		if strings.HasPrefix(trimmed, "<!--") && strings.HasSuffix(trimmed, "-->") {
			i++
			continue
		}

		// Fenced code block (supports 3+ backticks, including nested triple backticks)
		if fenceLen := leadingBacktickCount(trimmed); fenceLen >= 3 {
			closeLists()
			lang := strings.TrimSpace(trimmed[fenceLen:])
			var codeLines []string
			i++
			for i < len(lines) {
				closeTrim := strings.TrimSpace(lines[i])
				if leadingBacktickCount(closeTrim) >= fenceLen && strings.Trim(closeTrim, "`") == "" {
					i++
					break
				}
				codeLines = append(codeLines, lines[i])
				i++
			}
			codeText := strings.Join(codeLines, "\n")
			if strings.EqualFold(lang, "suggestion") {
				out.WriteString(`<div class="suggestion-wrap"><div class="suggestion-head"><span>Suggested change</span><span class="suggestion-btn">Commit suggestion</span></div><pre class="suggestion-body">` + html.EscapeString(codeText) + `</pre></div>` + "\n")
			} else {
				out.WriteString(`<pre><code class="lang-` + html.EscapeString(lang) + `">` + html.EscapeString(codeText) + `</code></pre>` + "\n")
			}
			continue
		}

		// Collapsible <details> / <summary> blocks emitted directly in GFM
		if trimmed == "<details>" || strings.HasPrefix(trimmed, "<details ") {
			closeLists()
			openAttr := ""
			if strings.Contains(trimmed, "open") {
				openAttr = " open"
			}
			out.WriteString("<details class=\"gh-details\"" + openAttr + ">\n")
			i++
			continue
		}
		if trimmed == "</details>" {
			closeLists()
			out.WriteString("</details>\n")
			i++
			continue
		}
		if strings.HasPrefix(trimmed, "<summary>") && strings.HasSuffix(trimmed, "</summary>") {
			closeLists()
			inner := strings.TrimSuffix(strings.TrimPrefix(trimmed, "<summary>"), "</summary>")
			out.WriteString(`<summary class="gh-summary">` + renderInline(inner) + `</summary>` + "\n")
			i++
			continue
		}

		// Safe ScanDrix / Drixy mascot <img> elements
		if drixyImgPattern.MatchString(trimmed) {
			closeLists()
			srcMatch := drixyImgPattern.FindStringSubmatch(trimmed)
			src := ""
			if len(srcMatch) > 1 {
				src = srcMatch[1]
			}
			src = strings.ReplaceAll(src, "https://www.scandrix.dev/drixy/", "assets/drixy/")
			src = strings.ReplaceAll(src, "https://scandrix.dev/drixy/", "assets/drixy/")
			alt := "Drixy"
			if am := imgAltPattern.FindStringSubmatch(trimmed); len(am) > 1 {
				alt = am[1]
			}
			width := "52"
			if wm := imgWidthPattern.FindStringSubmatch(trimmed); len(wm) > 1 {
				width = wm[1]
			}
			out.WriteString(fmt.Sprintf(`<img class="drixy-inline-mascot" src="%s" alt="%s" width="%s" />`+"\n", html.EscapeString(src), html.EscapeString(alt), html.EscapeString(width)))
			i++
			continue
		}

		// Horizontal rule
		if trimmed == "---" || trimmed == "***" {
			closeLists()
			out.WriteString("<hr>\n")
			i++
			continue
		}

		// Headings
		if m := headingPattern.FindStringSubmatch(trimmed); len(m) == 3 {
			closeLists()
			level := len(m[1])
			out.WriteString(fmt.Sprintf("<h%d>%s</h%d>\n", level, renderInline(m[2]), level))
			i++
			continue
		}

		// Blockquotes & GitHub [!NOTE]/[!TIP]/[!WARNING]/[!CAUTION]/[!IMPORTANT] alerts
		if strings.HasPrefix(trimmed, ">") {
			closeLists()
			var qLines []string
			for i < len(lines) && strings.HasPrefix(strings.TrimSpace(lines[i]), ">") {
				line := strings.TrimSpace(lines[i])
				line = strings.TrimPrefix(line, ">")
				line = strings.TrimPrefix(line, " ")
				qLines = append(qLines, line)
				i++
			}
			out.WriteString(renderBlockquoteOrAlert(qLines))
			continue
		}

		// GFM tables
		if i+1 < len(lines) && isTableRow(trimmed) && isTableSeparator(lines[i+1]) {
			closeLists()
			headerCells, alignments := parseTableRow(trimmed), parseTableAlignments(lines[i+1])
			i += 2
			var bodyRows [][]string
			for i < len(lines) {
				rowTrim := strings.TrimSpace(lines[i])
				if !isTableRow(rowTrim) {
					break
				}
				bodyRows = append(bodyRows, parseTableRow(rowTrim))
				i++
			}
			out.WriteString(renderTableHTML(headerCells, alignments, bodyRows))
			continue
		}

		// Nested unordered sub-bullet inside ordered list item (e.g., "   - Impact: ...")
		if inOL && inOLItem && (strings.HasPrefix(raw, "  - ") || strings.HasPrefix(raw, "   - ") || strings.HasPrefix(raw, "  * ") || strings.HasPrefix(raw, "   * ")) {
			if !inSubUL {
				out.WriteString("<ul>\n")
				inSubUL = true
			}
			out.WriteString("<li>" + renderInline(trimmed[2:]) + "</li>\n")
			i++
			continue
		}

		// Unordered list item
		if strings.HasPrefix(trimmed, "- ") || strings.HasPrefix(trimmed, "* ") {
			if inSubUL {
				out.WriteString("</ul>\n")
				inSubUL = false
			}
			if inOLItem {
				out.WriteString("</li>\n")
				inOLItem = false
			}
			if inOL {
				out.WriteString("</ol>\n")
				inOL = false
			}
			if !inUL {
				out.WriteString("<ul>\n")
				inUL = true
			}
			out.WriteString("<li>" + renderInline(trimmed[2:]) + "</li>\n")
			i++
			continue
		}

		// Ordered list item
		if m := orderedListItem.FindStringSubmatch(trimmed); len(m) == 2 {
			if inUL {
				out.WriteString("</ul>\n")
				inUL = false
			}
			if inSubUL {
				out.WriteString("</ul>\n")
				inSubUL = false
			}
			if inOLItem {
				out.WriteString("</li>\n")
				inOLItem = false
			}
			if !inOL {
				out.WriteString("<ol>\n")
				inOL = true
			}
			out.WriteString("<li>" + renderInline(m[1]))
			inOLItem = true
			i++
			continue
		}

		// Standalone paragraph
		closeLists()
		var pLines []string
		for i < len(lines) {
			nextTrim := strings.TrimSpace(lines[i])
			if nextTrim == "" ||
				strings.HasPrefix(nextTrim, "#") ||
				strings.HasPrefix(nextTrim, ">") ||
				strings.HasPrefix(nextTrim, "<details") ||
				nextTrim == "</details>" ||
				strings.HasPrefix(nextTrim, "<summary>") ||
				drixyImgPattern.MatchString(nextTrim) ||
				nextTrim == "---" ||
				strings.HasPrefix(nextTrim, "- ") ||
				strings.HasPrefix(nextTrim, "* ") ||
				orderedListItem.MatchString(nextTrim) ||
				leadingBacktickCount(nextTrim) >= 3 ||
				(i+1 < len(lines) && isTableRow(nextTrim) && isTableSeparator(lines[i+1])) {
				break
			}
			pLines = append(pLines, nextTrim)
			i++
		}
		out.WriteString("<p>" + renderInline(strings.Join(pLines, "<br>")) + "</p>\n")
	}

	closeLists()
	return out.String()
}

func leadingBacktickCount(s string) int {
	n := 0
	for n < len(s) && s[n] == '`' {
		n++
	}
	return n
}

func renderBlockquoteOrAlert(qLines []string) string {
	if len(qLines) == 0 {
		return ""
	}
	first := strings.TrimSpace(qLines[0])
	alertMeta := map[string]struct {
		class string
		label string
		icon  string
	}{
		"[!NOTE]":      {"note", "Note", "ℹ️"},
		"[!TIP]":       {"tip", "Tip", "💡"},
		"[!IMPORTANT]": {"important", "Important", "📌"},
		"[!WARNING]":   {"warning", "Warning", "⚠️"},
		"[!CAUTION]":   {"caution", "Caution", "🚨"},
	}
	if meta, ok := alertMeta[strings.ToUpper(first)]; ok {
		bodyHTML := renderGFMToHTML(strings.Join(qLines[1:], "\n"))
		return fmt.Sprintf(
			`<div class="gh-alert gh-alert-%s"><div class="gh-alert-title"><span>%s</span><span>%s</span></div><div class="gh-alert-body">%s</div></div>`+"\n",
			meta.class, meta.icon, meta.label, bodyHTML,
		)
	}
	return `<blockquote class="gh-blockquote">` + renderGFMToHTML(strings.Join(qLines, "\n")) + `</blockquote>` + "\n"
}

func isTableRow(line string) bool {
	trimmed := strings.TrimSpace(line)
	return strings.Contains(trimmed, "|") && len(parseTableRow(trimmed)) >= 2
}

func isTableSeparator(line string) bool {
	cells := parseTableRow(line)
	if len(cells) < 2 {
		return false
	}
	for _, c := range cells {
		if !tableDividerCell.MatchString(strings.TrimSpace(c)) {
			return false
		}
	}
	return true
}

func parseTableRow(line string) []string {
	trimmed := strings.TrimSpace(line)
	trimmed = strings.TrimPrefix(trimmed, "|")
	trimmed = strings.TrimSuffix(trimmed, "|")
	raw := strings.Split(trimmed, "|")
	cells := make([]string, 0, len(raw))
	for _, c := range raw {
		cells = append(cells, strings.TrimSpace(c))
	}
	return cells
}

func parseTableAlignments(line string) []string {
	cells := parseTableRow(line)
	align := make([]string, len(cells))
	for idx, c := range cells {
		left := strings.HasPrefix(c, ":")
		right := strings.HasSuffix(c, ":")
		switch {
		case left && right:
			align[idx] = "center"
		case right:
			align[idx] = "right"
		default:
			align[idx] = "left"
		}
	}
	return align
}

func renderTableHTML(headers, alignments []string, rows [][]string) string {
	var b strings.Builder
	b.WriteString("<table>\n<thead>\n<tr>")
	for idx, h := range headers {
		al := "left"
		if idx < len(alignments) {
			al = alignments[idx]
		}
		b.WriteString(fmt.Sprintf(`<th align="%s">%s</th>`, al, renderInline(h)))
	}
	b.WriteString("</tr>\n</thead>\n<tbody>\n")
	for _, r := range rows {
		b.WriteString("<tr>")
		for idx := range headers {
			val := ""
			if idx < len(r) {
				val = r[idx]
			}
			al := "left"
			if idx < len(alignments) {
				al = alignments[idx]
			}
			b.WriteString(fmt.Sprintf(`<td align="%s">%s</td>`, al, renderInline(val)))
		}
		b.WriteString("</tr>\n")
	}
	b.WriteString("</tbody>\n</table>\n")
	return b.String()
}

var allowedInlineHTMLTags = map[string]string{
	"<sub>":     "<sub>",
	"</sub>":    "</sub>",
	"<sup>":     "<sup>",
	"</sup>":    "</sup>",
	"<strong>":  "<strong>",
	"</strong>": "</strong>",
	"<em>":      "<em>",
	"</em>":     "</em>",
	"<kbd>":     "<kbd>",
	"</kbd>":    "</kbd>",
	"<br>":      "<br>",
	"<br/>":     "<br>",
	"<br />":    "<br>",
}

func renderInline(s string) string {
	var out strings.Builder
	i := 0
	for i < len(s) {
		// 1. Inline code span (`...`)
		if s[i] == '`' {
			if end := strings.IndexByte(s[i+1:], '`'); end >= 0 {
				code := s[i+1 : i+1+end]
				out.WriteString("<code>" + html.EscapeString(code) + "</code>")
				i += end + 2
				continue
			}
		}

		// 2. Safe inline HTML structural tags generated by ScanDrix
		if s[i] == '<' {
			matched := false
			for tag, canonical := range allowedInlineHTMLTags {
				if len(s)-i >= len(tag) && strings.EqualFold(s[i:i+len(tag)], tag) {
					out.WriteString(canonical)
					i += len(tag)
					matched = true
					break
				}
			}
			if matched {
				continue
			}
		}

		// 3. Markdown image ![alt](url) (including shields.io inline badges rendered offline-safe)
		if strings.HasPrefix(s[i:], "![") {
			if closeBracket := strings.IndexByte(s[i+2:], ']'); closeBracket >= 0 {
				labelEnd := i + 2 + closeBracket
				if labelEnd+1 < len(s) && s[labelEnd+1] == '(' {
					if closeParen := strings.IndexByte(s[labelEnd+2:], ')'); closeParen >= 0 {
						alt := s[i+2 : labelEnd]
						href := strings.TrimSpace(s[labelEnd+2 : labelEnd+2+closeParen])
						if pillHTML, ok := renderShieldsBadgeHTML(href, alt); ok {
							out.WriteString(pillHTML)
						} else {
							out.WriteString(`<img src="` + html.EscapeString(href) + `" alt="` + html.EscapeString(alt) + `" />`)
						}
						i = labelEnd + 2 + closeParen + 1
						continue
					}
				}
			}
		}

		// 4. Markdown link [label](url)
		if s[i] == '[' {
			if closeBracket := strings.IndexByte(s[i+1:], ']'); closeBracket >= 0 {
				labelEnd := i + 1 + closeBracket
				if labelEnd+1 < len(s) && s[labelEnd+1] == '(' {
					if closeParen := strings.IndexByte(s[labelEnd+2:], ')'); closeParen >= 0 {
						label := s[i+1 : labelEnd]
						href := strings.TrimSpace(s[labelEnd+2 : labelEnd+2+closeParen])
						if !strings.HasPrefix(href, "https://") && !strings.HasPrefix(href, "http://") && !strings.HasPrefix(href, "#") {
							href = "#"
						}
						out.WriteString(`<a href="` + html.EscapeString(href) + `" target="_blank" rel="noopener noreferrer">` + renderInline(label) + `</a>`)
						i = labelEnd + 2 + closeParen + 1
						continue
					}
				}
			}
		}

		// 4. Bold (**text**)
		if strings.HasPrefix(s[i:], "**") {
			if end := strings.Index(s[i+2:], "**"); end > 0 {
				out.WriteString("<strong>" + renderInline(s[i+2:i+2+end]) + "</strong>")
				i += end + 4
				continue
			}
		}

		// 5. Bold (__text__)
		if strings.HasPrefix(s[i:], "__") {
			if end := strings.Index(s[i+2:], "__"); end > 0 {
				out.WriteString("<strong>" + renderInline(s[i+2:i+2+end]) + "</strong>")
				i += end + 4
				continue
			}
		}

		// 6. Strikethrough (~~text~~)
		if strings.HasPrefix(s[i:], "~~") {
			if end := strings.Index(s[i+2:], "~~"); end > 0 {
				out.WriteString("<del>" + renderInline(s[i+2:i+2+end]) + "</del>")
				i += end + 4
				continue
			}
		}

		// 7. Italic (*text*)
		if s[i] == '*' && (i+1 >= len(s) || s[i+1] != '*') {
			if end := strings.IndexByte(s[i+1:], '*'); end > 0 {
				out.WriteString("<em>" + renderInline(s[i+1:i+1+end]) + "</em>")
				i += end + 2
				continue
			}
		}

		// 8. Underscore italic (_text_) on whitespace/start boundary
		if s[i] == '_' && (i+1 >= len(s) || s[i+1] != '_') && (i == 0 || !isWordChar(s[i-1])) {
			if end := findClosingUnderscore(s, i+1); end > i+1 {
				out.WriteString("<em>" + renderInline(s[i+1:end]) + "</em>")
				i = end + 1
				continue
			}
		}

		out.WriteString(html.EscapeString(s[i : i+1]))
		i++
	}
	return out.String()
}

func isWordChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

func findClosingUnderscore(s string, start int) int {
	for j := start; j < len(s); j++ {
		if s[j] == '`' {
			if end := strings.IndexByte(s[j+1:], '`'); end >= 0 {
				j += end + 1
			}
			continue
		}
		if s[j] == '_' && (j+1 >= len(s) || !isWordChar(s[j+1])) {
			return j
		}
	}
	return -1
}

func renderShieldsBadgeHTML(rawURL, alt string) (string, bool) {
	const prefix = "https://img.shields.io/badge/"
	if !strings.HasPrefix(rawURL, prefix) {
		return "", false
	}
	spec := strings.TrimPrefix(rawURL, prefix)
	labelColor := ""
	if idx := strings.Index(spec, "?labelColor="); idx >= 0 {
		labelColor = strings.TrimPrefix(spec[idx:], "?labelColor=")
		spec = spec[:idx]
	}
	parts := strings.Split(spec, "-")
	for i := range parts {
		parts[i] = strings.ReplaceAll(parts[i], "__", "_")
	}
	cleanHex := func(h string) string {
		h = strings.TrimPrefix(strings.TrimSpace(h), "#")
		if len(h) != 6 {
			return "30363d"
		}
		return "#" + h
	}
	decodeToken := func(tok string) string {
		tok = strings.ReplaceAll(tok, "--", "-")
		return tok
	}
	// Format 1: label-message-color?labelColor=hex (e.g. drixy-code--review-16161E?labelColor=F97316)
	if len(parts) >= 3 && labelColor != "" {
		msgHex := cleanHex(parts[len(parts)-1])
		labelHex := cleanHex(labelColor)
		labelTxt := decodeToken(parts[0])
		msgTxt := decodeToken(strings.Join(parts[1:len(parts)-1], "-"))
		return fmt.Sprintf(
			`<span class="shield-pill" title="%s"><span class="shield-label" style="background:%s">%s</span><span class="shield-msg" style="background:%s">%s</span></span>`,
			html.EscapeString(alt), labelHex, html.EscapeString(labelTxt), msgHex, html.EscapeString(msgTxt),
		), true
	}
	// Format 2: label-message-color (e.g. severity_level-critical-FF3D3D)
	if len(parts) == 3 {
		msgHex := cleanHex(parts[2])
		labelTxt := decodeToken(parts[0])
		msgTxt := decodeToken(parts[1])
		return fmt.Sprintf(
			`<span class="shield-pill" title="%s"><span class="shield-label" style="background:#555">%s</span><span class="shield-msg" style="background:%s">%s</span></span>`,
			html.EscapeString(alt), html.EscapeString(labelTxt), msgHex, html.EscapeString(msgTxt),
		), true
	}
	// Format 3: label-color (e.g. security-D50000)
	if len(parts) >= 2 {
		msgHex := cleanHex(parts[len(parts)-1])
		txt := decodeToken(strings.Join(parts[:len(parts)-1], "-"))
		return fmt.Sprintf(
			`<span class="shield-pill" title="%s"><span class="shield-msg" style="background:%s">%s</span></span>`,
			html.EscapeString(alt), msgHex, html.EscapeString(txt),
		), true
	}
	return "", false
}
