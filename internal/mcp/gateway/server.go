package gateway

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sync"
)

// ResourceReader defines a function that resolves a resource URI to content.
type ResourceReader func(ctx context.Context, uri string) (string, error)

// MCPServer implements the Model Context Protocol server over JSON-RPC 2.0.
type MCPServer struct {
	mu              sync.RWMutex
	tools           []Tool
	handlers        map[string]ToolHandler
	resources       []Resource
	resourceReaders map[string]ResourceReader
	prompts         []PromptTemplate
}

// NewMCPServer initializes a server with built-in ScanDrix code review tools.
func NewMCPServer() *MCPServer {
	tools, handlers := GetBuiltinTools()

	s := &MCPServer{
		tools:           tools,
		handlers:        handlers,
		resources:       make([]Resource, 0),
		resourceReaders: make(map[string]ResourceReader),
		prompts:         make([]PromptTemplate, 0),
	}

	// Register default rule catalog resource
	s.RegisterResource(Resource{
		URI:         "scandrix://rules/catalog",
		Name:        "OWASP Security Catalog",
		Description: "Live static security rule definitions",
		MimeType:    "application/json",
	}, func(ctx context.Context, uri string) (string, error) {
		res, _ := handleCatalogSearch(ctx, map[string]any{})
		if len(res.Content) > 0 {
			return res.Content[0].Text, nil
		}
		return "[]", nil
	})

	return s
}

// RegisterResource adds a readable resource endpoint.
func (s *MCPServer) RegisterResource(res Resource, reader ResourceReader) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.resources = append(s.resources, res)
	s.resourceReaders[res.URI] = reader
}

// RegisterTool adds a custom MCP tool.
func (s *MCPServer) RegisterTool(tool Tool, handler ToolHandler) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tools = append(s.tools, tool)
	s.handlers[tool.Name] = handler
}

type contextKey string

const (
	ContextKeyRole  contextKey = "mcp_caller_role"
	ContextKeyToken contextKey = "mcp_caller_token"
)

// WithCallerRole attaches an agent authorization role to the context for MCP requests.
func WithCallerRole(ctx context.Context, role AgentRole) context.Context {
	return context.WithValue(ctx, ContextKeyRole, role)
}

// WithCallerToken attaches an authentication access token to the context for MCP requests.
func WithCallerToken(ctx context.Context, token string) context.Context {
	return context.WithValue(ctx, ContextKeyToken, token)
}

// HandleRequest processes an incoming JSON-RPC 2.0 message and returns the response.
func (s *MCPServer) HandleRequest(ctx context.Context, req JSONRPCRequest) *JSONRPCResponse {
	if req.JSONRPC != "2.0" {
		return &JSONRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &JSONRPCError{Code: CodeInvalidRequest, Message: "invalid jsonrpc version, must be '2.0'"},
		}
	}

	switch req.Method {
	case "initialize":
		return &JSONRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"protocolVersion": "2024-11-05",
				"serverInfo": map[string]string{
					"name":    "scandrix-mcp-gateway",
					"version": "1.0.0",
				},
				"capabilities": map[string]any{
					"tools":     map[string]bool{"listChanged": true},
					"resources": map[string]bool{"subscribe": false, "listChanged": true},
					"prompts":   map[string]bool{"listChanged": true},
				},
			},
		}

	case "tools/list":
		s.mu.RLock()
		tools := s.tools
		s.mu.RUnlock()
		return &JSONRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"tools": tools,
			},
		}

	case "tools/call":
		var params struct {
			Name      string         `json:"name"`
			Role      AgentRole      `json:"role,omitempty"`
			Token     string         `json:"token,omitempty"`
			Arguments map[string]any `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return &JSONRPCResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Error:   &JSONRPCError{Code: CodeInvalidParams, Message: "failed parsing tool call parameters"},
			}
		}

		if params.Token != "" {
			ctx = WithCallerToken(ctx, params.Token)
		}

		s.mu.RLock()
		handler, exists := s.handlers[params.Name]
		var targetTool *Tool
		for i := range s.tools {
			if s.tools[i].Name == params.Name {
				toolCopy := s.tools[i]
				targetTool = &toolCopy
				break
			}
		}
		s.mu.RUnlock()

		if !exists || targetTool == nil {
			return &JSONRPCResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Error:   &JSONRPCError{Code: CodeMethodNotFound, Message: fmt.Sprintf("tool '%s' not found", params.Name)},
			}
		}

		// Enforce role-based access control strictly from authenticated context (fail-closed)
		callerRole, hasCtxRole := ctx.Value(ContextKeyRole).(AgentRole)
		if !hasCtxRole || callerRole == "" {
			if params.Role != "" {
				return &JSONRPCResponse{
					JSONRPC: "2.0",
					ID:      req.ID,
					Error:   &JSONRPCError{Code: CodeInvalidRequest, Message: "role spoofing prohibited: role must originate from authenticated context"},
				}
			}
		} else if params.Role != "" && params.Role != callerRole {
			return &JSONRPCResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Error:   &JSONRPCError{Code: CodeInvalidRequest, Message: fmt.Sprintf("role spoofing prohibited: caller role '%s' cannot assert '%s'", callerRole, params.Role)},
			}
		}

		if len(targetTool.AllowedRoles) > 0 {
			if callerRole == "" {
				return &JSONRPCResponse{
					JSONRPC: "2.0",
					ID:      req.ID,
					Error: &JSONRPCError{
						Code:    CodeForbidden,
						Message: fmt.Sprintf("anonymous tool execution rejected: role required to execute tool '%s'", params.Name),
					},
				}
			}

			authorized := false
			for _, allowed := range targetTool.AllowedRoles {
				if allowed == callerRole || callerRole == RoleAdmin {
					authorized = true
					break
				}
			}
			if !authorized {
				return &JSONRPCResponse{
					JSONRPC: "2.0",
					ID:      req.ID,
					Error: &JSONRPCError{
						Code:    CodeForbidden,
						Message: fmt.Sprintf("agent role '%s' is not authorized to execute tool '%s'", callerRole, params.Name),
					},
				}
			}
		}

		result, err := handler(ctx, params.Arguments)
		if err != nil {
			return &JSONRPCResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Result: ToolCallResult{
					IsError: true,
					Content: []ToolContent{{Type: "text", Text: err.Error()}},
				},
			}
		}

		return &JSONRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  result,
		}

	case "resources/list":
		s.mu.RLock()
		res := s.resources
		s.mu.RUnlock()
		return &JSONRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"resources": res,
			},
		}

	case "resources/read":
		var params struct {
			URI string `json:"uri"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return &JSONRPCResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Error:   &JSONRPCError{Code: CodeInvalidParams, Message: "missing or invalid 'uri' parameter"},
			}
		}

		s.mu.RLock()
		reader, exists := s.resourceReaders[params.URI]
		s.mu.RUnlock()

		if !exists {
			return &JSONRPCResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Error:   &JSONRPCError{Code: CodeMethodNotFound, Message: fmt.Sprintf("resource '%s' not found", params.URI)},
			}
		}

		content, err := reader(ctx, params.URI)
		if err != nil {
			return &JSONRPCResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Error:   &JSONRPCError{Code: CodeInternalError, Message: err.Error()},
			}
		}

		return &JSONRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"contents": []map[string]string{
					{"uri": params.URI, "text": content},
				},
			},
		}

	default:
		return &JSONRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &JSONRPCError{Code: CodeMethodNotFound, Message: fmt.Sprintf("unsupported method: %s", req.Method)},
		}
	}
}

// ServeStdio starts a JSON-RPC 2.0 transport loop over standard input and output.
func (s *MCPServer) ServeStdio(ctx context.Context, in io.Reader, out io.Writer) error {
	if _, ok := ctx.Value(ContextKeyRole).(AgentRole); !ok {
		ctx = WithCallerRole(ctx, RoleReviewer)
	}
	scanner := bufio.NewScanner(in)
	buf := make([]byte, 1024*1024)
	scanner.Buffer(buf, 10*1024*1024)

	for scanner.Scan() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		line := scanner.Bytes()
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			continue
		}

		var req JSONRPCRequest
		if err := json.Unmarshal(trimmed, &req); err != nil {
			errResp := &JSONRPCResponse{
				JSONRPC: "2.0",
				ID:      nil,
				Error:   &JSONRPCError{Code: CodeParseError, Message: fmt.Sprintf("invalid JSON-RPC: %v", err)},
			}
			respBytes, _ := json.Marshal(errResp)
			_, _ = out.Write(append(respBytes, '\n'))
			continue
		}

		resp := s.HandleRequest(ctx, req)
		if resp != nil {
			respBytes, err := json.Marshal(resp)
			if err != nil {
				errResp := &JSONRPCResponse{
					JSONRPC: "2.0",
					ID:      req.ID,
					Error:   &JSONRPCError{Code: CodeInternalError, Message: fmt.Sprintf("failed marshaling response: %v", err)},
				}
				respBytes, _ = json.Marshal(errResp)
			}
			_, _ = out.Write(append(respBytes, '\n'))
		}
	}

	return scanner.Err()
}

