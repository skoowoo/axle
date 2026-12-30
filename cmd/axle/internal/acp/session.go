package acp

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/google/uuid"
	"github.com/skoowoo/axle/cmd/axle/internal/host"
	"github.com/skoowoo/axle/permission"
	"github.com/skoowoo/axle/prompt"
	"github.com/skoowoo/axle/runtime"
	"github.com/skoowoo/axle/session"
	"github.com/skoowoo/axle/skill"
)

type sessionOpenKind int

const (
	sessionNew sessionOpenKind = iota
	sessionLoad
	sessionResume
)

type sessionOpenParams struct {
	SessionID             string           `json:"sessionId"`
	Cwd                   string           `json:"cwd"`
	MCPServers            []MCPServerSpec  `json:"mcpServers"`
	AdditionalDirectories []string         `json:"additionalDirectories"`
	ConfigOptions         []configOptionIn `json:"configOptions"`
	SystemPrompt          *systemPromptIn  `json:"systemPrompt"`
	Meta                  sessionMeta      `json:"_meta"`
}

type sessionMeta struct {
	SessionID         string   `json:"sessionId"`
	Model             string   `json:"model"`
	Reasoning         string   `json:"reasoning"`
	PermissionMode    string   `json:"permissionMode"`
	Instructions      string   `json:"instructions"`
	ExtraWritableDirs []string `json:"extraWritableDirs"`
	ExtraAllowedDirs  []string `json:"extraAllowedDirs"` // legacy alias for extraWritableDirs
	SkillsDirs        []string `json:"skillsDirs"`
	Replay            *bool    `json:"replay"`
	ApprovalMode      string   `json:"approvalMode"`
}

type systemPromptIn struct {
	Mode    string `json:"mode"`
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
}

type configOptionIn struct {
	ConfigID string          `json:"configId"`
	Type     string          `json:"type"`
	Value    json.RawMessage `json:"value"`
}

func (s *Server) handleSessionOpen(ctx context.Context, msg rpcMessage, kind sessionOpenKind) {
	var p sessionOpenParams
	if err := json.Unmarshal(msg.Params, &p); err != nil {
		s.reply(msg.ID, nil, &rpcError{Code: errCodeInvalidParams, Message: err.Error()})
		return
	}
	sid := p.SessionID
	if sid == "" {
		sid = p.Meta.SessionID
	}
	if sid == "" {
		if kind != sessionNew {
			s.reply(msg.ID, nil, &rpcError{Code: errCodeInvalidParams, Message: "sessionId is required"})
			return
		}
		sid = uuid.NewString()
	}
	cwd := strings.TrimSpace(p.Cwd)
	if cwd == "" {
		if wd, err := os.Getwd(); err == nil && strings.TrimSpace(wd) != "" {
			wd = host.CleanAbsPath(wd)
			if !host.IsBroadWorkspaceRoot(wd) {
				cwd = wd
			}
		}
	} else {
		cwd = host.CleanAbsPath(cwd)
	}

	cfg := SessionParams{
		SessionID:         sid,
		Cwd:               cwd,
		Model:             strings.TrimSpace(p.Meta.Model),
		Reasoning:         runtime.DefaultReasoning,
		PermissionMode:    permission.Mode(p.Meta.PermissionMode),
		Instructions:      strings.TrimSpace(p.Meta.Instructions),
		ExtraWritableDirs: append([]string{}, p.AdditionalDirectories...),
		SkillsDirs:        p.Meta.SkillsDirs,
		MCPServers:        p.MCPServers,
		ApprovalMode:      p.Meta.ApprovalMode,
	}
	if cfg.Model == "" && s.defaultModel != "" {
		cfg.Model = s.defaultModel
	}
	if p.Meta.Reasoning != "" {
		parsed, ok := runtime.ParseReasoningEffort(p.Meta.Reasoning)
		if !ok {
			s.reply(msg.ID, nil, &rpcError{Code: errCodeInvalidParams, Message: fmt.Sprintf("unknown reasoning %q (want none|low|medium|high|max)", p.Meta.Reasoning)})
			return
		}
		cfg.Reasoning = parsed
	}
	if cfg.PermissionMode == "" {
		cfg.PermissionMode = permission.ModeStandard
	}
	cfg.ExtraWritableDirs = append(cfg.ExtraWritableDirs, p.Meta.ExtraWritableDirs...)
	cfg.ExtraWritableDirs = append(cfg.ExtraWritableDirs, p.Meta.ExtraAllowedDirs...)
	if text := systemPromptText(p.SystemPrompt); text != "" {
		cfg.Instructions = applySystemPrompt(p.SystemPrompt.Mode, text)
	}
	if err := s.applyConfigOptions(&cfg, p.ConfigOptions, true); err != nil {
		s.reply(msg.ID, nil, &rpcError{Code: errCodeInvalidParams, Message: err.Error()})
		return
	}

	cfg.Sink = s.newEventSink(sid)
	if cfg.ApprovalMode == "suspend" {
		cfg.Approver = runtime.SuspendApprover()
	} else {
		cfg.Approver = s.newApprover(sid)
	}

	var mcpInspector func() []MCPServerInfo
	cfg.RegisterMCP = func(fn func() []MCPServerInfo) {
		mcpInspector = fn
	}
	var modeSetter func(permission.Mode) error
	cfg.RegisterModeSetter = func(fn func(permission.Mode) error) {
		modeSetter = fn
	}
	var skillLister func(context.Context) []skill.Meta
	cfg.RegisterSkillLister = func(fn func(context.Context) []skill.Meta) {
		skillLister = fn
	}

	alreadyActive := s.getSession(sid) != nil

	ag, cleanup, err := s.factory(ctx, cfg)
	if err != nil {
		s.reply(msg.ID, nil, &rpcError{Code: errCodeServer, Message: err.Error()})
		return
	}
	// Guarantee a single mode-switching path per session: use the host-registered
	// Harness setter when provided, or fall back once at creation for bare Agents.
	if modeSetter == nil && ag != nil {
		modeSetter = func(m permission.Mode) error {
			ag.SetPermissionChecker(permission.NewModeChecker(m))
			return nil
		}
	}

	replay := kind == sessionLoad && (p.Meta.Replay == nil || *p.Meta.Replay)
	var records []runtime.Record
	if replay {
		records, err = session.History(ctx, ag.SessionStore(), sid)
		if err != nil {
			if cleanup != nil {
				cleanup()
			}
			s.reply(msg.ID, nil, &rpcError{Code: errCodeServer, Message: err.Error()})
			return
		}
		if !alreadyActive && len(records) == 0 {
			if cleanup != nil {
				cleanup()
			}
			s.reply(msg.ID, nil, &rpcError{Code: errCodeSessionNotFound, Message: "session not found: " + sid})
			return
		}
	} else if kind == sessionLoad || kind == sessionResume {
		exists, herr := session.Exists(ctx, ag.SessionStore(), sid)
		if herr != nil {
			if cleanup != nil {
				cleanup()
			}
			s.reply(msg.ID, nil, &rpcError{Code: errCodeServer, Message: herr.Error()})
			return
		}
		if !alreadyActive && !exists {
			if cleanup != nil {
				cleanup()
			}
			s.reply(msg.ID, nil, &rpcError{Code: errCodeSessionNotFound, Message: "session not found: " + sid})
			return
		}
	}

	var prevCleanup func()
	s.sessMu.Lock()
	if prev, ok := s.sessions[sid]; ok {
		prevCleanup = s.detachSession(prev)
	}
	s.sessions[sid] = &activeSession{
		cfg:          cfg,
		ag:           ag,
		cleanup:      cleanup,
		mcpInspector: mcpInspector,
		modeSetter:   modeSetter,
		skillLister:  skillLister,
	}
	s.sessMu.Unlock()
	if prevCleanup != nil {
		prevCleanup()
	}

	if replay {
		s.replayRecords(sid, records)
	}

	result := s.sessionStateResult(ctx, cfg)
	if kind == sessionNew {
		result["sessionId"] = sid
	}
	var skillsList []skill.Meta
	if skillLister != nil {
		skillsList = skillLister(ctx)
	}
	var mcpServers []MCPServerInfo
	if mcpInspector != nil {
		mcpServers = mcpInspector()
	}
	if len(skillsList) > 0 || len(mcpServers) > 0 {
		meta := map[string]any{}
		if len(skillsList) > 0 {
			meta["skills"] = skillsList
		}
		if len(mcpServers) > 0 {
			meta["mcp"] = mcpServers
		}
		result["_meta"] = meta
	}
	s.reply(msg.ID, result, nil)
	if len(skillsList) > 0 {
		s.emitAvailableSkillCommands(sid, skillsList)
	}
}

func (s *Server) handleSessionList(ctx context.Context, msg rpcMessage) {
	var p struct {
		Cwd string `json:"cwd"`
	}
	_ = json.Unmarshal(msg.Params, &p)

	wantCwd := host.CleanAbsPath(strings.TrimSpace(p.Cwd))

	var infos []SessionInfo
	seen := map[string]struct{}{}
	if s.admin != nil {
		list, err := s.admin.ListByCwd(ctx, wantCwd)
		if err != nil {
			s.reply(msg.ID, nil, &rpcError{Code: errCodeServer, Message: err.Error()})
			return
		}
		for _, info := range list {
			seen[info.SessionID] = struct{}{}
			infos = append(infos, info)
		}
	}

	// Merge active in-memory sessions not yet persisted to the store.
	s.sessMu.Lock()
	for id, sess := range s.sessions {
		if _, ok := seen[id]; ok {
			continue
		}
		sess.mu.Lock()
		infos = append(infos, SessionInfo{
			SessionID:             id,
			Cwd:                   sess.cfg.Cwd,
			AdditionalDirectories: append([]string(nil), sess.cfg.ExtraWritableDirs...),
		})
		sess.mu.Unlock()
	}
	s.sessMu.Unlock()

	out := make([]map[string]any, 0, len(infos))
	for _, info := range infos {
		if wantCwd != "" && (info.Cwd == "" || host.CleanAbsPath(info.Cwd) != wantCwd) {
			continue
		}
		item := map[string]any{
			"sessionId": info.SessionID,
			"cwd":       info.Cwd,
		}
		if info.Title != "" {
			item["title"] = info.Title
		}
		if !info.UpdatedAt.IsZero() {
			item["updatedAt"] = info.UpdatedAt.UTC().Format("2006-01-02T15:04:05Z07:00")
		}
		if len(info.AdditionalDirectories) > 0 {
			item["additionalDirectories"] = info.AdditionalDirectories
		}
		out = append(out, item)
	}
	s.reply(msg.ID, map[string]any{"sessions": out}, nil)
}

func (s *Server) handleSessionClose(msg rpcMessage) {
	var p struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(msg.Params, &p); err != nil {
		s.reply(msg.ID, nil, &rpcError{Code: errCodeInvalidParams, Message: err.Error()})
		return
	}
	if p.SessionID == "" {
		s.reply(msg.ID, nil, &rpcError{Code: errCodeInvalidParams, Message: "sessionId is required"})
		return
	}
	var cleanup func()
	s.sessMu.Lock()
	if sess, ok := s.sessions[p.SessionID]; ok {
		cleanup = s.detachSession(sess)
		delete(s.sessions, p.SessionID)
	}
	s.sessMu.Unlock()
	if cleanup != nil {
		cleanup()
	}
	s.reply(msg.ID, map[string]any{}, nil)
}

func (s *Server) handleSessionDelete(ctx context.Context, msg rpcMessage) {
	var p struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(msg.Params, &p); err != nil {
		s.reply(msg.ID, nil, &rpcError{Code: errCodeInvalidParams, Message: err.Error()})
		return
	}
	if p.SessionID == "" {
		s.reply(msg.ID, nil, &rpcError{Code: errCodeInvalidParams, Message: "sessionId is required"})
		return
	}
	var cleanup func()
	s.sessMu.Lock()
	if sess, ok := s.sessions[p.SessionID]; ok {
		cleanup = s.detachSession(sess)
		delete(s.sessions, p.SessionID)
	}
	s.sessMu.Unlock()
	if cleanup != nil {
		cleanup()
	}
	if s.admin != nil {
		if err := s.admin.Delete(ctx, p.SessionID); err != nil && !os.IsNotExist(err) {
			s.reply(msg.ID, nil, &rpcError{Code: errCodeServer, Message: err.Error()})
			return
		}
	}
	s.reply(msg.ID, map[string]any{}, nil)
}

func (s *Server) handleSetModel(ctx context.Context, msg rpcMessage) {
	var p struct {
		SessionID string `json:"sessionId"`
		ModelID   string `json:"modelId"`
	}
	if err := json.Unmarshal(msg.Params, &p); err != nil {
		s.reply(msg.ID, nil, &rpcError{Code: errCodeInvalidParams, Message: err.Error()})
		return
	}
	p.ModelID = strings.TrimSpace(p.ModelID)
	if p.ModelID == "" {
		s.reply(msg.ID, nil, &rpcError{Code: errCodeInvalidParams, Message: "modelId is required"})
		return
	}
	sess := s.getSession(p.SessionID)
	if sess == nil {
		s.reply(msg.ID, nil, &rpcError{Code: errCodeSessionNotFound, Message: "unknown session"})
		return
	}
	sess.mu.Lock()
	sess.cfg.Model = p.ModelID
	cfg := sess.cfg
	ag := sess.ag
	sess.mu.Unlock()
	s.syncModelContextWindow(ctx, ag, p.ModelID)
	s.emitConfigOptionUpdate(ctx, p.SessionID, cfg)
	s.reply(msg.ID, map[string]any{}, nil)
}

func (s *Server) handleSetMode(ctx context.Context, msg rpcMessage) {
	var p struct {
		SessionID string `json:"sessionId"`
		ModeID    string `json:"modeId"`
	}
	if err := json.Unmarshal(msg.Params, &p); err != nil {
		s.reply(msg.ID, nil, &rpcError{Code: errCodeInvalidParams, Message: err.Error()})
		return
	}
	cfg, rpcErr := s.setPermissionMode(p.SessionID, p.ModeID)
	if rpcErr != nil {
		s.reply(msg.ID, nil, rpcErr)
		return
	}
	s.notify("session/update", map[string]any{
		"sessionId": p.SessionID,
		"update": map[string]any{
			"sessionUpdate": "current_mode_update",
			"modeId":        string(cfg.PermissionMode),
		},
	})
	s.emitConfigOptionUpdate(ctx, p.SessionID, cfg)
	s.reply(msg.ID, map[string]any{}, nil)
}

func (s *Server) handleSetConfigOption(ctx context.Context, msg rpcMessage) {
	var p struct {
		SessionID string          `json:"sessionId"`
		ConfigID  string          `json:"configId"`
		Type      string          `json:"type"`
		Value     json.RawMessage `json:"value"`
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
	cfg := sess.cfg
	ag := sess.ag
	setter := sess.modeSetter
	sess.mu.Unlock()

	prevModel := cfg.Model
	prevMode := cfg.PermissionMode
	if err := s.applyConfigOptions(&cfg, []configOptionIn{{ConfigID: p.ConfigID, Type: p.Type, Value: p.Value}}, false); err != nil {
		s.reply(msg.ID, nil, &rpcError{Code: errCodeInvalidParams, Message: err.Error()})
		return
	}

	// Apply permission mode before committing state so a failed setter leaves cfg unchanged.
	modeChanged := cfg.PermissionMode != "" && cfg.PermissionMode != prevMode
	if modeChanged && setter != nil {
		if err := setter(cfg.PermissionMode); err != nil {
			s.reply(msg.ID, nil, &rpcError{Code: errCodeInvalidParams, Message: err.Error()})
			return
		}
	}

	sess.mu.Lock()
	sess.cfg.Model = cfg.Model
	sess.cfg.Reasoning = cfg.Reasoning
	sess.cfg.PermissionMode = cfg.PermissionMode
	sess.mu.Unlock()

	if cfg.Model != "" && cfg.Model != prevModel {
		s.syncModelContextWindow(ctx, ag, cfg.Model)
	}
	if modeChanged {
		s.notify("session/update", map[string]any{
			"sessionId": p.SessionID,
			"update": map[string]any{
				"sessionUpdate": "current_mode_update",
				"modeId":        string(cfg.PermissionMode),
			},
		})
	}
	s.reply(msg.ID, map[string]any{"configOptions": s.configOptions(ctx, cfg)}, nil)
}

func (s *Server) emitConfigOptionUpdate(ctx context.Context, sessionID string, cfg SessionParams) {
	s.notify("session/update", map[string]any{
		"sessionId": sessionID,
		"update": map[string]any{
			"sessionUpdate": "config_option_update",
			"configOptions": s.configOptions(ctx, cfg),
		},
	})
}

func (s *Server) syncModelContextWindow(ctx context.Context, ag *runtime.Agent, modelID string) {
	if ag == nil || strings.TrimSpace(modelID) == "" {
		return
	}
	for _, m := range s.listModels(ctx) {
		if m.ID == modelID && m.ContextWindow > 0 {
			ag.SetContextWindow(m.ContextWindow)
			return
		}
	}
}

func (s *Server) setPermissionMode(sessionID, modeID string) (SessionParams, *rpcError) {
	mode, ok := permission.ParseMode(modeID)
	if !ok {
		return SessionParams{}, &rpcError{Code: errCodeInvalidParams, Message: "unknown mode: " + modeID}
	}
	sess := s.getSession(sessionID)
	if sess == nil {
		return SessionParams{}, &rpcError{Code: errCodeSessionNotFound, Message: "unknown session"}
	}
	sess.mu.Lock()
	setter := sess.modeSetter
	sess.mu.Unlock()

	if setter != nil {
		if err := setter(mode); err != nil {
			return SessionParams{}, &rpcError{Code: errCodeInvalidParams, Message: err.Error()}
		}
	}

	sess.mu.Lock()
	sess.cfg.PermissionMode = mode
	cfg := sess.cfg
	sess.mu.Unlock()
	return cfg, nil
}

func (s *Server) sessionStateResult(ctx context.Context, cfg SessionParams) map[string]any {
	return map[string]any{
		"modes":         modeState(cfg.PermissionMode),
		"configOptions": s.configOptions(ctx, cfg),
	}
}

func modeState(mode permission.Mode) map[string]any {
	if mode == "" {
		mode = permission.ModeStandard
	}
	return map[string]any{
		"currentModeId": string(mode),
		"availableModes": []map[string]string{
			{"id": string(permission.ModeReadOnly), "name": "Read-only", "description": "Allow only read-only tools and read-only commands; deny all writes and mutations"},
			{"id": string(permission.ModeSupervised), "name": "Supervised", "description": "Allow read-only tools and commands; ask before writes, mutations, or non-read-only tools"},
			{"id": string(permission.ModeStandard), "name": "Standard", "description": "Autonomous within the workspace; ask on destructive commands, publishing, or destructive tools"},
			{"id": string(permission.ModePermissive), "name": "Permissive", "description": "Autonomous within the workspace without prompts; keeps hard red lines and OS sandbox"},
		},
	}
}

func systemPromptText(sp *systemPromptIn) string {
	if sp == nil {
		return ""
	}
	var parts []string
	for _, c := range sp.Content {
		if strings.TrimSpace(c.Text) != "" {
			parts = append(parts, c.Text)
		}
	}
	return strings.TrimSpace(strings.Join(parts, "\n"))
}

func applySystemPrompt(mode, text string) string {
	if mode == "override" {
		return text
	}
	return strings.TrimSpace(prompt.DefaultBaseInstructions + "\n\n" + text)
}
