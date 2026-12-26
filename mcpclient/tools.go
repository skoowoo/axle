package mcpclient

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/skoowoo/axle/runtime"
)

var emptyObjectSchema = json.RawMessage(`{"type":"object","properties":{}}`)

func normalizeToolSchema(schema any) json.RawMessage {
	b, err := json.Marshal(schema)
	if err != nil || len(b) == 0 || string(b) == "null" {
		return emptyObjectSchema
	}
	return b
}

// Tools implements runtime.ToolSource.
// In addition to every connected server's MCP tools, it automatically exposes read-only
// resource/prompt helper tools whenever at least one connected server advertises those
// capabilities (unless disabled via ConnectOptions).
func (m *Manager) Tools(_ context.Context, _ int, _ map[string]any) ([]runtime.Tool, error) {
	all := m.RemoteTools()
	hasRes, hasPrompts := m.capabilitySummary()
	if (hasRes && !m.opts.DisableAutoResourceTools) || (hasPrompts && !m.opts.DisableAutoPromptTools) {
		m.initAuxTools()
		if hasRes && !m.opts.DisableAutoResourceTools {
			all = append(all, m.resourceTools...)
		}
		if hasPrompts && !m.opts.DisableAutoPromptTools {
			all = append(all, m.promptTools...)
		}
	}
	return all, nil
}

func (m *Manager) initAuxTools() {
	m.auxOnce.Do(func() {
		m.resourceTools = m.ResourceTools()
		m.promptTools = m.PromptTools()
	})
}

func (m *Manager) capabilitySummary() (hasResources, hasPrompts bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, name := range m.order {
		if entry, ok := m.servers[name]; ok && entry.status.Connected {
			if entry.status.HasResources {
				hasResources = true
			}
			if entry.status.HasPrompts {
				hasPrompts = true
			}
		}
	}
	return hasResources, hasPrompts
}

// RemoteTools returns every discovered MCP tool across connected servers
// (excluding auto-generated resource/prompt helper tools).
func (m *Manager) RemoteTools() []runtime.Tool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var all []runtime.Tool
	for _, name := range m.order {
		if entry, ok := m.servers[name]; ok && entry.status.Connected {
			all = append(all, entry.tools...)
		}
	}
	return all
}

func discoverTools(ctx context.Context, cs *mcp.ClientSession, cfg ServerConfig, sendProgressToken bool) ([]runtime.Tool, error) {
	cursor := ""
	var discovered []runtime.Tool
	callTimeout := cfg.effectiveTimeout(defaultCallTimeout)

	for {
		res, err := cs.ListTools(ctx, &mcp.ListToolsParams{Cursor: cursor})
		if err != nil {
			return nil, err
		}
		for _, t := range res.Tools {
			if !toolAllowed(cfg, t.Name) {
				continue
			}
			schemaBytes := normalizeToolSchema(t.InputSchema)
			exposedName := sanitizeToolName(cfg.Name, t.Name)
			destructive := t.Annotations != nil && t.Annotations.DestructiveHint != nil && *t.Annotations.DestructiveHint
			// Never mark a destructive tool as read-only even if a server sets both hints.
			readOnly := t.Annotations != nil && t.Annotations.ReadOnlyHint && !destructive
			meta := map[string]any{
				"mcp_server": cfg.Name,
				"mcp_tool":   t.Name,
			}
			if t.Annotations != nil {
				if t.Annotations.Title != "" {
					meta["title"] = t.Annotations.Title
				}
				if t.Annotations.DestructiveHint != nil {
					meta["destructiveHint"] = *t.Annotations.DestructiveHint
				}
				if t.Annotations.OpenWorldHint != nil {
					meta["openWorldHint"] = *t.Annotations.OpenWorldHint
				}
				if t.Annotations.IdempotentHint {
					meta["idempotentHint"] = true
				}
			}
			discovered = append(discovered, &remoteTool{
				session:           cs,
				remoteName:        t.Name,
				exposedName:       exposedName,
				description:       t.Description,
				schema:            schemaBytes,
				readOnly:          readOnly,
				meta:              meta,
				timeout:           callTimeout,
				sendProgressToken: sendProgressToken,
			})
		}
		if res.NextCursor == "" {
			return discovered, nil
		}
		cursor = res.NextCursor
	}
}

// sanitizeToolName produces a provider-safe tool identifier matching ^[a-zA-Z0-9_-]{1,64}$
// while preserving server__tool namespacing and avoiding collisions on truncation.
func sanitizeToolName(serverName, remoteName string) string {
	cleanPart := func(s string) string {
		var b strings.Builder
		b.Grow(len(s))
		for i := 0; i < len(s); i++ {
			c := s[i]
			if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' {
				b.WriteByte(c)
			} else {
				b.WriteByte('_')
			}
		}
		return strings.Trim(b.String(), "_")
	}

	raw := remoteName
	if serverName != "" && !strings.HasPrefix(remoteName, serverName+"__") {
		raw = serverName + "__" + remoteName
	}

	srv := cleanPart(serverName)
	tool := cleanPart(remoteName)
	if tool == "" {
		tool = "tool"
	}
	name := tool
	if srv != "" && !strings.HasPrefix(tool, srv+"__") {
		name = srv + "__" + tool
	}
	if len(name) <= maxToolNameLen {
		return name
	}
	sum := sha256.Sum256([]byte(raw))
	suffix := "_" + hex.EncodeToString(sum[:4])
	return name[:maxToolNameLen-len(suffix)] + suffix
}

func toolAllowed(cfg ServerConfig, name string) bool {
	if cfg.ToolFilter != nil && !cfg.ToolFilter(name) {
		return false
	}
	if len(cfg.AllowTools) > 0 {
		matched := false
		for _, pat := range cfg.AllowTools {
			if matchToolPattern(pat, name) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	for _, pat := range cfg.DenyTools {
		if matchToolPattern(pat, name) {
			return false
		}
	}
	return true
}

func matchToolPattern(pattern, name string) bool {
	if pattern == name || pattern == "*" {
		return true
	}
	ok, _ := filepath.Match(pattern, name)
	return ok
}

type remoteTool struct {
	session           *mcp.ClientSession
	remoteName        string
	exposedName       string
	description       string
	schema            json.RawMessage
	readOnly          bool
	meta              map[string]any
	timeout           time.Duration
	sendProgressToken bool
}

func (r *remoteTool) Spec() runtime.ToolSpec {
	return runtime.ToolSpec{
		Name:        r.exposedName,
		Description: r.description,
		InputSchema: r.schema,
		ReadOnly:    r.readOnly,
		Meta:        r.meta,
	}
}

func (r *remoteTool) Execute(ctx context.Context, call runtime.ToolCall) (runtime.ToolResult, error) {
	var args map[string]any
	if len(call.Input) > 0 && string(call.Input) != "null" {
		if err := json.Unmarshal(call.Input, &args); err != nil {
			return runtime.ToolResult{
				ToolCallID: call.ID,
				Name:       r.exposedName,
				Content:    "invalid arguments: " + err.Error(),
				IsError:    true,
			}, nil
		}
	}
	callCtx := ctx
	var cancel context.CancelFunc
	if r.timeout > 0 {
		callCtx, cancel = context.WithTimeout(ctx, r.timeout)
		defer cancel()
	}
	params := &mcp.CallToolParams{
		Name:      r.remoteName,
		Arguments: args,
	}
	if r.sendProgressToken {
		tok := strings.TrimSpace(call.ID)
		if tok == "" {
			tok = uuid.NewString()
		}
		params.SetProgressToken(tok)
	}
	res, err := r.session.CallTool(callCtx, params)
	if err != nil {
		return runtime.ToolResult{ToolCallID: call.ID, Name: r.exposedName, Content: err.Error(), IsError: true}, nil
	}

	text, blocks := convertMCPContent(res.Content, res.StructuredContent)
	var meta map[string]any
	if res.StructuredContent != nil {
		meta = map[string]any{"structuredContent": res.StructuredContent}
	}
	return runtime.ToolResult{
		ToolCallID: call.ID,
		Name:       r.exposedName,
		Content:    text,
		Blocks:     blocks,
		IsError:    res.IsError,
		Meta:       meta,
	}, nil
}

func convertMCPContent(items []mcp.Content, structured any) (string, []runtime.ContentBlock) {
	var textParts []string
	var blocks []runtime.ContentBlock
	hasMedia := false

	for _, c := range items {
		switch v := c.(type) {
		case *mcp.TextContent:
			if v != nil && v.Text != "" {
				textParts = append(textParts, v.Text)
				blocks = append(blocks, runtime.TextBlock(v.Text))
			}
		case *mcp.ImageContent:
			if v != nil && len(v.Data) > 0 {
				hasMedia = true
				mime := v.MIMEType
				if mime == "" {
					mime = "image/png"
				}
				summary := fmt.Sprintf("[image %s, %d bytes]", mime, len(v.Data))
				textParts = append(textParts, summary)
				blocks = append(blocks, runtime.ImageBase64Block(mime, base64.StdEncoding.EncodeToString(v.Data)))
			}
		case *mcp.AudioContent:
			if v != nil && len(v.Data) > 0 {
				summary := fmt.Sprintf("[audio %s, %d bytes]", v.MIMEType, len(v.Data))
				textParts = append(textParts, summary)
				blocks = append(blocks, runtime.TextBlock(summary))
			}
		case *mcp.EmbeddedResource:
			if v != nil && v.Resource != nil {
				rc := v.Resource
				if rc.Text != "" {
					entry := fmt.Sprintf("[resource %s]\n%s", rc.URI, rc.Text)
					textParts = append(textParts, entry)
					blocks = append(blocks, runtime.TextBlock(entry))
				} else if len(rc.Blob) > 0 {
					if strings.HasPrefix(rc.MIMEType, "image/") {
						hasMedia = true
						summary := fmt.Sprintf("[resource image %s (%s), %d bytes]", rc.URI, rc.MIMEType, len(rc.Blob))
						textParts = append(textParts, summary)
						blocks = append(blocks, runtime.ImageBase64Block(rc.MIMEType, base64.StdEncoding.EncodeToString(rc.Blob)))
					} else {
						summary := fmt.Sprintf("[resource %s (%s), %d bytes]", rc.URI, rc.MIMEType, len(rc.Blob))
						textParts = append(textParts, summary)
						blocks = append(blocks, runtime.TextBlock(summary))
					}
				}
			}
		case *mcp.ResourceLink:
			if v != nil {
				summary := fmt.Sprintf("[resource link %s (%s)]", v.Name, v.URI)
				if v.Description != "" {
					summary += ": " + v.Description
				}
				textParts = append(textParts, summary)
				blocks = append(blocks, runtime.TextBlock(summary))
			}
		}
	}

	if len(textParts) == 0 && structured != nil {
		if b, err := json.Marshal(structured); err == nil {
			s := string(b)
			textParts = append(textParts, s)
			blocks = append(blocks, runtime.TextBlock(s))
		}
	}
	if !hasMedia {
		// Keep ToolResult compact when result is pure text.
		return strings.Join(textParts, "\n"), nil
	}
	return strings.Join(textParts, "\n"), blocks
}
