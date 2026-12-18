package explain

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode"
)

const (
	// MaxASTFileBytes caps single-file AST parsing to prevent excessive latency/memory on generated blobs.
	MaxASTFileBytes = 256 * 1024
	// MaxSemanticDiffLines caps total diff lines per file before graceful line-diff fallback.
	MaxSemanticDiffLines = 40000
	// JaccardMatchThreshold is the minimum token similarity to pair renamed/refactored entities.
	JaccardMatchThreshold = 0.55
)

// SemanticFileInput supplies base/head content and patch text for one changed file.
type SemanticFileInput struct {
	FilePath   string `json:"filePath"`
	OldPath    string `json:"oldPath,omitempty"`
	OldContent string `json:"oldContent"`
	NewContent string `json:"newContent"`
	Patch      string `json:"patch"`
	Status     string `json:"status"` // added | modified | removed | renamed
}

// ComputeSemanticDiffs runs dual-tree AST entity extraction, cross-file move detection,
// intra-entity token diffing, and graceful per-file fallback across all changed files.
func ComputeSemanticDiffs(files []SemanticFileInput, ignoreWhitespace bool) []FileSemanticDiff {
	out := make([]FileSemanticDiff, 0, len(files))

	type parsedFile struct {
		input      SemanticFileInput
		lang       string
		richKind   string
		oldEntities []SemanticEntity
		newEntities []SemanticEntity
		fallback   bool
		reason     string
		wsOnly     bool
	}

	parsed := make([]parsedFile, len(files))
	var globalOldUnmatched []SemanticEntity
	var globalNewUnmatched []SemanticEntity

	for i, f := range files {
		cleanPath := filepath.ToSlash(filepath.Clean(f.FilePath))
		lang, richKind := detectLanguageAndRichKind(cleanPath)
		pf := parsedFile{
			input:    f,
			lang:     lang,
			richKind: richKind,
		}
		pf.input.FilePath = cleanPath

		if richKind != "code" {
			pf.fallback = true
			pf.reason = "rich_non_code_renderer"
			parsed[i] = pf
			continue
		}

		if len(f.OldContent) > MaxASTFileBytes || len(f.NewContent) > MaxASTFileBytes {
			pf.fallback = true
			pf.reason = "file_exceeds_ast_byte_limit"
			parsed[i] = pf
			continue
		}
		if countLines(f.Patch) > MaxSemanticDiffLines {
			pf.fallback = true
			pf.reason = "diff_exceeds_40k_line_ceiling"
			parsed[i] = pf
			continue
		}

		if ignoreWhitespace && normalizeWhitespace(f.OldContent) == normalizeWhitespace(f.NewContent) && f.OldContent != "" && f.NewContent != "" {
			pf.wsOnly = true
		}

		// When full blobs are unavailable (e.g. compare API omitted blobs), synthesize pseudo-entities
		// from patch hunks or degrade cleanly to line diff without hiding anything.
		if strings.TrimSpace(f.OldContent) == "" && strings.TrimSpace(f.NewContent) == "" {
			pf.fallback = true
			pf.reason = "blobs_unavailable_using_line_diff"
			parsed[i] = pf
			continue
		}

		var oldErr, newErr error
		if strings.TrimSpace(f.OldContent) != "" {
			pf.oldEntities, oldErr = extractEntities(cleanPath, lang, f.OldContent)
		}
		if strings.TrimSpace(f.NewContent) != "" {
			pf.newEntities, newErr = extractEntities(cleanPath, lang, f.NewContent)
		}
		if oldErr != nil || newErr != nil {
			pf.fallback = true
			if oldErr != nil {
				pf.reason = "base_ast_parse_error: " + oldErr.Error()
			} else {
				pf.reason = "head_ast_parse_error: " + newErr.Error()
			}
			parsed[i] = pf
			continue
		}
		if len(pf.oldEntities) == 0 && len(pf.newEntities) == 0 {
			pf.fallback = true
			pf.reason = "no_structural_entities_detected"
			parsed[i] = pf
			continue
		}

		parsed[i] = pf
	}

	// Track matched entity IDs across all files to support cross-file move detection!
	oldMatched := make(map[string]bool)
	newMatched := make(map[string]bool)
	diffsByFile := make(map[string][]EntityDiff)

	// Pass 1: Same-file exact hash & signature matches.
	for _, pf := range parsed {
		if pf.fallback {
			continue
		}
		// 1a. Exact normalized subtree hash within the same file -> unchanged or moved within file.
		oldByHash := make(map[string][]SemanticEntity)
		for _, oe := range pf.oldEntities {
			oldByHash[oe.NormHash] = append(oldByHash[oe.NormHash], oe)
		}
		for _, ne := range pf.newEntities {
			cands := oldByHash[ne.NormHash]
			for _, oe := range cands {
				if oldMatched[oe.ID] {
					continue
				}
				oldMatched[oe.ID] = true
				newMatched[ne.ID] = true
				state := EntityUnchanged
				if oe.Name != ne.Name || absInt(oe.StartLine-ne.StartLine) > 15 {
					state = EntityMoved
				}
				diffsByFile[pf.input.FilePath] = append(diffsByFile[pf.input.FilePath], EntityDiff{
					EntityID:     ne.ID,
					Kind:         ne.Kind,
					Name:         ne.Name,
					Signature:    ne.Signature,
					State:        state,
					OldFilePath:  oe.FilePath,
					NewFilePath:  ne.FilePath,
					OldStartLine: oe.StartLine,
					OldEndLine:   oe.EndLine,
					NewStartLine: ne.StartLine,
					NewEndLine:   ne.EndLine,
					Similarity:   1.0,
					OldSource:    oe.RawSource,
					NewSource:    ne.RawSource,
				})
				break
			}
		}

		// 1b. Exact signature match within the same file (modified_in_place vs moved_and_modified).
		oldBySig := make(map[string][]SemanticEntity)
		for _, oe := range pf.oldEntities {
			if !oldMatched[oe.ID] {
				key := oe.Kind + "::" + oe.Signature
				oldBySig[key] = append(oldBySig[key], oe)
			}
		}
		for _, ne := range pf.newEntities {
			if newMatched[ne.ID] {
				continue
			}
			key := ne.Kind + "::" + ne.Signature
			for _, oe := range oldBySig[key] {
				if oldMatched[oe.ID] {
					continue
				}
				oldMatched[oe.ID] = true
				newMatched[ne.ID] = true
				state := EntityModifiedInPlace
				if absInt(oe.StartLine-ne.StartLine) > 25 {
					state = EntityMovedAndModified
				}
				diffsByFile[pf.input.FilePath] = append(diffsByFile[pf.input.FilePath], buildModifiedEntityDiff(oe, ne, state, jaccardSimilarity(oe.Tokens, ne.Tokens)))
				break
			}
		}
	}

	// Collect remaining unmatched entities across all files for cross-file move & Jaccard matching.
	for _, pf := range parsed {
		if pf.fallback {
			continue
		}
		for _, oe := range pf.oldEntities {
			if !oldMatched[oe.ID] {
				globalOldUnmatched = append(globalOldUnmatched, oe)
			}
		}
		for _, ne := range pf.newEntities {
			if !newMatched[ne.ID] {
				globalNewUnmatched = append(globalNewUnmatched, ne)
			}
		}
	}

	// Pass 2: Cross-file exact normalized hash match -> EntityMoved!
	globalOldByHash := make(map[string][]SemanticEntity)
	for _, oe := range globalOldUnmatched {
		globalOldByHash[oe.NormHash] = append(globalOldByHash[oe.NormHash], oe)
	}
	for _, ne := range globalNewUnmatched {
		if newMatched[ne.ID] {
			continue
		}
		for _, oe := range globalOldByHash[ne.NormHash] {
			if oldMatched[oe.ID] {
				continue
			}
			oldMatched[oe.ID] = true
			newMatched[ne.ID] = true
			diffsByFile[ne.FilePath] = append(diffsByFile[ne.FilePath], EntityDiff{
				EntityID:     ne.ID,
				Kind:         ne.Kind,
				Name:         ne.Name,
				Signature:    ne.Signature,
				State:        EntityMoved,
				OldFilePath:  oe.FilePath,
				NewFilePath:  ne.FilePath,
				OldStartLine: oe.StartLine,
				OldEndLine:   oe.EndLine,
				NewStartLine: ne.StartLine,
				NewEndLine:   ne.EndLine,
				Similarity:   1.0,
				OldSource:    oe.RawSource,
				NewSource:    ne.RawSource,
			})
			break
		}
	}

	// Pass 3: Cross-file or same-file renamed/refactored entities via token Jaccard similarity (>= 0.55).
	type pairCandidate struct {
		oe  SemanticEntity
		ne  SemanticEntity
		sim float64
	}
	var pairs []pairCandidate
	for _, oe := range globalOldUnmatched {
		if oldMatched[oe.ID] {
			continue
		}
		for _, ne := range globalNewUnmatched {
			if newMatched[ne.ID] || oe.Kind != ne.Kind {
				continue
			}
			sim := jaccardSimilarity(oe.Tokens, ne.Tokens)
			if sim >= JaccardMatchThreshold {
				pairs = append(pairs, pairCandidate{oe: oe, ne: ne, sim: sim})
			}
		}
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].sim != pairs[j].sim {
			return pairs[i].sim > pairs[j].sim
		}
		return pairs[i].oe.ID < pairs[j].oe.ID
	})
	for _, p := range pairs {
		if oldMatched[p.oe.ID] || newMatched[p.ne.ID] {
			continue
		}
		oldMatched[p.oe.ID] = true
		newMatched[p.ne.ID] = true
		state := EntityMovedAndModified
		if p.oe.FilePath == p.ne.FilePath && absInt(p.oe.StartLine-p.ne.StartLine) <= 25 {
			state = EntityModifiedInPlace
		}
		diffsByFile[p.ne.FilePath] = append(diffsByFile[p.ne.FilePath], buildModifiedEntityDiff(p.oe, p.ne, state, p.sim))
	}

	// Pass 4: Remaining unmatched entities -> Added or Deleted.
	for _, pf := range parsed {
		if !pf.fallback {
			for _, ne := range pf.newEntities {
				if newMatched[ne.ID] {
					continue
				}
				diffsByFile[pf.input.FilePath] = append(diffsByFile[pf.input.FilePath], EntityDiff{
					EntityID:     ne.ID,
					Kind:         ne.Kind,
					Name:         ne.Name,
					Signature:    ne.Signature,
					State:        EntityAdded,
					NewFilePath:  ne.FilePath,
					NewStartLine: ne.StartLine,
					NewEndLine:   ne.EndLine,
					NewSource:    ne.RawSource,
					TokenSpans:   []TokenSpan{{Kind: TokenInsert, Text: ne.RawSource}},
				})
			}
			for _, oe := range pf.oldEntities {
				if oldMatched[oe.ID] {
					continue
				}
				diffsByFile[pf.input.FilePath] = append(diffsByFile[pf.input.FilePath], EntityDiff{
					EntityID:     oe.ID,
					Kind:         oe.Kind,
					Name:         oe.Name,
					Signature:    oe.Signature,
					State:        EntityDeleted,
					OldFilePath:  oe.FilePath,
					OldStartLine: oe.StartLine,
					OldEndLine:   oe.EndLine,
					OldSource:    oe.RawSource,
					TokenSpans:   []TokenSpan{{Kind: TokenDelete, Text: oe.RawSource}},
				})
			}
		}

		entities := diffsByFile[pf.input.FilePath]
		sort.Slice(entities, func(a, b int) bool {
			la := entities[a].NewStartLine
			if la == 0 {
				la = entities[a].OldStartLine
			}
			lb := entities[b].NewStartLine
			if lb == 0 {
				lb = entities[b].OldStartLine
			}
			return la < lb
		})
		if entities == nil {
			entities = []EntityDiff{}
		}

		item := FileSemanticDiff{
			FilePath:         pf.input.FilePath,
			OldPath:          pf.input.OldPath,
			Language:         pf.lang,
			RichKind:         pf.richKind,
			FallbackLineDiff: pf.fallback,
			FallbackReason:   pf.reason,
			WhitespaceOnly:   pf.wsOnly,
			Entities:         entities,
			Patch:            pf.input.Patch,
		}
		if pf.richKind != "code" {
			item.OldContent = pf.input.OldContent
			item.NewContent = pf.input.NewContent
		}
		out = append(out, item)
	}

	return out
}

func buildModifiedEntityDiff(oe, ne SemanticEntity, state EntityState, sim float64) EntityDiff {
	return EntityDiff{
		EntityID:     ne.ID,
		Kind:         ne.Kind,
		Name:         ne.Name,
		Signature:    ne.Signature,
		State:        state,
		OldFilePath:  oe.FilePath,
		NewFilePath:  ne.FilePath,
		OldStartLine: oe.StartLine,
		OldEndLine:   oe.EndLine,
		NewStartLine: ne.StartLine,
		NewEndLine:   ne.EndLine,
		Similarity:   sim,
		TokenSpans:   ComputeIntraEntityTokenDiff(oe.RawSource, ne.RawSource),
		OldSource:    oe.RawSource,
		NewSource:    ne.RawSource,
	}
}

// ComputeIntraEntityTokenDiff computes an LCS token-level diff between old and new entity sources,
// coalescing contiguous runs of equal, deleted, or inserted tokens.
func ComputeIntraEntityTokenDiff(oldSrc, newSrc string) []TokenSpan {
	oldTokens := tokenizeWithDelimiters(oldSrc)
	newTokens := tokenizeWithDelimiters(newSrc)

	// Guard quadratic LCS DP table for huge entities by falling back to line-split tokens.
	if len(oldTokens)*len(newTokens) > 1_200_000 {
		return []TokenSpan{
			{Kind: TokenDelete, Text: oldSrc},
			{Kind: TokenInsert, Text: newSrc},
		}
	}

	n, m := len(oldTokens), len(newTokens)
	dp := make([][]int, n+1)
	for i := range dp {
		dp[i] = make([]int, m+1)
	}
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if oldTokens[i] == newTokens[j] {
				dp[i][j] = dp[i+1][j+1] + 1
			} else if dp[i+1][j] >= dp[i][j+1] {
				dp[i][j] = dp[i+1][j]
			} else {
				dp[i][j] = dp[i][j+1]
			}
		}
	}

	var spans []TokenSpan
	appendSpan := func(kind TokenOpKind, text string) {
		if text == "" {
			return
		}
		if len(spans) > 0 && spans[len(spans)-1].Kind == kind {
			spans[len(spans)-1].Text += text
			return
		}
		spans = append(spans, TokenSpan{Kind: kind, Text: text})
	}

	i, j := 0, 0
	for i < n && j < m {
		if oldTokens[i] == newTokens[j] {
			appendSpan(TokenEqual, oldTokens[i])
			i++
			j++
		} else if dp[i+1][j] >= dp[i][j+1] {
			appendSpan(TokenDelete, oldTokens[i])
			i++
		} else {
			appendSpan(TokenInsert, newTokens[j])
			j++
		}
	}
	for i < n {
		appendSpan(TokenDelete, oldTokens[i])
		i++
	}
	for j < m {
		appendSpan(TokenInsert, newTokens[j])
		j++
	}
	return spans
}

func detectLanguageAndRichKind(path string) (string, string) {
	ext := strings.ToLower(filepath.Ext(path))
	switch ext {
	case ".md", ".mdx", ".markdown":
		return "markdown", "prose"
	case ".svg":
		return "svg", "svg"
	case ".png", ".jpg", ".jpeg", ".gif", ".webp":
		return strings.TrimPrefix(ext, "."), "image"
	case ".go":
		return "go", "code"
	case ".ts", ".tsx":
		return "typescript", "code"
	case ".js", ".jsx", ".mjs", ".cjs":
		return "javascript", "code"
	case ".py":
		return "python", "code"
	case ".rs":
		return "rust", "code"
	case ".java":
		return "java", "code"
	case ".rb":
		return "ruby", "code"
	case ".sql":
		return "sql", "code"
	default:
		return strings.TrimPrefix(ext, "."), "code"
	}
}

func extractEntities(filePath, lang, src string) ([]SemanticEntity, error) {
	switch lang {
	case "go":
		return extractGoEntities(filePath, src)
	case "typescript", "javascript", "rust", "java":
		return extractBraceEntities(filePath, lang, src)
	case "python":
		return extractPythonEntities(filePath, src)
	default:
		return nil, fmt.Errorf("unsupported semantic diff grammar for %q", lang)
	}
}

func extractGoEntities(filePath, src string) ([]SemanticEntity, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filePath, src, parser.ParseComments)
	if err != nil {
		return nil, err
	}
	lines := strings.Split(src, "\n")
	var entities []SemanticEntity
	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			start := fset.Position(d.Pos()).Line
			end := fset.Position(d.End()).Line
			kind := "function"
			sig := d.Name.Name
			if d.Recv != nil && len(d.Recv.List) > 0 {
				kind = "method"
				sig = exprSummary(d.Recv.List[0].Type) + "." + d.Name.Name
			}
			if strings.HasPrefix(d.Name.Name, "Test") && strings.HasSuffix(filePath, "_test.go") {
				kind = "test"
			}
			raw := sliceLines(lines, start, end)
			entities = append(entities, buildEntity(filePath, kind, d.Name.Name, sig, start, end, raw))
		case *ast.GenDecl:
			if d.Tok != token.TYPE {
				continue
			}
			for _, spec := range d.Specs {
				ts, ok := spec.(*ast.TypeSpec)
				if !ok {
					continue
				}
				start := fset.Position(ts.Pos()).Line
				end := fset.Position(ts.End()).Line
				kind := "type"
				switch ts.Type.(type) {
				case *ast.StructType:
					kind = "struct"
				case *ast.InterfaceType:
					kind = "interface"
				}
				raw := sliceLines(lines, start, end)
				entities = append(entities, buildEntity(filePath, kind, ts.Name.Name, kind+" "+ts.Name.Name, start, end, raw))
			}
		}
	}
	return entities, nil
}

var (
	braceDeclRe   = regexp.MustCompile(`^\s*(?:export\s+(?:default\s+)?)?(?:pub(?:\([^)]*\))?\s+)?(?:public|private|protected|async|static|abstract|readonly)*\s*(function|class|interface|type|struct|enum|fn|impl|const|let)\s+([A-Za-z_][A-Za-z0-9_]*)`)
	braceMethodRe = regexp.MustCompile(`^(\s+)(?:public|private|protected|async|static|override|get|set|\s)*([A-Za-z_][A-Za-z0-9_]*)\s*\([^;]*\)[^{;]*\{`)
	pyDeclRe      = regexp.MustCompile(`^(\s*)(?:async\s+)?(def|class)\s+([A-Za-z_][A-Za-z0-9_]*)`)
)

var controlFlowKeywords = map[string]bool{
	"if": true, "for": true, "while": true, "switch": true, "catch": true,
	"else": true, "return": true, "throw": true, "new": true, "typeof": true,
}

func extractBraceEntities(filePath, lang, src string) ([]SemanticEntity, error) {
	lines := strings.Split(src, "\n")
	var entities []SemanticEntity
	for i := 0; i < len(lines); i++ {
		if m := braceDeclRe.FindStringSubmatch(lines[i]); len(m) >= 3 {
			kw, name := m[1], m[2]
			// For const/let, require arrow function or component block with '{'
			if (kw == "const" || kw == "let") && !strings.Contains(lines[i], "=>") && !strings.Contains(lines[i], "{") {
				continue
			}
			start := i + 1
			end := findMatchingBraceEnd(lines, i)
			if end < start {
				end = start
			}
			kind := kw
			if kw == "fn" {
				kind = "function"
			} else if (kw == "const" || kw == "let") && len(name) > 0 && unicode.IsUpper(rune(name[0])) {
				kind = "component"
			}
			raw := sliceLines(lines, start, end)
			entities = append(entities, buildEntity(filePath, kind, name, kind+" "+name, start, end, raw))
			// Recurse into class/impl containers instead of jumping past their body so methods are extracted too.
			if kw != "class" && kw != "impl" && end-1 > i {
				i = end - 1
			}
			continue
		}
		if mm := braceMethodRe.FindStringSubmatch(lines[i]); len(mm) >= 3 {
			name := mm[2]
			if controlFlowKeywords[name] {
				continue
			}
			start := i + 1
			end := findMatchingBraceEnd(lines, i)
			if end < start {
				end = start
			}
			raw := sliceLines(lines, start, end)
			entities = append(entities, buildEntity(filePath, "method", name, "method "+name, start, end, raw))
			if end-1 > i {
				i = end - 1
			}
		}
	}
	_ = lang
	return entities, nil
}

func findMatchingBraceEnd(lines []string, startIdx int) int {
	depth := 0
	seenBrace := false
	inSingle, inDouble, inBacktick, inBlockComment := false, false, false, false

	for idx := startIdx; idx < len(lines); idx++ {
		line := lines[idx]
		for k := 0; k < len(line); k++ {
			ch := line[k]
			next := byte(0)
			if k+1 < len(line) {
				next = line[k+1]
			}
			if inBlockComment {
				if ch == '*' && next == '/' {
					inBlockComment = false
					k++
				}
				continue
			}
			if !inSingle && !inDouble && !inBacktick {
				if ch == '/' && next == '/' {
					break
				}
				if ch == '/' && next == '*' {
					inBlockComment = true
					k++
					continue
				}
			}
			if ch == '\\' && (inSingle || inDouble || inBacktick) {
				k++
				continue
			}
			if ch == '\'' && !inDouble && !inBacktick {
				inSingle = !inSingle
				continue
			}
			if ch == '"' && !inSingle && !inBacktick {
				inDouble = !inDouble
				continue
			}
			if ch == '`' && !inSingle && !inDouble {
				inBacktick = !inBacktick
				continue
			}
			if inSingle || inDouble || inBacktick {
				continue
			}
			if ch == '{' {
				depth++
				seenBrace = true
			} else if ch == '}' && seenBrace {
				depth--
				if depth == 0 {
					return idx + 1
				}
			}
		}
		if !seenBrace && strings.HasSuffix(strings.TrimSpace(line), ";") {
			return idx + 1
		}
	}
	return len(lines)
}

func extractPythonEntities(filePath, src string) ([]SemanticEntity, error) {
	lines := strings.Split(src, "\n")
	var entities []SemanticEntity
	for i := 0; i < len(lines); i++ {
		m := pyDeclRe.FindStringSubmatch(lines[i])
		if len(m) < 4 {
			continue
		}
		indent := len(m[1])
		kw, name := m[2], m[3]
		kind := "function"
		if kw == "class" {
			kind = "class"
		}
		start := i + 1
		end := start
		for j := i + 1; j < len(lines); j++ {
			trimmed := strings.TrimSpace(lines[j])
			if trimmed == "" || strings.HasPrefix(trimmed, "#") {
				continue
			}
			curIndent := len(lines[j]) - len(strings.TrimLeft(lines[j], " \t"))
			if curIndent <= indent {
				break
			}
			end = j + 1
		}
		raw := sliceLines(lines, start, end)
		entities = append(entities, buildEntity(filePath, kind, name, kind+" "+name, start, end, raw))
	}
	return entities, nil
}

func buildEntity(filePath, kind, name, sig string, start, end int, raw string) SemanticEntity {
	norm := normalizeCodeForHash(raw)
	sum := sha256.Sum256([]byte(kind + "|" + norm))
	idSum := sha256.Sum256([]byte(fmt.Sprintf("%s:%d:%s:%s", filePath, start, kind, name)))
	return SemanticEntity{
		ID:        hex.EncodeToString(idSum[:8]),
		Kind:      kind,
		Name:      name,
		Signature: sig,
		FilePath:  filePath,
		StartLine: start,
		EndLine:   end,
		NormHash:  hex.EncodeToString(sum[:12]),
		RawSource: raw,
		Tokens:    extractIdentifierTokens(raw),
	}
}

func normalizeCodeForHash(src string) string {
	var b strings.Builder
	for _, line := range strings.Split(src, "\n") {
		t := strings.TrimSpace(line)
		if t == "" || strings.HasPrefix(t, "//") || strings.HasPrefix(t, "#") {
			continue
		}
		for _, tok := range strings.Fields(t) {
			b.WriteString(tok)
			b.WriteByte(' ')
		}
	}
	return strings.TrimSpace(b.String())
}

func normalizeWhitespace(src string) string {
	return strings.Join(strings.Fields(src), " ")
}

func extractIdentifierTokens(src string) []string {
	var tokens []string
	var cur strings.Builder
	for _, r := range src {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' {
			cur.WriteRune(r)
		} else if cur.Len() > 0 {
			tokens = append(tokens, cur.String())
			cur.Reset()
		}
	}
	if cur.Len() > 0 {
		tokens = append(tokens, cur.String())
	}
	return tokens
}

func tokenizeWithDelimiters(src string) []string {
	var tokens []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			tokens = append(tokens, cur.String())
			cur.Reset()
		}
	}
	for _, r := range src {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' {
			cur.WriteRune(r)
		} else {
			flush()
			tokens = append(tokens, string(r))
		}
	}
	flush()
	return tokens
}

func jaccardSimilarity(a, b []string) float64 {
	if len(a) == 0 && len(b) == 0 {
		return 1.0
	}
	if len(a) == 0 || len(b) == 0 {
		return 0.0
	}
	setA := make(map[string]struct{}, len(a))
	for _, x := range a {
		setA[x] = struct{}{}
	}
	setB := make(map[string]struct{}, len(b))
	for _, x := range b {
		setB[x] = struct{}{}
	}
	inter := 0
	for x := range setA {
		if _, ok := setB[x]; ok {
			inter++
		}
	}
	union := len(setA) + len(setB) - inter
	if union == 0 {
		return 0
	}
	return float64(inter) / float64(union)
}

func exprSummary(e ast.Expr) string {
	switch t := e.(type) {
	case *ast.Ident:
		return t.Name
	case *ast.StarExpr:
		return "*" + exprSummary(t.X)
	default:
		return "recv"
	}
}

func sliceLines(lines []string, start, end int) string {
	if start < 1 {
		start = 1
	}
	if end > len(lines) {
		end = len(lines)
	}
	if start > end || len(lines) == 0 {
		return ""
	}
	return strings.Join(lines[start-1:end], "\n")
}

func countLines(s string) int {
	if s == "" {
		return 0
	}
	return strings.Count(s, "\n") + 1
}

func absInt(x int) int {
	if x < 0 {
		return -x
	}
	return x
}
