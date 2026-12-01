// Copyright (c) 2026 ScanDrix AI.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package tools

import (
	"context"
)

// ToolHandlerFunc executes an MCP tool given input arguments.
type ToolHandlerFunc func(ctx context.Context, args map[string]any) (any, error)

// MCPTool defines a registered tool exposed over the Model Context Protocol.
type MCPTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema map[string]any  `json:"inputSchema"`
	Handler     ToolHandlerFunc `json:"-"`
}
