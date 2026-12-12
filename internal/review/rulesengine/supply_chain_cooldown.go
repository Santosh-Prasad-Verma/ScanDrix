// Copyright (c) 2026 ScanDrix Authors. All rights reserved.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).
// Domain: scandrix.dev

package rulesengine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/netguard"
	"github.com/scandrix/backend/internal/review/diff"
	"github.com/scandrix/backend/pkg/models"
)

const (
	// DefaultSupplyChainCooldownDays mirrors the 5-day minimum package maturity threshold.
	DefaultSupplyChainCooldownDays = 5
	defaultMaxCooldownLookups      = 25
	defaultRegistryTimeoutSec      = 8
	defaultMaxRegistryBodyBytes    = 2 * 1024 * 1024
)

// PackageEcosystem identifies the dependency registry associated with a manifest or lockfile.
type PackageEcosystem string

const (
	EcosystemGo   PackageEcosystem = "go"
	EcosystemNPM  PackageEcosystem = "npm"
	EcosystemPyPI PackageEcosystem = "pypi"
)

// DependencyCandidate represents a newly added/bumped dependency discovered in a PR diff.
type DependencyCandidate struct {
	Ecosystem PackageEcosystem `json:"ecosystem"`
	Name      string           `json:"name"`
	Version   string           `json:"version"`
	FilePath  string           `json:"filePath"`
	LineNo    int              `json:"lineNo"`
}

// PackagePublishInfo captures the authoritative publication timestamp returned by a package registry.
type PackagePublishInfo struct {
	PublishedAt time.Time `json:"publishedAt"`
	SourceURL   string    `json:"sourceUrl,omitempty"`
}

// PackageMetadataFetcher resolves when a specific package version was published upstream.
type PackageMetadataFetcher interface {
	FetchPublishTime(ctx context.Context, dep DependencyCandidate) (PackagePublishInfo, error)
}

// CooldownEvaluationReport summarizes supply-chain cooldown checks alongside any skipped lookups.
type CooldownEvaluationReport struct {
	Findings       []models.CodeFinding `json:"findings"`
	CheckedCount   int                  `json:"checkedCount"`
	SkippedReasons map[string]string    `json:"skippedReasons,omitempty"`
}

// HTTPPackageMetadataFetcher queries Go module proxy, npm registry, and PyPI JSON APIs
// using an SSRF-hardened bounded HTTP client.
type HTTPPackageMetadataFetcher struct {
	client       *http.Client
	goProxyURL   string
	npmURL       string
	pypiURL      string
}

// HTTPFetcherOption customizes base registry endpoints or HTTP client (primarily for tests/mirrors).
type HTTPFetcherOption func(*HTTPPackageMetadataFetcher)

// WithFetcherHTTPClient injects a custom HTTP client (e.g., an httptest client).
func WithFetcherHTTPClient(c *http.Client) HTTPFetcherOption {
	return func(f *HTTPPackageMetadataFetcher) {
		if c != nil {
			f.client = c
		}
	}
}

// WithRegistryBaseURLs overrides registry base URLs for local testing or internal mirrors.
func WithRegistryBaseURLs(goProxy, npmReg, pypi string) HTTPFetcherOption {
	return func(f *HTTPPackageMetadataFetcher) {
		if strings.TrimSpace(goProxy) != "" {
			f.goProxyURL = strings.TrimRight(goProxy, "/")
		}
		if strings.TrimSpace(npmReg) != "" {
			f.npmURL = strings.TrimRight(npmReg, "/")
		}
		if strings.TrimSpace(pypi) != "" {
			f.pypiURL = strings.TrimRight(pypi, "/")
		}
	}
}

// NewHTTPPackageMetadataFetcher constructs a real registry metadata client guarded by netguard.
func NewHTTPPackageMetadataFetcher(opts ...HTTPFetcherOption) *HTTPPackageMetadataFetcher {
	f := &HTTPPackageMetadataFetcher{
		client: netguard.NewClient(defaultRegistryTimeoutSec, netguard.Options{
			BlockPrivateNetworks: true,
			DisableRedirects:     true,
			MaxResponseBytes:     defaultMaxRegistryBodyBytes,
		}),
		goProxyURL: "https://proxy.golang.org",
		npmURL:     "https://registry.npmjs.org",
		pypiURL:    "https://pypi.org",
	}
	for _, opt := range opts {
		if opt != nil {
			opt(f)
		}
	}
	return f
}

// FetchPublishTime retrieves the real publication timestamp for dep from the corresponding upstream registry.
func (f *HTTPPackageMetadataFetcher) FetchPublishTime(ctx context.Context, dep DependencyCandidate) (PackagePublishInfo, error) {
	if f == nil || f.client == nil {
		return PackagePublishInfo{}, fmt.Errorf("registry metadata HTTP client unavailable")
	}

	var targetURL string
	switch dep.Ecosystem {
	case EcosystemGo:
		targetURL = fmt.Sprintf("%s/%s/@v/%s.info", f.goProxyURL, escapeGoModulePath(dep.Name), escapeGoModulePath(dep.Version))
	case EcosystemNPM:
		targetURL = fmt.Sprintf("%s/%s", f.npmURL, url.PathEscape(dep.Name))
	case EcosystemPyPI:
		targetURL = fmt.Sprintf("%s/pypi/%s/%s/json", f.pypiURL, url.PathEscape(dep.Name), url.PathEscape(dep.Version))
	default:
		return PackagePublishInfo{}, fmt.Errorf("unsupported ecosystem %q", dep.Ecosystem)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return PackagePublishInfo{}, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "ScanDrix-SupplyChain-Guard/1.0")

	resp, err := f.client.Do(req)
	if err != nil {
		return PackagePublishInfo{}, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return PackagePublishInfo{}, fmt.Errorf("registry returned HTTP %d for %s@%s", resp.StatusCode, dep.Name, dep.Version)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, defaultMaxRegistryBodyBytes))
	if err != nil {
		return PackagePublishInfo{}, err
	}

	switch dep.Ecosystem {
	case EcosystemGo:
		var info struct {
			Time string `json:"Time"`
		}
		if err := json.Unmarshal(body, &info); err != nil {
			return PackagePublishInfo{}, err
		}
		t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(info.Time))
		if err != nil {
			return PackagePublishInfo{}, fmt.Errorf("invalid go proxy Time %q: %w", info.Time, err)
		}
		return PackagePublishInfo{PublishedAt: t.UTC(), SourceURL: targetURL}, nil

	case EcosystemNPM:
		var doc struct {
			Time map[string]string `json:"time"`
		}
		if err := json.Unmarshal(body, &doc); err != nil {
			return PackagePublishInfo{}, err
		}
		rawTime, ok := doc.Time[dep.Version]
		if !ok || strings.TrimSpace(rawTime) == "" {
			return PackagePublishInfo{}, fmt.Errorf("npm registry metadata missing time entry for %s@%s", dep.Name, dep.Version)
		}
		t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(rawTime))
		if err != nil {
			return PackagePublishInfo{}, fmt.Errorf("invalid npm time %q: %w", rawTime, err)
		}
		return PackagePublishInfo{PublishedAt: t.UTC(), SourceURL: targetURL}, nil

	case EcosystemPyPI:
		var doc struct {
			URLs []struct {
				UploadTimeISO string `json:"upload_time_iso_8601"`
			} `json:"urls"`
		}
		if err := json.Unmarshal(body, &doc); err != nil {
			return PackagePublishInfo{}, err
		}
		var earliest time.Time
		for _, u := range doc.URLs {
			t, pErr := time.Parse(time.RFC3339Nano, strings.TrimSpace(u.UploadTimeISO))
			if pErr != nil {
				continue
			}
			if earliest.IsZero() || t.Before(earliest) {
				earliest = t.UTC()
			}
		}
		if earliest.IsZero() {
			return PackagePublishInfo{}, fmt.Errorf("pypi metadata missing upload_time_iso_8601 for %s==%s", dep.Name, dep.Version)
		}
		return PackagePublishInfo{PublishedAt: earliest, SourceURL: targetURL}, nil
	}

	return PackagePublishInfo{}, fmt.Errorf("unhandled ecosystem %q", dep.Ecosystem)
}

func escapeGoModulePath(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 8)
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			b.WriteByte('!')
			b.WriteByte(c + ('a' - 'A'))
		} else {
			b.WriteByte(c)
		}
	}
	return b.String()
}

// SupplyChainCooldownChecker flags newly added or bumped packages published more recently than CooldownWindow.
type SupplyChainCooldownChecker struct {
	fetcher        PackageMetadataFetcher
	cooldownWindow time.Duration
	maxLookups     int
	nowFn          func() time.Time
}

// CooldownCheckerOption configures cooldown window, lookup bounds, or clock injection.
type CooldownCheckerOption func(*SupplyChainCooldownChecker)

// WithCooldownWindow overrides the default 5-day cooldown duration.
func WithCooldownWindow(d time.Duration) CooldownCheckerOption {
	return func(c *SupplyChainCooldownChecker) {
		if d > 0 {
			c.cooldownWindow = d
		}
	}
}

// WithCooldownClock injects a clock source for deterministic testing.
func WithCooldownClock(fn func() time.Time) CooldownCheckerOption {
	return func(c *SupplyChainCooldownChecker) {
		if fn != nil {
			c.nowFn = fn
		}
	}
}

// WithMaxCooldownLookups caps the number of registry HTTP queries issued per PR review.
func WithMaxCooldownLookups(n int) CooldownCheckerOption {
	return func(c *SupplyChainCooldownChecker) {
		if n > 0 {
			c.maxLookups = n
		}
	}
}

// NewSupplyChainCooldownChecker creates a supply-chain cooldown gate with a default 5-day maturity window.
func NewSupplyChainCooldownChecker(fetcher PackageMetadataFetcher, opts ...CooldownCheckerOption) *SupplyChainCooldownChecker {
	days := DefaultSupplyChainCooldownDays
	if raw := strings.TrimSpace(os.Getenv("SCANDRIX_SUPPLY_CHAIN_COOLDOWN_DAYS")); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed > 0 {
			days = parsed
		}
	}
	c := &SupplyChainCooldownChecker{
		fetcher:        fetcher,
		cooldownWindow: time.Duration(days) * 24 * time.Hour,
		maxLookups:     defaultMaxCooldownLookups,
		nowFn:          time.Now,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	return c
}

// EvaluatePatches parses newly added dependencies from PR diff patches, queries real publish timestamps,
// and flags any package published within the cooldown window.
func (c *SupplyChainCooldownChecker) EvaluatePatches(
	ctx context.Context,
	reviewID, workspaceID uuid.UUID,
	patches []*diff.FilePatch,
) CooldownEvaluationReport {
	report := CooldownEvaluationReport{}
	if c == nil || len(patches) == 0 {
		return report
	}

	candidates := ExtractAddedDependenciesFromPatches(patches)
	if len(candidates) == 0 {
		return report
	}

	if strings.EqualFold(strings.TrimSpace(os.Getenv("SCANDRIX_SUPPLY_CHAIN_COOLDOWN_OFFLINE")), "true") {
		report.SkippedReasons = map[string]string{
			"supply_chain_cooldown": "offline_mode_configured",
		}
		return report
	}
	if c.fetcher == nil {
		report.SkippedReasons = map[string]string{
			"supply_chain_cooldown": "metadata_fetcher_unavailable",
		}
		return report
	}

	if len(candidates) > c.maxLookups {
		report.SkippedReasons = map[string]string{
			"lookup_cap": fmt.Sprintf("checked first %d of %d added dependencies", c.maxLookups, len(candidates)),
		}
		candidates = candidates[:c.maxLookups]
	}

	lookupCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()

	type lookupResult struct {
		dep  DependencyCandidate
		info PackagePublishInfo
		err  error
	}

	results := make([]lookupResult, len(candidates))
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup
	for i, dep := range candidates {
		wg.Add(1)
		go func(idx int, d DependencyCandidate) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-lookupCtx.Done():
				results[idx] = lookupResult{dep: d, err: lookupCtx.Err()}
				return
			}
			info, err := c.fetcher.FetchPublishTime(lookupCtx, d)
			results[idx] = lookupResult{dep: d, info: info, err: err}
		}(i, dep)
	}
	wg.Wait()

	now := c.nowFn().UTC()
	for _, res := range results {
		if res.err != nil {
			if report.SkippedReasons == nil {
				report.SkippedReasons = make(map[string]string)
			}
			report.SkippedReasons[fmt.Sprintf("%s:%s@%s", res.dep.Ecosystem, res.dep.Name, res.dep.Version)] = res.err.Error()
			continue
		}
		report.CheckedCount++
		if res.info.PublishedAt.IsZero() {
			continue
		}
		age := now.Sub(res.info.PublishedAt)
		if age < 0 {
			age = 0
		}
		if age < c.cooldownWindow {
			report.Findings = append(report.Findings, buildCooldownFinding(
				reviewID, workspaceID, res.dep, res.info, age, c.cooldownWindow,
			))
		}
	}

	sort.Slice(report.Findings, func(i, j int) bool {
		if report.Findings[i].FilePath != report.Findings[j].FilePath {
			return report.Findings[i].FilePath < report.Findings[j].FilePath
		}
		return report.Findings[i].StartLine < report.Findings[j].StartLine
	})
	return report
}

func buildCooldownFinding(
	reviewID, workspaceID uuid.UUID,
	dep DependencyCandidate,
	info PackagePublishInfo,
	age, window time.Duration,
) models.CodeFinding {
	hours := int(age.Hours())
	ageLabel := fmt.Sprintf("%d hour(s)", hours)
	if hours >= 24 {
		ageLabel = fmt.Sprintf("%.1f day(s)", age.Hours()/24.0)
	}
	windowDays := int(window.Hours() / 24)

	sev := models.SeverityHigh
	if age < 24*time.Hour {
		sev = models.SeverityCritical
	}

	line := dep.LineNo
	if line <= 0 {
		line = 1
	}

	title := fmt.Sprintf("Supply-Chain Cooldown: %s package %s@%s published %s ago", dep.Ecosystem, dep.Name, dep.Version, ageLabel)
	desc := fmt.Sprintf(
		"Dependency `%s@%s` (%s) was published at `%s` (%s old), which is newer than the %d-day supply-chain maturity cooldown. Newly published releases carry elevated malware, hijacked-maintainer, and rapid-yank risk.",
		dep.Name, dep.Version, dep.Ecosystem, info.PublishedAt.UTC().Format(time.RFC3339), ageLabel, windowDays,
	)
	if info.SourceURL != "" {
		desc += fmt.Sprintf(" Metadata source: %s.", info.SourceURL)
	}

	sum := sha256.Sum256([]byte(fmt.Sprintf("supply-chain-cooldown:%s:%s:%s:%s:%d", dep.Ecosystem, dep.Name, dep.Version, dep.FilePath, line)))
	return models.CodeFinding{
		ID:          uuid.New(),
		ReviewID:    reviewID,
		WorkspaceID: workspaceID,
		FilePath:    dep.FilePath,
		StartLine:   line,
		EndLine:     line,
		Severity:    sev,
		Category:    "security",
		Title:       title,
		Description: desc,
		Remediation: fmt.Sprintf("Wait until `%s@%s` passes the %d-day cooldown window, pin an established prior release, or explicitly verify maintainer provenance and checksums.", dep.Name, dep.Version, windowDays),
		Fingerprint: hex.EncodeToString(sum[:16]),
	}
}

var (
	goModRequireSingleRe  = regexp.MustCompile(`^require\s+([^\s]+)\s+(v[^\s/]+)(?:\s*//.*)?$`)
	goModRequireEntryRe   = regexp.MustCompile(`^([^\s/][^\s]*\.[^\s]+)\s+(v[^\s/]+)(?:\s*//.*)?$`)
	npmLockPkgHeaderRe    = regexp.MustCompile(`^"(?:.*node_modules/)?([^"]+)":\s*\{`)
	npmJSONVersionLineRe  = regexp.MustCompile(`^"version":\s*"(\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?)"`)
	packageJSONDepLineRe  = regexp.MustCompile(`^"([@a-zA-Z0-9._/-]+)":\s*"[\^~]?(\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?)"`)
	pnpmPackageKeyRe      = regexp.MustCompile(`^['"]?/?((?:@[^/\s]+/)?[^@\s:'"]+)@(\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?)(?:\([^)]*\))?['"]?:`)
	uvLockNameRe          = regexp.MustCompile(`^name\s*=\s*"([^"]+)"`)
	uvLockVersionRe       = regexp.MustCompile(`^version\s*=\s*"([^"]+)"`)
	reqTxtExactPinRe      = regexp.MustCompile(`^([A-Za-z0-9._-]+)==([0-9A-Za-z._+-]+)`)
)

var ignoredPackageJSONKeys = map[string]bool{
	"version": true, "name": true, "description": true, "license": true,
	"main": true, "module": true, "types": true, "packageManager": true,
	"node": true, "npm": true, "pnpm": true, "yarn": true,
}

// ExtractAddedDependenciesFromPatches parses added dependency versions across
// go.mod, package.json, package-lock.json, pnpm-lock.yaml, uv.lock, and requirements*.txt hunks.
func ExtractAddedDependenciesFromPatches(patches []*diff.FilePatch) []DependencyCandidate {
	var out []DependencyCandidate
	seen := make(map[string]bool)

	addCandidate := func(c DependencyCandidate) {
		c.Name = strings.TrimSpace(c.Name)
		c.Version = strings.TrimSpace(c.Version)
		if c.Name == "" || c.Version == "" {
			return
		}
		key := fmt.Sprintf("%s:%s@%s", c.Ecosystem, strings.ToLower(c.Name), c.Version)
		if seen[key] {
			return
		}
		seen[key] = true
		out = append(out, c)
	}

	for _, patch := range patches {
		if patch == nil || len(patch.Hunks) == 0 {
			continue
		}
		filePath := patch.NewPath
		if filePath == "" {
			filePath = patch.OldPath
		}
		base := strings.ToLower(filepath.Base(filePath))

		switch {
		case base == "go.mod":
			extractGoModDeps(filePath, patch.Hunks, addCandidate)
		case base == "package-lock.json":
			extractNPMLockDeps(filePath, patch.Hunks, addCandidate)
		case base == "package.json":
			extractPackageJSONDeps(filePath, patch.Hunks, addCandidate)
		case base == "pnpm-lock.yaml":
			extractPnpmLockDeps(filePath, patch.Hunks, addCandidate)
		case base == "uv.lock":
			extractUvLockDeps(filePath, patch.Hunks, addCandidate)
		case strings.HasPrefix(base, "requirements") && strings.HasSuffix(base, ".txt"):
			extractRequirementsTxtDeps(filePath, patch.Hunks, addCandidate)
		}
	}

	return out
}

func extractGoModDeps(filePath string, hunks []diff.Hunk, add func(DependencyCandidate)) {
	for _, h := range hunks {
		for _, line := range h.Lines {
			if line.Type != diff.LineAddition {
				continue
			}
			trimmed := strings.TrimSpace(line.Content)
			if trimmed == "" || strings.HasPrefix(trimmed, "//") || strings.HasPrefix(trimmed, "replace ") {
				continue
			}
			if m := goModRequireSingleRe.FindStringSubmatch(trimmed); len(m) == 3 {
				if strings.Contains(m[1], ".") {
					add(DependencyCandidate{
						Ecosystem: EcosystemGo, Name: m[1], Version: m[2],
						FilePath: filePath, LineNo: line.NewLineNo,
					})
				}
				continue
			}
			if m := goModRequireEntryRe.FindStringSubmatch(trimmed); len(m) == 3 {
				add(DependencyCandidate{
					Ecosystem: EcosystemGo, Name: m[1], Version: m[2],
					FilePath: filePath, LineNo: line.NewLineNo,
				})
			}
		}
	}
}

func extractNPMLockDeps(filePath string, hunks []diff.Hunk, add func(DependencyCandidate)) {
	for _, h := range hunks {
		currentPkg := ""
		for _, line := range h.Lines {
			if line.Type == diff.LineDeletion {
				continue
			}
			trimmed := strings.TrimSpace(line.Content)
			if m := npmLockPkgHeaderRe.FindStringSubmatch(trimmed); len(m) == 2 {
				pkg := strings.TrimSpace(m[1])
				if pkg != "" {
					currentPkg = pkg
				} else {
					currentPkg = ""
				}
				continue
			}
			if trimmed == "}" || trimmed == "}," {
				currentPkg = ""
				continue
			}
			if line.Type == diff.LineAddition && currentPkg != "" {
				if m := npmJSONVersionLineRe.FindStringSubmatch(trimmed); len(m) == 2 {
					add(DependencyCandidate{
						Ecosystem: EcosystemNPM, Name: currentPkg, Version: m[1],
						FilePath: filePath, LineNo: line.NewLineNo,
					})
				}
			}
		}
	}
}

func extractPackageJSONDeps(filePath string, hunks []diff.Hunk, add func(DependencyCandidate)) {
	inIgnoredSection := false
	for _, h := range hunks {
		for _, line := range h.Lines {
			if line.Type == diff.LineDeletion {
				continue
			}
			trimmed := strings.TrimSpace(line.Content)
			if strings.HasPrefix(trimmed, `"scripts":`) || strings.HasPrefix(trimmed, `"engines":`) {
				inIgnoredSection = true
				continue
			}
			if inIgnoredSection && strings.HasPrefix(trimmed, "}") {
				inIgnoredSection = false
				continue
			}
			if line.Type != diff.LineAddition || inIgnoredSection {
				continue
			}
			if m := packageJSONDepLineRe.FindStringSubmatch(trimmed); len(m) == 3 {
				if ignoredPackageJSONKeys[m[1]] {
					continue
				}
				add(DependencyCandidate{
					Ecosystem: EcosystemNPM, Name: m[1], Version: m[2],
					FilePath: filePath, LineNo: line.NewLineNo,
				})
			}
		}
	}
}

func extractPnpmLockDeps(filePath string, hunks []diff.Hunk, add func(DependencyCandidate)) {
	for _, h := range hunks {
		for _, line := range h.Lines {
			if line.Type != diff.LineAddition {
				continue
			}
			trimmed := strings.TrimSpace(line.Content)
			if m := pnpmPackageKeyRe.FindStringSubmatch(trimmed); len(m) == 3 {
				add(DependencyCandidate{
					Ecosystem: EcosystemNPM, Name: m[1], Version: m[2],
					FilePath: filePath, LineNo: line.NewLineNo,
				})
			}
		}
	}
}

func extractUvLockDeps(filePath string, hunks []diff.Hunk, add func(DependencyCandidate)) {
	for _, h := range hunks {
		pkgName := ""
		pkgVersion := ""
		versionAdded := false
		flush := func(lineNo int) {
			if versionAdded && pkgName != "" && pkgVersion != "" {
				add(DependencyCandidate{
					Ecosystem: EcosystemPyPI, Name: pkgName, Version: pkgVersion,
					FilePath: filePath, LineNo: lineNo,
				})
			}
			pkgName = ""
			pkgVersion = ""
			versionAdded = false
		}
		for _, line := range h.Lines {
			if line.Type == diff.LineDeletion {
				continue
			}
			trimmed := strings.TrimSpace(line.Content)
			if trimmed == "[[package]]" {
				flush(line.NewLineNo)
				continue
			}
			if m := uvLockNameRe.FindStringSubmatch(trimmed); len(m) == 2 {
				pkgName = m[1]
				continue
			}
			if m := uvLockVersionRe.FindStringSubmatch(trimmed); len(m) == 2 {
				pkgVersion = m[1]
				if line.Type == diff.LineAddition {
					versionAdded = true
				}
			}
		}
		flush(1)
	}
}

func extractRequirementsTxtDeps(filePath string, hunks []diff.Hunk, add func(DependencyCandidate)) {
	for _, h := range hunks {
		for _, line := range h.Lines {
			if line.Type != diff.LineAddition {
				continue
			}
			trimmed := strings.TrimSpace(line.Content)
			if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, "-") {
				continue
			}
			if idx := strings.Index(trimmed, ";"); idx >= 0 {
				trimmed = strings.TrimSpace(trimmed[:idx])
			}
			if m := reqTxtExactPinRe.FindStringSubmatch(trimmed); len(m) == 3 {
				add(DependencyCandidate{
					Ecosystem: EcosystemPyPI, Name: m[1], Version: m[2],
					FilePath: filePath, LineNo: line.NewLineNo,
				})
			}
		}
	}
}
