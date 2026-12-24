package permission

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	"mvdan.cc/sh/v3/syntax"
)

// ParsedCommand represents one simple command extracted from a shell AST.
type ParsedCommand struct {
	Name     string   // raw argv[0]
	BaseName string   // base command name when safe to normalize
	Args     []string // full static argv including argv[0]
	ReadOnly bool
	Reason   string
}

// BashAnalysis is the result of statically analyzing a bash command string via shell AST.
type BashAnalysis struct {
	Valid           bool
	ReadOnly        bool
	HasUnsafeSyntax bool // true when redirects, substitutions, control flow, dynamic words, or unsafe env vars are present
	Reason          string
	Commands        []ParsedCommand
}

type pooledParser struct {
	parser *syntax.Parser
	reader *strings.Reader
}

var parserPool = sync.Pool{
	New: func() any {
		return &pooledParser{
			parser: syntax.NewParser(syntax.Variant(syntax.LangBash)),
			reader: strings.NewReader(""),
		}
	},
}

// simpleCmdUnsafeByte marks bytes that cannot appear in a guaranteed single-CallExpr
// shell command without invoking the full shell AST parser.
var simpleCmdUnsafeByte = func() [256]bool {
	var t [256]bool
	for i := 0; i < 0x20; i++ {
		if i != '\t' {
			t[i] = true
		}
	}
	t[0x7f] = true
	for i := 0x80; i < 256; i++ {
		t[i] = true
	}
	for _, b := range []byte("'\"\\`$|&;<>(){}#![]:") {
		t[b] = true
	}
	return t
}()

var bashReservedKeywords = map[string]bool{
	"if": true, "then": true, "else": true, "elif": true, "fi": true,
	"for": true, "in": true, "do": true, "done": true,
	"while": true, "until": true, "case": true, "esac": true,
	"select": true, "function": true, "time": true, "coproc": true,
	"declare": true, "local": true, "export": true, "readonly": true,
	"typeset": true, "let": true,
}

// tryFastSplitSimpleCommand splits a pure ASCII, metacharacter-free shell command directly into buf.
// Whenever ok is true, the resulting argv is mathematically equivalent to parsing the input as a
// single syntax.CallExpr with no assignments, redirects, quotes, escapes, or expansions.
func tryFastSplitSimpleCommand(s string, buf *[16]string) ([]string, bool) {
	n := len(s)
	if n == 0 {
		return nil, false
	}
	count := 0
	i := 0
	for i < n {
		for i < n && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
		if i >= n {
			break
		}
		start := i
		hasEq := false
		for i < n {
			c := s[i]
			if c == ' ' || c == '\t' {
				break
			}
			if simpleCmdUnsafeByte[c] {
				return nil, false
			}
			if c == '=' {
				hasEq = true
			}
			i++
		}
		word := s[start:i]
		if count == 0 {
			// A leading token containing '=' could be an env assignment (FOO=1 cmd);
			// reserved keywords start compound/declaration clauses rather than CallExpr.
			if hasEq || bashReservedKeywords[word] {
				return nil, false
			}
		}
		if count >= len(buf) {
			return nil, false
		}
		buf[count] = word
		count++
	}
	if count == 0 {
		return nil, false
	}
	return buf[:count], true
}

// ExtractBashCommand extracts the "command" string argument from a bash tool JSON payload.
func ExtractBashCommand(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	if val, ok := extractJSONStringFieldFast(raw, "command"); ok {
		return val
	}
	var payload struct {
		Command string `json:"command"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return ""
	}
	return payload.Command
}

// extractJSONStringFieldFast scans a flat JSON object for an unescaped string field without
// reflection or map allocation. Any escaped string, nested value, or unexpected syntax returns
// ok=false so callers fall back to encoding/json.
func extractJSONStringFieldFast(raw []byte, key string) (string, bool) {
	i := skipJSONSpace(raw, 0)
	if i >= len(raw) || raw[i] != '{' {
		return "", false
	}
	i++
	var found bool
	var foundVal string
	for {
		i = skipJSONSpace(raw, i)
		if i >= len(raw) {
			return "", false
		}
		if raw[i] == '}' {
			if skipJSONSpace(raw, i+1) != len(raw) {
				return "", false
			}
			return foundVal, true
		}
		if raw[i] != '"' {
			return "", false
		}
		kStart := i + 1
		kEnd, ok := scanUnescapedJSONString(raw, kStart)
		if !ok {
			return "", false
		}
		i = skipJSONSpace(raw, kEnd+1)
		if i >= len(raw) || raw[i] != ':' {
			return "", false
		}
		i = skipJSONSpace(raw, i+1)
		if i >= len(raw) {
			return "", false
		}

		matchedKey := len(key) == kEnd-kStart && string(raw[kStart:kEnd]) == key
		if raw[i] == '"' {
			vStart := i + 1
			vEnd, ok := scanUnescapedJSONString(raw, vStart)
			if !ok {
				return "", false
			}
			if matchedKey {
				if found {
					// Duplicate key: defer to encoding/json for exact last-key semantics.
					return "", false
				}
				found = true
				foundVal = string(raw[vStart:vEnd])
			}
			i = vEnd + 1
		} else {
			if matchedKey {
				return "", false
			}
			next, ok := skipSimpleJSONPrimitive(raw, i)
			if !ok {
				return "", false
			}
			i = next
		}

		i = skipJSONSpace(raw, i)
		if i >= len(raw) {
			return "", false
		}
		if raw[i] == ',' {
			i++
			continue
		}
		if raw[i] == '}' {
			if skipJSONSpace(raw, i+1) != len(raw) {
				return "", false
			}
			return foundVal, true
		}
		return "", false
	}
}

func skipJSONSpace(b []byte, i int) int {
	for i < len(b) {
		switch b[i] {
		case ' ', '\t', '\n', '\r':
			i++
		default:
			return i
		}
	}
	return i
}

func scanUnescapedJSONString(b []byte, start int) (int, bool) {
	for i := start; i < len(b); i++ {
		c := b[i]
		if c == '"' {
			return i, true
		}
		if c == '\\' || c < 0x20 {
			return 0, false
		}
	}
	return 0, false
}

func skipSimpleJSONPrimitive(b []byte, i int) (int, bool) {
	if i >= len(b) || b[i] == '{' || b[i] == '[' || b[i] == '"' {
		return 0, false
	}
	start := i
	for i < len(b) {
		c := b[i]
		if c == ',' || c == '}' || c == ' ' || c == '\t' || c == '\n' || c == '\r' {
			break
		}
		i++
	}
	return i, i > start
}

// AnalyzeBashCommand parses a shell command using a real shell AST parser (mvdan.cc/sh/v3/syntax)
// and classifies whether it is strictly read-only. Any parse error, unknown construct, write
// redirection, command/process substitution, dynamic expansion, or unrecognized command fails closed
// (ReadOnly == false).
//
// Simple ASCII commands without any shell metacharacters take a mathematically equivalent fast path;
// all other commands are parsed with a pooled mvdan.cc/sh/v3/syntax.Parser.
//
// Note: static analysis does not perform filesystem path, glob (*, ?), brace, or tilde (~)
// expansion; words containing glob characters or ~ are treated as literals.
func AnalyzeBashCommand(command string) BashAnalysis {
	trimmed := strings.TrimSpace(command)
	if trimmed == "" {
		return BashAnalysis{Valid: false, ReadOnly: false, HasUnsafeSyntax: true, Reason: "empty command"}
	}

	var stackBuf [16]string
	if argv, ok := tryFastSplitSimpleCommand(trimmed, &stackBuf); ok {
		argsCopy := make([]string, len(argv))
		copy(argsCopy, argv)
		pc := classifyParsedCommand(argsCopy)
		return BashAnalysis{
			Valid:    true,
			ReadOnly: pc.ReadOnly,
			Reason:   pc.Reason,
			Commands: []ParsedCommand{pc},
		}
	}

	return analyzeBashCommandAST(trimmed)
}

// analyzeBashReadOnlyFast checks whether command is strictly read-only without allocating a
// BashAnalysis slice on the fast path. Used by ModeSafe / ModeReadOnly.
func analyzeBashReadOnlyFast(command string) (readOnly bool, reason string) {
	trimmed := strings.TrimSpace(command)
	if trimmed == "" {
		return false, "empty command"
	}
	var stackBuf [16]string
	if argv, ok := tryFastSplitSimpleCommand(trimmed, &stackBuf); ok {
		_, ro, r := classifyCommandReadOnly(argv)
		return ro, r
	}
	analysis := analyzeBashCommandAST(trimmed)
	return analysis.ReadOnly, analysis.Reason
}

func analyzeBashCommandAST(trimmed string) BashAnalysis {
	pp := parserPool.Get().(*pooledParser)
	pp.reader.Reset(trimmed)
	file, err := pp.parser.Parse(pp.reader, "")
	pp.reader.Reset("")
	parserPool.Put(pp)

	if err != nil || file == nil || len(file.Stmts) == 0 {
		reason := "could not parse shell command"
		if err != nil {
			reason = fmt.Sprintf("shell parse error: %v", err)
		}
		return BashAnalysis{Valid: false, ReadOnly: false, HasUnsafeSyntax: true, Reason: reason}
	}

	a := bashAnalyzer{}
	for _, st := range file.Stmts {
		a.visitStmt(st)
	}

	res := BashAnalysis{
		Valid:           true,
		HasUnsafeSyntax: a.unsafeSyntax,
		Commands:        a.commands,
	}
	if a.unsafeSyntax {
		// When unsafe syntax is present (nested substitutions, control flow, dynamic args),
		// walk the entire AST for all CallExprs so Deny/Ask rules can still inspect nested commands.
		res.Commands = collectAllCallExprs(file)
		res.ReadOnly = false
		res.Reason = a.firstReason
		return res
	}
	if len(a.commands) == 0 && !a.hasReadOnlyConstruct {
		res.ReadOnly = false
		res.HasUnsafeSyntax = true
		res.Reason = "no executable commands found"
		return res
	}
	for _, cmd := range a.commands {
		if !cmd.ReadOnly {
			res.ReadOnly = false
			res.Reason = cmd.Reason
			return res
		}
	}
	res.ReadOnly = true
	return res
}

// collectAllCallExprs walks the full AST and extracts every CallExpr whose command name
// is statically resolvable (including those nested inside $(...), <(...), if/for/while, etc.).
// Used only when HasUnsafeSyntax is true so Deny/Ask rules cannot be evaded by nesting.
func collectAllCallExprs(file *syntax.File) []ParsedCommand {
	var out []ParsedCommand
	syntax.Walk(file, func(n syntax.Node) bool {
		call, ok := n.(*syntax.CallExpr)
		if !ok || len(call.Args) == 0 {
			return true
		}
		name, ok := extractStaticWord(call.Args[0])
		if !ok || name == "" {
			return true
		}
		argv := make([]string, 0, len(call.Args))
		argv = append(argv, name)
		for _, w := range call.Args[1:] {
			if val, static := extractStaticWord(w); static {
				argv = append(argv, val)
			} else {
				// Preserve positional alignment with a non-matching placeholder.
				argv = append(argv, "")
			}
		}
		out = append(out, classifyParsedCommand(argv))
		return true
	})
	return out
}

type bashAnalyzer struct {
	commands             []ParsedCommand
	hasReadOnlyConstruct bool
	unsafeSyntax         bool
	firstReason          string
}

func (a *bashAnalyzer) markUnsafe(reason string) {
	a.unsafeSyntax = true
	if a.firstReason == "" {
		a.firstReason = reason
	}
}

func (a *bashAnalyzer) visitStmt(st *syntax.Stmt) {
	if st == nil {
		return
	}
	if st.Background || st.Coprocess || st.Disown {
		a.markUnsafe("background execution requires approval")
	}
	for _, r := range st.Redirs {
		a.checkRedirect(r)
	}
	if st.Cmd == nil {
		a.markUnsafe("empty statement requires approval")
		return
	}
	a.visitCmd(st.Cmd)
}

func (a *bashAnalyzer) visitCmd(cmd syntax.Command) {
	switch c := cmd.(type) {
	case *syntax.CallExpr:
		a.visitCallExpr(c)
	case *syntax.BinaryCmd:
		switch c.Op {
		case syntax.AndStmt, syntax.OrStmt, syntax.Pipe, syntax.PipeAll:
			a.visitStmt(c.X)
			a.visitStmt(c.Y)
		default:
			a.markUnsafe("unsupported binary shell operator")
		}
	case *syntax.Subshell:
		if len(c.Stmts) == 0 {
			a.markUnsafe("empty subshell")
			return
		}
		for _, st := range c.Stmts {
			a.visitStmt(st)
		}
	case *syntax.Block:
		if len(c.Stmts) == 0 {
			a.markUnsafe("empty command block")
			return
		}
		for _, st := range c.Stmts {
			a.visitStmt(st)
		}
	case *syntax.TimeClause:
		if c.Stmt == nil {
			a.markUnsafe("empty time clause")
			return
		}
		a.visitStmt(c.Stmt)
	case *syntax.TestClause:
		if isReadOnlyTestClause(c) {
			a.hasReadOnlyConstruct = true
		} else {
			a.markUnsafe("test clause with dynamic/arithmetic expansion requires approval")
		}
	default:
		a.markUnsafe(fmt.Sprintf("shell control structure (%T) requires approval", cmd))
	}
}

func isReadOnlyTestClause(tc *syntax.TestClause) bool {
	if tc == nil || tc.X == nil {
		return false
	}
	safe := true
	syntax.Walk(tc.X, func(n syntax.Node) bool {
		switch n.(type) {
		case *syntax.CmdSubst, *syntax.ProcSubst, *syntax.ArithmExp:
			safe = false
			return false
		}
		return true
	})
	return safe
}

func (a *bashAnalyzer) checkRedirect(r *syntax.Redirect) {
	if r == nil {
		return
	}
	if r.N != nil && strings.HasPrefix(r.N.Value, "{") {
		a.markUnsafe("variable file-descriptor redirection requires approval")
		return
	}
	switch r.Op {
	case syntax.RdrIn, syntax.Hdoc, syntax.DashHdoc, syntax.WordHdoc:
		if reason := wordSubstReason(r.Word); reason != "" {
			a.markUnsafe(reason)
			return
		}
		if reason := wordSubstReason(r.Hdoc); reason != "" {
			a.markUnsafe(reason)
			return
		}
		return
	case syntax.DplOut, syntax.DplIn:
		target, ok := extractStaticWord(r.Word)
		if !ok || !isSafeFDTarget(target) {
			a.markUnsafe("file-descriptor redirection requires approval")
		}
	case syntax.RdrOut, syntax.AppOut, syntax.RdrClob, syntax.AppClob,
		syntax.RdrAll, syntax.AppAll, syntax.RdrAllClob, syntax.AppAllClob:
		target, ok := extractStaticWord(r.Word)
		if !ok || target != "/dev/null" {
			a.markUnsafe("output redirection requires approval")
		}
	default:
		a.markUnsafe("redirection requires approval")
	}
}

func wordSubstReason(w *syntax.Word) string {
	if w == nil {
		return ""
	}
	for _, part := range w.Parts {
		switch p := part.(type) {
		case *syntax.CmdSubst:
			return "command substitution is not allowed automatically"
		case *syntax.ProcSubst:
			return "process substitution is not allowed automatically"
		case *syntax.DblQuoted:
			for _, dp := range p.Parts {
				switch dp.(type) {
				case *syntax.CmdSubst:
					return "command substitution is not allowed automatically"
				case *syntax.ProcSubst:
					return "process substitution is not allowed automatically"
				}
			}
		}
	}
	return ""
}

func isSafeFDTarget(s string) bool {
	if s == "-" {
		return true
	}
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func (a *bashAnalyzer) visitCallExpr(call *syntax.CallExpr) {
	for _, assign := range call.Assigns {
		if !isSafeReadOnlyEnvAssign(assign) {
			if assign != nil && assign.Value != nil {
				if reason := wordSubstReason(assign.Value); reason != "" {
					a.markUnsafe(reason)
					continue
				}
			}
			name := ""
			if assign != nil && assign.Name != nil {
				name = assign.Name.Value
			}
			if name != "" {
				a.markUnsafe("environment assignment " + name + " requires approval")
			} else {
				a.markUnsafe("environment assignment requires approval")
			}
		}
	}

	if len(call.Args) == 0 {
		a.markUnsafe("variable assignment without command requires approval")
		return
	}

	argv := make([]string, len(call.Args))
	for i, w := range call.Args {
		val, ok := extractStaticWord(w)
		if !ok {
			if reason := wordSubstReason(w); reason != "" {
				a.markUnsafe(reason)
			} else if i == 0 {
				a.markUnsafe("dynamic command name requires approval")
			} else {
				a.markUnsafe("dynamic shell expansion in arguments requires approval")
			}
			return
		}
		argv[i] = val
	}

	a.commands = append(a.commands, classifyParsedCommand(argv))
}

func isSafeReadOnlyEnvAssign(assign *syntax.Assign) bool {
	if assign == nil || assign.Name == nil || assign.Append || assign.Index != nil || assign.Array != nil || assign.Naked {
		return false
	}
	name := assign.Name.Value
	val := ""
	if assign.Value != nil {
		v, ok := extractStaticWord(assign.Value)
		if !ok {
			return false
		}
		val = v
	}
	switch name {
	case "GIT_PAGER", "PAGER":
		return val == "" || val == "cat"
	case "GIT_OPTIONAL_LOCKS":
		return val == "0"
	case "NO_COLOR", "CLICOLOR", "CLICOLOR_FORCE", "COLORTERM", "TERM",
		"TZ", "LANG", "LC_ALL", "LC_CTYPE", "LC_COLLATE", "LC_TIME", "COLUMNS", "LINES":
		return true
	default:
		return false
	}
}

// extractStaticWord returns the statically resolved string value of a shell Word.
// Common single-part words return directly with zero allocations.
// Any parameter expansion ($VAR), command substitution ($(...)), process substitution (<(...)),
// arithmetic expansion, or ANSI-C $'...' quoting returns ok=false.
func extractStaticWord(w *syntax.Word) (string, bool) {
	if w == nil || len(w.Parts) == 0 {
		return "", false
	}
	// Zero-allocation fast path for the 99% case: single literal or single quoted string.
	if len(w.Parts) == 1 {
		switch p := w.Parts[0].(type) {
		case *syntax.Lit:
			if strings.IndexByte(p.Value, '\\') < 0 {
				return p.Value, true
			}
			return unescapeUnquotedLit(p.Value), true
		case *syntax.SglQuoted:
			if p.Dollar {
				return "", false
			}
			return p.Value, true
		case *syntax.DblQuoted:
			if p.Dollar {
				return "", false
			}
			if len(p.Parts) == 0 {
				return "", true
			}
			if len(p.Parts) == 1 {
				lit, ok := p.Parts[0].(*syntax.Lit)
				if !ok {
					return "", false
				}
				if strings.IndexByte(lit.Value, '\\') < 0 {
					return lit.Value, true
				}
				return unescapeDoubleQuotedLit(lit.Value), true
			}
		default:
			return "", false
		}
	}

	var sb strings.Builder
	for _, part := range w.Parts {
		switch p := part.(type) {
		case *syntax.Lit:
			sb.WriteString(unescapeUnquotedLit(p.Value))
		case *syntax.SglQuoted:
			if p.Dollar {
				return "", false
			}
			sb.WriteString(p.Value)
		case *syntax.DblQuoted:
			if p.Dollar {
				return "", false
			}
			for _, dp := range p.Parts {
				lit, ok := dp.(*syntax.Lit)
				if !ok {
					return "", false
				}
				sb.WriteString(unescapeDoubleQuotedLit(lit.Value))
			}
		default:
			return "", false
		}
	}
	return sb.String(), true
}

func unescapeUnquotedLit(s string) string {
	if strings.IndexByte(s, '\\') < 0 {
		return s
	}
	var sb strings.Builder
	sb.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			if s[i+1] == '\n' {
				i++
				continue
			}
			i++
			sb.WriteByte(s[i])
			continue
		}
		sb.WriteByte(s[i])
	}
	return sb.String()
}

func unescapeDoubleQuotedLit(s string) string {
	if strings.IndexByte(s, '\\') < 0 {
		return s
	}
	var sb strings.Builder
	sb.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			switch s[i+1] {
			case '$', '`', '"', '\\':
				i++
				sb.WriteByte(s[i])
				continue
			case '\n':
				i++
				continue
			}
		}
		sb.WriteByte(s[i])
	}
	return sb.String()
}
