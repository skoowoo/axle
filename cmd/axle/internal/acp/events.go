package acp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/skoowoo/axle/runtime"
)

func (s *Server) replayRecords(sessionID string, records []runtime.Record) {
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
				switch b.Type {
				case runtime.BlockText:
					if b.Text != "" {
						s.notify("session/update", map[string]any{
							"sessionId": sessionID,
							"update": map[string]any{
								"sessionUpdate": "user_message_chunk",
								"content":       map[string]any{"type": "text", "text": b.Text},
							},
						})
					}
				case runtime.BlockImage:
					if b.ImageData != "" {
						s.notify("session/update", map[string]any{
							"sessionId": sessionID,
							"update": map[string]any{
								"sessionUpdate": "user_message_chunk",
								"content": map[string]any{
									"type":     "image",
									"mimeType": b.MimeType,
									"data":     b.ImageData,
								},
							},
						})
					}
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
								"status":        "in_progress",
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
				if locs := acpLocations(b.ToolResult.Locations); len(locs) > 0 {
					update["locations"] = locs
				}
				s.notify("session/update", map[string]any{
					"sessionId": sessionID,
					"update":    update,
				})
			}
		}
	}
}

func (s *Server) newEventSink(sessionID string) runtime.EventSink {
	return runtime.EventSinkFunc(func(ev runtime.Event) {
		if s.clientCaps().axleEvents {
			s.notify(extEvent, ev)
		}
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
				if locs := acpLocations(ev.ToolResult.Locations); len(locs) > 0 {
					update["locations"] = locs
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

func acpLocations(locs []runtime.Location) []map[string]any {
	if len(locs) == 0 {
		return nil
	}
	out := make([]map[string]any, 0, len(locs))
	for _, loc := range locs {
		if loc.Path == "" {
			continue
		}
		item := map[string]any{"path": loc.Path}
		if loc.Line > 0 {
			item["line"] = loc.Line
		}
		out = append(out, item)
	}
	return out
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
	case "read":
		kind = "read"
		var in struct {
			Path string `json:"path"`
		}
		if json.Unmarshal(call.Input, &in) == nil && strings.TrimSpace(in.Path) != "" {
			title = "Read: " + strings.TrimSpace(in.Path)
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
				// Truncate to at most 80 runes (UTF-8 safe).
				if runes := []rune(cmd); len(runes) > 80 {
					cmd = string(runes[:77]) + "..."
				}
				title = "Run: " + cmd
			}
		}
	case "subagent":
		kind = "other"
		var in struct {
			Task        string `json:"task"`
			Name        string `json:"name"`
			Description string `json:"description"`
		}
		if json.Unmarshal(call.Input, &in) == nil {
			summary := strings.TrimSpace(in.Task)
			if summary == "" {
				summary = strings.TrimSpace(in.Description)
			}
			if summary == "" {
				summary = strings.TrimSpace(in.Name)
			}
			if summary != "" {
				summary = strings.Join(strings.Fields(summary), " ")
				if runes := []rune(summary); len(runes) > 80 {
					summary = string(runes[:77]) + "..."
				}
				title = "Sub-agent: " + summary
			}
		}
	default:
		kind = "other"
		if call.ReadOnly {
			kind = "read"
		}
		if call.Meta != nil {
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
		reqID := fmt.Sprintf("perm-%d", s.nextReqID.Add(1))
		key := rpcIDKeyString(reqID)
		ch := make(chan rpcMessage, 1)
		s.pendingMu.Lock()
		s.pending[key] = ch
		s.pendingMu.Unlock()
		defer func() {
			s.pendingMu.Lock()
			delete(s.pending, key)
			s.pendingMu.Unlock()
		}()

		var rawInput any
		_ = json.Unmarshal(call.Input, &rawInput)
		title, kind := acpToolTitleAndKind(&call)
		permMeta := map[string]any{"reason": reason}
		if call.Approval != nil {
			if call.Approval.Dangerous {
				permMeta["dangerous"] = true
			}
			if len(call.Approval.BatchItems) > 0 {
				permMeta["batchItems"] = call.Approval.BatchItems
			}
		}
		s.writeJSON(rpcMessage{
			JSONRPC: "2.0",
			ID:      mustMarshal(reqID),
			Method:  "session/request_permission",
			Params: mustMarshal(map[string]any{
				"sessionId": sessionID,
				"toolCall": map[string]any{
					"toolCallId": call.ID,
					"title":      title,
					"kind":       kind,
					"status":     "pending",
					"rawInput":   rawInput,
				},
				"options": []map[string]string{
					{"optionId": "allow_once", "name": "Allow once", "kind": "allow_once"},
					{"optionId": "reject_once", "name": "Reject", "kind": "reject_once"},
				},
				"_meta": permMeta,
			}),
		})

		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-s.stdinClosed:
			return false, context.Canceled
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
			if out.Outcome.Outcome == "cancelled" {
				return false, context.Canceled
			}
			return out.Outcome.Outcome == "selected" && strings.HasPrefix(out.Outcome.OptionID, "allow"), nil
		}
	})
}
