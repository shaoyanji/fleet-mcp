// Code vendored from tf2mcp 344b37c22a2c66a86a14c955691a64f7956e6bd0 by scripts/sync-tf2mcp.sh. DO NOT EDIT; re-run the script.

package tf2mcp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"
)

// Input limits.
const (
	maxValueLen     = 256
	maxFreeTextLen  = 4096
	defaultCharset  = `A-Z a-z 0-9 . _ : / @ = + , % -`
	outputTruncated = "\n[tf2mcp: output truncated at %d bytes]"
	// redactSlack is how much more than max_output the runner captures, so the
	// redactor sees a secret that straddles the cap in full before the cut.
	redactSlack = 16 << 10
)

var defaultValueRe = regexp.MustCompile(`^[A-Za-z0-9._:/@=+,%-]+$`)

// ExecSpec describes one child process. There is never a shell: Bin is run
// directly with Args, an explicit environment, and stdin from /dev/null.
type ExecSpec struct {
	Bin        string
	Args       []string
	Dir        string
	Env        []string
	MaxOutput  int
	StdoutOnly bool // keep stderr out of Output (used for --json discovery)
}

// ExecResult is what a Runner reports. ExitCode is -1 when the process was
// killed or never exited normally.
type ExecResult struct {
	Output    string
	Stderr    string // only set when StdoutOnly
	Truncated bool
	ExitCode  int
}

// Runner runs one process. A non-nil error means it did not run to an exit
// (start failure, or the context ended and the process group was killed).
// Tests inject a stub here.
type Runner func(ctx context.Context, spec ExecSpec) (ExecResult, error)

type capBuf struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	max       int
	truncated bool
}

func (c *capBuf) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	room := c.max - c.buf.Len()
	if room > 0 {
		n := len(p)
		if n > room {
			n = room
		}
		c.buf.Write(p[:n])
	}
	if len(p) > room {
		c.truncated = true
	}
	return len(p), nil
}

func (c *capBuf) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return strings.ToValidUTF8(c.buf.String(), "\uFFFD")
}

// ExecRunner is the default Runner. The child gets its own process group, which
// is killed when ctx ends. Unix only.
func ExecRunner(ctx context.Context, spec ExecSpec) (ExecResult, error) {
	cmd := exec.CommandContext(ctx, spec.Bin, spec.Args...)
	cmd.Dir = spec.Dir
	cmd.Env = append([]string{}, spec.Env...) // non-nil: never inherit the parent env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 2 * time.Second
	out := &capBuf{max: spec.MaxOutput}
	cmd.Stdout = out
	errBuf := out
	if spec.StdoutOnly {
		errBuf = &capBuf{max: 8192}
	}
	cmd.Stderr = errBuf
	err := cmd.Run()
	res := ExecResult{Output: out.String(), Truncated: out.truncated, ExitCode: -1}
	if spec.StdoutOnly {
		res.Stderr = errBuf.String()
	}
	if ctx.Err() != nil {
		return res, ctx.Err()
	}
	var ee *exec.ExitError
	switch {
	case err == nil:
		res.ExitCode = 0
	case errors.As(err, &ee):
		res.ExitCode = ee.ExitCode()
	default:
		return res, err
	}
	return res, nil
}

// baseEnv is the whole environment a task sees, apart from validated vars:
// PATH, HOME, LANG, TERM=dumb, pass_env names, and the two markers that make
// any agent-gate fail closed (defense in depth; gated tasks are refused anyway).
func baseEnv(srv Server) []string {
	env := []string{"TERM=dumb"}
	for _, k := range append([]string{"PATH", "HOME", "LANG"}, srv.PassEnv...) {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	return append(env, "AGENT_SESSION=tf2mcp", "TF2MCP=1")
}

// Result is the JSON a tool call returns.
type Result struct {
	OK         bool   `json:"ok"`
	Task       string `json:"task"`
	Mode       string `json:"mode"`
	DryRun     bool   `json:"dry_run"`
	ExitCode   int    `json:"exit_code"`
	Output     string `json:"output"`
	Truncated  bool   `json:"truncated"`
	DurationMS int64  `json:"duration_ms"`
}

// AuditArg records an argument name and a short hash of its value, never the value.
type AuditArg struct {
	Name   string `json:"name"`
	SHA256 string `json:"sha256"`
}

// AuditEntry is one audit log line.
type AuditEntry struct {
	Time       string     `json:"time"`
	Tool       string     `json:"tool"`
	Task       string     `json:"task"`
	Mode       string     `json:"mode"`
	DryRun     bool       `json:"dry_run"`
	Args       []AuditArg `json:"args"`
	ExitCode   int        `json:"exit_code"`
	DurationMS int64      `json:"duration_ms"`
	Caller     string     `json:"caller,omitempty"`
	Error      string     `json:"error,omitempty"`
}

type callerKey struct{}

// WithCaller labels the context with a caller name for the audit log.
func WithCaller(ctx context.Context, label string) context.Context {
	return context.WithValue(ctx, callerKey{}, label)
}

func callerOf(ctx context.Context) string {
	s, _ := ctx.Value(callerKey{}).(string)
	return s
}

// limiter enforces one running call per task and one real mutation at a time.
type limiter struct {
	mu       sync.Mutex
	busy     map[string]bool
	mutating bool
}

func (l *limiter) acquire(task string, realMutate bool) (func(), error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.busy[task] {
		return nil, fmt.Errorf("busy: task %s is already running", task)
	}
	if realMutate && l.mutating {
		return nil, fmt.Errorf("busy: another mutating task is running")
	}
	if l.busy == nil {
		l.busy = map[string]bool{}
	}
	l.busy[task] = true
	if realMutate {
		l.mutating = true
	}
	return func() {
		l.mu.Lock()
		delete(l.busy, task)
		if realMutate {
			l.mutating = false
		}
		l.mu.Unlock()
	}, nil
}

// engine holds what all tools of one Build share.
type engine struct {
	srv      Server
	dir      string
	opts     Options
	redact   func(string) string
	lim      limiter
	auditMu  sync.Mutex
	taskArgs func(rest ...string) []string
}

// toolSpec is the validated shape of one tool.
type toolSpec struct {
	tool     string
	task     string
	mode     string
	vars     []VarSpec
	freeText map[string]bool
	patterns map[string]*regexp.Regexp
}

func (t *toolSpec) varSpec(name string) (VarSpec, bool) {
	for _, v := range t.vars {
		if v.Name == name {
			return v, true
		}
	}
	return VarSpec{}, false
}

// parseArgs decodes the call arguments into raw JSON values.
func parseArgs(raw json.RawMessage) (map[string]json.RawMessage, error) {
	m := map[string]json.RawMessage{}
	b := bytes.TrimSpace(raw)
	if len(b) == 0 || string(b) == "null" {
		return m, nil
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("arguments must be a JSON object")
	}
	return m, nil
}

// validate checks every input before anything runs.
func (t *toolSpec) validate(m map[string]json.RawMessage) (map[string]string, bool, error) {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	dry := t.mode == ModeMutate // mutate tools default to a dry run
	for _, k := range keys {
		if k == "dry_run" && t.mode == ModeMutate {
			if err := json.Unmarshal(m[k], &dry); err != nil {
				return nil, false, fmt.Errorf("dry_run must be a boolean")
			}
			continue
		}
		if _, ok := t.varSpec(k); !ok {
			return nil, false, fmt.Errorf("unknown argument %q", k)
		}
	}
	vars := map[string]string{}
	for _, v := range t.vars {
		rawVal, ok := m[v.Name]
		if !ok {
			return nil, false, fmt.Errorf("missing required argument %q", v.Name)
		}
		var s string
		if err := json.Unmarshal(rawVal, &s); err != nil {
			return nil, false, fmt.Errorf("argument %q must be a string", v.Name)
		}
		if err := t.checkValue(v, s); err != nil {
			return nil, false, err
		}
		vars[v.Name] = s
	}
	return vars, dry, nil
}

// checkValue never echoes the value in its errors.
func (t *toolSpec) checkValue(v VarSpec, s string) error {
	max := maxValueLen
	if t.freeText[v.Name] {
		max = maxFreeTextLen
	}
	switch {
	case s == "":
		return fmt.Errorf("argument %q must not be empty", v.Name)
	case !utf8.ValidString(s):
		return fmt.Errorf("argument %q is not valid UTF-8", v.Name)
	case len(s) > max:
		return fmt.Errorf("argument %q is longer than %d bytes", v.Name, max)
	}
	for _, r := range s {
		if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' {
			return fmt.Errorf("argument %q contains a control character or newline", v.Name)
		}
	}
	if len(v.Enum) > 0 {
		for _, e := range v.Enum {
			if s == e {
				return nil
			}
		}
		return fmt.Errorf("argument %q must be one of %s", v.Name, strings.Join(v.Enum, ", "))
	}
	if re := t.patterns[v.Name]; re != nil {
		if !re.MatchString(s) {
			return fmt.Errorf("argument %q does not match the allowed pattern", v.Name)
		}
		return nil
	}
	if t.freeText[v.Name] {
		return nil
	}
	if !defaultValueRe.MatchString(s) {
		return fmt.Errorf("argument %q may only contain: %s", v.Name, defaultCharset)
	}
	// The charset keeps shell metacharacters out but not argument-position
	// abuse: a leading "-" reads as an option and ".." climbs out of a
	// directory. Tasks that need either must opt in with var_pattern.
	if s[0] == '-' {
		return fmt.Errorf("argument %q must not start with '-' (use var_pattern to allow it)", v.Name)
	}
	for _, seg := range strings.Split(s, "/") {
		if seg == ".." {
			return fmt.Errorf("argument %q must not contain a '..' path segment (use var_pattern to allow it)", v.Name)
		}
	}
	return nil
}

func argHash(raw json.RawMessage) string {
	var s string
	b := []byte(raw)
	if json.Unmarshal(raw, &s) == nil {
		b = []byte(s)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])[:12]
}

// call runs one tool call end to end: validate, limit, execute, redact, audit.
func (e *engine) call(ctx context.Context, t *toolSpec, raw json.RawMessage) (res Result, err error) {
	start := time.Now()
	entry := AuditEntry{Tool: t.tool, Task: t.task, Mode: t.mode, ExitCode: -1, Caller: callerOf(ctx)}
	defer func() {
		entry.Time = start.UTC().Format(time.RFC3339)
		entry.DurationMS = time.Since(start).Milliseconds()
		entry.DryRun = res.DryRun
		if err != nil {
			err = errors.New(e.redact(err.Error()))
			entry.Error = err.Error()
		}
		if err == nil {
			entry.ExitCode = res.ExitCode
		}
		e.writeAudit(entry)
	}()

	m, err := parseArgs(raw)
	if err != nil {
		return Result{}, err
	}
	names := make([]string, 0, len(m))
	for k := range m {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		entry.Args = append(entry.Args, AuditArg{Name: k, SHA256: argHash(m[k])})
	}
	vars, dry, err := t.validate(m)
	if err != nil {
		return Result{}, err
	}
	entry.DryRun = dry
	release, err := e.lim.acquire(t.task, t.mode == ModeMutate && !dry)
	if err != nil {
		return Result{}, err
	}
	defer release()

	env := baseEnv(e.srv)
	for _, v := range t.vars {
		env = append(env, v.Name+"="+vars[v.Name])
	}
	var args []string
	if dry {
		args = e.taskArgs("--dry", t.task)
	} else {
		args = e.taskArgs(t.task)
	}
	if t.mode == ModeMutate && !dry {
		// A dropped client connection must not SIGKILL a real mutation
		// halfway. Values (the caller label) survive; only cancellation does
		// not. The server timeout still bounds the run.
		ctx = context.WithoutCancel(ctx)
	}
	cctx, cancel := context.WithTimeout(ctx, e.srv.Timeout)
	defer cancel()
	er, runErr := e.opts.runner()(cctx, ExecSpec{
		Bin: e.opts.taskBin(), Args: args, Dir: e.dir, Env: env, MaxOutput: e.srv.MaxOutput + redactSlack,
	})
	res = Result{Task: t.task, Mode: t.mode, DryRun: dry, ExitCode: er.ExitCode, Truncated: er.Truncated,
		DurationMS: time.Since(start).Milliseconds()}
	// Redact first, then cap: a secret that straddles max_output must not leave
	// a prefix behind. The runner captured redactSlack extra bytes for this.
	out := e.redact(er.Output)
	if len(out) > e.srv.MaxOutput {
		out = cutUTF8(out, e.srv.MaxOutput)
		res.Truncated = true
	}
	if res.Truncated {
		out += fmt.Sprintf(outputTruncated, e.srv.MaxOutput)
	}
	switch {
	case errors.Is(runErr, context.DeadlineExceeded):
		out += fmt.Sprintf("\n[tf2mcp: timed out after %s, process group killed]", e.srv.Timeout)
		res.ExitCode = -1
	case runErr != nil:
		return Result{}, fmt.Errorf("could not run task: %v", runErr)
	}
	res.Output = out
	res.OK = runErr == nil && er.ExitCode == 0
	return res, nil
}

// cutUTF8 returns at most n bytes of s without splitting a rune.
func cutUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// writeAudit emits one JSON line to the Audit hook and to audit_log. Failures
// to write the file are ignored: auditing must not turn into an outage.
func (e *engine) writeAudit(entry AuditEntry) {
	if e.opts.Audit != nil {
		e.opts.Audit(entry)
	}
	if e.srv.AuditLog == "" {
		return
	}
	line, err := json.Marshal(entry)
	if err != nil {
		return
	}
	e.auditMu.Lock()
	defer e.auditMu.Unlock()
	f, err := os.OpenFile(e.srv.AuditLog, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	f.Write(append(line, '\n'))
}
