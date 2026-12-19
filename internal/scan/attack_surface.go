package scan

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"go/parser"
	"go/printer"
	"go/token"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// AttackSurfaceLane enumerates the 5 canonical ScanDrix Secure v2 Attack Surface lanes.
type AttackSurfaceLane string

const (
	LaneInternetIngress AttackSurfaceLane = "internet_ingress"
	LaneAuthIdentity    AttackSurfaceLane = "auth_identity"
	LaneDataStores      AttackSurfaceLane = "data_stores"
	LaneEgressWebhooks  AttackSurfaceLane = "egress_webhooks"
	LaneBackgroundJobs  AttackSurfaceLane = "background_jobs"
)

// AttackSurfaceNode represents one discovered boundary node inside one of the 5 lanes.
type AttackSurfaceNode struct {
	NodeKey         string            `json:"nodeKey"`
	Lane            AttackSurfaceLane `json:"lane"`
	Label           string            `json:"label"`
	FilePath        string            `json:"filePath"`
	LineNumber      int               `json:"lineNumber"`
	HTTPMethod      string            `json:"httpMethod,omitempty"`
	RoutePattern    string            `json:"routePattern,omitempty"`
	Controls        []string          `json:"controls"`
	MissingControls []string          `json:"missingControls"`
	OutlierReason   string            `json:"outlierReason,omitempty"`
	IsOutlier       bool              `json:"isOutlier"`
	ASTHash         string            `json:"astHash"`
	FreshnessStatus string            `json:"freshnessStatus"` // verified | stale | unverified
	Metadata        map[string]any    `json:"metadata,omitempty"`
}

// AttackSurfaceEdge models a directional relationship across the 5-lane map.
type AttackSurfaceEdge struct {
	SourceKey string `json:"sourceKey"`
	TargetKey string `json:"targetKey"`
	EdgeKind  string `json:"edgeKind"` // authenticates | queries | calls_egress | dispatches
	Label     string `json:"label,omitempty"`
	Tainted   bool   `json:"tainted"`
}

// SecurityLearning models an isolated security suppression pinned by normalized ast_hash.
type SecurityLearning struct {
	ID                 string     `json:"id"`
	RepositoryID       string     `json:"repositoryId"`
	FindingFingerprint string     `json:"findingFingerprint"`
	RuleID             string     `json:"ruleId"`
	FilePath           string     `json:"filePath"`
	ASTHash            string     `json:"astHash"`
	Verdict            string     `json:"verdict"` // false_positive | accepted_risk | mitigated | compensating_control
	Status             string     `json:"status"`  // active | reopened_stale | expired
	Rationale          string     `json:"rationale"`
	Actor              string     `json:"actor"`
	ReopenedReason     string     `json:"reopenedReason,omitempty"`
	ReopenedAt         *time.Time `json:"reopenedAt,omitempty"`
}

// DeltaTrigger describes a file/node flagged for automated Delta re-verification after push drift.
type DeltaTrigger struct {
	NodeKey  string `json:"nodeKey"`
	FilePath string `json:"filePath"`
	OldHash  string `json:"oldHash"`
	NewHash  string `json:"newHash"`
	Reason   string `json:"reason"`
}

var (
	chiRouteLineRe  = regexp.MustCompile(`\b(r|router|mux|authGroup|[a-zA-Z][a-zA-Z0-9_]*Group)\.(Get|Post|Put|Patch|Delete)\(\s*"([^"]+)"`)
	tsRouteLineRe   = regexp.MustCompile(`(?i)\b(app|router|[a-zA-Z][a-zA-Z0-9_]*Router)\.(get|post|put|patch|delete)\(\s*['"]([^'"]+)['"]`)
	pyRouteLineRe   = regexp.MustCompile(`(?i)@(app|router)\.(get|post|put|patch|delete)\(\s*['"]([^'"]+)['"]`)
	middlewareUseRe = regexp.MustCompile(`\b([A-Za-z_][A-Za-z0-9_]*)\.(?:Use|use|With)\((.+)$`)
	controlTagRe    = []struct {
		Name string
		Re   *regexp.Regexp
	}{
		{Name: "rbac.RequirePolicy", Re: regexp.MustCompile(`RequirePolicy|CheckPermission|CheckSecurityTier`)},
		{Name: "auth_middleware", Re: regexp.MustCompile(`AuthService\.Middleware|RequireAuth|Depends\(get_current_user\)|authenticateRequest|sessionFromCookie`)},
		{Name: "step_up_auth", Re: regexp.MustCompile(`stepUpGuard|StepUp|auth_time`)},
		{Name: "rate_limit", Re: regexp.MustCompile(`RateLimit|TierRateLimit`)},
		{Name: "ssrf_guard", Re: regexp.MustCompile(`netguard|ValidateOutboundURL`)},
		{Name: "tenant_rls", Re: regexp.MustCompile(`ExecWithTenant|scandrix_current_tenant_id|FORCE ROW LEVEL SECURITY`)},
	}
)

type surfaceTargetCandidate struct {
	key      string
	filePath string
	dir      string
	stem     string
}

type scopeMiddleware struct {
	depth     int
	routerVar string
	controls  []string
}

// BuildAttackSurfaceGraph builds a 5-lane Attack Surface Map from repository source files
// and detects sibling-route missing-control outliers.
func BuildAttackSurfaceGraph(files []ScannedFile, taintFindings []ScanFinding) ([]AttackSurfaceNode, []AttackSurfaceEdge) {
	var nodes []AttackSurfaceNode
	var edges []AttackSurfaceEdge
	nodeByKey := make(map[string]int)

	addNode := func(n AttackSurfaceNode) {
		if _, exists := nodeByKey[n.NodeKey]; exists {
			return
		}
		nodeByKey[n.NodeKey] = len(nodes)
		nodes = append(nodes, n)
	}

	taintedFiles := make(map[string]bool)
	for _, tf := range taintFindings {
		if strings.HasPrefix(tf.RuleID, "taint.") || strings.Contains(strings.ToLower(tf.Title), "taint") {
			taintedFiles[tf.FilePath] = true
		}
	}

	contentByFile := make(map[string]string, len(files))
	for _, f := range files {
		if f.RelativePath != "" {
			contentByFile[f.RelativePath] = f.Content
		}
	}

	var authTargets []surfaceTargetCandidate
	var dataTargets []surfaceTargetCandidate
	var egressTargets []surfaceTargetCandidate
	var workerTargets []surfaceTargetCandidate

	makeCandidate := func(key, filePath string) surfaceTargetCandidate {
		slash := filepath.ToSlash(filePath)
		base := filepath.Base(slash)
		ext := filepath.Ext(base)
		return surfaceTargetCandidate{
			key:      key,
			filePath: slash,
			dir:      filepath.ToSlash(filepath.Dir(slash)),
			stem:     strings.TrimSuffix(base, ext),
		}
	}

	for _, f := range files {
		if strings.TrimSpace(f.Content) == "" || strings.HasSuffix(f.RelativePath, "_test.go") {
			continue
		}
		astHash := NormalizedASTHash(f.RelativePath, f.Content)
		lowerPath := strings.ToLower(f.RelativePath)
		controls := extractControls(f.Content)
		lines := strings.Split(f.Content, "\n")

		// Lane 1: Internet Ingress routes (inherit enclosing router/group middleware controls)
		routeFound := false
		var activeScopes []scopeMiddleware
		braceDepth := 0
		for i, raw := range lines {
			// Record middleware `.Use(...)` / `.With(...)` scopes active at current depth before updating depth on `}`
			if um := middlewareUseRe.FindStringSubmatch(raw); len(um) >= 3 && !strings.Contains(um[0], ".Get(") && !strings.Contains(um[0], ".Post(") && !strings.Contains(um[0], ".Put(") && !strings.Contains(um[0], ".Patch(") && !strings.Contains(um[0], ".Delete(") {
				mwCtrls := extractControls(um[2])
				if len(mwCtrls) > 0 {
					activeScopes = append(activeScopes, scopeMiddleware{
						depth:     braceDepth,
						routerVar: um[1],
						controls:  mwCtrls,
					})
				}
			}

			if routerVar, method, pat, ok := matchRouteCall(raw); ok {
				routeFound = true
				lineControls := extractRouteLineControls(lines, i)
				for _, sc := range activeScopes {
					if braceDepth >= sc.depth && (sc.routerVar == routerVar || sc.routerVar == "router" || sc.routerVar == "app") {
						lineControls = mergeControlLists(lineControls, sc.controls)
					}
				}
				if !fileHasMultipleRoutes(lines) && len(lineControls) == 0 {
					lineControls = append([]string{}, controls...)
				}
				key := fmt.Sprintf("ingress:%s:%s:%s", f.RelativePath, method, pat)
				addNode(AttackSurfaceNode{
					NodeKey:         key,
					Lane:            LaneInternetIngress,
					Label:           fmt.Sprintf("%s %s", method, pat),
					FilePath:        f.RelativePath,
					LineNumber:      i + 1,
					HTTPMethod:      method,
					RoutePattern:    pat,
					Controls:        lineControls,
					MissingControls: []string{},
					ASTHash:         astHash,
					FreshnessStatus: "verified",
				})
			}

			braceDepth += countSurfaceBraces(raw)
			if braceDepth < 0 {
				braceDepth = 0
			}
			// Pop scopes whose enclosing block just closed.
			kept := activeScopes[:0]
			for _, sc := range activeScopes {
				if braceDepth >= sc.depth {
					kept = append(kept, sc)
				}
			}
			activeScopes = kept
		}
		if !routeFound && (strings.Contains(lowerPath, "controller") || strings.Contains(lowerPath, "/api/") || strings.Contains(lowerPath, "handler")) {
			key := "ingress:module:" + f.RelativePath
			addNode(AttackSurfaceNode{
				NodeKey:         key,
				Lane:            LaneInternetIngress,
				Label:           filepath.Base(f.RelativePath),
				FilePath:        f.RelativePath,
				LineNumber:      1,
				Controls:        controls,
				MissingControls: []string{},
				ASTHash:         astHash,
				FreshnessStatus: "verified",
			})
		}

		// Lane 2: Auth & Identity plane
		if strings.Contains(lowerPath, "auth") || strings.Contains(lowerPath, "rbac") || strings.Contains(lowerPath, "sso") || strings.Contains(lowerPath, "scim") {
			key := "auth:" + f.RelativePath
			authTargets = append(authTargets, makeCandidate(key, f.RelativePath))
			addNode(AttackSurfaceNode{
				NodeKey:         key,
				Lane:            LaneAuthIdentity,
				Label:           filepath.Base(f.RelativePath),
				FilePath:        f.RelativePath,
				LineNumber:      1,
				Controls:        controls,
				MissingControls: []string{},
				ASTHash:         astHash,
				FreshnessStatus: "verified",
			})
		}

		// Lane 3: Data Stores
		if strings.Contains(lowerPath, "database") || strings.Contains(lowerPath, "repository") || strings.Contains(lowerPath, "store") || strings.Contains(lowerPath, "migrations/") {
			key := "data:" + f.RelativePath
			dataTargets = append(dataTargets, makeCandidate(key, f.RelativePath))
			addNode(AttackSurfaceNode{
				NodeKey:         key,
				Lane:            LaneDataStores,
				Label:           filepath.Base(f.RelativePath),
				FilePath:        f.RelativePath,
				LineNumber:      1,
				Controls:        controls,
				MissingControls: []string{},
				ASTHash:         astHash,
				FreshnessStatus: "verified",
			})
		}

		// Lane 4: Egress & Webhooks
		if strings.Contains(lowerPath, "webhook") || strings.Contains(lowerPath, "proxy") || strings.Contains(lowerPath, "egress") || strings.Contains(f.Content, "http.NewRequest") || strings.Contains(f.Content, "fetch(") {
			key := "egress:" + f.RelativePath
			egressTargets = append(egressTargets, makeCandidate(key, f.RelativePath))
			addNode(AttackSurfaceNode{
				NodeKey:         key,
				Lane:            LaneEgressWebhooks,
				Label:           filepath.Base(f.RelativePath),
				FilePath:        f.RelativePath,
				LineNumber:      1,
				Controls:        controls,
				MissingControls: []string{},
				ASTHash:         astHash,
				FreshnessStatus: "verified",
			})
		}

		// Lane 5: Background Jobs & Sandboxes
		if strings.Contains(lowerPath, "worker") || strings.Contains(lowerPath, "queue") || strings.Contains(lowerPath, "sandbox") || strings.Contains(lowerPath, "cron") || strings.Contains(lowerPath, "deep_scan_runner") {
			key := "job:" + f.RelativePath
			workerTargets = append(workerTargets, makeCandidate(key, f.RelativePath))
			addNode(AttackSurfaceNode{
				NodeKey:         key,
				Lane:            LaneBackgroundJobs,
				Label:           filepath.Base(f.RelativePath),
				FilePath:        f.RelativePath,
				LineNumber:      1,
				Controls:        controls,
				MissingControls: []string{},
				ASTHash:         astHash,
				FreshnessStatus: "verified",
			})
		}
	}

	sortTargetCandidates := func(list []surfaceTargetCandidate) {
		sort.Slice(list, func(i, j int) bool { return list[i].key < list[j].key })
	}
	sortTargetCandidates(authTargets)
	sortTargetCandidates(dataTargets)
	sortTargetCandidates(egressTargets)
	sortTargetCandidates(workerTargets)

	for _, n := range nodes {
		if n.Lane != LaneInternetIngress {
			continue
		}
		isTainted := taintedFiles[n.FilePath]
		srcContent := contentByFile[n.FilePath]
		if targetKey, ok := selectCrossLaneTarget(n.FilePath, srcContent, authTargets); ok {
			edges = append(edges, AttackSurfaceEdge{
				SourceKey: n.NodeKey,
				TargetKey: targetKey,
				EdgeKind:  "authenticates",
				Label:     "enforces policy",
			})
		}
		if targetKey, ok := selectCrossLaneTarget(n.FilePath, srcContent, dataTargets); ok {
			edges = append(edges, AttackSurfaceEdge{
				SourceKey: n.NodeKey,
				TargetKey: targetKey,
				EdgeKind:  "queries",
				Label:     "tenant SQL",
				Tainted:   isTainted,
			})
		}
		if len(egressTargets) > 0 && (strings.Contains(n.FilePath, "webhook") || strings.Contains(srcContent, "http.NewRequest") || strings.Contains(srcContent, "fetch(")) {
			if targetKey, ok := selectCrossLaneTarget(n.FilePath, srcContent, egressTargets); ok {
				edges = append(edges, AttackSurfaceEdge{
					SourceKey: n.NodeKey,
					TargetKey: targetKey,
					EdgeKind:  "calls_egress",
					Label:     "outbound call",
					Tainted:   isTainted,
				})
			}
		}
		if len(workerTargets) > 0 && (strings.Contains(n.RoutePattern, "scan") || strings.Contains(srcContent, "Dispatch") || strings.Contains(srcContent, "Submit")) {
			if targetKey, ok := selectCrossLaneTarget(n.FilePath, srcContent, workerTargets); ok {
				edges = append(edges, AttackSurfaceEdge{
					SourceKey: n.NodeKey,
					TargetKey: targetKey,
					EdgeKind:  "dispatches",
					Label:     "queues job",
				})
			}
		}
	}

	DetectSiblingRouteOutliers(nodes)
	return nodes, edges
}

func selectCrossLaneTarget(srcPath, srcContent string, candidates []surfaceTargetCandidate) (string, bool) {
	if len(candidates) == 0 {
		return "", false
	}
	srcDir := filepath.ToSlash(filepath.Dir(filepath.ToSlash(srcPath)))
	lowerContent := strings.ToLower(srcContent)
	bestIdx := 0
	bestScore := -1
	for i, cand := range candidates {
		score := 0
		if cand.dir != "" && cand.dir != "." && strings.Contains(lowerContent, strings.ToLower(cand.dir)) {
			score += 5
		}
		if cand.stem != "" && len(cand.stem) >= 3 && strings.Contains(lowerContent, strings.ToLower(cand.stem)) {
			score += 3
		}
		if cand.dir == srcDir {
			score += 2
		}
		if score > bestScore {
			bestScore = score
			bestIdx = i
		}
	}
	return candidates[bestIdx].key, true
}

func mergeControlLists(base, extra []string) []string {
	if len(extra) == 0 {
		return base
	}
	seen := make(map[string]bool, len(base)+len(extra))
	out := make([]string, 0, len(base)+len(extra))
	for _, c := range base {
		if !seen[c] {
			seen[c] = true
			out = append(out, c)
		}
	}
	for _, c := range extra {
		if !seen[c] {
			seen[c] = true
			out = append(out, c)
		}
	}
	return out
}

func countSurfaceBraces(line string) int {
	delta := 0
	var quote byte
	escaped := false
	for i := 0; i < len(line); i++ {
		ch := line[i]
		if quote != 0 {
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' && quote != '`' {
				escaped = true
				continue
			}
			if ch == quote {
				quote = 0
			}
			continue
		}
		if ch == '/' && i+1 < len(line) && line[i+1] == '/' {
			break
		}
		if ch == '"' || ch == '\'' || ch == '`' {
			quote = ch
			continue
		}
		if ch == '{' {
			delta++
		} else if ch == '}' {
			delta--
		}
	}
	return delta
}

// DetectSiblingRouteOutliers identifies internet_ingress routes inside the same directory/file/route-prefix
// that lack a security control enforced by >= 60% (and at least 2) of their sibling routes.
func DetectSiblingRouteOutliers(nodes []AttackSurfaceNode) {
	type groupKey struct {
		dir    string
		prefix string
	}
	groups := make(map[groupKey][]int)
	for i := range nodes {
		if nodes[i].Lane != LaneInternetIngress || nodes[i].RoutePattern == "" {
			continue
		}
		gk := groupKey{
			dir:    filepath.ToSlash(filepath.Dir(nodes[i].FilePath)),
			prefix: routeFirstSegment(nodes[i].RoutePattern),
		}
		groups[gk] = append(groups[gk], i)
	}

	for gk, idxs := range groups {
		if len(idxs) < 3 {
			continue
		}
		ctrlFreq := make(map[string]int)
		for _, idx := range idxs {
			seenCtrl := make(map[string]bool)
			for _, c := range nodes[idx].Controls {
				if !seenCtrl[c] {
					seenCtrl[c] = true
					ctrlFreq[c]++
				}
			}
		}
		var majorityControls []string
		for ctrl, count := range ctrlFreq {
			if count >= 2 && float64(count)/float64(len(idxs)) >= 0.6 {
				majorityControls = append(majorityControls, ctrl)
			}
		}
		if len(majorityControls) == 0 {
			continue
		}
		sort.Strings(majorityControls)

		for _, idx := range idxs {
			has := make(map[string]bool, len(nodes[idx].Controls))
			for _, c := range nodes[idx].Controls {
				has[c] = true
			}
			var missing []string
			for _, req := range majorityControls {
				if !has[req] {
					missing = append(missing, req)
				}
			}
			if len(missing) > 0 {
				nodes[idx].IsOutlier = true
				nodes[idx].MissingControls = missing
				nodes[idx].OutlierReason = fmt.Sprintf(
					"Sibling route outlier in %s/%s: %d/%d siblings enforce [%s], omitted here",
					gk.dir, gk.prefix, ctrlFreq[missing[0]], len(idxs), strings.Join(missing, ", "),
				)
			}
		}
	}
}

// NormalizedASTHash computes a comment- and formatting-insensitive hash so cosmetic edits
// do not cause false staleness while semantic logic edits reliably flip verified -> stale.
func NormalizedASTHash(filePath, content string) string {
	ext := strings.ToLower(filepath.Ext(filePath))
	if ext == ".go" {
		fset := token.NewFileSet()
		if fileAST, err := parser.ParseFile(fset, filePath, content, 0); err == nil {
			fileAST.Comments = nil
			var b strings.Builder
			if pErr := printer.Fprint(&b, fset, fileAST); pErr == nil {
				norm := strings.Join(strings.Fields(b.String()), " ")
				sum := sha256.Sum256([]byte(norm))
				return hex.EncodeToString(sum[:16])
			}
		}
	}
	// Language-agnostic comment + whitespace normalization fallback for TS/JS/Python/etc.
	stripped := stripBlockAndLineComments(content)
	norm := strings.Join(strings.Fields(stripped), " ")
	sum := sha256.Sum256([]byte(norm))
	return hex.EncodeToString(sum[:16])
}

// EvaluateNodeAndLearningDrift detects post-push AST hash drift across nodes & security learnings,
// flagging changed nodes as `stale`, producing DeltaTriggers, and reopening affected learnings.
func EvaluateNodeAndLearningDrift(
	existingNodes []AttackSurfaceNode,
	existingLearnings []SecurityLearning,
	pushedFileASTHashes map[string]string,
) ([]AttackSurfaceNode, []SecurityLearning, []DeltaTrigger) {
	now := time.Now().UTC()
	var staleNodes []AttackSurfaceNode
	var triggers []DeltaTrigger
	for _, n := range existingNodes {
		newHash, touched := pushedFileASTHashes[filepath.ToSlash(n.FilePath)]
		if !touched || newHash == "" || newHash == n.ASTHash {
			continue
		}
		if n.FreshnessStatus == "verified" {
			triggers = append(triggers, DeltaTrigger{
				NodeKey:  n.NodeKey,
				FilePath: n.FilePath,
				OldHash:  n.ASTHash,
				NewHash:  newHash,
				Reason:   "Post-push normalized AST drift invalidated verified node",
			})
		}
		n.FreshnessStatus = "stale"
		n.ASTHash = newHash
		staleNodes = append(staleNodes, n)
	}

	var reopenedLearnings []SecurityLearning
	for _, l := range existingLearnings {
		newHash, touched := pushedFileASTHashes[filepath.ToSlash(l.FilePath)]
		if !touched || newHash == "" || newHash == l.ASTHash || l.Status != "active" {
			continue
		}
		l.Status = "reopened_stale"
		l.ReopenedReason = fmt.Sprintf("Normalized ast_hash changed from %s to %s on push", l.ASTHash, newHash)
		l.ASTHash = newHash
		l.ReopenedAt = &now
		reopenedLearnings = append(reopenedLearnings, l)
	}

	return staleNodes, reopenedLearnings, triggers
}

func matchRouteCall(line string) (string, string, string, bool) {
	if m := chiRouteLineRe.FindStringSubmatch(line); len(m) == 4 {
		return m[1], strings.ToUpper(m[2]), m[3], true
	}
	if m := tsRouteLineRe.FindStringSubmatch(line); len(m) == 4 {
		return m[1], strings.ToUpper(m[2]), m[3], true
	}
	if m := pyRouteLineRe.FindStringSubmatch(line); len(m) == 4 {
		return m[1], strings.ToUpper(m[2]), m[3], true
	}
	return "", "", "", false
}

func matchRouteLine(line string) (string, string, bool) {
	_, method, pat, ok := matchRouteCall(line)
	return method, pat, ok
}

func extractControls(snippet string) []string {
	var out []string
	for _, spec := range controlTagRe {
		if spec.Re.MatchString(snippet) {
			out = append(out, spec.Name)
		}
	}
	return out
}

func fileHasMultipleRoutes(lines []string) bool {
	count := 0
	for _, l := range lines {
		if _, _, ok := matchRouteLine(l); ok {
			count++
			if count >= 2 {
				return true
			}
		}
	}
	return false
}

func extractRouteLineControls(lines []string, idx int) []string {
	var parts []string
	parts = append(parts, lines[idx])
	// Include immediate non-route decorator/chain line above (e.g. Go `.With(...)` or Python decorator)
	if idx > 0 {
		prev := strings.TrimSpace(lines[idx-1])
		if _, _, isRoute := matchRouteLine(prev); !isRoute {
			if strings.HasPrefix(prev, "@") || strings.Contains(prev, ".With(") || strings.Contains(prev, ".Use(") {
				parts = append(parts, prev)
			}
		}
	}
	return extractControls(strings.Join(parts, "\n"))
}

func routeFirstSegment(pattern string) string {
	trimmed := strings.Trim(strings.TrimSpace(pattern), "/")
	if trimmed == "" {
		return "root"
	}
	parts := strings.Split(trimmed, "/")
	return parts[0]
}

// stripBlockAndLineComments removes //, #, and /* */ comments while preserving string literals intact
// so URLs or `#` inside quoted constants are never corrupted when computing AST hashes.
func stripBlockAndLineComments(src string) string {
	var b strings.Builder
	b.Grow(len(src))
	var quote byte
	escaped := false
	inBlock := false
	inLine := false

	for i := 0; i < len(src); i++ {
		ch := src[i]
		if inBlock {
			if ch == '*' && i+1 < len(src) && src[i+1] == '/' {
				inBlock = false
				i++
				b.WriteByte(' ')
			}
			continue
		}
		if inLine {
			if ch == '\n' {
				inLine = false
				b.WriteByte('\n')
			}
			continue
		}
		if quote != 0 {
			b.WriteByte(ch)
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' && quote != '`' {
				escaped = true
				continue
			}
			if ch == quote {
				quote = 0
			}
			continue
		}
		if ch == '/' && i+1 < len(src) {
			if src[i+1] == '*' {
				inBlock = true
				i++
				b.WriteByte(' ')
				continue
			}
			if src[i+1] == '/' {
				inLine = true
				i++
				b.WriteByte(' ')
				continue
			}
		}
		if ch == '#' && (i == 0 || src[i-1] == ' ' || src[i-1] == '\t' || src[i-1] == '\n' || src[i-1] == '\r') {
			inLine = true
			b.WriteByte(' ')
			continue
		}
		if ch == '"' || ch == '\'' || ch == '`' {
			quote = ch
		}
		b.WriteByte(ch)
	}
	return b.String()
}
