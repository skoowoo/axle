package acp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/skoowoo/axle/runtime"
)

func (s *Server) replaySession(ctx context.Context, ag *runtime.Agent, sessionID string) error {
	records, err := ag.LoadSession(ctx, sessionID)
	if err != nil {
		return err
	}
	caps := s.clientCaps()
	for _, rec := range records {
		if rec.Kind == runtime.RecordCompact && strings.TrimSpace(rec.Summary) != "" {
			if caps.compaction {
				s.notify("session/update", map[string]any{
					"sessionId": sessionID,
					"update": map[string]any{
						"sessionUpdate": "compaction_update",
						"compactionId":  rec.ID,
						"status":        "completed",
						"summary":       []map[string]any{{"type": "text", "text": rec.Summary}},
					},
				})
			} else {
				s.notify("session/update", map[string]any{
					"sessionId": sessionID,
					"update": map[string]any{
						"sessionUpdate": "agent_message_chunk",
						"content":       map[string]any{"type": "text", "text": "[Conversation summary]\n" + rec.Summary},
					},
				})
			}
			continue
		}
		if rec.Kind != runtime.RecordMessage || rec.Message == nil {
			continue
		}
		msg := rec.Message
		switch msg.Role {
		case runtime.RoleUser:
			for _, b := range msg.Blocks {
				if b.Type == runtime.BlockText && b.Text != "" {
					s.notify("session/update", map[string]any{
						"sessionId": sessionID,
						"update": map[string]any{
							"sessionUpdate": "user_message_chunk",
							"content":       map[string]any{"type": "text", "text": b.Text},
						},
					})
				}
			}
		case runtime.RoleAssistant:
			for _, b := range msg.Blocks {
				switch b.Type {
				case runtime.BlockThought:
					if b.Thought != "" {
						s.notify("session/update", map[string]any{
							"sessionId": sessionID,
							"update": map[string]any{
								"sessionUpdate": "agent_thought_chunk",
								"content":       map[string]any{"type": "text", "text": b.Thought},
							},
						})
					}
				case runtime.BlockText:
					if b.Text != "" {
						s.notify("session/update", map[string]any{
							"sessionId": sessionID,
							"update": map[string]any{
								"sessionUpdate": "agent_message_chunk",
								"content":       map[string]any{"type": "text", "text": b.Text},
							},
						})
					}
				case runtime.BlockToolCall:
					if b.ToolCall != nil {
						var rawInput any
						_ = json.Unmarshal(b.ToolCall.Input, &rawInput)
						title, kind := acpToolTitleAndKind(b.ToolCall)
						s.notify("session/update", map[string]any{
							"sessionId": sessionID,
							"update": map[string]any{
								"sessionUpdate": "tool_call",
								"toolCallId":    b.ToolCall.ID,
								"title":         title,
								"kind":          kind,
								"status":        "completed",
								"rawInput":      rawInput,
							},
						})
					}
				}
			}
		case runtime.RoleTool:
			for _, b := range msg.Blocks {
				if b.Type != runtime.BlockToolResult || b.ToolResult == nil {
					continue
				}
				status := "completed"
				if b.ToolResult.IsError {
					status = "failed"
				}
				update := map[string]any{
					"sessionUpdate": "tool_call_update",
					"toolCallId":    b.ToolResult.ToolCallID,
					"status":        status,
					"content": []map[string]any{
						{"type": "content", "content": map[string]any{"type": "text", "text": b.ToolResult.Content}},
					},
				}
				if len(b.ToolResult.Locations) > 0 {
					update["locations"] = b.ToolResult.Locations
				}
				s.notify("session/update", map[string]any{
					"sessionId": sessionID,
					"update":    update,
				})
			}
		}
	}
	return nil
}

func (s *Server) newEventSink(sessionID string) runtime.EventSink {
	return runtime.EventSinkFunc(func(ev runtime.Event) {
		s.notify(extEvent, ev)
		switch ev.Type {
		case runtime.EventTextDelta:
			s.notify("session/update", map[string]any{
				"sessionId": sessionID,
				"update": map[string]any{
					"sessionUpdate": "agent_message_chunk",
					"content":       map[string]any{"type": "text", "text": ev.Delta},
				},
			})
		case runtime.EventThoughtDelta:
			s.notify("session/update", map[string]any{
				"sessionId": sessionID,
				"update": map[string]any{
					"sessionUpdate": "agent_thought_chunk",
					"content":       map[string]any{"type": "text", "text": ev.Delta},
				},
			})
		case runtime.EventToolStart:
			if ev.ToolCall != nil {
				var rawInput any
				_ = json.Unmarshal(ev.ToolCall.Input, &rawInput)
				title, kind := acpToolTitleAndKind(ev.ToolCall)
				s.notify("session/update", map[string]any{
					"sessionId": sessionID,
					"update": map[string]any{
						"sessionUpdate": "tool_call",
						"toolCallId":    ev.ToolCall.ID,
						"title":         title,
						"kind":          kind,
						"status":        "in_progress",
						"rawInput":      rawInput,
					},
				})
			}
		case runtime.EventToolEnd:
			if ev.ToolResult != nil {
				status := "completed"
				if ev.ToolResult.IsError {
					status = "failed"
				}
				update := map[string]any{
					"sessionUpdate": "tool_call_update",
					"toolCallId":    ev.ToolResult.ToolCallID,
					"status":        status,
					"content": []map[string]any{
						{"type": "content", "content": map[string]any{"type": "text", "text": ev.ToolResult.Content}},
					},
				}
				if len(ev.ToolResult.Locations) > 0 {
					update["locations"] = ev.ToolResult.Locations
				}
				s.notify("session/update", map[string]any{
					"sessionId": sessionID,
					"update":    update,
				})
			}
		case runtime.EventUsage:
			if ev.Usage != nil {
				used := ev.Usage.PromptTokens()
				size := 0
				if sess := s.getSession(sessionID); sess != nil && sess.ag != nil {
					size = sess.ag.ContextWindow()
				}
				if size <= 0 {
					size = used
				}
				s.notify("session/update", map[string]any{
					"sessionId": sessionID,
					"update": map[string]any{
						"sessionUpdate": "usage_update",
						"used":          used,
						"size":          size,
					},
				})
			}
		case runtime.EventCompactStart:
			if s.clientCaps().compaction {
				s.notify("session/update", map[string]any{
					"sessionId": sessionID,
					"update": map[string]any{
						"sessionUpdate": "compaction_update",
						"compactionId":  fmt.Sprintf("compact-%d", ev.Step),
						"status":        "in_progress",
					},
				})
			}
		case runtime.EventCompactEnd:
			if s.clientCaps().compaction {
				status := "completed"
				if ev.Status == "failed" {
					status = "failed"
				}
				s.notify("session/update", map[string]any{
					"sessionId": sessionID,
					"update": map[string]any{
						"sessionUpdate": "compaction_update",
						"compactionId":  fmt.Sprintf("compact-%d", ev.Step),
						"status":        status,
					},
				})
			}
		case runtime.EventSubAgent:
			if ev.SubAgent != nil && ev.SubAgent.ToolCallID != "" &&
				ev.SubAgent.Event.Type == runtime.EventToolStart && ev.SubAgent.Event.ToolCall != nil {
				subTitle, _ := acpToolTitleAndKind(ev.SubAgent.Event.ToolCall)
				s.notify("session/update", map[string]any{
					"sessionId": sessionID,
					"update": map[string]any{
						"sessionUpdate": "tool_call_update",
						"toolCallId":    ev.SubAgent.ToolCallID,
						"title":         fmt.Sprintf("%s: %s", ev.SubAgent.Name, subTitle),
						"status":        "in_progress",
					},
				})
			}
		case runtime.EventError:
			s.emitNotice(sessionID, "error", "Agent error", ev.Error)
		case runtime.EventStatus:
			if ev.Status != "" {
				s.emitNotice(sessionID, "info", "Status", ev.Status)
			}
		case runtime.EventSuspended:
			s.emitNotice(sessionID, "warning", "Session suspended", suspendedText(ev.PendingAction))
		}
	})
}

func (s *Server) emitNotice(sessionID, severity, title, description string) {
	if !s.clientCaps().notices {
		return
	}
	update := map[string]any{
		"sessionUpdate": "notice",
		"severity":      severity,
		"title":         title,
	}
	if description != "" {
		update["description"] = description
	}
	s.notify("session/update", map[string]any{
		"sessionId": sessionID,
		"update":    update,
	})
}

func (s *Server) emitAvailableSkillCommands(sessionID string, skills []runtime.SkillMeta) {
	cmds := make([]map[string]any, 0, len(skills))
	for _, sk := range skills {
		if strings.TrimSpace(sk.Name) == "" {
			continue
		}
		cmds = append(cmds, map[string]any{
			"name":        sk.Name,
			"description": strings.Join(strings.Fields(sk.Description), " "),
			"input":       map[string]string{"hint": "Instructions for the " + sk.Name + " skill"},
		})
	}
	if len(cmds) == 0 {
		return
	}
	s.notify("session/update", map[string]any{
		"sessionId": sessionID,
		"update": map[string]any{
			"sessionUpdate":     "available_commands_update",
			"availableCommands": cmds,
		},
	})
}

func acpToolTitleAndKind(call *runtime.ToolCall) (title, kind string) {
	if call == nil {
		return "", "other"
	}
	name := call.Name
	title = name
	switch name {
	case "load_skill":
		kind = "read"
		var in struct {
			Name string `json:"name"`
			Path string `json:"path"`
		}
		if json.Unmarshal(call.Input, &in) == nil && strings.TrimSpace(in.Name) != "" {
			if p := strings.TrimSpace(in.Path); p != "" && p != "SKILL.md" {
				title = fmt.Sprintf("Load skill: %s (%s)", strings.TrimSpace(in.Name), p)
			} else {
				title = "Load skill: " + strings.TrimSpace(in.Name)
			}
		}
	case "recall_history":
		kind = "read"
		var in struct {
			Query    string `json:"query"`
			RecordID string `json:"record_id"`
		}
		if json.Unmarshal(call.Input, &in) == nil {
			switch {
			case strings.TrimSpace(in.RecordID) != "":
				title = "Recall history: " + strings.TrimSpace(in.RecordID)
			case strings.TrimSpace(in.Query) != "":
				title = fmt.Sprintf("Recall history: %q", strings.TrimSpace(in.Query))
			default:
				title = "Recall session history"
			}
		}
	case "mcp_list_resources":
		kind = "read"
		title = "List MCP resources"
	case "mcp_read_resource":
		kind = "read"
		var in struct {
			Server string `json:"server"`
			URI    string `json:"uri"`
		}
		if json.Unmarshal(call.Input, &in) == nil && in.URI != "" {
			title = fmt.Sprintf("Read MCP resource: %s", in.URI)
		} else {
			title = "Read MCP resource"
		}
	case "mcp_list_prompts":
		kind = "read"
		title = "List MCP prompts"
	case "mcp_get_prompt":
		kind = "read"
		var in struct {
			Server string `json:"server"`
			Name   string `json:"name"`
		}
		if json.Unmarshal(call.Input, &in) == nil && in.Name != "" {
			title = fmt.Sprintf("Get MCP prompt: %s/%s", in.Server, in.Name)
		} else {
			title = "Get MCP prompt"
		}
	case "read":
		kind = "read"
		var in struct {
			Path string `json:"path"`
		}
		if json.Unmarshal(call.Input, &in) == nil && strings.TrimSpace(in.Path) != "" {
			title = "Read: " + strings.TrimSpace(in.Path)
		}
	case "glob":
		kind = "read"
		var in struct {
			Pattern string `json:"pattern"`
		}
		if json.Unmarshal(call.Input, &in) == nil && strings.TrimSpace(in.Pattern) != "" {
			title = "Glob: " + strings.TrimSpace(in.Pattern)
		}
	case "grep":
		kind = "read"
		var in struct {
			Pattern string `json:"pattern"`
		}
		if json.Unmarshal(call.Input, &in) == nil && strings.TrimSpace(in.Pattern) != "" {
			title = fmt.Sprintf("Grep: %q", strings.TrimSpace(in.Pattern))
		}
	case "edit", "write":
		kind = "edit"
		var in struct {
			Path string `json:"path"`
		}
		if json.Unmarshal(call.Input, &in) == nil && strings.TrimSpace(in.Path) != "" {
			label := "Edit"
			if name == "write" {
				label = "Write"
			}
			title = label + ": " + strings.TrimSpace(in.Path)
		}
	case "bash":
		kind = "execute"
		var in struct {
			Command string `json:"command"`
		}
		if json.Unmarshal(call.Input, &in) == nil {
			if cmd := strings.Join(strings.Fields(in.Command), " "); cmd != "" {
				if len(cmd) > 80 {
					// UTF-8 safe truncation to <= 80 bytes.
					runes := []rune(cmd)
					if len(runes) > 77 {
						cmd = string(runes[:77]) + "..."
					}
				}
				title = "Run: " + cmd
			}
		}
	default:
		kind = "other"
		if call.Meta != nil {
			if ro, _ := call.Meta["readOnly"].(bool); ro {
				kind = "read"
			}
			if t, _ := call.Meta["title"].(string); strings.TrimSpace(t) != "" {
				title = strings.TrimSpace(t)
			} else if srv, _ := call.Meta["mcp_server"].(string); srv != "" {
				if toolName, _ := call.Meta["mcp_tool"].(string); toolName != "" {
					title = srv + " / " + toolName
				}
			}
		}
		if title == name && strings.Contains(name, "__") {
			if srv, toolName, ok := strings.Cut(name, "__"); ok && srv != "" && toolName != "" {
				title = srv + " / " + toolName
			}
		}
	}
	return title, kind
}

func suspendedText(p *runtime.PendingAction) string {
	if p == nil {
		return ""
	}
	if p.Reason != "" {
		return p.Reason
	}
	return string(p.Kind)
}

func (s *Server) newApprover(sessionID string) runtime.Approver {
	return runtime.ApproverFunc(func(ctx context.Context, call runtime.ToolCall, reason string) (bool, error) {
		id := fmt.Sprintf(`"perm-%d"`, s.nextReqID.Add(1))
		ch := make(chan rpcMessage, 1)
		s.pendingMu.Lock()
		s.pending[id] = ch
		s.pendingMu.Unlock()
		defer func() {
			s.pendingMu.Lock()
			delete(s.pending, id)
			s.pendingMu.Unlock()
		}()

		var rawInput any
		_ = json.Unmarshal(call.Input, &rawInput)
		title, kind := acpToolTitleAndKind(&call)
		s.writeJSON(rpcMessage{
			JSONRPC: "2.0",
			ID:      json.RawMessage(id),
			Method:  "session/request_permission",
			Params: mustMarshal(map[string]any{
				"sessionId": sessionID,
				"toolCall": map[string]any{
					"toolCallId": call.ID,
					"title":      title,
					"kind":       kind,
					"rawInput":   rawInput,
				},
				"options": []map[string]string{
					{"optionId": "allow_once", "name": "Allow once", "kind": "allow_once"},
					{"optionId": "reject_once", "name": "Reject", "kind": "reject_once"},
				},
				"_meta": map[string]string{"reason": reason},
			}),
		})

		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case resp := <-ch:
			if resp.Error != nil {
				return false, nil
			}
			b, _ := json.Marshal(resp.Result)
			var out struct {
				Outcome struct {
					Outcome  string `json:"outcome"`
					OptionID string `json:"optionId"`
				} `json:"outcome"`
			}
			_ = json.Unmarshal(b, &out)
			return out.Outcome.Outcome == "selected" && strings.HasPrefix(out.Outcome.OptionID, "allow"), nil
		}
	})
}
