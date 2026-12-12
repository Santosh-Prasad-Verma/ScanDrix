// ═══════════════════════════════════════════════════════════════
// ScanDrix AI - Enterprise Agent Tools Architecture
// Copyright (c) 2026 ScanDrix AI.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).
// ═══════════════════════════════════════════════════════════════

package tools

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/scandrix/backend/internal/agentharness/contracts"
	"github.com/scandrix/backend/internal/agentharness/infrastructure/tools"
	"github.com/scandrix/backend/internal/pathguard"
)

func resolveSafeAgentToolPath(rootDir, rel string, mustExist bool) (string, error) {
	trimmed := strings.TrimSpace(rel)
	if trimmed == "" || trimmed == "." {
		return pathguard.Resolve(rootDir)
	}
	if filepath.IsAbs(trimmed) {
		return "", fmt.Errorf("absolute path %q is outside repository root", rel)
	}
	if isSensitiveAgentFilePath(trimmed) {
		return "", fmt.Errorf("access to sensitive path %q is prohibited", rel)
	}
	var resolved string
	var err error
	if mustExist {
		resolved, err = pathguard.ResolveExisting(rootDir, trimmed)
	} else {
		resolved, err = pathguard.ResolvePath(rootDir, trimmed)
	}
	if err != nil {
		return "", err
	}
	relClean, relErr := filepath.Rel(rootDir, resolved)
	if relErr != nil || strings.HasPrefix(relClean, "..") {
		return "", fmt.Errorf("path %q escapes repository root", rel)
	}
	if isSensitiveAgentFilePath(relClean) {
		return "", fmt.Errorf("access to sensitive path %q is prohibited", rel)
	}
	return resolved, nil
}

func isSensitiveAgentFilePath(rel string) bool {
	for _, seg := range strings.Split(filepath.ToSlash(rel), "/") {
		lower := strings.ToLower(seg)
		if lower == ".git" || lower == ".ssh" || lower == ".aws" || lower == ".gnupg" ||
			lower == ".env" || strings.HasPrefix(lower, ".env.") ||
			strings.HasPrefix(lower, "id_rsa") || strings.HasPrefix(lower, "id_ed25519") ||
			strings.HasSuffix(lower, ".pem") || strings.HasSuffix(lower, ".key") ||
			strings.HasSuffix(lower, ".p12") || strings.HasSuffix(lower, ".pfx") {
			return true
		}
	}
	return false
}

// BaseNativeTool implements contracts.AgentTool.
type BaseNativeTool struct {
	ToolName    string
	ToolDesc    string
	Schema      contracts.JSONSchema
	IsStrict    bool
	ExecHandler func(ctx contracts.ToolContext, input any) (contracts.ToolResult, error)
}

func (b *BaseNativeTool) Name() string                      { return b.ToolName }
func (b *BaseNativeTool) Description() string               { return b.ToolDesc }
func (b *BaseNativeTool) InputSchema() contracts.JSONSchema { return b.Schema }
func (b *BaseNativeTool) Strict() bool                      { return b.IsStrict }
func (b *BaseNativeTool) Execute(ctx contracts.ToolContext, input any) (contracts.ToolResult, error) {
	return b.ExecHandler(ctx, input)
}

// GrepMatch describes an individual search result.
type GrepMatch struct {
	Path       string `json:"path"`
	LineNumber int    `json:"line_number"`
	LineText   string `json:"line_text"`
}

const (
	maxAgentGrepFileBytes = 2 * 1024 * 1024
	maxAgentScanLineBytes = 512 * 1024
)

func scanGrepFile(openPath, relPath string, re *regexp.Regexp, matches *[]GrepMatch, maxMatches int) error {
	file, err := os.Open(openPath)
	if err != nil {
		return nil
	}
	defer file.Close()

	// Skip binary blobs cleanly before line scanning.
	var peek [512]byte
	if n, _ := file.Read(peek[:]); n > 0 {
		if bytes.IndexByte(peek[:n], 0) >= 0 {
			return nil
		}
		if _, sErr := file.Seek(0, 0); sErr != nil {
			return nil
		}
	}

	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 0, 64*1024), maxAgentScanLineBytes)
	lineNo := 1
	for scanner.Scan() {
		line := scanner.Text()
		if re.MatchString(line) {
			*matches = append(*matches, GrepMatch{
				Path:       relPath,
				LineNumber: lineNo,
				LineText:   strings.TrimSpace(line),
			})
			if len(*matches) >= maxMatches {
				return fmt.Errorf("reached match ceiling")
			}
		}
		lineNo++
	}
	return nil
}

// BuildGrepTool constructs the repository regex search tool.
func BuildGrepTool(rootDir string) contracts.AgentTool {
	return &BaseNativeTool{
		ToolName: "grep",
		ToolDesc: "Search for a regex pattern in the repository. Returns matching lines with file path and line number. Use to find symbols, references, configuration entries, or any text occurrence.",
		IsStrict: true,
		Schema: contracts.JSONSchema{
			Type: "object",
			Properties: map[string]contracts.JSONSchema{
				"pattern": {
					Type:        "string",
					Description: "Regex pattern to search for. Case-sensitive.",
				},
				"path": {
					Type:        "string",
					Description: "Optional sub-path to scope the search (relative to repo root). Defaults to current directory.",
				},
				"glob": {
					Type:        "string",
					Description: "Optional glob filter (e.g. '*.go', '*.ts') to restrict file types.",
				},
			},
			Required: []string{"pattern"},
		},
		ExecHandler: func(ctx contracts.ToolContext, input any) (contracts.ToolResult, error) {
			var args struct {
				Pattern string `json:"pattern"`
				Path    string `json:"path"`
				Glob    string `json:"glob"`
			}
			rawBytes, _ := json.Marshal(input)
			if err := json.Unmarshal(rawBytes, &args); err != nil {
				return contracts.ToolResult{Output: fmt.Sprintf("invalid input: %v", err), IsError: true}, nil
			}

			if args.Pattern == "" {
				return contracts.ToolResult{Output: "pattern is required", IsError: true}, nil
			}

			re, err := regexp.Compile(args.Pattern)
			if err != nil {
				return contracts.ToolResult{Output: fmt.Sprintf("invalid regex pattern: %v", err), IsError: true}, nil
			}

			targetDir, err := resolveSafeAgentToolPath(rootDir, args.Path, true)
			if err != nil {
				return contracts.ToolResult{Output: fmt.Sprintf("invalid path: %v", err), IsError: true}, nil
			}

			var matches []GrepMatch
			maxMatches := 100
			if envMax := os.Getenv("SCANDRIX_AGENT_GREP_MAX_MATCHES"); envMax != "" {
				if parsed, err := strconv.Atoi(envMax); err == nil && parsed > 0 {
					maxMatches = parsed
				}
			}

			_ = filepath.Walk(targetDir, func(p string, info os.FileInfo, walkErr error) error {
				if walkErr != nil || info == nil {
					return nil
				}
				relPath, relErr := filepath.Rel(rootDir, p)
				if relErr != nil || strings.HasPrefix(relPath, "..") {
					if info.IsDir() {
						return filepath.SkipDir
					}
					return nil
				}
				if info.IsDir() {
					if info.Name() == ".git" || info.Name() == "node_modules" || info.Name() == "vendor" ||
						(relPath != "." && isSensitiveAgentFilePath(relPath)) {
						return filepath.SkipDir
					}
					return nil
				}
				if isSensitiveAgentFilePath(relPath) {
					return nil
				}

				targetToOpen := p
				if info.Mode()&os.ModeSymlink != 0 {
					resolved, sErr := pathguard.ResolveExisting(rootDir, relPath)
					if sErr != nil {
						return nil
					}
					resolvedRel, rErr := filepath.Rel(rootDir, resolved)
					if rErr != nil || isSensitiveAgentFilePath(resolvedRel) {
						return nil
					}
					st, stErr := os.Stat(resolved)
					if stErr != nil || st.IsDir() || st.Size() > maxAgentGrepFileBytes {
						return nil
					}
					targetToOpen = resolved
				} else if info.Size() > maxAgentGrepFileBytes {
					return nil
				}

				if args.Glob != "" {
					matched, _ := filepath.Match(args.Glob, filepath.Base(p))
					if !matched {
						return nil
					}
				}

				return scanGrepFile(targetToOpen, relPath, re, &matches, maxMatches)
			})

			outJSON, _ := json.Marshal(map[string]any{"matches": matches})
			return contracts.ToolResult{Output: string(outJSON)}, nil
		},
	}
}

// BuildReadFileTool constructs the line-bounded file reader.
func BuildReadFileTool(rootDir string) contracts.AgentTool {
	return &BaseNativeTool{
		ToolName: "readFile",
		ToolDesc: "Read a file from the repository between two line numbers (1-indexed, inclusive). Use to inspect implementation details after grep.",
		IsStrict: true,
		Schema: contracts.JSONSchema{
			Type: "object",
			Properties: map[string]contracts.JSONSchema{
				"path": {
					Type:        "string",
					Description: "Repo-relative path to the file.",
				},
				"start": {
					Type:        "integer",
					Description: "First line to return (1-indexed, inclusive).",
				},
				"end": {
					Type:        "integer",
					Description: "Last line to return (1-indexed, inclusive).",
				},
			},
			Required: []string{"path", "start", "end"},
		},
		ExecHandler: func(ctx contracts.ToolContext, input any) (contracts.ToolResult, error) {
			var args struct {
				Path  string `json:"path"`
				Start int    `json:"start"`
				End   int    `json:"end"`
			}
			rawBytes, _ := json.Marshal(input)
			if err := json.Unmarshal(rawBytes, &args); err != nil {
				return contracts.ToolResult{Output: fmt.Sprintf("invalid input: %v", err), IsError: true}, nil
			}

			if args.Path == "" {
				return contracts.ToolResult{Output: "path is required", IsError: true}, nil
			}
			if args.Start <= 0 {
				args.Start = 1
			}
			if args.End < args.Start {
				args.End = args.Start + 100
			}

			fullPath, err := resolveSafeAgentToolPath(rootDir, args.Path, true)
			if err != nil {
				return contracts.ToolResult{Output: fmt.Sprintf("invalid file path: %v", err), IsError: true}, nil
			}
			file, err := os.Open(fullPath)
			if err != nil {
				return contracts.ToolResult{Output: fmt.Sprintf("failed to read file: %v", err), IsError: true}, nil
			}
			defer file.Close()

			scanner := bufio.NewScanner(file)
			scanner.Buffer(make([]byte, 0, 64*1024), 512*1024)
			currentLine := 1
			var builder strings.Builder

			for scanner.Scan() {
				if currentLine >= args.Start && currentLine <= args.End {
					builder.WriteString(fmt.Sprintf("%4d | %s\n", currentLine, scanner.Text()))
				}
				if currentLine > args.End {
					break
				}
				currentLine++
			}

			resJSON, _ := json.Marshal(map[string]string{"content": builder.String()})
			return contracts.ToolResult{Output: string(resJSON)}, nil
		},
	}
}

// BuildListDirTool constructs the directory listing tool.
func BuildListDirTool(rootDir string) contracts.AgentTool {
	return &BaseNativeTool{
		ToolName: "listDir",
		ToolDesc: "List files and folders under a directory in the repository, up to a maximum depth. Use to explore unfamiliar projects.",
		IsStrict: true,
		Schema: contracts.JSONSchema{
			Type: "object",
			Properties: map[string]contracts.JSONSchema{
				"path": {
					Type:        "string",
					Description: "Repo-relative directory path.",
				},
				"maxDepth": {
					Type:        "integer",
					Description: "Maximum recursion depth. Default 2.",
				},
			},
			Required: []string{"path"},
		},
		ExecHandler: func(ctx contracts.ToolContext, input any) (contracts.ToolResult, error) {
			var args struct {
				Path     string `json:"path"`
				MaxDepth int    `json:"maxDepth"`
			}
			rawBytes, _ := json.Marshal(input)
			_ = json.Unmarshal(rawBytes, &args)

			if args.MaxDepth <= 0 {
				args.MaxDepth = 2
			}
			if args.MaxDepth > 10 {
				args.MaxDepth = 10
			}

			targetDir, err := resolveSafeAgentToolPath(rootDir, args.Path, true)
			if err != nil {
				return contracts.ToolResult{Output: fmt.Sprintf("invalid path: %v", err), IsError: true}, nil
			}

			var listings []string
			baseDepth := len(strings.Split(filepath.Clean(targetDir), string(filepath.Separator)))

			_ = filepath.Walk(targetDir, func(p string, info os.FileInfo, err error) error {
				if err != nil || info == nil {
					return nil
				}
				rel, relErr := filepath.Rel(rootDir, p)
				if relErr != nil || strings.HasPrefix(rel, "..") {
					if info.IsDir() {
						return filepath.SkipDir
					}
					return nil
				}
				if info.IsDir() && (info.Name() == ".git" || info.Name() == "node_modules" || info.Name() == "vendor" ||
					(rel != "." && isSensitiveAgentFilePath(rel))) {
					return filepath.SkipDir
				}
				if rel != "." && isSensitiveAgentFilePath(rel) {
					return nil
				}
				if info.Mode()&os.ModeSymlink != 0 {
					resolved, sErr := pathguard.ResolveExisting(rootDir, rel)
					if sErr != nil {
						return nil
					}
					if resolvedRel, rErr := filepath.Rel(rootDir, resolved); rErr != nil || isSensitiveAgentFilePath(resolvedRel) {
						return nil
					}
				}
				currentDepth := len(strings.Split(filepath.Clean(p), string(filepath.Separator))) - baseDepth
				if currentDepth > args.MaxDepth {
					if info.IsDir() {
						return filepath.SkipDir
					}
					return nil
				}

				if rel != "." {
					if info.IsDir() {
						listings = append(listings, rel+"/")
					} else {
						listings = append(listings, rel)
					}
				}
				return nil
			})

			resJSON, _ := json.Marshal(map[string]any{"listing": listings})
			return contracts.ToolResult{Output: string(resJSON)}, nil
		},
	}
}

// BuildExecTool constructs the read-only shell command execution sandbox.
func BuildExecTool(rootDir string) contracts.AgentTool {
	return &BaseNativeTool{
		ToolName: "exec",
		ToolDesc: "Run a read-only command inside the sandbox without a shell. Use sparingly for ad-hoc read-only inspection (git log, cat, git diff).",
		IsStrict: true,
		Schema: contracts.JSONSchema{
			Type: "object",
			Properties: map[string]contracts.JSONSchema{
				"command": {
					Type:        "string",
					Description: "Command line to run without a shell. Must be read-only (no writes, no network calls outside the sandbox).",
				},
			},
			Required: []string{"command"},
		},
		ExecHandler: func(ctx contracts.ToolContext, input any) (contracts.ToolResult, error) {
			var args struct {
				Command string `json:"command"`
			}
			rawBytes, _ := json.Marshal(input)
			_ = json.Unmarshal(rawBytes, &args)

			cmdStr := strings.TrimSpace(args.Command)
			if cmdStr == "" {
				return contracts.ToolResult{Output: "command is required", IsError: true}, nil
			}

			// Security guard: allow only read-only commands, and execute them
			// without a shell.
			//
			// This used to be a blocklist of destructive words checked with
			// strings.HasPrefix, followed by `sh -c cmdStr`. Every shell
			// metacharacter was therefore live and the blocklist was defeated by
			// anything that merely started with an allowed word:
			// `cat x; rm -rf /`, `echo hi && rm -rf /`, `$(rm -rf /)`.
			// gosec G702. Now it is an allowlist of binaries plus a literal
			// argument vector passed straight to exec, with no shell involved.
			argv, err := validateReadOnlyCommandInRoot(cmdStr, rootDir)
			if err != nil {
				return contracts.ToolResult{
					Output:  fmt.Sprintf("command rejected in read-only sandbox: %v", err),
					IsError: true,
				}, nil
			}

			timeoutSec := 5
			if envTimeout := os.Getenv("SCANDRIX_AGENT_EXEC_TIMEOUT_SECONDS"); envTimeout != "" {
				if parsed, err := strconv.Atoi(envTimeout); err == nil && parsed > 0 {
					timeoutSec = parsed
				}
			}

			execCtx, cancel := context.WithTimeout(ctx.Context, time.Duration(timeoutSec)*time.Second)
			defer cancel()

			pathEnv := os.Getenv("PATH")
			if pathEnv == "" {
				pathEnv = "/usr/local/bin:/usr/bin:/bin"
			}
			// No shell: argv[0] is executed directly, so metacharacters in any
			// argument are inert data rather than syntax.
			// #nosec G702 -- the taint is neutralised before this line:
			// validateReadOnlyCommand tokenises the input and admits it only if
			// argv[0] is on commandAllowlist, argv[1:] contains no shell
			// metacharacters, and any `git` subcommand is read-only. exec is
			// given argv directly, so no shell parses the arguments and
			// metacharacters cannot be syntax. gosec's taint analysis does not
			// follow the allowlist, hence the annotation. See
			// readonly_command.go and its tests for the bypasses it blocks.
			cmd := exec.CommandContext(execCtx, argv[0], argv[1:]...)
			cmd.Dir = rootDir
			cmd.Env = []string{
				"PATH=" + pathEnv,
				"HOME=" + rootDir,
				"TMPDIR=" + rootDir,
				"LC_ALL=C",
				"GIT_CONFIG_GLOBAL=/dev/null",
				"GIT_CONFIG_NOSYSTEM=1",
				"GIT_TERMINAL_PROMPT=0",
			}

			var outBuf, errBuf bytes.Buffer
			cmd.Stdout = &outBuf
			cmd.Stderr = &errBuf

			err = cmd.Run()
			if err != nil {
				return contracts.ToolResult{
					Output:  fmt.Sprintf("error executing command: %v\nstderr: %s", err, errBuf.String()),
					IsError: true,
				}, nil
			}

			return contracts.ToolResult{
				Output: outBuf.String(),
			}, nil
		},
	}
}

// BuildNativeToolsRegistry packs grep, readFile, listDir, and exec into an InMemoryToolRegistry.
func BuildNativeToolsRegistry(rootDir string) contracts.ToolRegistry {
	return tools.NewInMemoryToolRegistry(
		BuildGrepTool(rootDir),
		BuildReadFileTool(rootDir),
		BuildListDirTool(rootDir),
		BuildExecTool(rootDir),
	)
}
