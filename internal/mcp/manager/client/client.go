// ═══════════════════════════════════════════════════════════════
// ScanDrix AI - Enterprise Code Review Platform
// Copyright (c) 2026 ScanDrix AI.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).
// ═══════════════════════════════════════════════════════════════

package client

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"testing"

	"github.com/scandrix/backend/internal/mcp/manager/models"
	"github.com/scandrix/backend/internal/netguard"
)

// MCPClient communicates with remote Model Context Protocol servers over HTTP JSON-RPC 2.0.
type MCPClient struct {
	httpClient   *http.Client
	baseURL      string
	headers      map[string]string
	serverName   string
	providerType models.MCPProviderType
	urlOpts      netguard.Options
}

// NewMCPClient creates a client configured with SSRF guards, DNS rebinding protection,
// disabled redirects, and circuit-breaker timeouts.
func NewMCPClient(baseURL string, headers map[string]string, serverName string, providerType models.MCPProviderType) *MCPClient {
	if headers == nil {
		headers = make(map[string]string)
	}
	opts := netguard.StrictExternalOptions
	return &MCPClient{
		httpClient:   netguard.NewClient(8, opts),
		baseURL:      baseURL,
		headers:      headers,
		serverName:   serverName,
		providerType: providerType,
		urlOpts:      opts,
	}
}

// NewTestLoopbackMCPClient creates a client for automated tests against local httptest
// servers (permitting loopback IPs while still blocking private LAN and metadata ranges).
// Fails closed with StrictExternalOptions outside `go test`.
func NewTestLoopbackMCPClient(baseURL string, headers map[string]string, serverName string, providerType models.MCPProviderType) *MCPClient {
	if !testing.Testing() {
		return NewMCPClient(baseURL, headers, serverName, providerType)
	}
	if headers == nil {
		headers = make(map[string]string)
	}
	opts := netguard.Options{
		AllowHTTPLoopback: true,
		DisableRedirects:  true,
	}
	return &MCPClient{
		httpClient:   netguard.NewClient(8, opts),
		baseURL:      baseURL,
		headers:      headers,
		serverName:   serverName,
		providerType: providerType,
		urlOpts:      opts,
	}
}

// NewInternalMCPClient creates an MCP client for explicitly server-configured
// internal/loopback service endpoints (never callable with tenant-supplied URLs).
func NewInternalMCPClient(baseURL string, headers map[string]string, serverName string, providerType models.MCPProviderType) *MCPClient {
	if headers == nil {
		headers = make(map[string]string)
	}
	opts := netguard.Options{
		AllowHTTPLoopback: true,
		DisableRedirects:  true,
	}
	return &MCPClient{
		httpClient:   netguard.NewClient(8, opts),
		baseURL:      baseURL,
		headers:      headers,
		serverName:   serverName,
		providerType: providerType,
		urlOpts:      opts,
	}
}

// JSONRPCRequest represents an outgoing MCP request.
type JSONRPCRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int    `json:"id"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

// JSONRPCResponse represents an incoming MCP response.
type JSONRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      any             `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   any             `json:"error,omitempty"`
}

// RawToolDefinition represents the tool schema returned by an MCP server.
type RawToolDefinition struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
	Annotations struct {
		ReadOnlyHint bool `json:"readOnlyHint"`
	} `json:"annotations"`
}

// postJSONRPC validates the target URL against SSRF policy and executes a JSON-RPC 2.0 POST.
func (c *MCPClient) postJSONRPC(ctx context.Context, id int, method string, params any) (*JSONRPCResponse, error) {
	if _, err := netguard.Validate(c.baseURL, c.urlOpts); err != nil {
		return nil, fmt.Errorf("MCP target URL blocked by SSRF guard: %w", err)
	}

	reqPayload := JSONRPCRequest{
		JSONRPC: "2.0",
		ID:      id,
		Method:  method,
		Params:  params,
	}

	body, err := json.Marshal(reqPayload)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	for k, v := range c.headers {
		req.Header.Set(k, v)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("remote MCP request to %s failed: %w", c.baseURL, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		respBytes, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("remote MCP server error (HTTP %d): %s", resp.StatusCode, string(respBytes))
	}

	var jsonRPCResp JSONRPCResponse
	if err := json.NewDecoder(resp.Body).Decode(&jsonRPCResp); err != nil {
		return nil, fmt.Errorf("failed decoding JSON-RPC response: %w", err)
	}

	if jsonRPCResp.Error != nil {
		errBytes, _ := json.Marshal(jsonRPCResp.Error)
		return nil, fmt.Errorf("remote MCP tool error: %s", string(errBytes))
	}

	return &jsonRPCResp, nil
}

// GetTools sends a "tools/list" JSON-RPC request to the remote MCP server.
func (c *MCPClient) GetTools(ctx context.Context) ([]models.MCPTool, error) {
	jsonRPCResp, err := c.postJSONRPC(ctx, 1, "tools/list", map[string]any{})
	if err != nil {
		return nil, err
	}

	var result struct {
		Tools []RawToolDefinition `json:"tools"`
	}
	if err := json.Unmarshal(jsonRPCResp.Result, &result); err != nil {
		return nil, fmt.Errorf("failed unmarshaling tools list: %w", err)
	}

	tools := make([]models.MCPTool, 0, len(result.Tools))
	for _, t := range result.Tools {
		tools = append(tools, models.MCPTool{
			Slug:        t.Name,
			Name:        t.Name,
			Description: t.Description,
			Provider:    c.providerType,
			ReadOnly:    t.Annotations.ReadOnlyHint,
			InputSchema: t.InputSchema,
		})
	}

	return tools, nil
}

// CallTool executes a specific tool on the remote MCP server.
func (c *MCPClient) CallTool(ctx context.Context, toolName string, arguments map[string]any) (string, error) {
	jsonRPCResp, err := c.postJSONRPC(ctx, 2, "tools/call", map[string]any{
		"name":      toolName,
		"arguments": arguments,
	})
	if err != nil {
		return "", err
	}

	return string(jsonRPCResp.Result), nil
}
