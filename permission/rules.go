package permission

import (
	"path/filepath"
	"strings"

	"github.com/skoowoo/axle/agsh"
	"github.com/skoowoo/axle/runtime"
)

func compileRule(r CommandRule) (compiledRule, bool) {
	cr := compiledRule{
		name:   r.Name,
		action: r.Action,
		match:  r.Match,
		reason: r.Reason,
	}
	prefix := strings.TrimSpace(r.Prefix)
	if prefix != "" {
		tokens := strings.Fields(prefix)
		if len(tokens) > 0 && tokens[len(tokens)-1] == "*" {
			cr.prefixWild = true
			tokens = tokens[:len(tokens)-1]
		}
		cr.prefix = tokens
	}
	if r.Category != 0 {
		cr.hasCategory = true
		cr.category = r.Category
	}
	if len(cr.prefix) == 0 && !cr.hasCategory && cr.match == nil {
		return compiledRule{}, false
	}
	if cr.name == "" {
		switch {
		case prefix != "":
			cr.name = string(r.Action) + ":" + prefix
		case cr.hasCategory:
			cr.name = string(r.Action) + ":category:" + r.Category.String()
		default:
			cr.name = string(r.Action) + ":custom"
		}
	}
	if cr.reason == "" {
		cr.reason = "matched rule " + cr.name
	}
	return cr, true
}

func appendCompiledRules(s *engineSnapshot, rules []CommandRule) {
	for _, r := range rules {
		cr, ok := compileRule(r)
		if !ok {
			continue
		}
		switch r.Action {
		case runtime.PermissionDeny:
			s.denyRules = append(s.denyRules, cr)
		case runtime.PermissionAsk:
			s.askRules = append(s.askRules, cr)
		case runtime.PermissionAllow:
			s.allowRules = append(s.allowRules, cr)
		}
	}
}

func appendPresetRules(s *engineSnapshot, rules []CommandRule) {
	for _, r := range rules {
		cr, ok := compileRule(r)
		if !ok {
			continue
		}
		switch r.Action {
		case runtime.PermissionDeny:
			s.presetDeny = append(s.presetDeny, cr)
		case runtime.PermissionAsk:
			s.presetAsk = append(s.presetAsk, cr)
		case runtime.PermissionAllow:
			s.presetAllow = append(s.presetAllow, cr)
		}
	}
}

func (e *Engine) appendPathRules(rules []PathRule) {
	var askPatterns []agsh.PathPattern
	for _, r := range rules {
		switch r.Action {
		case runtime.PermissionDeny:
			if e.pathGuard != nil {
				e.pathGuard.AddRule(agsh.BoundaryRule{
					Name:   r.Name,
					Deny:   true,
					Op:     r.Op,
					Path:   r.Path,
					Match:  r.Match,
					Reason: r.Reason,
				})
			}
		case runtime.PermissionAllow:
			if e.pathGuard != nil {
				e.pathGuard.AddRule(agsh.BoundaryRule{
					Name:   r.Name,
					Deny:   false,
					Op:     r.Op,
					Path:   r.Path,
					Match:  r.Match,
					Reason: r.Reason,
				})
			}
		case runtime.PermissionAsk:
			name := r.Name
			if name == "" {
				op := r.Op
				if op == 0 {
					op = agsh.FileAny
				}
				if raw := strings.TrimSpace(r.Path); raw != "" {
					name = "ask:" + op.String() + ":" + raw
				} else {
					name = "ask:" + op.String() + ":custom"
				}
			}
			askPatterns = append(askPatterns, agsh.PathPattern{
				Name:   name,
				Op:     r.Op,
				Path:   r.Path,
				Match:  r.Match,
				Reason: r.Reason,
			})
		}
	}
	if len(askPatterns) > 0 && e.askPaths != nil {
		e.askPaths.Add(askPatterns...)
	}
}

func cloneEngineSnapshot(old *engineSnapshot) *engineSnapshot {
	cp := &engineSnapshot{
		defaultCommand: old.defaultCommand,
		defaultRead:    old.defaultRead,
		defaultWrite:   old.defaultWrite,
	}
	if len(old.denyRules) > 0 {
		cp.denyRules = append([]compiledRule(nil), old.denyRules...)
	}
	if len(old.askRules) > 0 {
		cp.askRules = append([]compiledRule(nil), old.askRules...)
	}
	if len(old.allowRules) > 0 {
		cp.allowRules = append([]compiledRule(nil), old.allowRules...)
	}
	if len(old.presetDeny) > 0 {
		cp.presetDeny = append([]compiledRule(nil), old.presetDeny...)
	}
	if len(old.presetAsk) > 0 {
		cp.presetAsk = append([]compiledRule(nil), old.presetAsk...)
	}
	if len(old.presetAllow) > 0 {
		cp.presetAllow = append([]compiledRule(nil), old.presetAllow...)
	}
	return cp
}

func filterRules(rules []compiledRule, drop func(compiledRule) bool, removed bool) ([]compiledRule, bool) {
	if len(rules) == 0 {
		return nil, removed
	}
	out := make([]compiledRule, 0, len(rules))
	for _, r := range rules {
		if drop(r) {
			removed = true
			continue
		}
		out = append(out, r)
	}
	return out, removed
}

func matchCommandRules(rules []compiledRule, req agsh.CommandRequest, cat agsh.CommandCategory) (compiledRule, bool) {
	if len(rules) == 0 || len(req.Argv) == 0 {
		return compiledRule{}, false
	}
	argv := req.Argv
	base0 := agsh.CommandBaseName(argv[0])
	var normArgv []string
	normReady := false
	for i := range rules {
		r := &rules[i]
		if r.hasCategory && r.category != cat {
			continue
		}
		if len(r.prefix) > 0 && !matchPrefix(r.prefix, base0, argv) {
			if !normReady {
				normArgv = agsh.NormalizeCommandArgv(argv)
				normReady = true
			}
			if len(normArgv) == 0 || !matchPrefix(r.prefix, base0, normArgv) {
				continue
			}
		}
		if r.match != nil && !r.match(req) {
			continue
		}
		return *r, true
	}
	return compiledRule{}, false
}

func matchPrefix(prefix []string, base0 string, argv []string) bool {
	if len(argv) < len(prefix) {
		return false
	}
	p0 := strings.ToLower(prefix[0])
	if strings.ContainsAny(p0, "*?[") {
		if ok, _ := filepath.Match(p0, base0); !ok {
			return false
		}
	} else if base0 != p0 {
		return false
	}
	for i := 1; i < len(prefix); i++ {
		pat := prefix[i]
		if strings.ContainsAny(pat, "*?[") {
			if ok, _ := filepath.Match(pat, argv[i]); !ok {
				return false
			}
		} else if argv[i] != pat {
			return false
		}
	}
	return true
}
