package acp

import (
	"context"
	"encoding/json"

	"github.com/skoowoo/axle/runtime"
)

func (s *Server) handleSteer(msg rpcMessage, followUp bool) {
	var p struct {
		SessionID string        `json:"sessionId"`
		Prompt    []promptBlock `json:"prompt"`
		Message   string        `json:"message"`
	}
	if err := json.Unmarshal(msg.Params, &p); err != nil {
		s.reply(msg.ID, nil, &rpcError{Code: -32602, Message: err.Error()})
		return
	}
	sess := s.getSession(p.SessionID)
	if sess == nil {
		s.reply(msg.ID, nil, &rpcError{Code: -32004, Message: "unknown session"})
		return
	}
	blocks := contentBlocks(p.Prompt)
	if len(blocks) == 0 && p.Message != "" {
		blocks = []runtime.ContentBlock{runtime.TextBlock(p.Message)}
	}
	if len(blocks) == 0 {
		s.reply(msg.ID, nil, &rpcError{Code: -32602, Message: "prompt or message is required"})
		return
	}
	var ok bool
	if followUp {
		ok = sess.ag.FollowUp(p.SessionID, blocks...)
	} else {
		ok = sess.ag.Steer(p.SessionID, blocks...)
	}
	s.reply(msg.ID, map[string]any{"accepted": ok}, nil)
}

func (s *Server) handleAxleResume(ctx context.Context, msg rpcMessage) {
	var p struct {
		SessionID  string              `json:"sessionId"`
		Token      string              `json:"token"`
		Approved   *bool               `json:"approved"`
		ToolResult *runtime.ToolResult `json:"toolResult"`
		Meta       struct {
			Model        string `json:"model"`
			Reasoning    string `json:"reasoning"`
			Instructions string `json:"instructions"`
		} `json:"_meta"`
	}
	if err := json.Unmarshal(msg.Params, &p); err != nil {
		s.reply(msg.ID, nil, &rpcError{Code: -32602, Message: err.Error()})
		return
	}
	sess := s.getSession(p.SessionID)
	if sess == nil {
		s.reply(msg.ID, nil, &rpcError{Code: -32004, Message: "unknown session"})
		return
	}
	sess.mu.Lock()
	runCtx := sess.runCtx
	if runCtx == nil {
		runCtx = ctx
	}
	ag := sess.ag
	sess.mu.Unlock()

	res, err := ag.Resume(runCtx, runtime.ResumeInput{
		SessionID:    p.SessionID,
		Token:        p.Token,
		Approved:     p.Approved,
		ToolResult:   p.ToolResult,
		Model:        p.Meta.Model,
		Reasoning:    runtime.ReasoningEffort(p.Meta.Reasoning),
		Instructions: p.Meta.Instructions,
	})
	s.markIdle(p.SessionID)
	s.replyRun(msg.ID, runCtx, res, err)
}

func (s *Server) handlePending(ctx context.Context, msg rpcMessage) {
	var p struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(msg.Params, &p); err != nil {
		s.reply(msg.ID, nil, &rpcError{Code: -32602, Message: err.Error()})
		return
	}
	sess := s.getSession(p.SessionID)
	if sess == nil {
		s.reply(msg.ID, nil, &rpcError{Code: -32004, Message: "unknown session"})
		return
	}
	pending, err := sess.ag.PendingAction(ctx, p.SessionID)
	if err != nil {
		s.reply(msg.ID, nil, &rpcError{Code: -32000, Message: err.Error()})
		return
	}
	s.reply(msg.ID, map[string]any{"pending": pending}, nil)
}

func (s *Server) handleCancelPending(ctx context.Context, msg rpcMessage) {
	var p struct {
		SessionID string `json:"sessionId"`
		Reason    string `json:"reason"`
	}
	if err := json.Unmarshal(msg.Params, &p); err != nil {
		s.reply(msg.ID, nil, &rpcError{Code: -32602, Message: err.Error()})
		return
	}
	sess := s.getSession(p.SessionID)
	if sess == nil {
		s.reply(msg.ID, nil, &rpcError{Code: -32004, Message: "unknown session"})
		return
	}
	if err := sess.ag.CancelPending(ctx, p.SessionID, p.Reason); err != nil {
		s.reply(msg.ID, nil, &rpcError{Code: -32000, Message: err.Error()})
		return
	}
	s.reply(msg.ID, map[string]any{}, nil)
}

func (s *Server) handleCompact(ctx context.Context, msg rpcMessage) {
	var p struct {
		SessionID string `json:"sessionId"`
		Model     string `json:"model"`
	}
	if err := json.Unmarshal(msg.Params, &p); err != nil {
		s.reply(msg.ID, nil, &rpcError{Code: -32602, Message: err.Error()})
		return
	}
	sess := s.getSession(p.SessionID)
	if sess == nil {
		s.reply(msg.ID, nil, &rpcError{Code: -32004, Message: "unknown session"})
		return
	}
	sess.mu.Lock()
	model := p.Model
	if model == "" {
		model = sess.cfg.Model
	}
	ag := sess.ag
	busy := sess.busy
	sess.mu.Unlock()
	if busy {
		s.reply(msg.ID, nil, &rpcError{Code: -32000, Message: "session is busy"})
		return
	}
	summary, err := ag.Compact(ctx, p.SessionID, model)
	if err != nil {
		s.reply(msg.ID, nil, &rpcError{Code: -32000, Message: err.Error()})
		return
	}
	s.reply(msg.ID, map[string]any{"summary": summary}, nil)
}

func (s *Server) handleFork(ctx context.Context, msg rpcMessage) {
	var p struct {
		SessionID    string `json:"sessionId"`
		AtRecordID   string `json:"atRecordId"`
		NewSessionID string `json:"newSessionId"`
	}
	if err := json.Unmarshal(msg.Params, &p); err != nil {
		s.reply(msg.ID, nil, &rpcError{Code: -32602, Message: err.Error()})
		return
	}
	sess := s.getSession(p.SessionID)
	if sess == nil {
		s.reply(msg.ID, nil, &rpcError{Code: -32004, Message: "unknown session"})
		return
	}
	sess.mu.Lock()
	ag := sess.ag
	sess.mu.Unlock()
	newID, err := ag.Fork(ctx, p.SessionID, p.AtRecordID, p.NewSessionID)
	if err != nil {
		s.reply(msg.ID, nil, &rpcError{Code: -32000, Message: err.Error()})
		return
	}
	s.reply(msg.ID, map[string]any{"sessionId": newID, "forkedFrom": p.SessionID}, nil)
}

func (s *Server) handleRewind(ctx context.Context, msg rpcMessage) {
	var p struct {
		SessionID      string `json:"sessionId"`
		TargetRecordID string `json:"targetRecordId"`
	}
	if err := json.Unmarshal(msg.Params, &p); err != nil {
		s.reply(msg.ID, nil, &rpcError{Code: -32602, Message: err.Error()})
		return
	}
	sess := s.getSession(p.SessionID)
	if sess == nil {
		s.reply(msg.ID, nil, &rpcError{Code: -32004, Message: "unknown session"})
		return
	}
	sess.mu.Lock()
	ag := sess.ag
	busy := sess.busy
	sess.mu.Unlock()
	if busy {
		s.reply(msg.ID, nil, &rpcError{Code: -32000, Message: "session is busy"})
		return
	}
	if err := ag.Rewind(ctx, p.SessionID, p.TargetRecordID); err != nil {
		s.reply(msg.ID, nil, &rpcError{Code: -32000, Message: err.Error()})
		return
	}
	s.reply(msg.ID, map[string]any{"sessionId": p.SessionID, "rewoundTo": p.TargetRecordID}, nil)
}

func (s *Server) handleSkills(ctx context.Context, msg rpcMessage) {
	var p struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(msg.Params, &p); err != nil {
		s.reply(msg.ID, nil, &rpcError{Code: -32602, Message: err.Error()})
		return
	}
	sess := s.getSession(p.SessionID)
	if sess == nil {
		s.reply(msg.ID, nil, &rpcError{Code: -32004, Message: "unknown session"})
		return
	}
	sess.mu.Lock()
	ag := sess.ag
	sess.mu.Unlock()
	list := ag.Skills(ctx)
	if list == nil {
		list = []runtime.SkillMeta{}
	}
	s.reply(msg.ID, map[string]any{"skills": list}, nil)
}

func (s *Server) handleMCP(msg rpcMessage) {
	var p struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(msg.Params, &p); err != nil {
		s.reply(msg.ID, nil, &rpcError{Code: -32602, Message: err.Error()})
		return
	}
	sess := s.getSession(p.SessionID)
	if sess == nil {
		s.reply(msg.ID, nil, &rpcError{Code: -32004, Message: "unknown session"})
		return
	}
	sess.mu.Lock()
	insp := sess.mcpInspector
	sess.mu.Unlock()
	var servers []MCPServerInfo
	if insp != nil {
		servers = insp()
	}
	if servers == nil {
		servers = []MCPServerInfo{}
	}
	s.reply(msg.ID, map[string]any{"servers": servers}, nil)
}
