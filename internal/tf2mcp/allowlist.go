// Code vendored from tf2mcp 86c4e86bf7e5f1fc468bb6ea928d5505316100c2 by scripts/sync-tf2mcp.sh. DO NOT EDIT; re-run the script.

// Package tf2mcp turns an allowlisted subset of go-task tasks into MCP tools.
//
// The allowlist is a small TOML subset (tf2mcp.toml). Tasks are discovered with
// `task --list-all --json`, inspected with a restricted line scanner, and run
// without a shell, with inputs passed only through the child environment after
// strict validation. See README.md for the security model.
package tf2mcp

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Task modes.
const (
	ModeRead   = "read"
	ModeMutate = "mutate"
)

// Server defaults and limits.
const (
	DefaultTaskfile  = "Taskfile.yml"
	DefaultDir       = "."
	DefaultTimeout   = 60 * time.Second
	MaxTimeout       = 10 * time.Minute
	DefaultMaxOutput = 65536
	MaxMaxOutput     = 16 << 20
)

// Server is the [server] table.
type Server struct {
	Taskfile  string
	Dir       string
	Timeout   time.Duration
	MaxOutput int
	PassEnv   []string
	AuditLog  string
}

// TaskEntry is one [[task]] table.
type TaskEntry struct {
	Name        string
	Mode        string
	Tool        string
	Description string
	FreeText    []string
	VarPattern  []string // "VAR=regex"
	Line        int      // line of the [[task]] header
}

// Allowlist is a parsed and validated tf2mcp.toml.
type Allowlist struct {
	Server Server
	Tasks  []TaskEntry
}

var (
	identRe    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	taskNameRe = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_:.-]*$`)
	toolNameRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
)

// LoadAllowlist reads and parses the file at path.
func LoadAllowlist(path string) (*Allowlist, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	al, err := ParseAllowlist(string(b))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return al, nil
}

type tval struct {
	kind byte // 's' string, 'i' int, 'b' bool, 'a' string array
	s    string
	n    int64
	b    bool
	a    []string
}

// ParseAllowlist parses the TOML subset and validates the result. Errors carry
// the line number.
func ParseAllowlist(src string) (*Allowlist, error) {
	al := &Allowlist{Server: Server{
		Taskfile: DefaultTaskfile, Dir: DefaultDir, Timeout: DefaultTimeout, MaxOutput: DefaultMaxOutput,
	}}
	lines := strings.Split(src, "\n")
	const (
		none = iota
		inServer
		inTask
	)
	cur := none
	seenServer := false
	var seen map[string]bool
	for i := 0; i < len(lines); i++ {
		lineNo := i + 1
		t := strings.TrimSpace(stripComment(lines[i]))
		if t == "" {
			continue
		}
		if strings.HasPrefix(t, "[") && !strings.Contains(t, "=") {
			seen = map[string]bool{}
			switch t {
			case "[server]":
				if seenServer {
					return nil, fmt.Errorf("line %d: duplicate [server] table", lineNo)
				}
				seenServer, cur = true, inServer
			case "[[task]]":
				al.Tasks = append(al.Tasks, TaskEntry{Line: lineNo})
				cur = inTask
			default:
				return nil, fmt.Errorf("line %d: unknown table %s (only [server] and [[task]] are allowed)", lineNo, t)
			}
			continue
		}
		eq := strings.Index(t, "=")
		if eq < 0 {
			return nil, fmt.Errorf("line %d: expected key = value", lineNo)
		}
		key := strings.TrimSpace(t[:eq])
		if !regexp.MustCompile(`^[A-Za-z0-9_-]+$`).MatchString(key) {
			return nil, fmt.Errorf("line %d: invalid key %q", lineNo, key)
		}
		valSrc := strings.TrimSpace(t[eq+1:])
		// Arrays may span lines.
		for strings.HasPrefix(valSrc, "[") && bracketDepth(valSrc) > 0 {
			i++
			if i >= len(lines) {
				return nil, fmt.Errorf("line %d: unterminated array", lineNo)
			}
			valSrc += " " + strings.TrimSpace(stripComment(lines[i]))
		}
		if cur == none {
			return nil, fmt.Errorf("line %d: key %q outside a table", lineNo, key)
		}
		if seen[key] {
			return nil, fmt.Errorf("line %d: duplicate key %q", lineNo, key)
		}
		seen[key] = true
		v, err := parseValue(valSrc)
		if err != nil {
			return nil, fmt.Errorf("line %d: %v", lineNo, err)
		}
		if cur == inServer {
			err = setServerKey(&al.Server, key, v)
		} else {
			err = setTaskKey(&al.Tasks[len(al.Tasks)-1], key, v)
		}
		if err != nil {
			return nil, fmt.Errorf("line %d: %v", lineNo, err)
		}
	}
	if err := al.validate(); err != nil {
		return nil, err
	}
	return al, nil
}

func stripComment(s string) string {
	var q byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case q == '"' && c == '\\':
			i++
		case q != 0 && c == q:
			q = 0
		case q == 0 && (c == '"' || c == '\''):
			q = c
		case q == 0 && c == '#':
			return s[:i]
		}
	}
	return s
}

// bracketDepth counts unclosed '[' outside strings.
func bracketDepth(s string) int {
	var q byte
	d := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case q == '"' && c == '\\':
			i++
		case q != 0 && c == q:
			q = 0
		case q == 0 && (c == '"' || c == '\''):
			q = c
		case q == 0 && c == '[':
			d++
		case q == 0 && c == ']':
			d--
		}
	}
	return d
}

func parseValue(s string) (tval, error) {
	if s == "" {
		return tval{}, fmt.Errorf("missing value")
	}
	switch {
	case s[0] == '"' || s[0] == '\'':
		str, rest, err := parseString(s)
		if err != nil {
			return tval{}, err
		}
		if strings.TrimSpace(rest) != "" {
			return tval{}, fmt.Errorf("unexpected text after string")
		}
		return tval{kind: 's', s: str}, nil
	case s[0] == '[':
		var arr []string
		rest := strings.TrimSpace(s[1:])
		for {
			if strings.HasPrefix(rest, "]") {
				if strings.TrimSpace(rest[1:]) != "" {
					return tval{}, fmt.Errorf("unexpected text after array")
				}
				return tval{kind: 'a', a: arr}, nil
			}
			if rest == "" || (rest[0] != '"' && rest[0] != '\'') {
				return tval{}, fmt.Errorf("arrays may only contain strings")
			}
			str, r, err := parseString(rest)
			if err != nil {
				return tval{}, err
			}
			arr = append(arr, str)
			rest = strings.TrimSpace(r)
			if strings.HasPrefix(rest, ",") {
				rest = strings.TrimSpace(rest[1:])
			} else if !strings.HasPrefix(rest, "]") {
				return tval{}, fmt.Errorf("expected , or ] in array")
			}
		}
	case s == "true":
		return tval{kind: 'b', b: true}, nil
	case s == "false":
		return tval{kind: 'b', b: false}, nil
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil && !strings.HasPrefix(s, "+") {
		return tval{kind: 'i', n: n}, nil
	}
	return tval{}, fmt.Errorf("unsupported value %q (use strings, integers, booleans or string arrays)", s)
}

// parseString parses a basic ("...") or literal ('...') string at the start of
// s and returns the remainder.
func parseString(s string) (string, string, error) {
	if s[0] == '\'' {
		end := strings.IndexByte(s[1:], '\'')
		if end < 0 {
			return "", "", fmt.Errorf("unterminated string")
		}
		return s[1 : 1+end], s[end+2:], nil
	}
	var b strings.Builder
	for i := 1; i < len(s); i++ {
		switch c := s[i]; c {
		case '"':
			return b.String(), s[i+1:], nil
		case '\\':
			i++
			if i >= len(s) {
				return "", "", fmt.Errorf("unterminated string")
			}
			switch s[i] {
			case '"', '\\':
				b.WriteByte(s[i])
			case 'n':
				b.WriteByte('\n')
			case 't':
				b.WriteByte('\t')
			case 'r':
				b.WriteByte('\r')
			default:
				return "", "", fmt.Errorf("unsupported escape \\%c", s[i])
			}
		default:
			b.WriteByte(c)
		}
	}
	return "", "", fmt.Errorf("unterminated string")
}

func wantKind(key string, v tval, kind byte, what string) error {
	if v.kind != kind {
		return fmt.Errorf("%s must be %s", key, what)
	}
	return nil
}

func setServerKey(s *Server, key string, v tval) error {
	switch key {
	case "taskfile":
		if err := wantKind(key, v, 's', "a string"); err != nil {
			return err
		}
		s.Taskfile = v.s
	case "dir":
		if err := wantKind(key, v, 's', "a string"); err != nil {
			return err
		}
		s.Dir = v.s
	case "timeout":
		switch v.kind {
		case 's':
			d, err := time.ParseDuration(v.s)
			if err != nil {
				return fmt.Errorf("timeout: %v", err)
			}
			s.Timeout = d
		case 'i':
			s.Timeout = time.Duration(v.n) * time.Second
		default:
			return fmt.Errorf("timeout must be a duration string like \"60s\" or an integer number of seconds")
		}
	case "max_output":
		if err := wantKind(key, v, 'i', "an integer"); err != nil {
			return err
		}
		s.MaxOutput = int(v.n)
	case "pass_env":
		if err := wantKind(key, v, 'a', "an array of strings"); err != nil {
			return err
		}
		s.PassEnv = v.a
	case "audit_log":
		if err := wantKind(key, v, 's', "a string"); err != nil {
			return err
		}
		s.AuditLog = v.s
	default:
		return fmt.Errorf("unknown key %q in [server]", key)
	}
	return nil
}

func setTaskKey(t *TaskEntry, key string, v tval) error {
	str := func(dst *string) error {
		if err := wantKind(key, v, 's', "a string"); err != nil {
			return err
		}
		*dst = v.s
		return nil
	}
	arr := func(dst *[]string) error {
		if err := wantKind(key, v, 'a', "an array of strings"); err != nil {
			return err
		}
		*dst = v.a
		return nil
	}
	switch key {
	case "name":
		return str(&t.Name)
	case "mode":
		return str(&t.Mode)
	case "tool":
		return str(&t.Tool)
	case "description":
		return str(&t.Description)
	case "free_text":
		return arr(&t.FreeText)
	case "var_pattern":
		return arr(&t.VarPattern)
	}
	return fmt.Errorf("unknown key %q in [[task]]", key)
}

// reservedEnv lists names that tf2mcp never lets callers or the allowlist set.
// AGENT_SESSION and TF2MCP are what make an agent-gate fail closed.
func reservedEnv(name string) bool {
	switch name {
	case "PATH", "HOME", "LANG", "TERM", "SHELL", "IFS", "ENV", "BASH_ENV", "CDPATH", "PS4",
		"PROMPT_COMMAND", "BASHOPTS", "SHELLOPTS", "AGENT_SESSION", "TF2MCP":
		return true
	}
	for _, p := range []string{"LD_", "DYLD_", "TASK_"} {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

// varPatterns compiles the "VAR=regex" entries, anchored to the whole value.
func (t *TaskEntry) varPatterns() (map[string]*regexp.Regexp, error) {
	out := map[string]*regexp.Regexp{}
	for _, p := range t.VarPattern {
		name, expr, ok := strings.Cut(p, "=")
		if !ok || !identRe.MatchString(name) || expr == "" {
			return nil, fmt.Errorf("var_pattern %q must look like VAR=regex", p)
		}
		if _, dup := out[name]; dup {
			return nil, fmt.Errorf("var_pattern for %s given twice", name)
		}
		re, err := regexp.Compile(`^(?:` + expr + `)$`)
		if err != nil {
			return nil, fmt.Errorf("var_pattern for %s: %v", name, err)
		}
		out[name] = re
	}
	return out, nil
}

func (al *Allowlist) validate() error {
	s := al.Server
	if s.Taskfile == "" || s.Dir == "" {
		return fmt.Errorf("[server] taskfile and dir must not be empty")
	}
	if s.Timeout <= 0 || s.Timeout > MaxTimeout {
		return fmt.Errorf("[server] timeout must be between 1ns and %s", MaxTimeout)
	}
	if s.MaxOutput < 1 || s.MaxOutput > MaxMaxOutput {
		return fmt.Errorf("[server] max_output must be between 1 and %d", MaxMaxOutput)
	}
	for _, n := range s.PassEnv {
		if !identRe.MatchString(n) {
			return fmt.Errorf("[server] pass_env: %q is not a valid variable name", n)
		}
		if n == "AGENT_SESSION" || n == "TF2MCP" {
			return fmt.Errorf("[server] pass_env: %s is set by tf2mcp and cannot be passed through", n)
		}
	}
	names := map[string]int{}
	tools := map[string]string{}
	for _, t := range al.Tasks {
		fail := func(f string, a ...any) error {
			return fmt.Errorf("line %d: [[task]] %s", t.Line, fmt.Sprintf(f, a...))
		}
		if t.Name == "" || !taskNameRe.MatchString(t.Name) {
			return fail("name is required and must be an exact go-task name (got %q)", t.Name)
		}
		if first, dup := names[t.Name]; dup {
			return fail("%s is listed twice (first at line %d)", t.Name, first)
		}
		names[t.Name] = t.Line
		if t.Mode != ModeRead && t.Mode != ModeMutate {
			return fail("%s: mode must be \"read\" or \"mutate\" (got %q)", t.Name, t.Mode)
		}
		tool := t.Tool
		if tool == "" {
			var err error
			if tool, err = ToolName(t.Name); err != nil {
				return fail("%s: %v", t.Name, err)
			}
		} else if !toolNameRe.MatchString(tool) {
			return fail("%s: tool %q must match [A-Za-z0-9_-]{1,64}", t.Name, tool)
		}
		if other, dup := tools[tool]; dup {
			return fail("%s: tool name %q collides with task %s", t.Name, tool, other)
		}
		tools[tool] = t.Name
		if len(t.FreeText) > 0 && t.Mode != ModeRead {
			return fail("%s: free_text is only allowed for mode = \"read\"", t.Name)
		}
		for _, v := range t.FreeText {
			if !identRe.MatchString(v) {
				return fail("%s: free_text entry %q is not a variable name", t.Name, v)
			}
		}
		if _, err := t.varPatterns(); err != nil {
			return fail("%s: %v", t.Name, err)
		}
	}
	return nil
}

// ResolvePaths makes server.dir and audit_log absolute, taking relative paths
// as relative to base (normally the directory of tf2mcp.toml). server.taskfile
// stays relative to server.dir.
func (al *Allowlist) ResolvePaths(base string) {
	abs := func(p string) string {
		if p == "" || filepath.IsAbs(p) {
			return p
		}
		return filepath.Join(base, p)
	}
	al.Server.Dir = abs(al.Server.Dir)
	al.Server.AuditLog = abs(al.Server.AuditLog)
}
