package acp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/skoowoo/axle"
	"github.com/skoowoo/axle/runtime"
)

type promptBlock struct {
	Type     string `json:"type"`
	Text     string `json:"text"`
	Data     string `json:"data"`
	MimeType string `json:"mimeType"`
	URI      string `json:"uri"`
	Name     string `json:"name"`
	Resource *struct {
		URI      string `json:"uri"`
		MimeType string `json:"mimeType"`
		Text     string `json:"text"`
		Blob     string `json:"blob"`
	} `json:"resource"`
}

func (s *Server) handlePrompt(sess *activeSession, runSeq uint64, runCtx context.Context, msg rpcMessage) {
	var p struct {
		SessionID string        `json:"sessionId"`
		Prompt    []promptBlock `json:"prompt"`
		Meta      struct {
			Reminder       string          `json:"reminder"`
			Instructions   string          `json:"instructions"` // legacy alias for reminder
			Model          string          `json:"model"`
			Reasoning      string          `json:"reasoning"`
			NoPersist      bool            `json:"noPersist"`
			ResponseFormat json.RawMessage `json:"responseFormat"`
		} `json:"_meta"`
	}
	if err := json.Unmarshal(msg.Params, &p); err != nil {
		s.releaseRun(sess, runSeq)
		s.reply(msg.ID, nil, &rpcError{Code: errCodeInvalidParams, Message: err.Error()})
		return
	}

	blocks := contentBlocks(p.Prompt)
	sess.mu.Lock()
	model := sess.cfg.Model
	if p.Meta.Model != "" {
		model = p.Meta.Model
	}
	reasoning := sess.cfg.Reasoning
	if p.Meta.Reasoning != "" {
		parsed, ok := runtime.ParseReasoningEffort(p.Meta.Reasoning)
		if !ok {
			sess.mu.Unlock()
			s.releaseRun(sess, runSeq)
			s.reply(msg.ID, nil, &rpcError{Code: errCodeInvalidParams, Message: fmt.Sprintf("unknown reasoning %q (want none|low|medium|high|max)", p.Meta.Reasoning)})
			return
		}
		reasoning = parsed
	}
	ag := sess.ag
	sess.mu.Unlock()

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

	in := axle.RunInput{
		SessionID:     p.SessionID,
		Blocks:        blocks,
		Model:         model,
		ContextWindow: runCW,
		Reasoning:     reasoning,
		Reminder:      firstNonEmpty(p.Meta.Reminder, p.Meta.Instructions),
		NoPersist:     p.Meta.NoPersist,
	}
	if format := parseResponseFormat(p.Meta.ResponseFormat); format != nil {
		in.ResponseFormat = format
	}

	res, err := ag.Run(runCtx, in)
	wasCancelled := runCtx.Err() != nil || errors.Is(err, context.Canceled)
	s.releaseRun(sess, runSeq)
	s.replyRun(msg.ID, wasCancelled, res, err)
}

func (s *Server) handleCancel(msg rpcMessage) {
	var p struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(msg.Params, &p)
	if sess := s.getSession(p.SessionID); sess != nil {
		sess.mu.Lock()
		if sess.cancelFn != nil {
			sess.cancelFn()
		}
		sess.mu.Unlock()
	}
	if len(msg.ID) > 0 {
		s.reply(msg.ID, map[string]any{}, nil)
	}
}

func (s *Server) replyRun(id json.RawMessage, wasCancelled bool, res *runtime.RunResult, err error) {
	if err != nil {
		if wasCancelled {
			s.reply(id, map[string]any{"stopReason": runtime.StopCancelled}, nil)
			return
		}
		if errors.Is(err, runtime.ErrSessionSuspended) {
			s.reply(id, map[string]any{
				"stopReason": runtime.StopEndTurn,
				"_meta": map[string]any{
					"local.axle/stopReason": runtime.StopSuspended,
				},
			}, nil)
			return
		}
		s.reply(id, nil, &rpcError{Code: errCodeServer, Message: err.Error()})
		return
	}
	if res == nil {
		s.reply(id, map[string]any{"stopReason": runtime.StopEndTurn}, nil)
		return
	}
	meta := map[string]any{
		"usage":                 res.TotalUsage,
		"steps":                 res.Steps,
		"durationMs":            res.Duration.Milliseconds(),
		"local.axle/stopReason": res.StopReason,
	}
	if res.PendingAction != nil {
		meta["local.axle/suspended"] = res.PendingAction
	}
	s.reply(id, map[string]any{
		"stopReason": mapStopReason(res.StopReason),
		"_meta":      meta,
	}, nil)
}

func mapStopReason(reason runtime.StopReason) string {
	switch reason {
	case runtime.StopCancelled:
		return "cancelled"
	case runtime.StopMaxSteps:
		return "max_turn_requests"
	case runtime.StopMaxTokens, runtime.StopTokenBudget:
		return "max_tokens"
	case runtime.StopRefusal:
		return "refusal"
	default:
		return string(runtime.StopEndTurn)
	}
}

func contentBlocks(prompt []promptBlock) []runtime.ContentBlock {
	var blocks []runtime.ContentBlock
	for _, b := range prompt {
		switch b.Type {
		case "text":
			blocks = append(blocks, runtime.TextBlock(b.Text))
		case "image":
			if b.Data != "" {
				blocks = append(blocks, runtime.ImageBase64Block(b.MimeType, b.Data))
			}
		case "resource_link":
			label := b.URI
			if b.Name != "" {
				label = b.Name + " (" + b.URI + ")"
			}
			if label != "" {
				blocks = append(blocks, runtime.TextBlock("[resource_link "+label+"]"))
			}
		case "resource":
			if b.Resource != nil {
				if b.Resource.Text != "" {
					header := ""
					if b.Resource.URI != "" {
						header = "[resource " + b.Resource.URI + "]\n"
					}
					blocks = append(blocks, runtime.TextBlock(header+b.Resource.Text))
				} else if b.Resource.Blob != "" && strings.HasPrefix(b.Resource.MimeType, "image/") {
					blocks = append(blocks, runtime.ImageBase64Block(b.Resource.MimeType, b.Resource.Blob))
				}
			}
		}
	}
	return blocks
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func parseResponseFormat(raw json.RawMessage) *runtime.ResponseFormat {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var format runtime.ResponseFormat
	if err := json.Unmarshal(raw, &format); err != nil {
		return nil
	}
	if len(format.Schema) == 0 && format.Name == "" {
		var schema json.RawMessage
		if err := json.Unmarshal(raw, &schema); err == nil && len(schema) > 0 && schema[0] == '{' {
			format.Schema = schema
		}
	}
	if len(format.Schema) == 0 {
		return nil
	}
	return &format
}
