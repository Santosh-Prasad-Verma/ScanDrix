package artifacts

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/scandrix/backend/internal/review/diff"
)

var (
	goExportFuncRe = regexp.MustCompile(`^\s*func\s+(?:\([^)]+\)\s*)?([A-Z][A-Za-z0-9_]*)\s*\(`)
	goExportTypeRe = regexp.MustCompile(`^\s*type\s+([A-Z][A-Za-z0-9_]*)\b`)
	tsExportRe     = regexp.MustCompile(`^\s*export\s+(?:async\s+)?(?:function|class|const|interface|type)\s+([A-Za-z_][A-Za-z0-9_]*)`)
)

// DocstringSuggestion proposes a concrete language-idiomatic docstring for an undocumented public symbol.
type DocstringSuggestion struct {
	FilePath   string `json:"filePath"`
	Line       int    `json:"line"`
	SymbolName string `json:"symbolName"`
	Docstring  string `json:"docstring"`
}

// DocstringAnalysis reports measured documentation ratio and actionable suggestions limited to PR hunks.
type DocstringAnalysis struct {
	DocumentedCount int                   `json:"documentedCount"`
	TotalSymbols    int                   `json:"totalSymbols"`
	Coverage        *float64              `json:"coverage"`
	Suggestions     []DocstringSuggestion `json:"suggestions"`
}

// AnalyzeDocstrings inspects added lines inside diff patches for exported symbols lacking preceding comments.
func AnalyzeDocstrings(patches []*diff.FilePatch) DocstringAnalysis {
	var out DocstringAnalysis
	for _, patch := range patches {
		if patch == nil {
			continue
		}
		filePath := patch.NewPath
		if filePath == "" || filePath == "/dev/null" {
			continue
		}
		ext := strings.ToLower(filepath.Ext(filePath))
		if ext != ".go" && ext != ".ts" && ext != ".tsx" && ext != ".js" && ext != ".jsx" {
			continue
		}

		for _, hunk := range patch.Hunks {
			prevAddedComment := false
			for idx, dl := range hunk.Lines {
				if dl.Type == diff.LineDeletion {
					continue
				}
				rightLine := dl.NewLineNo
				if rightLine <= 0 {
					rightLine = hunk.NewStart + idx
				}
				trimmed := strings.TrimSpace(dl.Content)
				if dl.Type == diff.LineAddition {
					if isCommentLine(trimmed, ext) {
						prevAddedComment = true
						continue
					}
					if sym := matchExportedSymbol(dl.Content, ext); sym != "" {
						out.TotalSymbols++
						if prevAddedComment {
							out.DocumentedCount++
						} else {
							out.Suggestions = append(out.Suggestions, DocstringSuggestion{
								FilePath:   filePath,
								Line:       rightLine,
								SymbolName: sym,
								Docstring:  renderDocstring(sym, ext),
							})
						}
					}
					prevAddedComment = false
					continue
				}
				prevAddedComment = isCommentLine(trimmed, ext)
			}
		}
	}

	if out.TotalSymbols > 0 {
		cov := float64(out.DocumentedCount) / float64(out.TotalSymbols)
		out.Coverage = &cov
	}
	return out
}

func isCommentLine(trimmed, ext string) bool {
	if ext == ".go" {
		return strings.HasPrefix(trimmed, "//") || strings.HasPrefix(trimmed, "/*")
	}
	return strings.HasPrefix(trimmed, "//") || strings.HasPrefix(trimmed, "/**") || strings.HasPrefix(trimmed, "*")
}

func matchExportedSymbol(code, ext string) string {
	if ext == ".go" {
		if m := goExportFuncRe.FindStringSubmatch(code); len(m) == 2 {
			return m[1]
		}
		if m := goExportTypeRe.FindStringSubmatch(code); len(m) == 2 {
			return m[1]
		}
		return ""
	}
	if m := tsExportRe.FindStringSubmatch(code); len(m) == 2 {
		return m[1]
	}
	return ""
}

func renderDocstring(sym, ext string) string {
	if ext == ".go" {
		return fmt.Sprintf("// %s documents the exported contract for %s.", sym, sym)
	}
	return fmt.Sprintf("/**\n * %s — documents behavior, parameters, and return guarantees.\n */", sym)
}
