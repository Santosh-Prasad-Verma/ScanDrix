// Copyright (c) ScanDrix Authors. All rights reserved.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/ide"
	"github.com/scandrix/backend/internal/pathguard"
)

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(1)
	}

	switch os.Args[1] {
	case "auth":
		os.Exit(runAuthCmd(os.Args[2:]))
	case "review":
		os.Exit(runReviewCmd(os.Args[2:]))
	case "verify":
		os.Exit(runVerifyCmd(os.Args[2:]))
	case "skills":
		os.Exit(runSkillsCmd(os.Args[2:]))
	case "api":
		os.Exit(runAPICmd(os.Args[2:]))
	case "tunnel":
		os.Exit(runTunnelCmd(os.Args[2:]))
	case "-h", "--help", "help":
		printUsage()
	default:
		fmt.Fprintf(os.Stderr, "Unknown command %q\n\n", os.Args[1])
		printUsage()
		os.Exit(1)
	}
}

func printUsage() {
	fmt.Println("ScanDrix CLI")
	fmt.Println()
	fmt.Println("Usage:")
	fmt.Println("  scandrix auth <login|status|logout>")
	fmt.Println("  scandrix review [flags]")
	fmt.Println("  scandrix verify [flags]")
	fmt.Println("  scandrix skills install <slug>")
	fmt.Println("  scandrix api <METHOD> <PATH>")
	fmt.Println("  scandrix tunnel connect [flags]")
	fmt.Println()
	fmt.Println("Flags:")
	fmt.Println("  --scope string     Review scope: all | committed | uncommitted (default \"uncommitted\")")
	fmt.Println("  --base string      Base branch/ref for committed/all comparison (e.g. origin/main)")
	fmt.Println("  --agent            Emit concise agent-ready findings and exit 2 on CRITICAL/HIGH issues")
	fmt.Println("  --format string    Output format: text | markdown | json (default \"text\")")
	fmt.Println("  --api-url string   ScanDrix API base URL (or SCANDRIX_API_URL)")
	fmt.Println("  --ca-cert string   Optional custom CA bundle PEM path (or SSL_CERT_FILE)")
	fmt.Println("  --token string     ScanDrix bearer JWT (or SCANDRIX_TOKEN)")
}

func runReviewCmd(args []string) int {
	fs := flag.NewFlagSet("review", flag.ContinueOnError)
	var (
		scope      string
		baseRef    string
		agent      bool
		format     string
		apiURL     string
		caCertPath string
		token      string
	)
	fs.StringVar(&scope, "scope", "uncommitted", "all | committed | uncommitted")
	fs.StringVar(&baseRef, "base", "", "Base branch ref")
	fs.BoolVar(&agent, "agent", false, "Agent mode")
	fs.StringVar(&format, "format", "text", "text | markdown | json")
	fs.StringVar(&apiURL, "api-url", strings.TrimSpace(os.Getenv("SCANDRIX_API_URL")), "API base URL")
	fs.StringVar(&caCertPath, "ca-cert", "", "Optional custom CA PEM bundle path")
	fs.StringVar(&token, "token", strings.TrimSpace(os.Getenv("SCANDRIX_TOKEN")), "Bearer JWT")

	if err := fs.Parse(args); err != nil {
		return 1
	}
	validatedURL, resolvedToken, httpClient, err := resolveAPIURLAndToken(apiURL, token, caCertPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Configuration error: %v\n", err)
		return 1
	}
	apiURL = validatedURL
	token = resolvedToken
	if token == "" {
		fmt.Fprintln(os.Stderr, "Error: SCANDRIX_TOKEN, --token, or `scandrix auth login` is required.")
		return 1
	}
	streamClient, err := newHardenedHTTPClient(caCertPath, 0)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Stream client configuration error: %v\n", err)
		return 1
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	reqPayload, err := buildGitReviewRequest(ctx, scope, baseRef)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Git collection error: %v\n", err)
		return 1
	}
	if len(reqPayload.Files) == 0 {
		if format == "json" {
			fmt.Println(`{"status":"CLEAN","findings":[]}`)
		} else {
			fmt.Println("ScanDrix: No changed files to review.")
		}
		return 0
	}

	reviewID, err := submitIDEReview(ctx, httpClient, apiURL, token, reqPayload)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Review submission error: %v\n", err)
		return 1
	}

	findings, warnings, err := streamIDEReview(ctx, streamClient, apiURL, token, reviewID, agent || format == "json")
	if err != nil {
		fmt.Fprintf(os.Stderr, "Stream error: %v\n", err)
		return 1
	}

	renderOutput(findings, warnings, format, agent)

	if agent {
		for _, f := range findings {
			if f.Severity == "CRITICAL" || f.Severity == "HIGH" {
				return 2
			}
		}
	}
	return 0
}

func buildGitReviewRequest(ctx context.Context, scope, baseRef string) (ide.CreateReviewRequest, error) {
	return buildGitReviewRequestInDir(ctx, ".", scope, baseRef)
}

func buildGitReviewRequestInDir(ctx context.Context, workDir, scope, baseRef string) (ide.CreateReviewRequest, error) {
	if baseRef != "" {
		if err := validateGitRef(baseRef); err != nil {
			return ide.CreateReviewRequest{}, err
		}
	}
	root, err := runHardenedGit(ctx, workDir, "rev-parse", "--show-toplevel")
	if err != nil {
		return ide.CreateReviewRequest{}, errors.New("not inside a git repository")
	}
	root = strings.TrimSpace(root)
	branch, _ := runHardenedGit(ctx, root, "rev-parse", "--abbrev-ref", "HEAD")
	headSHA, _ := runHardenedGit(ctx, root, "rev-parse", "HEAD")
	remote, _ := runHardenedGit(ctx, root, "remote", "get-url", "origin")

	baseSHA := ""
	if baseRef != "" {
		if scope == "all" {
			baseSHA, _ = runHardenedGit(ctx, root, "merge-base", baseRef, "HEAD")
		} else if scope == "committed" {
			baseSHA, _ = runHardenedGit(ctx, root, "rev-parse", "--verify", baseRef)
		}
	}
	baseSHA = strings.TrimSpace(baseSHA)
	if baseSHA != "" {
		if err := validateGitRef(baseSHA); err != nil {
			return ide.CreateReviewRequest{}, err
		}
	}

	files := make([]ide.ReviewFile, 0)
	seen := make(map[string]bool)
	totalBytes := 0

	addDiff := func(path, status, diffText string, untracked bool) bool {
		if len(files) >= maxReviewFiles {
			return false
		}
		if isWindowsUnsafePath(path) {
			return true
		}
		if _, skip := shouldSkipCandidatePath(path); skip {
			return true
		}
		if seen[path] || strings.TrimSpace(diffText) == "" {
			return true
		}
		if int64(len(diffText)) > maxFileBytes || looksBinaryContent([]byte(diffText)) {
			return true
		}
		scrubbedDiff, _ := scrubSecretsFromText(diffText)
		if totalBytes+len(scrubbedDiff) > maxTotalPayloadBytes {
			return false
		}
		seen[path] = true
		totalBytes += len(scrubbedDiff)
		sum := sha256.Sum256([]byte(scrubbedDiff))
		files = append(files, ide.ReviewFile{
			Path:      filepath.ToSlash(path),
			Status:    status,
			SHA256:    hex.EncodeToString(sum[:]),
			Diff:      scrubbedDiff,
			Untracked: untracked,
		})
		return true
	}

	collectChangedPaths := func(args ...string) []string {
		out, diffErr := runHardenedGit(ctx, root, args...)
		if diffErr != nil {
			return nil
		}
		var paths []string
		for _, p := range strings.Split(out, "\n") {
			p = strings.TrimSpace(p)
			if p != "" {
				paths = append(paths, p)
			}
		}
		return paths
	}

	allowPathOnDisk := func(relPath string) bool {
		if isWindowsUnsafePath(relPath) {
			return false
		}
		if _, skip := shouldSkipCandidatePath(relPath); skip {
			return false
		}
		absPath, resErr := pathguard.ResolveExisting(root, relPath)
		if resErr != nil {
			// Allow deleted tracked files to be diffed even when absent on disk, as long as relPath stays contained lexically.
			if errors.Is(resErr, os.ErrNotExist) {
				_, lexErr := pathguard.Resolve(root, relPath)
				return lexErr == nil
			}
			return false
		}
		info, lstatErr := os.Lstat(absPath)
		if lstatErr != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return false
		}
		return true
	}

	if scope == "committed" && baseSHA != "" {
		for _, p := range collectChangedPaths("-c", "core.quotePath=false", "diff", "--no-ext-diff", "--name-only", baseSHA, "HEAD", "--") {
			if !allowPathOnDisk(p) {
				continue
			}
			d, _ := runHardenedGit(ctx, root, "-c", "core.quotePath=false", "-c", "diff.noprefix=false", "-c", "diff.mnemonicPrefix=false", "diff", "--no-ext-diff", "--src-prefix=a/", "--dst-prefix=b/", baseSHA, "HEAD", "--", p)
			if !addDiff(p, "M", d, false) {
				break
			}
		}
	} else {
		diffBase := "HEAD"
		if scope == "all" && baseSHA != "" {
			diffBase = baseSHA
		}
		if strings.TrimSpace(headSHA) != "" || diffBase != "HEAD" {
			for _, p := range collectChangedPaths("-c", "core.quotePath=false", "diff", "--no-ext-diff", "--name-only", diffBase, "--") {
				if !allowPathOnDisk(p) {
					continue
				}
				d, _ := runHardenedGit(ctx, root, "-c", "core.quotePath=false", "-c", "diff.noprefix=false", "-c", "diff.mnemonicPrefix=false", "diff", "--no-ext-diff", "--src-prefix=a/", "--dst-prefix=b/", diffBase, "--", p)
				if !addDiff(p, "M", d, false) {
					break
				}
			}
		}
		if (scope == "all" || scope == "uncommitted") && len(files) < maxReviewFiles && totalBytes < maxTotalPayloadBytes {
			for _, p := range collectChangedPaths("-c", "core.quotePath=false", "ls-files", "--others", "--exclude-standard", "--") {
				if _, skip := shouldSkipCandidatePath(p); skip {
					continue
				}
				rawText, skipReason, readErr := readContainedRegularFile(root, p, maxFileBytes)
				if readErr != nil || skipReason != "" {
					continue
				}
				lines := strings.Split(strings.ReplaceAll(rawText, "\r\n", "\n"), "\n")
				var b strings.Builder
				slashPath := filepath.ToSlash(p)
				fmt.Fprintf(&b, "diff --git a/%s b/%s\nnew file mode 100644\n--- /dev/null\n+++ b/%s\n@@ -0,0 +1,%d @@\n", slashPath, slashPath, slashPath, len(lines))
				for _, l := range lines {
					b.WriteByte('+')
					b.WriteString(l)
					b.WriteByte('\n')
				}
				if !addDiff(p, "U", b.String(), true) {
					break
				}
			}
		}
	}

	return ide.CreateReviewRequest{
		RepoRemote: strings.TrimSpace(remote),
		Branch:     strings.TrimSpace(branch),
		BaseRef:    baseRef,
		BaseSHA:    baseSHA,
		HeadSHA:    strings.TrimSpace(headSHA),
		Scope:      scope,
		Files:      files,
	}, nil
}

func submitIDEReview(ctx context.Context, client *http.Client, apiURL, token string, reqPayload ide.CreateReviewRequest) (string, error) {
	bodyBytes, err := json.Marshal(reqPayload)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiURL+"/v1/ide/reviews", bytes.NewReader(bodyBytes))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", uuid.NewString())

	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()

	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("API returned %d: %s", resp.StatusCode, sanitizeTerminalText(strings.TrimSpace(string(raw))))
	}
	var out struct {
		ReviewID string `json:"review_id"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.ReviewID == "" {
		return "", errors.New("missing review_id in API response")
	}
	return out.ReviewID, nil
}

func streamIDEReview(ctx context.Context, client *http.Client, apiURL, token, reviewID string, quiet bool) ([]ide.StreamFindingPayload, []string, error) {
	streamURL := apiURL + "/v1/ide/reviews/" + url.PathEscape(reviewID) + "/stream"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, streamURL, nil)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "text/event-stream")

	resp, err := client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return nil, nil, fmt.Errorf("stream HTTP %d: %s", resp.StatusCode, sanitizeTerminalText(strings.TrimSpace(string(raw))))
	}

	var findings []ide.StreamFindingPayload
	var warnings []string

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)

	eventType := ""
	var dataLines []string

	flushEvent := func() bool {
		if len(dataLines) == 0 {
			eventType = ""
			return false
		}
		raw := strings.Join(dataLines, "\n")
		dataLines = nil

		switch eventType {
		case "progress":
			if !quiet {
				var p struct {
					Message string `json:"message"`
				}
				if json.Unmarshal([]byte(raw), &p) == nil && p.Message != "" {
					fmt.Fprintf(os.Stderr, "[ScanDrix] %s\n", sanitizeTerminalText(p.Message))
				}
			}
		case "finding":
			var f ide.StreamFindingPayload
			if json.Unmarshal([]byte(raw), &f) == nil {
				findings = append(findings, f)
			}
		case "warning":
			var w struct {
				Message string `json:"message"`
			}
			if json.Unmarshal([]byte(raw), &w) == nil && w.Message != "" {
				warnings = append(warnings, sanitizeTerminalText(w.Message))
			}
		case "complete":
			return true
		case "error":
			var e struct {
				Message string `json:"message"`
			}
			_ = json.Unmarshal([]byte(raw), &e)
			warnings = append(warnings, "Review ended with error: "+sanitizeTerminalText(e.Message))
			return true
		}
		eventType = ""
		return false
	}

	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if flushEvent() {
				break
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if strings.HasPrefix(line, "event:") {
			eventType = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		} else if strings.HasPrefix(line, "data:") {
			dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	return findings, warnings, scanner.Err()
}

func renderOutput(findings []ide.StreamFindingPayload, warnings []string, format string, agent bool) {
	if format == "json" {
		out, _ := json.MarshalIndent(map[string]any{
			"findings": findings,
			"warnings": warnings,
		}, "", "  ")
		fmt.Println(string(out))
		return
	}

	if format == "markdown" || agent {
		fmt.Printf("# ScanDrix Review (%d finding(s))\n\n", len(findings))
		for _, f := range findings {
			tag := sanitizeTerminalText(f.Severity)
			if f.IsNitpick {
				tag = "NITPICK"
			}
			fmt.Printf(
				"- **[%s]** `%s:%d-%d` — %s\n  %s\n",
				tag,
				sanitizeTerminalText(f.FilePath),
				f.StartLine,
				f.EndLine,
				sanitizeTerminalText(f.Title),
				sanitizeTerminalText(f.FixPrompt),
			)
		}
		return
	}

	for _, w := range warnings {
		fmt.Fprintf(os.Stderr, "Warning: %s\n", sanitizeTerminalText(w))
	}
	if len(findings) == 0 {
		fmt.Println("ScanDrix: No issues found.")
		return
	}
	for _, f := range findings {
		tag := sanitizeTerminalText(f.Severity)
		if f.IsNitpick {
			tag = "NITPICK"
		}
		fmt.Printf(
			"[%s] %s:%d-%d — %s\n%s\n\n",
			tag,
			sanitizeTerminalText(f.FilePath),
			f.StartLine,
			f.EndLine,
			sanitizeTerminalText(f.Title),
			sanitizeTerminalText(f.BodyMarkdown),
		)
	}
}
