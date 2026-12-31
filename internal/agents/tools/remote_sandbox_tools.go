package tools

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/scandrix/backend/internal/agentharness/contracts"
	sandboxContracts "github.com/scandrix/backend/internal/sandbox/contracts"
)

// BuildRemoteSandboxTools constructs grep, readFile, listDir, and exec backed by an
// isolated remote sandbox instance (e.g., E2B MicroVM) instead of host os/exec.
func BuildRemoteSandboxTools(rc sandboxContracts.RemoteCommands) []contracts.AgentTool {
	return []contracts.AgentTool{
		&BaseNativeTool{
			ToolName: "grep",
			ToolDesc: "Search for a regex pattern in the isolated remote repository sandbox.",
			IsStrict: true,
			Schema: contracts.JSONSchema{
				Type: "object",
				Properties: map[string]contracts.JSONSchema{
					"pattern": {Type: "string"},
					"path":    {Type: "string"},
					"glob":    {Type: "string"},
				},
				Required: []string{"pattern"},
			},
			ExecHandler: func(ctx contracts.ToolContext, input any) (contracts.ToolResult, error) {
				var args struct {
					Pattern string `json:"pattern"`
					Path    string `json:"path"`
					Glob    string `json:"glob"`
				}
				raw, _ := json.Marshal(input)
				if err := json.Unmarshal(raw, &args); err != nil || strings.TrimSpace(args.Pattern) == "" {
					return contracts.ToolResult{Output: "pattern is required", IsError: true}, nil
				}
				if args.Path != "" && args.Path != "." && isSensitiveAgentFilePath(args.Path) {
					return contracts.ToolResult{Output: "access to sensitive path prohibited", IsError: true}, nil
				}
				out, err := rc.Grep(ctx.Context, args.Pattern, args.Path, args.Glob)
				if err != nil {
					return contracts.ToolResult{Output: err.Error(), IsError: true}, nil
				}
				return contracts.ToolResult{Output: out}, nil
			},
		},
		&BaseNativeTool{
			ToolName: "readFile",
			ToolDesc: "Read a line range from a file inside the isolated remote repository sandbox.",
			IsStrict: true,
			Schema: contracts.JSONSchema{
				Type: "object",
				Properties: map[string]contracts.JSONSchema{
					"path":  {Type: "string"},
					"start": {Type: "integer"},
					"end":   {Type: "integer"},
				},
				Required: []string{"path", "start", "end"},
			},
			ExecHandler: func(ctx contracts.ToolContext, input any) (contracts.ToolResult, error) {
				var args struct {
					Path  string `json:"path"`
					Start int    `json:"start"`
					End   int    `json:"end"`
				}
				raw, _ := json.Marshal(input)
				if err := json.Unmarshal(raw, &args); err != nil || strings.TrimSpace(args.Path) == "" {
					return contracts.ToolResult{Output: "path is required", IsError: true}, nil
				}
				if isSensitiveAgentFilePath(args.Path) {
					return contracts.ToolResult{Output: "access to sensitive path prohibited", IsError: true}, nil
				}
				out, err := rc.Read(ctx.Context, args.Path, args.Start, args.End)
				if err != nil {
					return contracts.ToolResult{Output: err.Error(), IsError: true}, nil
				}
				resJSON, _ := json.Marshal(map[string]string{"content": out})
				return contracts.ToolResult{Output: string(resJSON)}, nil
			},
		},
		&BaseNativeTool{
			ToolName: "listDir",
			ToolDesc: "List files and directories inside the isolated remote repository sandbox.",
			IsStrict: true,
			Schema: contracts.JSONSchema{
				Type: "object",
				Properties: map[string]contracts.JSONSchema{
					"path":     {Type: "string"},
					"maxDepth": {Type: "integer"},
				},
				Required: []string{"path"},
			},
			ExecHandler: func(ctx contracts.ToolContext, input any) (contracts.ToolResult, error) {
				var args struct {
					Path     string `json:"path"`
					MaxDepth int    `json:"maxDepth"`
				}
				raw, _ := json.Marshal(input)
				_ = json.Unmarshal(raw, &args)
				if args.MaxDepth <= 0 {
					args.MaxDepth = 2
				}
				if args.Path != "" && args.Path != "." && isSensitiveAgentFilePath(args.Path) {
					return contracts.ToolResult{Output: "access to sensitive path prohibited", IsError: true}, nil
				}
				out, err := rc.ListDir(ctx.Context, args.Path, args.MaxDepth)
				if err != nil {
					return contracts.ToolResult{Output: err.Error(), IsError: true}, nil
				}
				return contracts.ToolResult{Output: out}, nil
			},
		},
		&BaseNativeTool{
			ToolName: "exec",
			ToolDesc: "Execute a validated read-only inspection command inside the isolated remote sandbox.",
			IsStrict: true,
			Schema: contracts.JSONSchema{
				Type: "object",
				Properties: map[string]contracts.JSONSchema{
					"command": {Type: "string"},
				},
				Required: []string{"command"},
			},
			ExecHandler: func(ctx contracts.ToolContext, input any) (contracts.ToolResult, error) {
				var args struct {
					Command string `json:"command"`
				}
				raw, _ := json.Marshal(input)
				_ = json.Unmarshal(raw, &args)
				cmdStr := strings.TrimSpace(args.Command)
				if cmdStr == "" {
					return contracts.ToolResult{Output: "command is required", IsError: true}, nil
				}
				argv, err := validateReadOnlyCommand(cmdStr)
				if err != nil {
					return contracts.ToolResult{Output: fmt.Sprintf("command rejected in read-only sandbox: %v", err), IsError: true}, nil
				}
				quoted := make([]string, len(argv))
				for i, part := range argv {
					quoted[i] = sandboxContracts.ShSingleQuote(part)
				}
				res, err := rc.Exec(ctx.Context, strings.Join(quoted, " "))
				if err != nil {
					return contracts.ToolResult{Output: err.Error(), IsError: true}, nil
				}
				if res.ExitCode != 0 {
					return contracts.ToolResult{Output: fmt.Sprintf("exit %d: %s", res.ExitCode, res.Stderr), IsError: true}, nil
				}
				return contracts.ToolResult{Output: res.Stdout}, nil
			},
		},
	}
}
