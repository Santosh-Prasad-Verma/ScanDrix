// ═══════════════════════════════════════════════════════════════
// ScanDrix AI - Enterprise Agent Tools Architecture
// Copyright (c) 2026 ScanDrix AI.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).
// ═══════════════════════════════════════════════════════════════

package tools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/scandrix/backend/internal/agentharness/contracts"
)

func TestNativeTools_Execution(t *testing.T) {
	tempDir := t.TempDir()

	// Create dummy test files
	file1 := filepath.Join(tempDir, "sample.go")
	content1 := `package sample

// ImportantFunction does calculation
func ImportantFunction(a int) int {
	return a * 42
}
`
	if err := os.WriteFile(file1, []byte(content1), 0644); err != nil {
		t.Fatalf("failed to write sample file: %v", err)
	}

	subDir := filepath.Join(tempDir, "pkg")
	_ = os.Mkdir(subDir, 0755)
	file2 := filepath.Join(subDir, "readme.txt")
	_ = os.WriteFile(file2, []byte("Documentation goes here"), 0644)

	reg := BuildNativeToolsRegistry(tempDir)
	toolCtx := contracts.ToolContext{
		RunID:   "test-run",
		Context: context.Background(),
	}

	// 1. Test Grep Tool
	grepTool, ok := reg.Get("grep")
	if !ok {
		t.Fatalf("grep tool not registered")
	}
	grepRes, err := grepTool.Execute(toolCtx, map[string]any{"pattern": "ImportantFunction"})
	if err != nil || grepRes.IsError {
		t.Fatalf("grep failed: %v, res=%v", err, grepRes)
	}
	if !strings.Contains(grepRes.Output, "sample.go") {
		t.Errorf("expected grep output to contain sample.go, got: %s", grepRes.Output)
	}

	// 2. Test ReadFile Tool
	readTool, ok := reg.Get("readFile")
	if !ok {
		t.Fatalf("readFile tool not registered")
	}
	readRes, err := readTool.Execute(toolCtx, map[string]any{
		"path":  "sample.go",
		"start": 3,
		"end":   5,
	})
	if err != nil || readRes.IsError {
		t.Fatalf("readFile failed: %v, res=%v", err, readRes)
	}
	if !strings.Contains(readRes.Output, "ImportantFunction") {
		t.Errorf("expected lines 3-5 to contain ImportantFunction, got: %s", readRes.Output)
	}

	// 3. Test ListDir Tool
	listTool, ok := reg.Get("listDir")
	if !ok {
		t.Fatalf("listDir tool not registered")
	}
	listRes, err := listTool.Execute(toolCtx, map[string]any{
		"path":     ".",
		"maxDepth": 2,
	})
	if err != nil || listRes.IsError {
		t.Fatalf("listDir failed: %v, res=%v", err, listRes)
	}
	if !strings.Contains(listRes.Output, "sample.go") || !strings.Contains(listRes.Output, "pkg/") {
		t.Errorf("expected listDir to list sample.go and pkg/, got: %s", listRes.Output)
	}

	// 4. Test Exec Tool (Read-only guard)
	execTool, ok := reg.Get("exec")
	if !ok {
		t.Fatalf("exec tool not registered")
	}
	// Safe command
	safeRes, err := execTool.Execute(toolCtx, map[string]any{"command": "echo 'hello world'"})
	if err != nil || safeRes.IsError {
		t.Fatalf("exec safe failed: %v, res=%v", err, safeRes)
	}
	if !strings.Contains(safeRes.Output, "hello world") {
		t.Errorf("expected hello world, got: %s", safeRes.Output)
	}

	// Disallowed destructive command
	badRes, err := execTool.Execute(toolCtx, map[string]any{"command": "rm -rf /tmp/xyz"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !badRes.IsError || !strings.Contains(badRes.Output, "not permitted in a read-only sandbox") {
		t.Errorf("expected not-permitted error for rm command, got: %v", badRes)
	}
}

func TestNativeTools_BlocksSymlinkEscapesAndSensitiveFiles(t *testing.T) {
	outsideDir := t.TempDir()
	outsideSecret := filepath.Join(outsideDir, "outside.txt")
	if err := os.WriteFile(outsideSecret, []byte("OUTSIDE_SECRET_TOKEN\n"), 0600); err != nil {
		t.Fatalf("write outside file: %v", err)
	}

	sandboxDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(sandboxDir, "app.go"), []byte("package main\n// safe marker SAFE_MATCH\n"), 0644)
	_ = os.WriteFile(filepath.Join(sandboxDir, ".env"), []byte("API_KEY=OUTSIDE_SECRET_TOKEN\n"), 0600)
	_ = os.Symlink(outsideSecret, filepath.Join(sandboxDir, "escape.txt"))
	_ = os.Symlink(outsideDir, filepath.Join(sandboxDir, "escapedir"))

	reg := BuildNativeToolsRegistry(sandboxDir)
	ctx := contracts.ToolContext{RunID: "sec-test", Context: context.Background()}

	// 1. Exec tool must reject reading symlink target outside sandboxDir
	execTool, _ := reg.Get("exec")
	for _, cmd := range []string{"cat escape.txt", "grep OUTSIDE escape.txt", "head escapedir/outside.txt", "find -L . -type f"} {
		res, err := execTool.Execute(ctx, map[string]any{"command": cmd})
		if err != nil {
			t.Fatalf("unexpected error running exec %q: %v", cmd, err)
		}
		if !res.IsError || strings.Contains(res.Output, "OUTSIDE_SECRET_TOKEN") {
			t.Fatalf("expected exec %q to fail without reading outside secret, got: %+v", cmd, res)
		}
	}

	// 2. Grep tool must skip escaping symlinks and .env without matching secrets
	grepTool, _ := reg.Get("grep")
	grepRes, err := grepTool.Execute(ctx, map[string]any{"pattern": "OUTSIDE_SECRET_TOKEN"})
	if err != nil || grepRes.IsError {
		t.Fatalf("grep execution error: %v %v", err, grepRes)
	}
	if strings.Contains(grepRes.Output, "OUTSIDE_SECRET_TOKEN") || strings.Contains(grepRes.Output, "escape.txt") || strings.Contains(grepRes.Output, ".env") {
		t.Fatalf("grep leaked secret/symlink/sensitive file: %s", grepRes.Output)
	}

	// 3. ListDir tool must omit .env and escaping symlinks
	listTool, _ := reg.Get("listDir")
	listRes, err := listTool.Execute(ctx, map[string]any{"path": ".", "maxDepth": 2})
	if err != nil || listRes.IsError {
		t.Fatalf("listDir error: %v %v", err, listRes)
	}
	if strings.Contains(listRes.Output, ".env") || strings.Contains(listRes.Output, "escape.txt") || strings.Contains(listRes.Output, "escapedir") {
		t.Fatalf("listDir disclosed sensitive file or escaping symlink: %s", listRes.Output)
	}
	if !strings.Contains(listRes.Output, "app.go") {
		t.Fatalf("listDir omitted normal file app.go: %s", listRes.Output)
	}
}
