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

func cloneEngineSnapshot(old *engineSnapshot) *engineSnapshot {
	cp := &engineSnapshot{
		mode:              old.mode,
		sessionAllowWrite: old.sessionAllowWrite,
	}
	if len(old.checkers) > 0 {
		cp.checkers = append([]runtime.PermissionChecker(nil), old.checkers...)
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
	return cp
}

func matchCommandRules(rules []compiledRule, req agsh.CommandRequest, cat agsh.CommandCategory, categoryOnly bool) (compiledRule, bool) {
	if len(rules) == 0 || len(req.Argv) == 0 {
		return compiledRule{}, false
	}
	argv := req.Argv
	base0 := agsh.CommandBaseName(argv[0])
	var normArgv []string
	normReady := false
	for i := range rules {
		r := &rules[i]
		if r.isCategoryOnly() != categoryOnly {
			continue
		}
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

func matchAllCommandRules(rules []compiledRule, req agsh.CommandRequest, cat agsh.CommandCategory) (compiledRule, bool) {
	if r, ok := matchCommandRules(rules, req, cat, false); ok {
		return r, true
	}
	return matchCommandRules(rules, req, cat, true)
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

// commandMayEscalateWithDynamicArgs reports whether a command with dynamic
// arguments could hit an Ask or Deny rule once arguments are expanded at runtime.
func commandMayEscalateWithDynamicArgs(base0 string, s *engineSnapshot) bool {
	switch base0 {
	case "rm", "git", "docker", "npm", "pnpm", "yarn", "cargo":
		return true
	}
	lists := [][]compiledRule{immutableHardDenyRules, s.denyRules, s.askRules}
	if s.mode == ModeStandard {
		lists = append(lists, standardPresetAskRules)
	}
	for _, list := range lists {
		for i := range list {
			r := &list[i]
			if len(r.prefix) == 0 {
				continue
			}
			p0 := strings.ToLower(r.prefix[0])
			if strings.ContainsAny(p0, "*?[") {
				if ok, _ := filepath.Match(p0, base0); ok {
					return true
				}
			} else if base0 == p0 {
				return true
			}
		}
	}
	return false
}
