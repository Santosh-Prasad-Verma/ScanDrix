package archreview

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/review/diff"
	"github.com/scandrix/backend/internal/review/knowledge"
	"github.com/scandrix/backend/pkg/models"
)

var (
	authPathRe   = regexp.MustCompile(`(?i)(auth|oauth|jwt|session|rbac|acl|perm|policy|sso|scim|login|step.?up|middleware|guard)`)
	authCodeRe   = regexp.MustCompile(`(?i)(RequirePolicy|VerifyToken|CheckPermission|bcrypt|argon2|hmac|ValidateSignature|SetCookie|csrf|step.?up|bearer)`)
	sqlPathRe    = regexp.MustCompile(`(?i)(migrations?/|database/|repository|repo\.go|store\.go|prisma|schema\.sql|drizzle|sql)`)
	sqlCodeRe    = regexp.MustCompile(`(?i)(ROW\s+LEVEL\s+SECURITY|SELECT\s+.+\s+FROM|INSERT\s+INTO|UPDATE\s+.+\s+SET|DELETE\s+FROM|ExecWithTenant|tx\.Exec|db\.Query)`)
	cryptoPathRe = regexp.MustCompile(`(?i)(kms|crypto|cipher|secret|token|vault|signing|attest|key|cert|tls)`)
	cryptoCodeRe = regexp.MustCompile(`(?i)(ed25519|aes\.|cipher\.NewGCM|PRIVATE\s+KEY|pkcs|x509|sha512|hmac\.New|kms|secret)`)
	netPathRe    = regexp.MustCompile(`(?i)(controller|router|route|handler|webhook|proxy|sandbox|egress|ingress|api/|v1/)`)
	netCodeRe    = regexp.MustCompile(`(?i)(http\.NewRequest|fetch\(|exec\.Command|net\.Dial|Chi\.|HandleFunc|Post\(|Get\(|Put\(|Delete\(|CORS|Origin)`)
	goImportRe   = regexp.MustCompile(`"([a-zA-Z0-9_.\-/]+)"`)
)

// Evaluate runs Stage 1 Material Signal gating, constructs the Security Architecture Triad,
// evaluates reviews.security_risk_instructions, and calculates the snapshot-pinned Blast Radius Graph.
func Evaluate(in AnalyzeInput) (*ArchReviewReport, *BlastRadiusGraph) {
	now := time.Now().UTC()
	snapshotHash := computeSnapshotHash(in)

	signals := detectMaterialSignals(in.Patches, in.Findings, in.SecurityRiskInstructions)
	report := &ArchReviewReport{
		ID:                    uuid.New(),
		WorkspaceID:           in.WorkspaceID,
		ReviewID:              in.ReviewID,
		RepositoryID:          in.RepositoryID,
		RepoNamespace:         strings.TrimSpace(in.RepoNamespace),
		PullNumber:            in.PullNumber,
		HeadSHA:               strings.TrimSpace(in.HeadSHA),
		SnapshotHash:          snapshotHash,
		Stage1Triggered:       len(signals) > 0,
		Stage1Signals:         signals,
		InstructionsText:      strings.TrimSpace(in.SecurityRiskInstructions),
		MaxSecurityRisk:       RiskLow,
		TrustBoundaries:       []TrustBoundary{},
		DataFlowsAssets:       []DataFlowAsset{},
		AttackVectorsControls: []AttackVectorControl{},
		Status:                "completed",
		CreatedAt:             now,
		UpdatedAt:             now,
	}

	blast := buildBlastRadius(in, snapshotHash, signals, now)

	if len(signals) == 0 {
		report.Status = "skipped"
		report.MaxSecurityRisk = RiskSkipped
		report.SkipReason = "Stage 1 gate skipped: no material security, auth, persistence, crypto, egress, or policy instruction signals in diff"
		report.WalkthroughMarkdown = formatWalkthroughMarkdown(report, blast)
		return report, blast
	}

	report.TrustBoundaries = synthesizeTrustBoundaries(in.Patches, signals)
	report.DataFlowsAssets = synthesizeDataFlows(in.Patches, signals)
	vectors, instrRisk := synthesizeAttackVectors(in.Patches, in.Findings, signals, in.SecurityRiskInstructions)
	report.AttackVectorsControls = vectors
	report.MaxSecurityRisk = computeMaxSecurityRisk(in.Findings, vectors, instrRisk, blast)
	report.WalkthroughMarkdown = formatWalkthroughMarkdown(report, blast)
	return report, blast
}

func computeSnapshotHash(in AnalyzeInput) string {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%s|%d|%s|%s\n", strings.TrimSpace(in.RepoNamespace), in.PullNumber, strings.TrimSpace(in.HeadSHA), strings.TrimSpace(in.SecurityRiskInstructions))
	paths := make([]string, 0, len(in.Patches))
	byPath := make(map[string]*diff.FilePatch, len(in.Patches))
	for _, p := range in.Patches {
		if p == nil {
			continue
		}
		path := p.NewPath
		if path == "" {
			path = p.OldPath
		}
		path = filepath.ToSlash(filepath.Clean(path))
		paths = append(paths, path)
		byPath[path] = p
	}
	sort.Strings(paths)
	for _, p := range paths {
		fp := byPath[p]
		_, _ = fmt.Fprintf(h, "%s:+%d:-%d:new=%t:del=%t\n", p, fp.Additions, fp.Deletions, fp.IsNew, fp.IsDeleted)
		for _, hk := range fp.Hunks {
			_, _ = fmt.Fprintf(h, "@%d,%d->%d,%d\n", hk.OldStart, hk.OldLines, hk.NewStart, hk.NewLines)
			for _, ln := range hk.Lines {
				if ln.Type != diff.LineContext {
					_, _ = fmt.Fprintf(h, "%d:%s\n", ln.NewLineNo, ln.Content)
				}
			}
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

func detectMaterialSignals(patches []*diff.FilePatch, findings []models.CodeFinding, instructions string) []MaterialSignal {
	var signals []MaterialSignal
	seen := make(map[string]bool)
	addSignal := func(cat, file string, line int, detail string) {
		key := fmt.Sprintf("%s|%s", cat, file)
		if seen[key] {
			return
		}
		seen[key] = true
		signals = append(signals, MaterialSignal{
			Category: cat,
			FilePath: file,
			Line:     line,
			Detail:   detail,
		})
	}

	instrTokens := extractInstructionFocusTokens(instructions)

	for _, p := range patches {
		if p == nil || p.IsBinary {
			continue
		}
		file := filepath.ToSlash(filepath.Clean(firstNonEmpty(p.NewPath, p.OldPath)))
		if isNonSecurityAssetFile(file) {
			continue
		}
		if authPathRe.MatchString(file) {
			addSignal("auth_identity", file, 1, "Auth / RBAC / session boundary file modified")
		}
		if sqlPathRe.MatchString(file) {
			addSignal("data_persistence_sql", file, 1, "Database schema, query, or tenant isolation store modified")
		}
		if cryptoPathRe.MatchString(file) {
			addSignal("crypto_secrets", file, 1, "Cryptographic signing, KMS, or credential module modified")
		}
		if netPathRe.MatchString(file) {
			addSignal("network_egress_ingress", file, 1, "HTTP ingress controller, webhook, proxy, or sandbox route modified")
		}
		for _, tok := range instrTokens {
			if strings.Contains(strings.ToLower(file), tok) {
				addSignal("security_instructions", file, 1, fmt.Sprintf("Matched reviews.security_risk_instructions focus token %q", tok))
			}
		}

		for _, hk := range p.Hunks {
			for _, ln := range hk.Lines {
				if ln.Type != diff.LineAddition {
					continue
				}
				switch {
				case authCodeRe.MatchString(ln.Content):
					addSignal("auth_identity", file, ln.NewLineNo, "Authorization / credential / token verification logic added")
				case sqlCodeRe.MatchString(ln.Content):
					addSignal("data_persistence_sql", file, ln.NewLineNo, "Direct SQL or RLS database call modified")
				case cryptoCodeRe.MatchString(ln.Content):
					addSignal("crypto_secrets", file, ln.NewLineNo, "Cryptographic key, cipher, or secret material touched")
				case netCodeRe.MatchString(ln.Content):
					addSignal("network_egress_ingress", file, ln.NewLineNo, "Network transport, subprocess, or route handler added")
				}
			}
		}
	}

	for _, f := range findings {
		sev := strings.ToLower(strings.TrimSpace(string(f.Severity)))
		cat := strings.ToLower(strings.TrimSpace(f.Category))
		if sev == "critical" || sev == "high" || strings.Contains(cat, "sec") || strings.Contains(cat, "auth") || strings.Contains(cat, "inject") {
			addSignal("finding_trigger", filepath.ToSlash(f.FilePath), f.StartLine, fmt.Sprintf("Static/AI finding (%s): %s", sev, f.Title))
		}
	}

	sort.Slice(signals, func(i, j int) bool {
		if signals[i].Category != signals[j].Category {
			return signals[i].Category < signals[j].Category
		}
		return signals[i].FilePath < signals[j].FilePath
	})
	return signals
}

func isNonSecurityAssetFile(path string) bool {
	lower := strings.ToLower(path)
	ext := filepath.Ext(lower)
	switch ext {
	case ".md", ".mdx", ".txt", ".css", ".scss", ".png", ".jpg", ".jpeg", ".gif", ".svg", ".ico", ".woff", ".woff2":
		return true
	}
	return strings.HasPrefix(lower, "docs/") && (ext == ".md" || ext == ".mdx")
}

func extractInstructionFocusTokens(instructions string) []string {
	lower := strings.ToLower(instructions)
	if strings.TrimSpace(lower) == "" {
		return nil
	}
	candidates := []string{"payment", "billing", "stripe", "razorpay", "auth", "oauth", "rbac", "admin", "kms", "webhook", "sql", "migration", "sandbox", "mcp", "internal/security", "internal/api"}
	var out []string
	for _, c := range candidates {
		if strings.Contains(lower, c) {
			out = append(out, c)
		}
	}
	return out
}

func synthesizeTrustBoundaries(patches []*diff.FilePatch, signals []MaterialSignal) []TrustBoundary {
	byCat := make(map[string][]string)
	for _, s := range signals {
		byCat[s.Category] = append(byCat[s.Category], s.FilePath)
	}
	var out []TrustBoundary
	if files := uniqueSorted(byCat["network_egress_ingress"]); len(files) > 0 {
		out = append(out, TrustBoundary{
			ID:            "tb-ingress",
			Name:          "HTTP / API Ingress & Egress Boundary",
			BoundaryKind:  "network_perimeter",
			AuthMechanism: inferAuthMechanism(patches, files),
			AffectedFiles: files,
			Status:        boundaryStatusForFiles(patches, files, "RequirePolicy|Middleware|hmac|Signature"),
		})
	}
	if files := uniqueSorted(byCat["auth_identity"]); len(files) > 0 {
		out = append(out, TrustBoundary{
			ID:            "tb-identity",
			Name:          "Authentication, Session & RBAC Policy Boundary",
			BoundaryKind:  "identity_control_plane",
			AuthMechanism: inferAuthMechanism(patches, files),
			AffectedFiles: files,
			Status:        "review_required",
		})
	}
	if files := uniqueSorted(byCat["data_persistence_sql"]); len(files) > 0 {
		out = append(out, TrustBoundary{
			ID:            "tb-tenant-data",
			Name:          "PostgreSQL Multi-Tenant RLS Boundary",
			BoundaryKind:  "data_store_isolation",
			AuthMechanism: "ExecWithTenant / FORCE ROW LEVEL SECURITY",
			AffectedFiles: files,
			Status:        boundaryStatusForFiles(patches, files, "ExecWithTenant|FORCE ROW LEVEL SECURITY|scandrix_current_tenant_id"),
		})
	}
	if files := uniqueSorted(byCat["crypto_secrets"]); len(files) > 0 {
		out = append(out, TrustBoundary{
			ID:            "tb-crypto",
			Name:          "Key Management, Signing & Secret Handling Boundary",
			BoundaryKind:  "cryptographic_trust",
			AuthMechanism: "Env/KMS runtime key resolution + Ed25519/AES-GCM",
			AffectedFiles: files,
			Status:        "review_required",
		})
	}
	return out
}

func synthesizeDataFlows(patches []*diff.FilePatch, signals []MaterialSignal) []DataFlowAsset {
	var out []DataFlowAsset
	seen := make(map[string]bool)
	for _, s := range signals {
		if seen[s.FilePath] {
			continue
		}
		seen[s.FilePath] = true
		asset := "Application state & API payload"
		sens := "internal"
		sink := s.FilePath
		protections := []string{"Parameterized SQL / schema validation"}
		switch s.Category {
		case "crypto_secrets":
			asset = "Cryptographic keys, tokens, or signed attestations"
			sens = "restricted"
			protections = []string{"Secret redaction", "Env/KMS isolation"}
		case "auth_identity":
			asset = "Session credentials, JWT claims & RBAC roles"
			sens = "restricted"
			protections = []string{"PolicyEngine role matrix", "Server-side session verification"}
		case "data_persistence_sql":
			asset = "Tenant database records"
			sens = "confidential"
			sink = "PostgreSQL (Neon)"
			protections = []string{"ExecWithTenant", "FORCE ROW LEVEL SECURITY"}
		case "network_egress_ingress":
			asset = "External HTTP request / webhook / subprocess I/O"
			sens = "confidential"
			protections = []string{"netguard SSRF check", "Auth & RBAC middleware"}
		}
		out = append(out, DataFlowAsset{
			ID:          fmt.Sprintf("df-%d", len(out)+1),
			Asset:       asset,
			Sensitivity: sens,
			SourcePath:  s.FilePath,
			SinkPath:    sink,
			Protections: protections,
		})
	}
	_ = patches
	return out
}

func synthesizeAttackVectors(
	patches []*diff.FilePatch,
	findings []models.CodeFinding,
	signals []MaterialSignal,
	instructions string,
) ([]AttackVectorControl, RiskLevel) {
	var out []AttackVectorControl
	instrRisk := RiskLow
	lowerInstr := strings.ToLower(instructions)
	tokens := extractInstructionFocusTokens(instructions)

	for _, f := range findings {
		sev := normalizeRisk(string(f.Severity))
		out = append(out, AttackVectorControl{
			ID:              fmt.Sprintf("av-f-%d", len(out)+1),
			Vector:          f.Title,
			Severity:        sev,
			AffectedFiles:   []string{filepath.ToSlash(f.FilePath)},
			ExistingControl: "Flagged by ScanDrix review pipeline",
			MissingControl:  firstNonEmpty(f.Remediation, "Remediation required prior to merge"),
		})
	}

	for _, s := range signals {
		if s.Category == "finding_trigger" {
			continue
		}
		hit := ""
		sev := RiskMedium
		for _, tok := range tokens {
			if strings.Contains(strings.ToLower(s.FilePath), tok) {
				hit = fmt.Sprintf("Policy instruction match (%s)", tok)
				switch {
				case strings.Contains(lowerInstr, "critical"):
					sev = RiskCritical
				case strings.Contains(lowerInstr, "high"):
					sev = RiskHigh
				default:
					sev = RiskHigh
				}
				if riskSeverityRank(sev) > riskSeverityRank(instrRisk) {
					instrRisk = sev
				}
				break
			}
		}
		missing := ""
		existing := "Standard review checks"
		if s.Category == "data_persistence_sql" && boundaryStatusForFiles(patches, []string{s.FilePath}, "ExecWithTenant|FORCE ROW LEVEL SECURITY|WHERE workspace_id") != "enforced" {
			existing = "SQL query path modified"
			missing = "Verify tenant scoping via ExecWithTenant / FORCE RLS"
			if riskSeverityRank(RiskHigh) > riskSeverityRank(sev) {
				sev = RiskHigh
			}
		}
		out = append(out, AttackVectorControl{
			ID:              fmt.Sprintf("av-s-%d", len(out)+1),
			Vector:          fmt.Sprintf("%s: %s", s.Category, s.Detail),
			Severity:        sev,
			AffectedFiles:   []string{s.FilePath},
			ExistingControl: existing,
			MissingControl:  missing,
			InstructionHit:  hit,
		})
	}
	return out, instrRisk
}

func computeMaxSecurityRisk(
	findings []models.CodeFinding,
	vectors []AttackVectorControl,
	instrRisk RiskLevel,
	blast *BlastRadiusGraph,
) RiskLevel {
	best := instrRisk
	for _, f := range findings {
		r := normalizeRisk(string(f.Severity))
		if riskSeverityRank(r) > riskSeverityRank(best) {
			best = r
		}
	}
	for _, v := range vectors {
		if riskSeverityRank(v.Severity) > riskSeverityRank(best) {
			best = v.Severity
		}
	}
	if blast != nil && blast.Tier1DownstreamCount+blast.Tier2DownstreamCount >= 8 && riskSeverityRank(RiskHigh) > riskSeverityRank(best) {
		best = RiskHigh
	}
	return best
}

func buildBlastRadius(in AnalyzeInput, snapshotHash string, signals []MaterialSignal, now time.Time) *BlastRadiusGraph {
	changed := make([]string, 0, len(in.Patches))
	signalByFile := make(map[string]string)
	for _, s := range signals {
		if signalByFile[s.FilePath] == "" {
			signalByFile[s.FilePath] = s.Category
		}
	}
	lineRanges := make(map[string][][2]int)
	for _, p := range in.Patches {
		if p == nil {
			continue
		}
		fp := filepath.ToSlash(filepath.Clean(firstNonEmpty(p.NewPath, p.OldPath)))
		if fp == "" || fp == "." {
			continue
		}
		changed = append(changed, fp)
		for _, hk := range p.Hunks {
			end := hk.NewStart + maxInt(hk.NewLines-1, 0)
			lineRanges[fp] = append(lineRanges[fp], [2]int{hk.NewStart, end})
		}
	}
	changed = uniqueSorted(changed)

	nodes := make([]BlastRadiusNode, 0, len(changed))
	edges := make([]BlastRadiusEdge, 0)
	var score float64
	directCount := len(changed)
	tier1Count := 0
	tier2Count := 0

	if in.SymbolIndex != nil && in.CallGraph != nil {
		calc := knowledge.NewBlastRadiusCalculator()
		kr := calc.CalculateBlastRadius(changed, lineRanges, in.SymbolIndex, in.CallGraph)
		score = kr.ImpactScore
		tier1Count = len(kr.Tier1ImpactedFiles)
		tier2Count = len(kr.Tier2ImpactedFiles)

		seenNode := make(map[string]bool)
		for _, f := range kr.DirectlyModifiedFiles {
			seenNode[f] = true
			nodes = append(nodes, BlastRadiusNode{
				ID:             f,
				Path:           f,
				Tier:           "direct",
				Role:           "modified",
				Symbols:        kr.DirectlyModifiedSymbols,
				SecuritySignal: signalByFile[f],
			})
		}
		for _, f := range kr.Tier1ImpactedFiles {
			if seenNode[f] {
				continue
			}
			seenNode[f] = true
			nodes = append(nodes, BlastRadiusNode{
				ID:             f,
				Path:           f,
				Tier:           "tier1",
				Role:           "caller",
				Symbols:        kr.Tier1ImpactedSymbols,
				SecuritySignal: signalByFile[f],
			})
		}
		for _, f := range kr.Tier2ImpactedFiles {
			if seenNode[f] {
				continue
			}
			seenNode[f] = true
			nodes = append(nodes, BlastRadiusNode{
				ID:   f,
				Path: f,
				Tier: "tier2",
				Role: "downstream",
			})
		}
		edgeSeen := make(map[string]bool)
		for _, sym := range kr.DirectlyModifiedSymbols {
			for _, e := range in.CallGraph.GetCallers(sym) {
				if e.CallerFile == "" || e.CalleeFile == "" {
					continue
				}
				k := e.CallerFile + "->" + e.CalleeFile + ":" + e.CalleeName
				if edgeSeen[k] {
					continue
				}
				edgeSeen[k] = true
				edges = append(edges, BlastRadiusEdge{
					From:   e.CallerFile,
					To:     e.CalleeFile,
					Symbol: e.CalleeName,
					Kind:   "call",
				})
			}
		}
	} else {
		// Derive direct nodes & diff-visible package/import edges when repo-wide graph isn't mounted yet.
		pkgNodeMap := make(map[string]bool)
		for _, f := range changed {
			nodes = append(nodes, BlastRadiusNode{
				ID:             f,
				Path:           f,
				Tier:           "direct",
				Role:           "modified",
				SecuritySignal: signalByFile[f],
			})
		}
		for _, p := range in.Patches {
			if p == nil {
				continue
			}
			fromPath := filepath.ToSlash(filepath.Clean(firstNonEmpty(p.NewPath, p.OldPath)))
			for _, hk := range p.Hunks {
				for _, ln := range hk.Lines {
					if ln.Type == diff.LineDeletion {
						continue
					}
					if m := goImportRe.FindStringSubmatch(ln.Content); len(m) == 2 && strings.Contains(m[1], "/internal/") {
						target := "pkg:" + m[1]
						if !pkgNodeMap[target] {
							pkgNodeMap[target] = true
							tier1Count++
							nodes = append(nodes, BlastRadiusNode{
								ID:   target,
								Path: m[1],
								Tier: "tier1",
								Role: "downstream",
							})
						}
						edges = append(edges, BlastRadiusEdge{
							From:   fromPath,
							To:     target,
							Symbol: filepath.Base(m[1]),
							Kind:   "import",
						})
					}
				}
			}
		}
		score = float64(directCount)*0.04 + float64(tier1Count)*0.12 + float64(len(signals))*0.18
		if score > 1.0 {
			score = 1.0
		}
	}

	summary := fmt.Sprintf("Direct files: %d, Tier-1 callers/imports: %d, Tier-2 downstream: %d (snapshot %s)",
		directCount, tier1Count, tier2Count, shortPrefix(snapshotHash, 12))

	return &BlastRadiusGraph{
		ID:                   uuid.New(),
		WorkspaceID:          in.WorkspaceID,
		ReviewID:             in.ReviewID,
		RepositoryID:         in.RepositoryID,
		RepoNamespace:        strings.TrimSpace(in.RepoNamespace),
		PullNumber:           in.PullNumber,
		HeadSHA:              strings.TrimSpace(in.HeadSHA),
		SnapshotHash:         snapshotHash,
		DirectImpactCount:    directCount,
		Tier1DownstreamCount: tier1Count,
		Tier2DownstreamCount: tier2Count,
		RiskScore:            &score,
		Nodes:                nodes,
		Edges:                edges,
		ImpactSummary:        summary,
		CreatedAt:            now,
		UpdatedAt:            now,
	}
}

func formatWalkthroughMarkdown(report *ArchReviewReport, blast *BlastRadiusGraph) string {
	var b strings.Builder
	b.WriteString("### Security Architecture Review & Blast Radius\n\n")
	if !report.Stage1Triggered {
		b.WriteString(fmt.Sprintf("- **Stage 1 Gate:** Skipped (`%s`)\n", report.SkipReason))
	} else {
		b.WriteString(fmt.Sprintf("- **Max Security Risk:** `%s` (Snapshot `%s`)\n", report.MaxSecurityRisk, shortPrefix(report.SnapshotHash, 12)))
		b.WriteString(fmt.Sprintf("- **Triad Coverage:** %d trust boundaries, %d sensitive data flows, %d attack vector controls\n",
			len(report.TrustBoundaries), len(report.DataFlowsAssets), len(report.AttackVectorsControls)))
	}
	if blast != nil {
		b.WriteString(fmt.Sprintf("- **Blast Radius:** %s\n", blast.ImpactSummary))
	}
	if len(report.TrustBoundaries) > 0 {
		b.WriteString("\n| Trust Boundary | Auth / Isolation | Status |\n|---|---|---|\n")
		for _, tb := range report.TrustBoundaries {
			b.WriteString(fmt.Sprintf("| %s | %s | `%s` |\n", tb.Name, tb.AuthMechanism, tb.Status))
		}
	}
	return b.String()
}

func inferAuthMechanism(patches []*diff.FilePatch, files []string) string {
	set := make(map[string]bool, len(files))
	for _, f := range files {
		set[f] = true
	}
	for _, p := range patches {
		if p == nil {
			continue
		}
		fp := filepath.ToSlash(filepath.Clean(firstNonEmpty(p.NewPath, p.OldPath)))
		if !set[fp] {
			continue
		}
		for _, hk := range p.Hunks {
			for _, ln := range hk.Lines {
				if strings.Contains(ln.Content, "RequirePolicy") {
					return "rbac.RequirePolicy"
				}
				if strings.Contains(ln.Content, "StepUp") || strings.Contains(ln.Content, "auth_time") {
					return "Step-Up Auth + RBAC"
				}
			}
		}
	}
	return "Session / Token / RBAC check"
}

func boundaryStatusForFiles(patches []*diff.FilePatch, files []string, pattern string) string {
	re := regexp.MustCompile(pattern)
	set := make(map[string]bool, len(files))
	for _, f := range files {
		set[f] = true
	}
	for _, p := range patches {
		if p == nil {
			continue
		}
		fp := filepath.ToSlash(filepath.Clean(firstNonEmpty(p.NewPath, p.OldPath)))
		if !set[fp] {
			continue
		}
		for _, hk := range p.Hunks {
			for _, ln := range hk.Lines {
				if ln.Type != diff.LineDeletion && re.MatchString(ln.Content) {
					return "enforced"
				}
			}
		}
	}
	return "review_required"
}

func normalizeRisk(sev string) RiskLevel {
	switch strings.ToLower(strings.TrimSpace(sev)) {
	case "critical":
		return RiskCritical
	case "high":
		return RiskHigh
	case "medium", "warning":
		return RiskMedium
	default:
		return RiskLow
	}
}

func riskSeverityRank(r RiskLevel) int {
	switch r {
	case RiskCritical:
		return 4
	case RiskHigh:
		return 3
	case RiskMedium:
		return 2
	case RiskLow:
		return 1
	default:
		return 0
	}
}

func uniqueSorted(items []string) []string {
	seen := make(map[string]bool, len(items))
	out := make([]string, 0, len(items))
	for _, it := range items {
		it = strings.TrimSpace(it)
		if it == "" || seen[it] {
			continue
		}
		seen[it] = true
		out = append(out, it)
	}
	sort.Strings(out)
	return out
}

func firstNonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}

func shortPrefix(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
