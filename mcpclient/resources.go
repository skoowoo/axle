package mcpclient

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/tool"
)

// ResourceInfo describes a resource exposed by a connected MCP server.
type ResourceInfo struct {
	Server      string `json:"server"`
	URI         string `json:"uri"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	MIMEType    string `json:"mimeType,omitempty"`
}

// ResourceTemplateInfo describes a URI template exposed by a connected MCP server.
type ResourceTemplateInfo struct {
	Server      string `json:"server"`
	URITemplate string `json:"uriTemplate"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	MIMEType    string `json:"mimeType,omitempty"`
}

// ResourceContent holds the read result of an MCP resource.
type ResourceContent struct {
	Server   string                 `json:"server"`
	URI      string                 `json:"uri"`
	MIMEType string                 `json:"mimeType,omitempty"`
	Text     string                 `json:"text,omitempty"`
	Blocks   []runtime.ContentBlock `json:"blocks,omitempty"`
}

// PromptInfo describes a prompt template exposed by a connected MCP server.
type PromptInfo struct {
	Server      string           `json:"server"`
	Name        string           `json:"name"`
	Description string           `json:"description,omitempty"`
	Arguments   []PromptArgument `json:"arguments,omitempty"`
}

type PromptArgument struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Required    bool   `json:"required,omitempty"`
}

// PromptMessage represents one rendered message from an MCP prompt template.
type PromptMessage struct {
	Role    string                 `json:"role"`
	Content string                 `json:"content"`
	Blocks  []runtime.ContentBlock `json:"blocks,omitempty"`
}

// ListResources lists resources exposed across all connected MCP servers that support resources.
func (m *Manager) ListResources(ctx context.Context) ([]ResourceInfo, error) {
	sessions := m.connectedSessions()
	var out []ResourceInfo
	var firstErr error
	for _, pair := range sessions {
		init := pair.session.InitializeResult()
		if init != nil && init.Capabilities != nil && init.Capabilities.Resources == nil {
			continue
		}
		callCtx, cancel := context.WithTimeout(ctx, pair.timeout)
		cursor := ""
		for {
			res, err := pair.session.ListResources(callCtx, &mcp.ListResourcesParams{Cursor: cursor})
			if err != nil {
				if firstErr == nil {
					firstErr = fmt.Errorf("mcp %q resources/list: %w", pair.name, err)
				}
				break
			}
			for _, r := range res.Resources {
				out = append(out, ResourceInfo{
					Server:      pair.name,
					URI:         r.URI,
					Name:        r.Name,
					Description: r.Description,
					MIMEType:    r.MIMEType,
				})
			}
			if res.NextCursor == "" {
				break
			}
			cursor = res.NextCursor
		}
		cancel()
	}
	if len(out) == 0 && firstErr != nil {
		return nil, firstErr
	}
	return out, nil
}

// ListResourceTemplates lists URI templates exposed across connected MCP servers that support resources.
func (m *Manager) ListResourceTemplates(ctx context.Context) ([]ResourceTemplateInfo, error) {
	sessions := m.connectedSessions()
	var out []ResourceTemplateInfo
	var firstErr error
	for _, pair := range sessions {
		init := pair.session.InitializeResult()
		if init != nil && init.Capabilities != nil && init.Capabilities.Resources == nil {
			continue
		}
		callCtx, cancel := context.WithTimeout(ctx, pair.timeout)
		cursor := ""
		for {
			res, err := pair.session.ListResourceTemplates(callCtx, &mcp.ListResourceTemplatesParams{Cursor: cursor})
			if err != nil {
				if firstErr == nil {
					firstErr = fmt.Errorf("mcp %q resources/templates/list: %w", pair.name, err)
				}
				break
			}
			for _, rt := range res.ResourceTemplates {
				out = append(out, ResourceTemplateInfo{
					Server:      pair.name,
					URITemplate: rt.URITemplate,
					Name:        rt.Name,
					Description: rt.Description,
					MIMEType:    rt.MIMEType,
				})
			}
			if res.NextCursor == "" {
				break
			}
			cursor = res.NextCursor
		}
		cancel()
	}
	if len(out) == 0 && firstErr != nil {
		return nil, firstErr
	}
	return out, nil
}

// ReadResource reads a resource by URI from the specified MCP server.
func (m *Manager) ReadResource(ctx context.Context, serverName, uri string) (*ResourceContent, error) {
	pair, err := m.sessionFor(serverName)
	if err != nil {
		return nil, err
	}
	callCtx, cancel := context.WithTimeout(ctx, pair.timeout)
	defer cancel()

	res, err := pair.session.ReadResource(callCtx, &mcp.ReadResourceParams{URI: uri})
	if err != nil {
		return nil, err
	}
	var textParts []string
	var blocks []runtime.ContentBlock
	mime := ""
	for _, c := range res.Contents {
		if mime == "" && c.MIMEType != "" {
			mime = c.MIMEType
		}
		if c.Text != "" {
			textParts = append(textParts, c.Text)
			blocks = append(blocks, runtime.TextBlock(c.Text))
		} else if len(c.Blob) > 0 {
			if strings.HasPrefix(c.MIMEType, "image/") {
				summary := fmt.Sprintf("[resource image %s (%s), %d bytes]", c.URI, c.MIMEType, len(c.Blob))
				textParts = append(textParts, summary)
				blocks = append(blocks, runtime.ImageBase64Block(c.MIMEType, base64.StdEncoding.EncodeToString(c.Blob)))
			} else {
				summary := fmt.Sprintf("[resource binary %s (%s), %d bytes]", c.URI, c.MIMEType, len(c.Blob))
				textParts = append(textParts, summary)
				blocks = append(blocks, runtime.TextBlock(summary))
			}
		}
	}
	return &ResourceContent{
		Server:   serverName,
		URI:      uri,
		MIMEType: mime,
		Text:     strings.Join(textParts, "\n"),
		Blocks:   blocks,
	}, nil
}

// ListPrompts lists prompt templates exposed across all connected MCP servers that support prompts.
func (m *Manager) ListPrompts(ctx context.Context) ([]PromptInfo, error) {
	sessions := m.connectedSessions()
	var out []PromptInfo
	var firstErr error
	for _, pair := range sessions {
		init := pair.session.InitializeResult()
		if init != nil && init.Capabilities != nil && init.Capabilities.Prompts == nil {
			continue
		}
		callCtx, cancel := context.WithTimeout(ctx, pair.timeout)
		cursor := ""
		for {
			res, err := pair.session.ListPrompts(callCtx, &mcp.ListPromptsParams{Cursor: cursor})
			if err != nil {
				if firstErr == nil {
					firstErr = fmt.Errorf("mcp %q prompts/list: %w", pair.name, err)
				}
				break
			}
			for _, p := range res.Prompts {
				var args []PromptArgument
				for _, a := range p.Arguments {
					args = append(args, PromptArgument{
						Name:        a.Name,
						Description: a.Description,
						Required:    a.Required,
					})
				}
				out = append(out, PromptInfo{
					Server:      pair.name,
					Name:        p.Name,
					Description: p.Description,
					Arguments:   args,
				})
			}
			if res.NextCursor == "" {
				break
			}
			cursor = res.NextCursor
		}
		cancel()
	}
	if len(out) == 0 && firstErr != nil {
		return nil, firstErr
	}
	return out, nil
}

// GetPrompt resolves an MCP prompt template with optional arguments.
func (m *Manager) GetPrompt(ctx context.Context, serverName, name string, args map[string]string) ([]PromptMessage, error) {
	pair, err := m.sessionFor(serverName)
	if err != nil {
		return nil, err
	}
	callCtx, cancel := context.WithTimeout(ctx, pair.timeout)
	defer cancel()

	res, err := pair.session.GetPrompt(callCtx, &mcp.GetPromptParams{
		Name:      name,
		Arguments: args,
	})
	if err != nil {
		return nil, err
	}
	out := make([]PromptMessage, 0, len(res.Messages))
	for _, msg := range res.Messages {
		text, blocks := convertMCPContent([]mcp.Content{msg.Content}, nil)
		out = append(out, PromptMessage{
			Role:    string(msg.Role),
			Content: text,
			Blocks:  blocks,
		})
	}
	return out, nil
}

// ResourceTools returns read-only tools (mcp_list_resources, mcp_read_resource)
// for browsing and reading MCP resources and URI templates.
func (m *Manager) ResourceTools() []runtime.Tool {
	type listIn struct{}
	listTool := tool.NewFuncTool(
		"mcp_list_resources",
		"List resources and URI templates exposed by connected MCP servers.",
		func(ctx context.Context, _ listIn) (string, error) {
			resources, rErr := m.ListResources(ctx)
			templates, _ := m.ListResourceTemplates(ctx)
			if len(resources) == 0 && len(templates) == 0 {
				if rErr != nil {
					return "", rErr
				}
				return "(no MCP resources available)", nil
			}
			payload := struct {
				Resources []ResourceInfo         `json:"resources,omitempty"`
				Templates []ResourceTemplateInfo `json:"templates,omitempty"`
			}{
				Resources: resources,
				Templates: templates,
			}
			b, err := json.MarshalIndent(payload, "", "  ")
			return string(b), err
		},
		tool.FuncToolReadOnly(),
	)

	readTool := &mcpReadResourceTool{mgr: m}
	return []runtime.Tool{listTool, readTool}
}

type mcpReadResourceTool struct {
	mgr *Manager
}

func (t *mcpReadResourceTool) Spec() runtime.ToolSpec {
	return runtime.ToolSpec{
		Name:        "mcp_read_resource",
		Description: "Read a resource by server name and URI from a connected MCP server.",
		ReadOnly:    true,
		InputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"server": {"type": "string", "description": "MCP server name"},
				"uri": {"type": "string", "description": "Resource URI"}
			},
			"required": ["server", "uri"]
		}`),
	}
}

func (t *mcpReadResourceTool) Execute(ctx context.Context, call runtime.ToolCall) (runtime.ToolResult, error) {
	var in struct {
		Server string `json:"server"`
		URI    string `json:"uri"`
	}
	if err := json.Unmarshal(call.Input, &in); err != nil {
		return runtime.ToolResult{ToolCallID: call.ID, Name: "mcp_read_resource", Content: "invalid arguments: " + err.Error(), IsError: true}, nil
	}
	rc, err := t.mgr.ReadResource(ctx, in.Server, in.URI)
	if err != nil {
		return runtime.ToolResult{ToolCallID: call.ID, Name: "mcp_read_resource", Content: err.Error(), IsError: true}, nil
	}
	return runtime.ToolResult{
		ToolCallID: call.ID,
		Name:       "mcp_read_resource",
		Content:    rc.Text,
		Blocks:     rc.Blocks,
	}, nil
}

// PromptTools returns read-only tools (mcp_list_prompts, mcp_get_prompt)
// for discovering and rendering MCP prompt templates.
func (m *Manager) PromptTools() []runtime.Tool {
	type listIn struct{}
	listTool := tool.NewFuncTool(
		"mcp_list_prompts",
		"List prompt templates exposed by connected MCP servers.",
		func(ctx context.Context, _ listIn) (string, error) {
			list, err := m.ListPrompts(ctx)
			if err != nil {
				return "", err
			}
			if len(list) == 0 {
				return "(no MCP prompts available)", nil
			}
			b, err := json.MarshalIndent(list, "", "  ")
			return string(b), err
		},
		tool.FuncToolReadOnly(),
	)

	type getIn struct {
		Server string            `json:"server" jsonschema:"MCP server name"`
		Name   string            `json:"name" jsonschema:"Prompt template name"`
		Args   map[string]string `json:"args,omitempty" jsonschema:"Optional prompt arguments"`
	}
	getTool := tool.NewFuncTool(
		"mcp_get_prompt",
		"Retrieve and render a prompt template from a connected MCP server.",
		func(ctx context.Context, in getIn) (string, error) {
			msgs, err := m.GetPrompt(ctx, in.Server, in.Name, in.Args)
			if err != nil {
				return "", err
			}
			var sb strings.Builder
			for _, msg := range msgs {
				fmt.Fprintf(&sb, "[%s]\n%s\n\n", msg.Role, msg.Content)
			}
			return strings.TrimSpace(sb.String()), nil
		},
		tool.FuncToolReadOnly(),
	)
	return []runtime.Tool{listTool, getTool}
}
