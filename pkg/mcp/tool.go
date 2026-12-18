package mcp

import (
	"strings"

	toolpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

// mcpToolParams derives the tool's parameter map from the server's input
// schema (the properties' descriptions, falling back to the type, then a
// generic label). Shared by the http and stdio wrappers.
func mcpToolParams(def MCPToolDef) map[string]string {
	params := map[string]string{}
	if props, ok := def.InputSchema["properties"].(map[string]interface{}); ok {
		for name, propRaw := range props {
			prop, ok := propRaw.(map[string]interface{})
			if !ok {
				params[name] = "parameter"
				continue
			}
			desc := ""
			if d, ok := prop["description"].(string); ok {
				desc = d
			}
			if t, ok := prop["type"].(string); ok && desc == "" {
				desc = t + " parameter"
			}
			if desc == "" {
				desc = "parameter"
			}
			params[name] = desc
		}
	}
	return params
}

// MCPTool is a toolpkg.Tool wrapper over one tool of an HTTP MCP server.
type MCPTool struct {
	client      *Client
	toolName    string
	description string
	params      map[string]string
}

func NewMCPTool(client *Client, def MCPToolDef) *MCPTool {
	return &MCPTool{
		client:      client,
		toolName:    def.Name,
		description: def.Description,
		params:      mcpToolParams(def),
	}
}

func (t *MCPTool) Name() string        { return t.toolName }
func (t *MCPTool) Description() string { return t.description }
func (t *MCPTool) Parameters() map[string]string {
	return t.params
}
func (t *MCPTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	output, err := t.client.CallTool(t.toolName, args)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	return toolpkg.ToolResult{Output: strings.TrimSpace(output)}
}

// StdioMCPTool is a toolpkg.Tool wrapper over one tool of a stdio MCP server
// (the subprocess transport). The client is kept alive for the turn and
// closed at session end by the caller.
type StdioMCPTool struct {
	client      *StdioClient
	toolName    string
	description string
	params      map[string]string
}

func NewStdioMCPTool(client *StdioClient, def MCPToolDef) *StdioMCPTool {
	return &StdioMCPTool{
		client:      client,
		toolName:    def.Name,
		description: def.Description,
		params:      mcpToolParams(def),
	}
}

func (t *StdioMCPTool) Name() string        { return t.toolName }
func (t *StdioMCPTool) Description() string { return t.description }
func (t *StdioMCPTool) Parameters() map[string]string {
	return t.params
}
func (t *StdioMCPTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	output, err := t.client.CallTool(t.toolName, args)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	return toolpkg.ToolResult{Output: strings.TrimSpace(output)}
}
