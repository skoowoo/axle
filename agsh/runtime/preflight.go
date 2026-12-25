package runtime

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"github.com/skoowoo/axle/agsh/policy"
)

type preApprovedKey struct{}

type preApprovedSet struct {
	commands map[string]bool
	files    map[string]bool
}

func withPreApproved(ctx context.Context, set *preApprovedSet) context.Context {
	if set == nil {
		return ctx
	}
	return context.WithValue(ctx, preApprovedKey{}, set)
}

func isPreApprovedCommand(ctx context.Context, cwd string, argv []string) bool {
	set, ok := ctx.Value(preApprovedKey{}).(*preApprovedSet)
	if !ok || set == nil {
		return false
	}
	return set.commands[joinCmdKey(normalizeDir(cwd), argv)]
}

func isPreApprovedFile(ctx context.Context, absPath string, op policy.FileOp) bool {
	set, ok := ctx.Value(preApprovedKey{}).(*preApprovedSet)
	if !ok || set == nil {
		return false
	}
	return set.files[joinFileKey(normalizeDir(absPath), op)]
}

func normalizeDir(p string) string {
	p = filepath.Clean(p)
	if abs, err := filepath.Abs(p); err == nil {
		return filepath.Clean(abs)
	}
	return p
}

func joinCmdKey(cwd string, argv []string) string {
	return cwd + "\x00" + strings.Join(argv, "\x00")
}

func joinFileKey(absPath string, op policy.FileOp) string {
	return absPath + "\x00" + op.String()
}

// preflightBatchApproval analyzes a static multi-operation script before execution
// in any non-readonly mode (ModeSafe, ModeAllowlist, or ModeBypass with explicit Ask rules)
// so all Ask operations are presented in a single approval prompt up front
// (preventing partial side effects if a later sub-command is rejected).
// Dynamic scripts or scripts containing directory changes (cd/pushd/popd) fall back
// cleanly to runtime post-expansion approval.
func (s *Shell) preflightBatchApproval(ctx context.Context, script, cwd string) (*preApprovedSet, *PolicyError) {
	if s.approver == nil {
		return nil, nil
	}
	if eng, ok := s.policy.(interface{ Mode() policy.Mode }); ok && eng.Mode() == policy.ModeReadOnly {
		return nil, nil
	}

	exp := policy.Explain(s.policy, script, cwd)
	if exp.ParseError != "" || exp.HasDynamicCode || exp.Overall != policy.Ask {
		return nil, nil
	}

	absDir := normalizeDir(cwd)
	for _, c := range exp.Commands {
		if len(c.Argv) > 0 {
			switch filepath.Base(c.Argv[0]) {
			case "cd", "pushd", "popd":
				return nil, nil
			}
		}
	}

	var (
		subItems  []string
		cmdKeys   = map[string]bool{}
		fileKeys  = map[string]bool{}
		scopeSeen = map[string]bool{}
		scopes    []string
		allScoped = true
		cat       = policy.CategoryMutating
		reason    = "multiple operations require approval"
	)

	for _, c := range exp.Commands {
		if c.Decision.Action != policy.Ask {
			continue
		}
		key := joinCmdKey(absDir, c.Argv)
		if !cmdKeys[key] {
			cmdKeys[key] = true
			subItems = append(subItems, strings.Join(c.Argv, " "))
		}
		if c.Decision.Category == policy.CategoryDestructive {
			cat = policy.CategoryDestructive
			allScoped = false
			if c.Decision.Reason != "" {
				reason = c.Decision.Reason
			}
		} else if c.Decision.Scope == "" {
			allScoped = false
		} else if !scopeSeen[c.Decision.Scope] {
			scopeSeen[c.Decision.Scope] = true
			scopes = append(scopes, c.Decision.Scope)
		}
	}

	for _, r := range exp.Redirects {
		if !r.Write || r.Decision == nil || r.Decision.Action != policy.Ask {
			continue
		}
		allScoped = false
		target := r.Target
		if strings.HasPrefix(target, "~/") {
			if home, err := os.UserHomeDir(); err == nil {
				target = filepath.Join(home, target[2:])
			}
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(absDir, target)
		}
		fkey := joinFileKey(filepath.Clean(target), policy.FileWrite)
		if !fileKeys[fkey] {
			fileKeys[fkey] = true
			subItems = append(subItems, r.Op+" "+r.Target)
		}
	}

	if len(subItems) < 2 {
		return nil, nil
	}
	if !allScoped {
		scopes = nil
	}

	dec := policy.Decision{
		Action:   policy.Ask,
		Category: cat,
		Reason:   reason,
	}
	approved, err := s.approver.Approve(ctx, ApprovalRequest{
		Kind:     "batch",
		Script:   script,
		SubItems: subItems,
		Scopes:   scopes,
		Cwd:      absDir,
		Decision: dec,
	})
	if err != nil {
		dec.Action = policy.Deny
		if rej, ok := AsRejectionError(err); ok {
			dec.Reason = rej.Error()
		} else {
			dec.Reason = err.Error()
		}
		return nil, &PolicyError{Kind: "batch", Target: script, Decision: dec}
	}
	if !approved {
		dec.Action = policy.Deny
		dec.Reason = "user denied approval"
		return nil, &PolicyError{Kind: "batch", Target: script, Decision: dec}
	}
	return &preApprovedSet{commands: cmdKeys, files: fileKeys}, nil
}
