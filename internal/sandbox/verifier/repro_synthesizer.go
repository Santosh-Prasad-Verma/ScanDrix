// Copyright (c) ScanDrix Authors. All rights reserved.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package verifier

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path"
	"strings"

	"github.com/scandrix/backend/internal/review/diff"
	"github.com/scandrix/backend/internal/sandbox/contracts"
)

// ApplyPatchToSource applies either a full-file replacement or a targeted snippet replacement
// against originalContent so single-hunk patches remain compilable in sandbox verification.
func ApplyPatchToSource(originalContent, existingCode, replacementCode string) string {
	trimmedRepl := strings.TrimSpace(replacementCode)
	if trimmedRepl == "" || strings.TrimSpace(originalContent) == "" {
		return replacementCode
	}
	if strings.HasPrefix(trimmedRepl, "package ") {
		return replacementCode
	}
	if ex := strings.TrimSpace(existingCode); ex != "" {
		if strings.Contains(originalContent, existingCode) {
			return strings.Replace(originalContent, existingCode, replacementCode, 1)
		}
		if strings.Contains(originalContent, ex) {
			return strings.Replace(originalContent, ex, trimmedRepl, 1)
		}
		if sLine, eLine, ok := diff.ResolveAnchorAgainstFileContent(originalContent, ex); ok && sLine > 0 && eLine >= sLine {
			lines := strings.Split(originalContent, "\n")
			if eLine <= len(lines) {
				var out []string
				out = append(out, lines[:sLine-1]...)
				out = append(out, strings.Split(trimmedRepl, "\n")...)
				out = append(out, lines[eLine:]...)
				return strings.Join(out, "\n")
			}
		}
	}
	return replacementCode
}

// SynthesizeReproTest inspects target source code in the sandbox and generates an isolated,
// non-destructive Proof-of-Bug test when the target function signature can be cleanly exercised.
func SynthesizeReproTest(
	_ context.Context,
	sb contracts.SandboxInstance,
	finding ExploitFinding,
) (reproPath, reproCode, reproCmd string, ok bool) {
	if sb == nil || !isSafeSandboxRelPath(finding.FilePath) {
		return "", "", "", false
	}
	lower := strings.ToLower(finding.FilePath)
	if !strings.HasSuffix(lower, ".go") || strings.HasSuffix(lower, "_test.go") {
		return "", "", "", false
	}

	rawBytes, err := sb.ReadFile(finding.FilePath)
	if err != nil || len(rawBytes) == 0 {
		return "", "", "", false
	}

	return SynthesizeGoReproTestFromSource(finding.FilePath, string(rawBytes), finding)
}

// SynthesizeGoReproTestFromSource AST-parses Go source text to construct a targeted Go test
// that invokes the vulnerable function with a non-destructive canary input matching finding.Type.
func SynthesizeGoReproTestFromSource(filePath, sourceCode string, finding ExploitFinding) (reproPath, reproCode, reproCmd string, ok bool) {
	if !isSafeSandboxRelPath(filePath) || strings.HasSuffix(strings.ToLower(filePath), "_test.go") {
		return "", "", "", false
	}
	fset := token.NewFileSet()
	fileAST, err := parser.ParseFile(fset, filePath, sourceCode, parser.SkipObjectResolution)
	if err != nil || fileAST == nil || fileAST.Name == nil || fileAST.Name.Name == "" {
		return "", "", "", false
	}

	targetFn := findTargetFuncDecl(fset, fileAST, finding.LineNumber)
	if targetFn == nil || targetFn.Name == nil || targetFn.Recv != nil {
		return "", "", "", false
	}

	argExprs, usedCanary, paramsOK := buildSafeGoCallArgs(targetFn.Type.Params, canaryPayloadForVuln(finding.Type))
	if !paramsOK || !usedCanary {
		return "", "", "", false
	}

	body, extraImports, retOK := buildGoAssertionBody(targetFn.Name.Name, argExprs, targetFn.Type.Results, finding.Type)
	if !retOK {
		return "", "", "", false
	}

	pkgDir := path.Dir(strings.ReplaceAll(filePath, "\\", "/"))
	testFileName := fmt.Sprintf("scandrix_pob_%s_test.go", sanitizeTestToken(finding.ID))
	if pkgDir == "" || pkgDir == "." {
		reproPath = testFileName
		reproCmd = "go test -run TestScanDrixProofOfBug_ -v ."
	} else {
		pkgDir = strings.TrimPrefix(pkgDir, "./")
		reproPath = pkgDir + "/" + testFileName
		reproCmd = "go test -run TestScanDrixProofOfBug_ -v ./" + pkgDir
	}

	var code strings.Builder
	fmt.Fprintf(&code, "package %s\n\nimport (\n", fileAST.Name.Name)
	for _, imp := range extraImports {
		fmt.Fprintf(&code, "\t%q\n", imp)
	}
	code.WriteString(")\n\n")
	fmt.Fprintf(&code, "func TestScanDrixProofOfBug_%s(t *testing.T) {\n", sanitizeTestToken(finding.ID))
	code.WriteString(body)
	code.WriteString("}\n")
	return reproPath, code.String(), reproCmd, true
}

func findTargetFuncDecl(fset *token.FileSet, fileAST *ast.File, line int) *ast.FuncDecl {
	var fallback *ast.FuncDecl
	for _, decl := range fileAST.Decls {
		fn, isFn := decl.(*ast.FuncDecl)
		if !isFn || fn.Body == nil || fn.Recv != nil {
			continue
		}
		if fallback == nil && fn.Name.Name != "main" && fn.Name.Name != "init" {
			fallback = fn
		}
		if line > 0 {
			startLine := fset.Position(fn.Pos()).Line
			endLine := fset.Position(fn.End()).Line
			if line >= startLine && line <= endLine {
				return fn
			}
		}
	}
	return fallback
}

func buildSafeGoCallArgs(params *ast.FieldList, canary string) (args []string, injectedCanary bool, ok bool) {
	if params == nil || len(params.List) == 0 {
		return nil, false, false
	}
	for _, field := range params.List {
		count := len(field.Names)
		if count == 0 {
			count = 1
		}
		for i := 0; i < count; i++ {
			expr, isStrOrBytes, supported := zeroOrCanaryGoExpr(field.Type, canary, !injectedCanary)
			if !supported {
				return nil, false, false
			}
			if isStrOrBytes && !injectedCanary {
				injectedCanary = true
			}
			args = append(args, expr)
		}
	}
	return args, injectedCanary, true
}

func zeroOrCanaryGoExpr(typ ast.Expr, canary string, injectCanary bool) (expr string, usedString bool, ok bool) {
	switch t := typ.(type) {
	case *ast.Ident:
		switch t.Name {
		case "string":
			if injectCanary {
				return fmt.Sprintf("%q", canary), true, true
			}
			return `"safe_value"`, false, true
		case "bool":
			return "false", false, true
		case "int", "int8", "int16", "int32", "int64", "uint", "uint8", "uint16", "uint32", "uint64", "rune":
			return "1", false, true
		case "float32", "float64":
			return "1.0", false, true
		}
	case *ast.ArrayType:
		if ident, okByte := t.Elt.(*ast.Ident); okByte && ident.Name == "byte" && t.Len == nil {
			if injectCanary {
				return fmt.Sprintf("[]byte(%q)", canary), true, true
			}
			return `[]byte("safe_value")`, false, true
		}
	case *ast.SelectorExpr:
		if pkgIdent, okPkg := t.X.(*ast.Ident); okPkg && pkgIdent.Name == "context" && t.Sel.Name == "Context" {
			return "context.Background()", false, true
		}
	}
	return "", false, false
}

func buildGoAssertionBody(fnName string, args []string, results *ast.FieldList, vulnType VulnerabilityType) (body string, imports []string, ok bool) {
	if results == nil || len(results.List) == 0 {
		return "", nil, false
	}
	callExpr := fmt.Sprintf("%s(%s)", fnName, strings.Join(args, ", "))
	needsCtx := strings.Contains(callExpr, "context.Background()")
	impSet := map[string]bool{"testing": true}
	if needsCtx {
		impSet["context"] = true
	}

	var retTypes []string
	for _, field := range results.List {
		count := len(field.Names)
		if count == 0 {
			count = 1
		}
		typStr := exprTypeLabel(field.Type)
		for i := 0; i < count; i++ {
			retTypes = append(retTypes, typStr)
		}
	}

	var b strings.Builder
	// Handle direct *exec.Cmd return for command-injection builders.
	if vulnType == VulnCommandInjection && len(retTypes) == 1 && retTypes[0] == "*exec.Cmd" {
		impSet["path/filepath"] = true
		fmt.Fprintf(&b, "\tcmd := %s\n", callExpr)
		b.WriteString("\tif cmd == nil {\n\t\tt.Fatal(\"expected non-nil command\")\n\t}\n")
		b.WriteString("\tbase := filepath.Base(cmd.Path)\n")
		b.WriteString("\tif base == \"sh\" || base == \"bash\" || base == \"zsh\" || base == \"dash\" || base == \"cmd\" {\n")
		b.WriteString("\t\tt.Fatalf(\"unsafe shell wrapper invoked (%q args=%v)\", cmd.Path, cmd.Args)\n")
		b.WriteString("\t}\n")
		return b.String(), sortedImportList(impSet), true
	}

	// Functions returning an error as last return value (safe validation gates should reject adversarial input).
	lastType := retTypes[len(retTypes)-1]
	if lastType == "error" {
		vars := make([]string, len(retTypes))
		for i := 0; i < len(retTypes)-1; i++ {
			vars[i] = fmt.Sprintf("r%d", i)
		}
		vars[len(retTypes)-1] = "err"
		fmt.Fprintf(&b, "\t%s := %s\n", strings.Join(vars, ", "), callExpr)
		switch vulnType {
		case VulnPathTraversal, VulnSSRF, VulnCommandInjection:
			b.WriteString("\tif err == nil {\n")
			b.WriteString("\t\tt.Fatal(\"expected adversarial input to be rejected with an error\")\n")
			b.WriteString("\t}\n")
			for i := 0; i < len(retTypes)-1; i++ {
				fmt.Fprintf(&b, "\t_ = r%d\n", i)
			}
			return b.String(), sortedImportList(impSet), true
		case VulnSQLInjection:
			if len(retTypes) >= 1 && retTypes[0] == "string" {
				impSet["strings"] = true
				b.WriteString("\tif err == nil && strings.Contains(r0, \"CANARY_SQLI_INJECT\") {\n")
				b.WriteString("\t\tt.Fatalf(\"SQL builder returned unparameterized injected payload: %s\", r0)\n")
				b.WriteString("\t}\n")
				for i := 1; i < len(retTypes)-1; i++ {
					fmt.Fprintf(&b, "\t_ = r%d\n", i)
				}
				return b.String(), sortedImportList(impSet), true
			}
		}
		return "", nil, false
	}

	// Single string / bool return values.
	if len(retTypes) == 1 && retTypes[0] == "string" {
		impSet["strings"] = true
		fmt.Fprintf(&b, "\tout := %s\n", callExpr)
		switch vulnType {
		case VulnSQLInjection:
			b.WriteString("\tif strings.Contains(out, \"CANARY_SQLI_INJECT\") {\n\t\tt.Fatalf(\"raw SQL injection canary survived unparameterized: %s\", out)\n\t}\n")
			return b.String(), sortedImportList(impSet), true
		case VulnPathTraversal:
			b.WriteString("\tif strings.Contains(out, \"..\") || strings.Contains(out, \"/etc/passwd\") {\n\t\tt.Fatalf(\"unsafe traversal path returned: %s\", out)\n\t}\n")
			return b.String(), sortedImportList(impSet), true
		case VulnInsecureLogging:
			b.WriteString("\tif strings.Contains(out, \"sk-scandrix-secret\") {\n\t\tt.Fatalf(\"sensitive secret token leaked unmasked: %s\", out)\n\t}\n")
			return b.String(), sortedImportList(impSet), true
		}
	}
	if len(retTypes) == 1 && retTypes[0] == "bool" {
		fmt.Fprintf(&b, "\tallowed := %s\n", callExpr)
		if vulnType == VulnSSRF || vulnType == VulnPathTraversal || vulnType == VulnBrokenAuth || vulnType == VulnCommandInjection {
			b.WriteString("\tif allowed {\n\t\tt.Fatal(\"adversarial payload was unexpectedly accepted\")\n\t}\n")
			return b.String(), sortedImportList(impSet), true
		}
	}

	return "", nil, false
}

func exprTypeLabel(typ ast.Expr) string {
	switch t := typ.(type) {
	case *ast.Ident:
		return t.Name
	case *ast.StarExpr:
		return "*" + exprTypeLabel(t.X)
	case *ast.SelectorExpr:
		if pkg, ok := t.X.(*ast.Ident); ok {
			return pkg.Name + "." + t.Sel.Name
		}
	}
	return "other"
}

func canaryPayloadForVuln(vulnType VulnerabilityType) string {
	switch vulnType {
	case VulnCommandInjection:
		return "; echo SCANDRIX_CMDI #"
	case VulnSQLInjection:
		return "' OR 'CANARY_SQLI_INJECT'='1' --"
	case VulnPathTraversal:
		return "../../../../etc/passwd"
	case VulnSSRF:
		return "http://169.254.169.254/latest/meta-data/"
	case VulnInsecureLogging:
		return "sk-scandrix-secret-canary-token-999999"
	default:
		return "scandrix-adversarial-canary"
	}
}

func sanitizeTestToken(id string) string {
	var b strings.Builder
	for _, r := range id {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "0"
	}
	return b.String()
}

func sortedImportList(set map[string]bool) []string {
	order := []string{"context", "path/filepath", "strings", "testing"}
	var out []string
	for _, imp := range order {
		if set[imp] {
			out = append(out, imp)
		}
	}
	return out
}
