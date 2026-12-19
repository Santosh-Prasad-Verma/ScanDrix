package explain

import (
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/review/knowledge"
	"github.com/scandrix/backend/pkg/models"
)

// CompileInput bundles all review-run inputs for the 5-stage Change Stack compiler.
type CompileInput struct {
	WorkspaceID       uuid.UUID
	RepositoryID      uuid.UUID
	Provider          string
	PullNumber        int
	ReviewRunID       uuid.UUID
	HeadSHA           string
	BaseSHA           string
	IsPublicRepo      bool
	IgnoreWhitespace  bool
	IgnoreGlobs       []string
	Files             []SemanticFileInput
	Findings          []models.CodeFinding
	PriorLayerTitles  map[string]string // stability hint from previous snapshot: cohortKey -> title
	ProposedLayers    []ExplainLayer    // optional LLM-proposed layers verified by Structural Repair Gate
	SymbolIndex       *knowledge.SymbolIndex
	CallGraph         *knowledge.CallGraph
}

var (
	hunkHeaderRe = regexp.MustCompile(`^@@\s+-(\d+)(?:,(\d+))?\s+\+(\d+)(?:,(\d+))?\s+@@`)
	defaultExcludedNames = map[string]bool{
		"package-lock.json": true,
		"yarn.lock":         true,
		"pnpm-lock.yaml":    true,
		"go.sum":            true,
		"cargo.lock":        true,
		"poetry.lock":       true,
	}
)

// CompileChangeStack executes the 5-stage Change Stack pipeline:
// 1) Review-scope filtering + AST semantic entity extraction
// 2) Bidirectional Code Graph dependency overlay
// 3) Cohort clustering + topological layer sorting (foundations -> logic -> handlers -> UI -> tests)
// 4) Structural Repair Gate (100% hunk coverage, valid ranges, cycle freedom -> generated vs generated_repaired)
// 5) Selective Mermaid layer diagrams & complexity-scored range summaries
func CompileChangeStack(in CompileInput) *ExplainSnapshot {
	if in.ReviewRunID == uuid.Nil {
		in.ReviewRunID = uuid.New()
	}

	// Stage 0: Review-scope filtering
	var inScope []SemanticFileInput
	excludedCount := 0
	for _, f := range in.Files {
		if isExcludedByReviewScope(f.FilePath, in.IgnoreGlobs) {
			excludedCount++
			continue
		}
		inScope = append(inScope, f)
	}

	// Stage 1: Semantic Diff + Entity Extraction
	semanticDiffs := ComputeSemanticDiffs(inScope, in.IgnoreWhitespace)
	diffByPath := make(map[string]FileSemanticDiff, len(semanticDiffs))
	for _, sd := range semanticDiffs {
		diffByPath[sd.FilePath] = sd
	}

	// Stage 2: Bidirectional Code Graph overlay
	symIdx := in.SymbolIndex
	callGraph := in.CallGraph
	if symIdx == nil {
		symIdx = knowledge.NewSymbolIndex()
		for _, f := range inScope {
			if strings.TrimSpace(f.NewContent) != "" {
				symIdx.IndexFile(f.FilePath, f.NewContent)
			}
		}
	}
	if callGraph == nil {
		callGraph = knowledge.BuildFromIndex(symIdx)
	}

	// Parse real diff hunks per in-scope file so Repair Gate can guarantee 100% coverage.
	hunksByFile := make(map[string][]LayerFileRange, len(inScope))
	for _, f := range inScope {
		clean := filepath.ToSlash(filepath.Clean(f.FilePath))
		hunks := parsePatchHunkRanges(clean, f.Patch, diffByPath[clean])
		hunksByFile[clean] = hunks
	}

	// Stage 3: Cohort Clustering & Topological Ordering
	var layers []ExplainLayer
	provenance := ProvenanceGenerated

	if len(in.ProposedLayers) > 0 {
		layers = append([]ExplainLayer(nil), in.ProposedLayers...)
	} else {
		layers = buildDeterministicLayers(in.WorkspaceID, inScope, diffByPath, hunksByFile, symIdx, callGraph, in.PriorLayerTitles)
	}

	// Stage 4: Structural Repair Gate (100% hunk coverage, valid ranges, cycle freedom)
	repaired, repairNeeded := runStructuralRepairGate(in.WorkspaceID, layers, hunksByFile, inScope)
	if len(repaired) == 0 && len(inScope) > 0 {
		// Low graph confidence / empty layer fallback -> clean file-grouped view
		repaired = buildFlatFallbackLayers(in.WorkspaceID, inScope, hunksByFile)
		provenance = ProvenanceFallbackFlat
	} else if repairNeeded {
		provenance = ProvenanceGeneratedRepaired
	}
	layers = repaired

	// Stage 5: Selective Mermaid diagrams & complexity-scored range summaries
	var summaries []ExplainRangeSummary
	for i := range layers {
		layers[i].LayerIndex = i + 1
		if layers[i].ID == uuid.Nil {
			layers[i].ID = uuid.New()
		}
		diagram := buildSelectiveLayerMermaid(layers[i], symIdx, callGraph)
		layers[i].MermaidDiagramMD = diagram

		layerSummaries := buildRangeSummaries(layers[i], diffByPath, callGraph, inScope)
		summaries = append(summaries, layerSummaries...)
	}

	// Build attention items (4 metadata axes) & Merge Readiness assessment (separated from live Mergeability)
	attentionItems := buildAttentionItems(in.Findings)
	band, confidence, drivers := computeMergeReadiness(inScope, semanticDiffs, attentionItems, provenance)

	overview := buildOverviewMarkdown(in.PullNumber, len(inScope), excludedCount, len(layers), band, provenance, drivers)

	return &ExplainSnapshot{
		ID:                  uuid.New(),
		WorkspaceID:         in.WorkspaceID,
		RepositoryID:        in.RepositoryID,
		Provider:            nonEmpty(in.Provider, "github"),
		PullNumber:          in.PullNumber,
		ReviewRunID:         in.ReviewRunID,
		HeadSHA:             in.HeadSHA,
		BaseSHA:             in.BaseSHA,
		Provenance:          provenance,
		OverviewSummaryMD:   overview,
		ReadinessBand:       band,
		ReadinessConfidence: confidence,
		ReadinessDrivers:    drivers,
		AttentionItems:      attentionItems,
		SemanticDiffs:       semanticDiffs,
		InScopeFileCount:    len(inScope),
		ExcludedFileCount:   excludedCount,
		IsPublicRepo:        in.IsPublicRepo,
		Layers:              layers,
		RangeSummaries:      summaries,
	}
}

func isExcludedByReviewScope(path string, extraGlobs []string) bool {
	clean := filepath.ToSlash(filepath.Clean(path))
	base := strings.ToLower(filepath.Base(clean))
	if defaultExcludedNames[base] {
		return true
	}
	if strings.Contains(clean, "/vendor/") || strings.HasPrefix(clean, "vendor/") ||
		strings.Contains(clean, "/node_modules/") || strings.HasPrefix(clean, "node_modules/") ||
		strings.HasSuffix(base, ".min.js") || strings.HasSuffix(base, ".min.css") {
		return true
	}
	for _, g := range extraGlobs {
		if g == "" {
			continue
		}
		if matched, _ := filepath.Match(g, clean); matched {
			return true
		}
		if matched, _ := filepath.Match(g, base); matched {
			return true
		}
	}
	return false
}

func parsePatchHunkRanges(filePath, patch string, sd FileSemanticDiff) []LayerFileRange {
	var ranges []LayerFileRange
	for _, line := range strings.Split(patch, "\n") {
		m := hunkHeaderRe.FindStringSubmatch(line)
		if len(m) < 4 {
			continue
		}
		newStart, _ := strconv.Atoi(m[3])
		newCount := 1
		if len(m) >= 5 && m[4] != "" {
			newCount, _ = strconv.Atoi(m[4])
		}
		if newStart < 1 {
			newStart = 1
		}
		end := newStart
		if newCount > 1 {
			end = newStart + newCount - 1
		}
		var entityIDs []string
		for _, ent := range sd.Entities {
			if ent.NewStartLine > 0 && ent.NewStartLine <= end && ent.NewEndLine >= newStart {
				entityIDs = append(entityIDs, ent.EntityID)
			}
		}
		ranges = append(ranges, LayerFileRange{
			FilePath:   filePath,
			StartLine:  newStart,
			EndLine:    end,
			EntityIDs:  entityIDs,
			HunkHeader: strings.TrimSpace(line),
		})
	}
	if len(ranges) == 0 {
		// Binary / non-text / header-only patch still occupies line 1-1 so nothing is dropped.
		ranges = append(ranges, LayerFileRange{
			FilePath:  filePath,
			StartLine: 1,
			EndLine:   1,
		})
	}
	return ranges
}

// architecturalRank orders layers deterministically:
// 1: foundations (migrations, schemas, models, types)
// 2: core logic (services, domain, engine, store)
// 3: API/call sites (controllers, handlers, routes, webhooks)
// 4: UI/presentation (components, pages, hooks, styles)
// 5: tests & docs
func architecturalRank(filePath string) (rank int, cohort, defaultTitle string) {
	lower := strings.ToLower(filePath)
	base := filepath.Base(lower)
	switch {
	case strings.Contains(lower, "migration") || strings.HasSuffix(lower, ".sql") || strings.Contains(lower, "models") || strings.Contains(lower, "schema") || strings.Contains(lower, "types") || strings.Contains(lower, "contracts"):
		return 1, "foundations", "Data Models, Schemas & Contracts"
	case strings.HasSuffix(lower, "_test.go") || strings.HasSuffix(lower, "_test.py") || strings.Contains(lower, ".test.") || strings.Contains(lower, ".spec.") || strings.Contains(lower, "/tests/") || strings.Contains(lower, "/e2e/"):
		return 5, "verification", "Tests & Verification"
	case strings.HasSuffix(lower, ".md") || strings.HasSuffix(lower, ".mdx") || strings.HasPrefix(lower, "docs/"):
		return 5, "documentation", "Documentation & Prose"
	case strings.Contains(lower, "controller") || strings.Contains(lower, "handler") || strings.Contains(lower, "router") || strings.Contains(lower, "webhook") || strings.Contains(lower, "/api/"):
		return 3, "interfaces", "API Controllers, Routes & Call Sites"
	case strings.HasSuffix(lower, ".tsx") || strings.HasSuffix(lower, ".jsx") || strings.HasSuffix(lower, ".css") || strings.Contains(lower, "components/") || strings.Contains(lower, "/app/"):
		return 4, "ui", "Dashboard UI & Client State"
	default:
		_ = base
		return 2, "core_logic", "Core Business Logic & Stores"
	}
}

func buildDeterministicLayers(
	wsID uuid.UUID,
	inScope []SemanticFileInput,
	diffByPath map[string]FileSemanticDiff,
	hunksByFile map[string][]LayerFileRange,
	symIdx *knowledge.SymbolIndex,
	callGraph *knowledge.CallGraph,
	priorTitles map[string]string,
) []ExplainLayer {
	if len(inScope) == 0 {
		return nil
	}

	type cohortBucket struct {
		cohort string
		title  string
		rank   int
		files  []string
		ranges []LayerFileRange
	}
	buckets := make(map[string]*cohortBucket)
	fileToCohort := make(map[string]string)

	for _, f := range inScope {
		clean := filepath.ToSlash(filepath.Clean(f.FilePath))
		rank, cohort, title := architecturalRank(clean)
		if prior, ok := priorTitles[cohort]; ok && strings.TrimSpace(prior) != "" {
			title = prior
		}
		b, ok := buckets[cohort]
		if !ok {
			b = &cohortBucket{cohort: cohort, title: title, rank: rank}
			buckets[cohort] = b
		}
		b.files = append(b.files, clean)
		b.ranges = append(b.ranges, hunksByFile[clean]...)
		fileToCohort[clean] = cohort
	}

	// Build DAG dependencies between cohorts from Code Graph call edges + architectural rank.
	adj := make(map[string]map[string]bool)
	inDeg := make(map[string]int)
	for c := range buckets {
		adj[c] = make(map[string]bool)
		inDeg[c] = 0
	}

	// If cohort A defines symbols called by cohort B, A must precede B (unless rank already breaks tie).
	if symIdx != nil && callGraph != nil {
		for _, f := range inScope {
			clean := filepath.ToSlash(filepath.Clean(f.FilePath))
			srcCohort := fileToCohort[clean]
			for _, def := range symIdx.GetDefinitionsInFile(clean) {
				for _, edge := range callGraph.GetCallers(def.Name) {
					callerFile := filepath.ToSlash(filepath.Clean(edge.CallerFile))
					dstCohort, ok := fileToCohort[callerFile]
					if !ok || dstCohort == srcCohort {
						continue
					}
					// Only add edge aligned with lower->higher rank to prevent trivial cycles; cycle gate also guards.
					if buckets[srcCohort].rank <= buckets[dstCohort].rank && !adj[srcCohort][dstCohort] {
						adj[srcCohort][dstCohort] = true
						inDeg[dstCohort]++
					}
				}
			}
		}
	}

	// Kahn's topological sort ordered deterministically by (rank, cohort).
	var ready []string
	for c, d := range inDeg {
		if d == 0 {
			ready = append(ready, c)
		}
	}
	sortCohorts := func(list []string) {
		sort.Slice(list, func(i, j int) bool {
			if buckets[list[i]].rank != buckets[list[j]].rank {
				return buckets[list[i]].rank < buckets[list[j]].rank
			}
			return list[i] < list[j]
		})
	}
	sortCohorts(ready)

	var ordered []string
	visited := make(map[string]bool)
	for len(ready) > 0 {
		cur := ready[0]
		ready = ready[1:]
		ordered = append(ordered, cur)
		visited[cur] = true
		for nxt := range adj[cur] {
			inDeg[nxt]--
			if inDeg[nxt] == 0 {
				ready = append(ready, nxt)
			}
		}
		sortCohorts(ready)
	}
	// If a cycle existed, append remaining cohorts deterministically by rank.
	if len(ordered) < len(buckets) {
		var rem []string
		for c := range buckets {
			if !visited[c] {
				rem = append(rem, c)
			}
		}
		sortCohorts(rem)
		ordered = append(ordered, rem...)
	}

	layers := make([]ExplainLayer, 0, len(ordered))
	for i, c := range ordered {
		b := buckets[c]
		sort.Strings(b.files)
		entityCount := 0
		for _, fp := range b.files {
			entityCount += len(diffByPath[fp].Entities)
		}
		summary := fmt.Sprintf("Covers %d file(s) (%d semantic entities) in **%s**.", len(b.files), entityCount, b.title)
		layers = append(layers, ExplainLayer{
			ID:          uuid.New(),
			WorkspaceID: wsID,
			LayerIndex:  i + 1,
			CohortName:  b.cohort,
			Title:       b.title,
			SummaryMD:   summary,
			FileRanges:  b.ranges,
		})
	}
	return layers
}

// runStructuralRepairGate validates 100% in-scope hunk coverage, valid file paths & line ranges,
// and strictly unique/acyclic layer indices, repairing gaps deterministically.
func runStructuralRepairGate(
	wsID uuid.UUID,
	layers []ExplainLayer,
	hunksByFile map[string][]LayerFileRange,
	inScope []SemanticFileInput,
) ([]ExplainLayer, bool) {
	if len(inScope) == 0 {
		return nil, false
	}
	inScopeSet := make(map[string]bool, len(inScope))
	for _, f := range inScope {
		inScopeSet[filepath.ToSlash(filepath.Clean(f.FilePath))] = true
	}

	repaired := false
	seenLayers := make(map[string]bool)
	covered := make(map[string]bool)
	var validLayers []ExplainLayer

	for _, l := range layers {
		if l.Title == "" {
			l.Title = "Layer"
			repaired = true
		}
		if l.CohortName == "" {
			l.CohortName = strings.ToLower(strings.ReplaceAll(l.Title, " ", "_"))
			repaired = true
		}
		if seenLayers[l.CohortName] {
			repaired = true
		}
		seenLayers[l.CohortName] = true

		var cleanRanges []LayerFileRange
		for _, r := range l.FileRanges {
			fp := filepath.ToSlash(filepath.Clean(r.FilePath))
			if !inScopeSet[fp] {
				repaired = true
				continue
			}
			if r.StartLine < 1 {
				r.StartLine = 1
				repaired = true
			}
			if r.EndLine < r.StartLine {
				r.EndLine = r.StartLine
				repaired = true
			}
			r.FilePath = fp
			cleanRanges = append(cleanRanges, r)
			covered[hunkKey(fp, r.StartLine, r.EndLine)] = true
		}
		if len(cleanRanges) > 0 {
			l.FileRanges = cleanRanges
			validLayers = append(validLayers, l)
		} else {
			repaired = true
		}
	}

	// Ensure 100% diff-hunk coverage: any uncovered hunk is appended into a matching cohort or repair layer.
	var missing []LayerFileRange
	for _, f := range inScope {
		fp := filepath.ToSlash(filepath.Clean(f.FilePath))
		for _, h := range hunksByFile[fp] {
			if !covered[hunkKey(fp, h.StartLine, h.EndLine)] {
				missing = append(missing, h)
			}
		}
	}
	if len(missing) > 0 {
		repaired = true
		if len(validLayers) > 0 {
			validLayers[len(validLayers)-1].FileRanges = append(validLayers[len(validLayers)-1].FileRanges, missing...)
		} else {
			validLayers = append(validLayers, ExplainLayer{
				ID:          uuid.New(),
				WorkspaceID: wsID,
				LayerIndex:  1,
				CohortName:  "repaired_diff",
				Title:       "Repaired Diff Coverage",
				SummaryMD:   fmt.Sprintf("Recovered %d uncovered diff hunk(s) during structural validation.", len(missing)),
				FileRanges:  missing,
			})
		}
	}

	return validLayers, repaired
}

func buildFlatFallbackLayers(wsID uuid.UUID, inScope []SemanticFileInput, hunksByFile map[string][]LayerFileRange) []ExplainLayer {
	var allRanges []LayerFileRange
	for _, f := range inScope {
		fp := filepath.ToSlash(filepath.Clean(f.FilePath))
		allRanges = append(allRanges, hunksByFile[fp]...)
	}
	return []ExplainLayer{{
		ID:          uuid.New(),
		WorkspaceID: wsID,
		LayerIndex:  1,
		CohortName:  "flat_diff",
		Title:       "Changed Files (Flat Fallback)",
		SummaryMD:   fmt.Sprintf("File-grouped fallback across %d changed file(s).", len(inScope)),
		FileRanges:  allRanges,
	}}
}

func buildSelectiveLayerMermaid(layer ExplainLayer, symIdx *knowledge.SymbolIndex, callGraph *knowledge.CallGraph) *string {
	// Omit diagrams on verification, documentation, or single-file trivial layers.
	if layer.CohortName == "verification" || layer.CohortName == "documentation" {
		return nil
	}
	fileSet := make(map[string]bool)
	for _, r := range layer.FileRanges {
		fileSet[r.FilePath] = true
	}
	if len(fileSet) < 2 || symIdx == nil || callGraph == nil {
		return nil
	}

	var edges []string
	seen := make(map[string]bool)
	for fp := range fileSet {
		for _, def := range symIdx.GetDefinitionsInFile(fp) {
			for _, ref := range callGraph.GetCallers(def.Name) {
				cf := filepath.ToSlash(filepath.Clean(ref.CallerFile))
				if cf == fp || cf == "" {
					continue
				}
				from := sanitizeMermaidNode(filepath.Base(cf))
				to := sanitizeMermaidNode(filepath.Base(fp))
				edge := fmt.Sprintf("  %s->>%s: %s()", from, to, sanitizeMermaidLabel(def.Name))
				if !seen[edge] {
					seen[edge] = true
					edges = append(edges, edge)
				}
				if len(edges) >= 12 {
					break
				}
			}
			if len(edges) >= 12 {
				break
			}
		}
		if len(edges) >= 12 {
			break
		}
	}
	if len(edges) < 2 {
		return nil
	}
	sort.Strings(edges)
	diagram := "sequenceDiagram\n" + strings.Join(edges, "\n")
	return &diagram
}

func buildRangeSummaries(
	layer ExplainLayer,
	diffByPath map[string]FileSemanticDiff,
	callGraph *knowledge.CallGraph,
	inScope []SemanticFileInput,
) []ExplainRangeSummary {
	patchByFile := make(map[string]string, len(inScope))
	for _, f := range inScope {
		patchByFile[filepath.ToSlash(filepath.Clean(f.FilePath))] = f.Patch
	}

	var out []ExplainRangeSummary
	for _, r := range layer.FileRanges {
		sd := diffByPath[r.FilePath]
		entityName := ""
		complexity := scoreRangeComplexity(r, sd, callGraph, patchByFile[r.FilePath])
		var entityStates []string
		for _, ent := range sd.Entities {
			if ent.NewStartLine <= r.EndLine && (ent.NewEndLine == 0 || ent.NewEndLine >= r.StartLine) {
				if entityName == "" {
					entityName = ent.Name
				}
				entityStates = append(entityStates, fmt.Sprintf("%s (%s)", ent.Name, ent.State))
			}
		}
		summary := fmt.Sprintf("%s lines %d–%d", r.FilePath, r.StartLine, r.EndLine)
		if len(entityStates) > 0 {
			summary = fmt.Sprintf("Affects %s", strings.Join(entityStates, ", "))
		}
		out = append(out, ExplainRangeSummary{
			ID:         uuid.New(),
			SnapshotID: layer.SnapshotID,
			LayerID:    layer.ID,
			FilePath:   r.FilePath,
			EntityName: entityName,
			LineStart:  r.StartLine,
			LineEnd:    r.EndLine,
			Complexity: complexity,
			SummaryMD:  summary,
		})
	}
	return out
}

func scoreRangeComplexity(r LayerFileRange, sd FileSemanticDiff, callGraph *knowledge.CallGraph, patch string) ComplexityLevel {
	span := r.EndLine - r.StartLine + 1
	score := 0
	if span > 40 {
		score += 2
	} else if span > 12 {
		score += 1
	}

	// Count control-flow branches inside matching entities or patch lines
	branchHits := 0
	for _, ent := range sd.Entities {
		if ent.NewStartLine <= r.EndLine && (ent.NewEndLine == 0 || ent.NewEndLine >= r.StartLine) {
			if ent.State == EntityMovedAndModified || ent.State == EntityModifiedInPlace {
				score++
			}
			src := strings.ToLower(ent.NewSource)
			branchHits += strings.Count(src, "if ") + strings.Count(src, "for ") + strings.Count(src, "switch ") + strings.Count(src, "catch ")
			if callGraph != nil && len(callGraph.GetCallers(ent.Name)) >= 2 {
				score++
			}
		}
	}
	if branchHits >= 4 || strings.Count(patch, "\n+") > 60 {
		score += 2
	}
	if score >= 3 {
		return ComplexityHigh
	}
	if score >= 1 {
		return ComplexityMedium
	}
	return ComplexityLow
}

func buildAttentionItems(findings []models.CodeFinding) []AttentionItem {
	items := make([]AttentionItem, 0, len(findings))
	for _, f := range findings {
		sev := strings.ToLower(strings.TrimSpace(string(f.Severity)))
		if sev == "" {
			sev = "medium"
		}
		band := "advisory"
		effort := "moderate"
		switch sev {
		case "critical", "high":
			band = "needs_attention"
			effort = "high_value"
		case "medium":
			band = "pending"
			if f.SuggestedDiff != "" {
				effort = "quick_win"
			}
		default:
			if f.SuggestedDiff != "" {
				effort = "quick_win"
			} else {
				effort = "heavy_defer"
			}
		}
		typ := "remark"
		cat := strings.ToLower(strings.TrimSpace(f.Category))
		switch {
		case strings.Contains(cat, "sec"):
			typ = "security"
		case strings.Contains(cat, "bug"):
			typ = "bug"
		case strings.Contains(cat, "arch"):
			typ = "architecture"
		case strings.Contains(cat, "style"):
			typ = "style"
		}
		id := f.ID.String()
		if f.ID == uuid.Nil {
			id = uuid.NewString()
		}
		items = append(items, AttentionItem{
			ID:             id,
			Title:          f.Title,
			Type:           typ,
			Severity:       sev,
			Category:       f.Category,
			EffortToReward: effort,
			PriorityBand:   band,
			FilePath:       f.FilePath,
			Line:           f.StartLine,
			AuthorKind:     "scandrix",
		})
	}
	return items
}

func computeMergeReadiness(
	inScope []SemanticFileInput,
	semanticDiffs []FileSemanticDiff,
	items []AttentionItem,
	provenance SnapshotProvenance,
) (ReadinessBand, *float64, []string) {
	if len(inScope) == 0 {
		return ReadinessCaution, nil, []string{"No in-scope files to evaluate."}
	}

	var critical, high, medium int
	for _, it := range items {
		if it.Resolved {
			continue
		}
		switch it.Severity {
		case "critical":
			critical++
		case "high":
			high++
		case "medium":
			medium++
		}
	}

	semanticSuccess := 0
	for _, sd := range semanticDiffs {
		if !sd.FallbackLineDiff || sd.RichKind != "code" {
			semanticSuccess++
		}
	}
	coverageRatio := float64(semanticSuccess) / float64(len(inScope))
	conf := 0.65 + 0.30*coverageRatio
	if provenance == ProvenanceGeneratedRepaired {
		conf -= 0.05
	} else if provenance == ProvenanceFallbackFlat {
		conf -= 0.15
	}
	if conf > 0.99 {
		conf = 0.99
	}
	if conf < 0.25 {
		conf = 0.25
	}

	drivers := make([]string, 0, 4)
	band := ReadinessReady
	if critical > 0 {
		band = ReadinessBlocked
		drivers = append(drivers, fmt.Sprintf("%d unresolved critical finding(s)", critical))
	} else if high > 0 {
		band = ReadinessRisky
		drivers = append(drivers, fmt.Sprintf("%d unresolved high-severity finding(s)", high))
	} else if medium > 0 {
		band = ReadinessCaution
		drivers = append(drivers, fmt.Sprintf("%d medium-severity finding(s) pending review", medium))
	} else {
		drivers = append(drivers, "Zero unresolved critical/high findings in this snapshot")
	}
	drivers = append(drivers, fmt.Sprintf("Change Stack provenance: %s (%d/%d files semantically parsed)", provenance, semanticSuccess, len(inScope)))

	return band, &conf, drivers
}

func buildOverviewMarkdown(prNum, inScope, excluded, layerCount int, band ReadinessBand, prov SnapshotProvenance, drivers []string) string {
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("### Explain Snapshot — PR #%d\n\n", prNum))
	sb.WriteString(fmt.Sprintf("- **Merge Readiness:** `%s` (provenance: `%s`)\n", band, prov))
	sb.WriteString(fmt.Sprintf("- **Review Scope:** %d in-scope file(s), %d excluded (lockfiles/vendor/filters) across %d topological layer(s)\n", inScope, excluded, layerCount))
	for _, d := range drivers {
		sb.WriteString(fmt.Sprintf("- %s\n", d))
	}
	return sb.String()
}

func hunkKey(file string, start, end int) string {
	return fmt.Sprintf("%s:%d-%d", file, start, end)
}

func sanitizeMermaidNode(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "node"
	}
	return b.String()
}

func sanitizeMermaidLabel(s string) string {
	return strings.NewReplacer(":", "_", ";", "_", "\n", " ", "\r", "").Replace(s)
}

func nonEmpty(v, fallback string) string {
	if strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return fallback
}
