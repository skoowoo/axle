package acp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/skoowoo/axle"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session"
	"github.com/skoowoo/axle/skill"
)

func (s *Server) handleSteer(msg rpcMessage, followUp bool) {
	var p struct {
		SessionID string        `json:"sessionId"`
		Prompt    []promptBlock `json:"prompt"`
		Message   string        `json:"message"`
	}
	if err := json.Unmarshal(msg.Params, &p); err != nil {
		s.reply(msg.ID, nil, &rpcError{Code: errCodeInvalidParams, Message: err.Error()})
		return
	}
	sess := s.getSession(p.SessionID)
	if sess == nil {
		s.reply(msg.ID, nil, &rpcError{Code: errCodeSessionNotFound, Message: "unknown session"})
		return
	}
	blocks := contentBlocks(p.Prompt)
	if len(blocks) == 0 && p.Message != "" {
		blocks = []runtime.ContentBlock{runtime.TextBlock(p.Message)}
	}
	if len(blocks) == 0 {
		s.reply(msg.ID, nil, &rpcError{Code: errCodeInvalidParams, Message: "prompt or message is required"})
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

func (s *Server) handleSuspendResume(sess *activeSession, runSeq uint64, runCtx context.Context, msg rpcMessage) {
	var p struct {
		SessionID  string              `json:"sessionId"`
		Token      string              `json:"token"`
		Approved   *bool               `json:"approved"`
		ToolResult *runtime.ToolResult `json:"toolResult"`
		Meta       struct {
			Model        string `json:"model"`
			Reasoning    string `json:"reasoning"`
			Reminder     string `json:"reminder"`
			Instructions string `json:"instructions"` // legacy alias for reminder
		} `json:"_meta"`
	}
	if err := json.Unmarshal(msg.Params, &p); err != nil {
		s.releaseRun(sess, runSeq)
		s.reply(msg.ID, nil, &rpcError{Code: errCodeInvalidParams, Message: err.Error()})
		return
	}
	sess.mu.Lock()
	ag := sess.ag
	sess.mu.Unlock()

	var resumeReasoning runtime.ReasoningEffort
	if p.Meta.Reasoning != "" {
		parsed, ok := runtime.ParseReasoningEffort(p.Meta.Reasoning)
		if !ok {
			s.releaseRun(sess, runSeq)
			s.reply(msg.ID, nil, &rpcError{Code: errCodeInvalidParams, Message: fmt.Sprintf("unknown reasoning %q (want none|low|medium|high|max)", p.Meta.Reasoning)})
			return
		}
		resumeReasoning = parsed
	}

	var runCW int
	if p.Meta.Model != "" {
		runCW = s.lookupModelContextWindow(runCtx, p.Meta.Model)
		if runCW > 0 {
			sess.mu.Lock()
			if sess.runSeq == runSeq && sess.busy {
				sess.runContextWindow = runCW
			}
			sess.mu.Unlock()
		}
	}

	res, err := ag.ResumeSuspended(runCtx, axle.ResumeInput{
		SessionID:     p.SessionID,
		Token:         p.Token,
		Approved:      p.Approved,
		ToolResult:    p.ToolResult,
		Model:         p.Meta.Model,
		ContextWindow: runCW,
		Reasoning:     resumeReasoning,
		Reminder:      firstNonEmpty(p.Meta.Reminder, p.Meta.Instructions),
	})
	wasCancelled := runCtx.Err() != nil || errors.Is(err, context.Canceled)
	s.releaseRun(sess, runSeq)
	s.replyRun(msg.ID, wasCancelled, res, err)
}

func (s *Server) handlePending(ctx context.Context, msg rpcMessage) {
	var p struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(msg.Params, &p); err != nil {
		s.reply(msg.ID, nil, &rpcError{Code: errCodeInvalidParams, Message: err.Error()})
		return
	}
	sess := s.getSession(p.SessionID)
	if sess == nil {
		s.reply(msg.ID, nil, &rpcError{Code: errCodeSessionNotFound, Message: "unknown session"})
		return
	}
	pending, err := sess.ag.Pending(ctx, p.SessionID)
	if err != nil {
		s.reply(msg.ID, nil, &rpcError{Code: errCodeServer, Message: err.Error()})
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
		s.reply(msg.ID, nil, &rpcError{Code: errCodeInvalidParams, Message: err.Error()})
		return
	}
	sess := s.getSession(p.SessionID)
	if sess == nil {
		s.reply(msg.ID, nil, &rpcError{Code: errCodeSessionNotFound, Message: "unknown session"})
		return
	}
	if err := sess.ag.CancelPending(ctx, p.SessionID, p.Reason); err != nil {
		s.reply(msg.ID, nil, &rpcError{Code: errCodeServer, Message: err.Error()})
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
		s.reply(msg.ID, nil, &rpcError{Code: errCodeInvalidParams, Message: err.Error()})
		return
	}
	sess := s.getSession(p.SessionID)
	if sess == nil {
		s.reply(msg.ID, nil, &rpcError{Code: errCodeSessionNotFound, Message: "unknown session"})
		return
	}
	sess.mu.Lock()
	model := p.Model
	if model == "" {
		model = sess.cfg.Model
	}
	ag := sess.ag
	busy := sess.busy || sess.closing
	sess.mu.Unlock()
	if busy {
		s.reply(msg.ID, nil, &rpcError{Code: errCodeServer, Message: "session is busy"})
		return
	}
	summary, err := session.Compact(ctx, session.CompactOptions{
		Service:   ag.SessionService(),
		SessionID: p.SessionID,
		Model:     model,
	})
	if err != nil {
		s.reply(msg.ID, nil, &rpcError{Code: errCodeServer, Message: err.Error()})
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
		s.reply(msg.ID, nil, &rpcError{Code: errCodeInvalidParams, Message: err.Error()})
		return
	}
	sess := s.getSession(p.SessionID)
	if sess == nil {
		s.reply(msg.ID, nil, &rpcError{Code: errCodeSessionNotFound, Message: "unknown session"})
		return
	}
	sess.mu.Lock()
	ag := sess.ag
	sess.mu.Unlock()
	newID, err := session.Fork(ctx, session.ForkOptions{
		Service:         ag.SessionService(),
		SourceSessionID: p.SessionID,
		AtRecordID:      p.AtRecordID,
		NewSessionID:    p.NewSessionID,
	})
	if err != nil {
		s.reply(msg.ID, nil, &rpcError{Code: errCodeServer, Message: err.Error()})
		return
	}
	s.reply(msg.ID, map[string]any{"sessionId": newID, "forkedFrom": p.SessionID}, nil)
}

func (s *Server) handleSkills(ctx context.Context, msg rpcMessage) {
	var p struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(msg.Params, &p); err != nil {
		s.reply(msg.ID, nil, &rpcError{Code: errCodeInvalidParams, Message: err.Error()})
		return
	}
	sess := s.getSession(p.SessionID)
	if sess == nil {
		s.reply(msg.ID, nil, &rpcError{Code: errCodeSessionNotFound, Message: "unknown session"})
		return
	}
	sess.mu.Lock()
	ag := sess.ag
	sess.mu.Unlock()
	var list []skill.Meta
	if ag != nil {
		list, _ = ag.Skills(ctx)
	}
	if list == nil {
		list = []skill.Meta{}
	}
	s.reply(msg.ID, map[string]any{"skills": list}, nil)
}

func (s *Server) handleMCP(msg rpcMessage) {
	var p struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(msg.Params, &p); err != nil {
		s.reply(msg.ID, nil, &rpcError{Code: errCodeInvalidParams, Message: err.Error()})
		return
	}
	sess := s.getSession(p.SessionID)
	if sess == nil {
		s.reply(msg.ID, nil, &rpcError{Code: errCodeSessionNotFound, Message: "unknown session"})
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
