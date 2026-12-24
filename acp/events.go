package acp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/skoowoo/axle/agent"
)

func (s *Server) replaySession(ctx context.Context, ag *agent.Agent, sessionID string) error {
	records, err := ag.LoadSession(ctx, sessionID)
	if err != nil {
		return err
	}
	caps := s.clientCaps()
	for _, rec := range records {
		if rec.Kind == agent.RecordCompact && strings.TrimSpace(rec.Summary) != "" {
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
		if rec.Kind != agent.RecordMessage || rec.Message == nil {
			continue
		}
		msg := rec.Message
		switch msg.Role {
		case agent.RoleUser:
			for _, b := range msg.Blocks {
				if b.Type == agent.BlockText && b.Text != "" {
					s.notify("session/update", map[string]any{
						"sessionId": sessionID,
						"update": map[string]any{
							"sessionUpdate": "user_message_chunk",
							"content":       map[string]any{"type": "text", "text": b.Text},
						},
					})
				}
			}
		case agent.RoleAssistant:
			for _, b := range msg.Blocks {
				switch b.Type {
				case agent.BlockThought:
					if b.Thought != "" {
						s.notify("session/update", map[string]any{
							"sessionId": sessionID,
							"update": map[string]any{
								"sessionUpdate": "agent_thought_chunk",
								"content":       map[string]any{"type": "text", "text": b.Thought},
							},
						})
					}
				case agent.BlockText:
					if b.Text != "" {
						s.notify("session/update", map[string]any{
							"sessionId": sessionID,
							"update": map[string]any{
								"sessionUpdate": "agent_message_chunk",
								"content":       map[string]any{"type": "text", "text": b.Text},
							},
						})
					}
				case agent.BlockToolCall:
					if b.ToolCall != nil {
						var rawInput any
						_ = json.Unmarshal(b.ToolCall.Input, &rawInput)
						s.notify("session/update", map[string]any{
							"sessionId": sessionID,
							"update": map[string]any{
								"sessionUpdate": "tool_call",
								"toolCallId":    b.ToolCall.ID,
								"title":         b.ToolCall.Name,
								"status":        "completed",
								"rawInput":      rawInput,
							},
						})
					}
				}
			}
		case agent.RoleTool:
			for _, b := range msg.Blocks {
				if b.Type != agent.BlockToolResult || b.ToolResult == nil {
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

func (s *Server) newEventSink(sessionID string) agent.EventSink {
	return agent.EventSinkFunc(func(ev agent.Event) {
		s.notify(extEvent, ev)
		switch ev.Type {
		case agent.EventTextDelta:
			s.notify("session/update", map[string]any{
				"sessionId": sessionID,
				"update": map[string]any{
					"sessionUpdate": "agent_message_chunk",
					"content":       map[string]any{"type": "text", "text": ev.Delta},
				},
			})
		case agent.EventThoughtDelta:
			s.notify("session/update", map[string]any{
				"sessionId": sessionID,
				"update": map[string]any{
					"sessionUpdate": "agent_thought_chunk",
					"content":       map[string]any{"type": "text", "text": ev.Delta},
				},
			})
		case agent.EventToolStart:
			if ev.ToolCall != nil {
				var rawInput any
				_ = json.Unmarshal(ev.ToolCall.Input, &rawInput)
				s.notify("session/update", map[string]any{
					"sessionId": sessionID,
					"update": map[string]any{
						"sessionUpdate": "tool_call",
						"toolCallId":    ev.ToolCall.ID,
						"title":         ev.ToolCall.Name,
						"status":        "in_progress",
						"rawInput":      rawInput,
					},
				})
			}
		case agent.EventToolEnd:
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
		case agent.EventUsage:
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
		case agent.EventCompactStart:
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
		case agent.EventCompactEnd:
			if s.clientCaps().compaction {
				s.notify("session/update", map[string]any{
					"sessionId": sessionID,
					"update": map[string]any{
						"sessionUpdate": "compaction_update",
						"compactionId":  fmt.Sprintf("compact-%d", ev.Step),
						"status":        "completed",
					},
				})
			}
		case agent.EventError:
			s.emitNotice(sessionID, "error", "Agent error", ev.Error)
		case agent.EventStatus:
			if ev.Status != "" {
				s.emitNotice(sessionID, "info", "Status", ev.Status)
			}
		case agent.EventSuspended:
			s.emitNotice(sessionID, "warning", "Session suspended", suspendedText(ev.Pending))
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

func suspendedText(p *agent.PendingAction) string {
	if p == nil {
		return ""
	}
	if p.Reason != "" {
		return p.Reason
	}
	return string(p.Kind)
}

func (s *Server) newApprover(sessionID string) agent.Approver {
	return agent.ApproverFunc(func(ctx context.Context, call agent.ToolCall, reason string) (bool, error) {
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
		s.writeJSON(rpcMessage{
			JSONRPC: "2.0",
			ID:      json.RawMessage(id),
			Method:  "session/request_permission",
			Params: mustMarshal(map[string]any{
				"sessionId": sessionID,
				"toolCall": map[string]any{
					"toolCallId": call.ID,
					"title":      call.Name,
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
