// ═══════════════════════════════════════════════════════════════
// ScanDrix AI - Enterprise MCP Server Engine
// File: server.go
// Copyright (c) 2026 ScanDrix AI.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).
// ═══════════════════════════════════════════════════════════════

package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/mcp/protocol"
	"github.com/scandrix/backend/internal/mcp/tools"
	"github.com/scandrix/backend/internal/review/artifacts"
	"github.com/scandrix/backend/internal/review/diff"
	"github.com/scandrix/backend/internal/review/gates"
	"github.com/scandrix/backend/internal/review/knowledge"
	"github.com/scandrix/backend/internal/rules"
	"github.com/scandrix/backend/pkg/models"
)

// JSONRPCRequest represents an incoming MCP JSON-RPC 2.0 message.
type JSONRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      any             `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

// JSONRPCResponse represents an outgoing MCP JSON-RPC 2.0 response.
type JSONRPCResponse struct {
	JSONRPC string `json:"jsonrpc"`
	ID      any    `json:"id"`
	Result  any    `json:"result,omitempty"`
	Error   any    `json:"error,omitempty"`
}

// Server provides the Model Context Protocol engine over stdio or HTTP.
type Server struct {
	evaluator     *rules.Evaluator
	mu            sync.RWMutex
	tools         map[string]tools.MCPTool
	toolList      []tools.MCPTool
	issuesTools   map[string]tools.MCPTool
	issuesList    []tools.MCPTool
	instanceID    string
	gateStore     gates.GateStore
	artifactStore artifacts.ArtifactStore
	backends      *tools.LiveBackends
}

// WithLiveStores attaches durable tenant-scoped gate & artifact stores for live PR queries.
func (s *Server) WithLiveStores(gs gates.GateStore, as artifacts.ArtifactStore) *Server {
	if s != nil {
		s.mu.Lock()
		s.gateStore = gs
		s.artifactStore = as
		s.mu.Unlock()
	}
	return s
}

// WithLiveBackends attaches durable tenant-scoped DB/SCM backends so remote HTTP MCP tool
// calls never touch server CWD or process-local global maps.
func (s *Server) WithLiveBackends(code tools.CodeBackend, issues tools.IssuesBackend, rulesMem tools.RulesAndMemoryBackend) *Server {
	if s != nil {
		if s.backends == nil {
			s.backends = &tools.LiveBackends{}
		}
		s.backends.Set(code, issues, rulesMem)
	}
	return s
}

// WithSecurityBackend attaches the durable multi-tenant security scan & findings backend.
func (s *Server) WithSecurityBackend(sec tools.SecurityBackend) *Server {
	if s != nil {
		if s.backends == nil {
			s.backends = &tools.LiveBackends{}
		}
		s.backends.SetSecurity(sec)
	}
	return s
}

// WithPlanningBackend attaches the durable multi-tenant Coding Plan backend (`list_coding_plans`, `get_coding_plan`).
func (s *Server) WithPlanningBackend(pl tools.PlanningBackend) *Server {
	if s != nil {
		if s.backends == nil {
			s.backends = &tools.LiveBackends{}
		}
		s.backends.SetPlanning(pl)
	}
	return s
}

// WithPlatformSuiteBackend attaches Triage, Explain, Verify, and Scheduled Report MCP tools.
func (s *Server) WithPlatformSuiteBackend(ps tools.PlatformSuiteBackend) *Server {
	if s != nil {
		if s.backends == nil {
			s.backends = &tools.LiveBackends{}
		}
		s.backends.SetPlatformSuite(ps)
	}
	return s
}

// NewServer initializes the MCP server with complete tool suites.
func NewServer() *Server {
	evaluator, _ := rules.NewEvaluator(rules.DefaultCatalog())
	host, _ := os.Hostname()
	if host == "" {
		host = "scandrix-mcp-node"
	}

	s := &Server{
		evaluator:   evaluator,
		tools:       make(map[string]tools.MCPTool),
		issuesTools: make(map[string]tools.MCPTool),
		instanceID:  host,
		backends:    &tools.LiveBackends{},
	}

	// 1. Register Code Management tools
	for _, t := range tools.GetCodeManagementToolsWithBackends(s.backends) {
		s.registerTool(t)
	}

	// 2. Register ScanDrix review finding issues tools
	for _, t := range tools.GetReviewIssuesToolsWithBackends(s.backends) {
		s.registerTool(t)
	}

	// 3. Register Drixy Rules and Memories tools
	for _, t := range tools.GetDrixyRulesToolsWithBackends(s.backends) {
		s.registerTool(t)
	}

	// 3b. Register ScanDrix Secure v2 tools (/v1/security/* MCP surface)
	for _, t := range tools.GetSecurityToolsWithBackends(s.backends) {
		s.registerTool(t)
	}

	// 3c. Register CodeRabbit Plan tools (`list_coding_plans`, `get_coding_plan`)
	for _, t := range tools.GetPlanningToolsWithBackends(s.backends) {
		s.registerTool(t)
	}

	// 3d. Register Triage, Explain, Verify, and Reports MCP tools
	for _, t := range tools.GetPlatformSuiteToolsWithBackends(s.backends) {
		s.registerTool(t)
	}

	// 4. Register SCM issue tools dedicated to /mcp/issues
	for _, t := range tools.GetSCMIssuesToolsWithBackends(s.backends) {
		s.issuesTools[t.Name] = t
		s.issuesList = append(s.issuesList, t)
	}

	// 5. Register diff review tools
	s.registerTool(tools.MCPTool{
		Name:        "drixy_review_diff",
		Description: "Trigger an autonomous Drixy AI code review on a git unified diff.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"diff": map[string]string{
					"type":        "string",
					"description": "Unified git diff string to analyze",
				},
			},
			"required": []string{"diff"},
		},
		Handler: s.handleDiffReview,
	})

	s.registerTool(tools.MCPTool{
		Name:        "scandrix_review_diff",
		Description: "Analyze a git unified diff for security vulnerabilities, bugs, and compliance defects.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"diff": map[string]string{
					"type":        "string",
					"description": "Unified git diff string to analyze",
				},
			},
			"required": []string{"diff"},
		},
		Handler: s.handleDiffReview,
	})

	s.registerTool(tools.MCPTool{
		Name:        "drixy_list_rules",
		Description: "List all active Drixy static security and quality rules (.drixy/rules/).",
		InputSchema: map[string]any{"type": "object"},
		Handler:     s.handleListRules,
	})

	s.registerTool(tools.MCPTool{
		Name:        "scandrix_list_rules",
		Description: "List all active static security and defect rules currently loaded in ScanDrix.",
		InputSchema: map[string]any{"type": "object"},
		Handler:     s.handleListRules,
	})

	s.registerTool(tools.MCPTool{
		Name:        "drixy_generate_artifacts",
		Description: "Generate Mermaid sequence diagram and docstring suggestions from a git unified diff.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"diff": map[string]string{
					"type":        "string",
					"description": "Unified git diff string to synthesize review artifacts from",
				},
			},
			"required": []string{"diff"},
		},
		Handler: s.handleGenerateArtifacts,
	})

	s.registerTool(tools.MCPTool{
		Name:        "drixy_gate_status",
		Description: "Evaluate ScanDrix pre-merge gate checks against finding severity counts and PR state.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"criticalCount":     map[string]string{"type": "integer"},
				"highCount":         map[string]string{"type": "integer"},
				"unresolvedThreads": map[string]string{"type": "integer"},
				"mode":              map[string]string{"type": "string"},
			},
		},
		Handler: s.handleGateStatus,
	})

	return s
}

func (s *Server) registerTool(t tools.MCPTool) {
	s.tools[t.Name] = t
	s.toolList = append(s.toolList, t)
}

func (s *Server) handleDiffReview(ctx context.Context, args map[string]any) (any, error) {
	diffStr, _ := args["diff"].(string)
	if diffStr == "" {
		return nil, fmt.Errorf("missing diff argument")
	}

	patches, err := diff.ParseUnifiedDiff(strings.NewReader(diffStr))
	if err != nil {
		return nil, fmt.Errorf("failed parsing diff: %w", err)
	}

	findings := s.evaluator.EvaluatePatches(uuid.New(), uuid.New(), patches)
	return map[string]any{
		"verdict":  "EVALUATED",
		"findings": findings,
	}, nil
}

func (s *Server) handleListRules(ctx context.Context, args map[string]any) (any, error) {
	return rules.DefaultCatalog(), nil
}

func (s *Server) handleGenerateArtifacts(ctx context.Context, args map[string]any) (any, error) {
	diffStr, _ := args["diff"].(string)
	repoID, _ := args["repositoryId"].(string)
	prNum := intArg(args, "pullNumber")
	if strings.TrimSpace(diffStr) == "" && strings.TrimSpace(repoID) != "" && prNum > 0 {
		s.mu.RLock()
		as := s.artifactStore
		s.mu.RUnlock()
		if as != nil {
			if wsID, err := auth.WorkspaceFromContext(ctx); err == nil && wsID != uuid.Nil {
				stored, err := as.ListArtifacts(ctx, wsID, strings.TrimSpace(repoID), prNum)
				if err == nil {
					return map[string]any{
						"source":       "database",
						"repositoryId": repoID,
						"pullNumber":   prNum,
						"artifacts":    stored,
					}, nil
				}
			}
		}
	}
	if strings.TrimSpace(diffStr) == "" {
		return nil, fmt.Errorf("missing required diff argument (or persisted repositoryId + pullNumber)")
	}
	if !strings.Contains(diffStr, "diff --git ") {
		for _, line := range strings.Split(diffStr, "\n") {
			if strings.HasPrefix(line, "+++ b/") {
				p := strings.TrimSpace(strings.TrimPrefix(line, "+++ b/"))
				if p != "" {
					diffStr = fmt.Sprintf("diff --git a/%s b/%s\n%s", p, p, diffStr)
				}
				break
			}
		}
	}
	patches, err := diff.ParseUnifiedDiff(strings.NewReader(diffStr))
	if err != nil {
		return nil, fmt.Errorf("failed parsing diff: %w", err)
	}
	changedFiles := make([]string, 0, len(patches))
	for _, p := range patches {
		if p != nil && p.NewPath != "" && p.NewPath != "/dev/null" {
			changedFiles = append(changedFiles, p.NewPath)
		}
	}
	seqDiagram, _ := artifacts.GenerateSequenceDiagram(changedFiles, knowledge.NewSymbolIndex(), knowledge.NewCallGraph())
	docAnalysis := artifacts.AnalyzeDocstrings(patches)
	return map[string]any{
		"changedFiles":      changedFiles,
		"sequenceDiagram":   seqDiagram,
		"docstringAnalysis": docAnalysis,
	}, nil
}

func intArg(args map[string]any, k string) int {
	if v, ok := args[k].(float64); ok && v > 0 {
		return int(v)
	}
	if v, ok := args[k].(int); ok && v > 0 {
		return v
	}
	return 0
}

func (s *Server) handleGateStatus(ctx context.Context, args map[string]any) (any, error) {
	repoID, _ := args["repositoryId"].(string)
	prNum := intArg(args, "pullNumber")
	if strings.TrimSpace(repoID) != "" && prNum > 0 {
		s.mu.RLock()
		gs := s.gateStore
		s.mu.RUnlock()
		if gs != nil {
			if wsID, err := auth.WorkspaceFromContext(ctx); err == nil && wsID != uuid.Nil {
				checks, err := gs.ListGateEvaluations(ctx, wsID, strings.TrimSpace(repoID), prNum)
				if err == nil && len(checks) > 0 {
					return map[string]any{
						"source":       "database",
						"repositoryId": repoID,
						"pullNumber":   prNum,
						"checks":       checks,
					}, nil
				}
			}
		}
	}
	policy := gates.DefaultGatePolicyConfig()
	if mStr, _ := args["mode"].(string); strings.TrimSpace(mStr) != "" {
		candidate := gates.GatePolicyConfig{
			Enabled:             true,
			Mode:                gates.GateMode(strings.ToLower(strings.TrimSpace(mStr))),
			FromProtectedBranch: false,
		}
		policy, _ = gates.MergePoliciesSafely(policy, &candidate)
	}
	critCount := intArg(args, "criticalCount")
	highCount := intArg(args, "highCount")
	findings := make([]models.CodeFinding, 0, critCount+highCount)
	for i := 0; i < critCount; i++ {
		findings = append(findings, models.CodeFinding{Severity: "critical"})
	}
	for i := 0; i < highCount; i++ {
		findings = append(findings, models.CodeFinding{Severity: "high"})
	}
	var unresolvedPtr *int
	if _, hasUnres := args["unresolvedThreads"]; hasUnres {
		u := intArg(args, "unresolvedThreads")
		unresolvedPtr = &u
	}
	summary := gates.NewEngine(nil, nil).Evaluate(policy, gates.GateInput{
		WorkspaceID:            uuid.New(),
		Findings:               findings,
		UnresolvedThreadsCount: unresolvedPtr,
	})
	return summary, nil
}

// ExtractMcpRequestMetadata extracts audit and tracing fields from a JSON-RPC request.
func ExtractMcpRequestMetadata(req JSONRPCRequest) map[string]any {
	meta := map[string]any{
		"jsonrpcMethod": req.Method,
	}

	if len(req.Params) > 0 {
		var p struct {
			Name      string         `json:"name"`
			RequestID string         `json:"requestId"`
			Arguments map[string]any `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err == nil {
			if p.Name != "" {
				meta["toolName"] = p.Name
			}
			if p.RequestID != "" {
				meta["requestId"] = p.RequestID
			}
			if p.Arguments != nil {
				if orgID, ok := p.Arguments["organizationId"].(string); ok && orgID != "" {
					meta["organizationId"] = orgID
				}
				if teamID, ok := p.Arguments["teamId"].(string); ok && teamID != "" {
					meta["teamId"] = teamID
				}
				if reqID, ok := p.Arguments["requestId"].(string); ok && reqID != "" {
					meta["requestId"] = reqID
				}
			}
		}
	}

	return meta
}

// HandleMethod dispatches a JSON-RPC 2.0 request against code management & review tools.
func (s *Server) HandleMethod(ctx context.Context, req JSONRPCRequest) JSONRPCResponse {
	return s.dispatch(ctx, req, s.toolList, s.tools, "scandrix-code-management")
}

// HandleIssuesMethod dispatches a JSON-RPC 2.0 request against SCM Issues tools.
func (s *Server) HandleIssuesMethod(ctx context.Context, req JSONRPCRequest) JSONRPCResponse {
	return s.dispatch(ctx, req, s.issuesList, s.issuesTools, "issues-by-scandrix")
}

func (s *Server) dispatch(ctx context.Context, req JSONRPCRequest, toolCatalog []tools.MCPTool, toolMap map[string]tools.MCPTool, serverName string) JSONRPCResponse {
	resp := JSONRPCResponse{
		JSONRPC: "2.0",
		ID:      req.ID,
	}

	switch req.Method {
	case "initialize":
		resp.Result = map[string]any{
			"protocolVersion": "2024-11-05",
			"serverInfo": map[string]string{
				"name":    serverName,
				"version": "1.0.0",
			},
			"capabilities": map[string]any{
				"tools": map[string]bool{"listChanged": false},
			},
		}

	case "ping":
		resp.Result = map[string]any{}

	case "tools/list":
		isStdio := tools.IsLocalStdioContext(ctx)
		hasLiveCodeBackend := s.backends != nil && s.backends.GetCode() != nil
		wireTools := make([]map[string]any, 0, len(toolCatalog))
		for _, t := range toolCatalog {
			if t.LocalFSOrSCM && !isStdio && !hasLiveCodeBackend {
				continue
			}
			wireTools = append(wireTools, map[string]any{
				"name":        t.Name,
				"description": t.Description,
				"inputSchema": t.InputSchema,
			})
		}
		resp.Result = map[string]any{
			"tools": wireTools,
		}

	case "tools/call":
		var callParams struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &callParams); err != nil {
			resp.Error = map[string]any{
				"code":    int(protocol.InvalidParams),
				"message": "Invalid params",
			}
			return resp
		}

		targetTool, ok := toolMap[callParams.Name]
		if !ok {
			resp.Error = map[string]any{
				"code":    int(protocol.MethodNotFound),
				"message": fmt.Sprintf("Tool %s not found", callParams.Name),
			}
			return resp
		}

		if reqScope, allowed := CheckToolScopeAuthorization(ctx, callParams.Name); !allowed {
			resp.Error = map[string]any{
				"code":    -32003,
				"message": fmt.Sprintf("forbidden: insufficient OAuth scope (requires %s)", reqScope),
			}
			return resp
		}

		start := time.Now()
		slog.Info("MCP tool invoked",
			"tool", callParams.Name,
			"organizationId", callParams.Arguments["organizationId"],
			"teamId", callParams.Arguments["teamId"],
		)

		result, err := targetTool.Handler(ctx, callParams.Arguments)
		duration := time.Since(start)

		if err != nil {
			slog.Error("MCP tool failed",
				"tool", callParams.Name,
				"durationMs", duration.Milliseconds(),
				"error", err,
			)
			errPayload := protocol.ToToolErrorPayload(err)
			errBytes, _ := json.Marshal(errPayload)
			resp.Result = map[string]any{
				"content": []map[string]string{
					{
						"type": "text",
						"text": string(errBytes),
					},
				},
				"isError": true,
			}
			return resp
		}

		slog.Info("MCP tool completed",
			"tool", callParams.Name,
			"durationMs", duration.Milliseconds(),
		)

		resultBytes, _ := json.MarshalIndent(result, "", "  ")
		resp.Result = map[string]any{
			"content": []map[string]string{
				{
					"type": "text",
					"text": string(resultBytes),
				},
			},
			"structuredContent": result,
		}

	default:
		resp.Error = map[string]any{
			"code":    int(protocol.MethodNotFound),
			"message": fmt.Sprintf("Method %s not found", req.Method),
		}
	}

	return resp
}

// ServeStdio executes the MCP JSON-RPC 2.0 protocol over standard input/output.
func (s *Server) ServeStdio(ctx context.Context, r io.Reader, w io.Writer) error {
	ctx = tools.WithLocalStdioContext(ctx)
	scanner := bufio.NewScanner(r)
	buf := make([]byte, 64*1024)
	scanner.Buffer(buf, 10*1024*1024) // Support up to 10MB payload
	encoder := json.NewEncoder(w)

	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}

		var req JSONRPCRequest
		if err := json.Unmarshal(line, &req); err != nil {
			_ = encoder.Encode(protocol.ToJSONRPCError(err, nil))
			continue
		}

		resp := s.HandleMethod(ctx, req)
		if err := encoder.Encode(resp); err != nil {
			return err
		}
	}

	return scanner.Err()
}

// RunCLI launches the MCP server on stdio.
func RunCLI() {
	server := NewServer()
	if err := server.ServeStdio(context.Background(), os.Stdin, os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "MCP server exited: %v\n", err)
		os.Exit(1)
	}
}
