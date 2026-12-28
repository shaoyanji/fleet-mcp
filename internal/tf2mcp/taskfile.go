// Code vendored from tf2mcp 344b37c22a2c66a86a14c955691a64f7956e6bd0 by scripts/sync-tf2mcp.sh. DO NOT EDIT; re-run the script.

package tf2mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// DiscTask is one entry of `task --list-all --json`.
type DiscTask struct {
	Name     string   `json:"name"`
	Desc     string   `json:"desc"`
	Summary  string   `json:"summary"`
	Aliases  []string `json:"aliases"`
	Location struct {
		Line     int    `json:"line"`
		Taskfile string `json:"taskfile"`
	} `json:"location"`
}

// VarSpec is one entry of a task's requires.vars.
type VarSpec struct {
	Name string
	Enum []string
}

// TaskInfo is what the restricted scanner learns about one task.
type TaskInfo struct {
	Name     string
	Vars     []VarSpec
	Warnings []string
	Body     string   // the task's YAML text, key line included
	Refs     []string // task names referenced via `task:` and `deps:` (unresolved)
}

// Discovery is the result of listing a Taskfile. It also lazily scans files.
type Discovery struct {
	Root  string // absolute path of the root Taskfile, as reported by go-task
	Dir   string // absolute working directory
	Tasks []DiscTask

	byName map[string]*DiscTask
	files  map[string][]string
	infos  map[string]*TaskInfo
}

// Discover runs `task --list-all --json` in srv.Dir.
func Discover(ctx context.Context, srv Server, opts Options) (*Discovery, error) {
	dir, err := filepath.Abs(srv.Dir)
	if err != nil {
		return nil, err
	}
	cctx, cancel := context.WithTimeout(ctx, srv.Timeout)
	defer cancel()
	res, err := opts.runner()(cctx, ExecSpec{
		Bin: opts.taskBin(), Args: taskArgs(srv, dir, "--list-all", "--json"), Dir: dir,
		Env: baseEnv(srv), MaxOutput: 64 << 20, StdoutOnly: true,
	})
	if err != nil {
		return nil, fmt.Errorf("task --list-all --json: %v", err)
	}
	if res.ExitCode != 0 {
		return nil, fmt.Errorf("task --list-all --json exited %d: %s", res.ExitCode, firstLine(res.Stderr+res.Output))
	}
	if res.Truncated {
		return nil, fmt.Errorf("task --list-all --json output exceeded the size limit")
	}
	return parseListing(res.Output, dir)
}

func parseListing(out, dir string) (*Discovery, error) {
	var doc struct {
		Tasks    []DiscTask `json:"tasks"`
		Location string     `json:"location"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		return nil, fmt.Errorf("parsing task --list-all --json: %v", err)
	}
	d := &Discovery{Root: doc.Location, Dir: dir, Tasks: doc.Tasks,
		byName: map[string]*DiscTask{}, files: map[string][]string{}, infos: map[string]*TaskInfo{}}
	for i := range d.Tasks {
		d.byName[d.Tasks[i].Name] = &d.Tasks[i]
	}
	return d, nil
}

func taskArgs(srv Server, dir string, rest ...string) []string {
	return append([]string{"--taskfile", srv.Taskfile, "--dir", dir}, rest...)
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return s
}

// Lookup finds a task by exact name.
func (d *Discovery) Lookup(name string) (*DiscTask, bool) {
	t, ok := d.byName[name]
	return t, ok
}

func (d *Discovery) readLines(path string) ([]string, error) {
	if l, ok := d.files[path]; ok {
		return l, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	l := strings.Split(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n")
	d.files[path] = l
	return l, nil
}

func indentOf(s string) int { return len(s) - len(strings.TrimLeft(s, " ")) }

func isBlankOrComment(s string) bool {
	t := strings.TrimSpace(s)
	return t == "" || strings.HasPrefix(t, "#")
}

// Inspect scans the task's text in its Taskfile, from the key line to the next
// line at the same or lower indent.
func (d *Discovery) Inspect(name string) (*TaskInfo, error) {
	if in, ok := d.infos[name]; ok {
		return in, nil
	}
	dt, ok := d.byName[name]
	if !ok {
		return nil, fmt.Errorf("task %q not found in go-task listing", name)
	}
	lines, err := d.readLines(dt.Location.Taskfile)
	if err != nil {
		return nil, err
	}
	idx := dt.Location.Line - 1
	if idx < 0 || idx >= len(lines) || strings.TrimSpace(lines[idx]) == "" {
		return nil, fmt.Errorf("task %q: location %s:%d is outside the file", name, dt.Location.Taskfile, dt.Location.Line)
	}
	keyIndent := indentOf(lines[idx])
	end := idx + 1
	for end < len(lines) {
		if !isBlankOrComment(lines[end]) && indentOf(lines[end]) <= keyIndent {
			break
		}
		end++
	}
	body := lines[idx:end]
	info := &TaskInfo{Name: name, Body: strings.Join(body, "\n")}
	info.Vars, info.Warnings = parseRequires(body[1:], name)
	info.Refs = parseRefs(body)
	d.infos[name] = info
	return info, nil
}

func unquote(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && (s[0] == '"' || s[0] == '\'') && s[len(s)-1] == s[0] {
		return s[1 : len(s)-1]
	}
	return s
}

// splitTop splits s on commas that are outside brackets, braces and quotes.
func splitTop(s string) []string {
	var parts []string
	depth, start := 0, 0
	var q byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case q != 0:
			if c == q {
				q = 0
			}
		case c == '"' || c == '\'':
			q = c
		case c == '[' || c == '{':
			depth++
		case c == ']' || c == '}':
			depth--
		case c == ',' && depth == 0:
			parts = append(parts, s[start:i])
			start = i + 1
		}
	}
	parts = append(parts, s[start:])
	var out []string
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func flowItems(s string) ([]string, bool) {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, "[") || !strings.HasSuffix(s, "]") {
		return nil, false
	}
	return splitTop(s[1 : len(s)-1]), true
}

func stripYAMLComment(s string) string {
	var q byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case q != 0:
			if c == q {
				q = 0
			}
		case c == '"' || c == '\'':
			q = c
		case c == '#' && (i == 0 || s[i-1] == ' '):
			return strings.TrimRight(s[:i], " ")
		}
	}
	return s
}

// applyKey applies one `key: value` pair of a mapping entry to cur. It reports
// whether an enum list follows on the next lines.
func applyKey(cur *VarSpec, line, task string, warn func(string)) (enumFollows bool) {
	key, val, _ := strings.Cut(line, ":")
	key, val = strings.TrimSpace(key), strings.TrimSpace(stripYAMLComment(val))
	switch key {
	case "name":
		cur.Name = unquote(val)
	case "enum":
		if val == "" {
			return true
		}
		items, ok := flowItems(val)
		if !ok {
			warn(fmt.Sprintf("task %s: enum for %s is not a literal list; no enum is enforced by the schema", task, cur.Name))
			return false
		}
		for _, it := range items {
			cur.Enum = append(cur.Enum, unquote(it))
		}
	case "ref":
		warn(fmt.Sprintf("task %s: a requires entry uses ref:, which tf2mcp does not resolve; no enum is enforced by the schema", task))
	}
	return false
}

var mapKeyRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*\s*:(\s|$)`)

// parseRequires reads the `requires: vars:` block from a task body (the lines
// after the key line). Supported: flow list, block list, mapping entries with
// name: and a flow or block enum:.
func parseRequires(body []string, task string) ([]VarSpec, []string) {
	var warns []string
	warn := func(s string) { warns = append(warns, s) }
	r := -1
	for i, l := range body {
		if strings.TrimSpace(l) == "requires:" {
			r = i
			break
		}
	}
	if r < 0 {
		return nil, nil
	}
	reqIndent := indentOf(body[r])
	var blk []string
	for _, l := range body[r+1:] {
		if !isBlankOrComment(l) && indentOf(l) <= reqIndent {
			break
		}
		if !isBlankOrComment(l) {
			blk = append(blk, l)
		}
	}
	v := -1
	for i, l := range blk {
		if strings.HasPrefix(strings.TrimSpace(l), "vars:") {
			v = i
			break
		}
	}
	if v < 0 {
		return nil, nil
	}
	varsIndent := indentOf(blk[v])
	rest := strings.TrimSpace(stripYAMLComment(strings.TrimSpace(blk[v])[len("vars:"):]))
	var out []VarSpec
	if rest != "" {
		items, ok := flowItems(rest)
		if !ok {
			warn(fmt.Sprintf("task %s: requires.vars is not a literal list; its variables are not exposed", task))
			return nil, warns
		}
		for _, it := range items {
			if strings.HasPrefix(it, "{") && strings.HasSuffix(it, "}") {
				cur := VarSpec{}
				for _, kv := range splitTop(it[1 : len(it)-1]) {
					applyKey(&cur, kv, task, warn)
				}
				if cur.Name != "" {
					out = append(out, cur)
				}
				continue
			}
			out = append(out, VarSpec{Name: unquote(it)})
		}
		return out, warns
	}
	var cur *VarSpec
	inEnum := false
	dashIndent := -1
	flush := func() {
		if cur != nil && cur.Name != "" {
			out = append(out, *cur)
		}
		cur, inEnum = nil, false
	}
	for _, l := range blk[v+1:] {
		ind := indentOf(l)
		t := strings.TrimSpace(l)
		if ind < varsIndent || (ind == varsIndent && !strings.HasPrefix(t, "- ")) {
			break
		}
		if strings.HasPrefix(t, "- ") || t == "-" {
			content := strings.TrimSpace(stripYAMLComment(strings.TrimPrefix(t, "-")))
			if dashIndent < 0 {
				dashIndent = ind
			}
			if ind > dashIndent {
				if inEnum && cur != nil {
					cur.Enum = append(cur.Enum, unquote(content))
				}
				continue
			}
			flush()
			if mapKeyRe.MatchString(content) {
				cur = &VarSpec{}
				inEnum = applyKey(cur, content, task, warn)
			} else if content != "" {
				out = append(out, VarSpec{Name: unquote(content)})
			}
			continue
		}
		if cur == nil {
			continue
		}
		if inEnum && strings.HasPrefix(t, "- ") {
			cur.Enum = append(cur.Enum, unquote(strings.TrimPrefix(t, "- ")))
			continue
		}
		inEnum = applyKey(cur, stripYAMLComment(t), task, warn)
	}
	flush()
	return out, warns
}

var taskRefRe = regexp.MustCompile(`(?:^|[\s{,\[-])task:\s*['"]?([^\s'",}\]]+)`)

// parseRefs returns names referenced by `task: x` and `deps:`.
func parseRefs(body []string) []string {
	seen := map[string]bool{}
	var refs []string
	add := func(r string) {
		r = unquote(strings.TrimSpace(r))
		if r != "" && !strings.Contains(r, "{{") && !seen[r] {
			seen[r] = true
			refs = append(refs, r)
		}
	}
	for i, l := range body {
		l = stripYAMLComment(l)
		for _, m := range taskRefRe.FindAllStringSubmatch(l, -1) {
			add(m[1])
		}
		t := strings.TrimSpace(l)
		if !strings.HasPrefix(t, "deps:") {
			continue
		}
		rest := strings.TrimSpace(strings.TrimPrefix(t, "deps:"))
		if items, ok := flowItems(rest); ok {
			for _, it := range items {
				if !strings.HasPrefix(it, "{") {
					add(it)
				}
			}
			continue
		}
		di := indentOf(body[i])
		for _, nl := range body[i+1:] {
			if isBlankOrComment(nl) {
				continue
			}
			nt := strings.TrimSpace(stripYAMLComment(nl))
			if indentOf(nl) < di || (indentOf(nl) == di && !strings.HasPrefix(nt, "- ")) {
				break
			}
			if strings.HasPrefix(nt, "- ") {
				item := strings.TrimSpace(nt[2:])
				if !mapKeyRe.MatchString(item) {
					add(item)
				}
			}
		}
	}
	return refs
}

// resolveRef maps a reference seen in task `from` to a listed task name. A
// leading ':' is root-absolute; otherwise the enclosing namespaces are tried
// innermost first, then the bare name, then aliases.
func (d *Discovery) resolveRef(from, ref string) (string, bool) {
	if strings.HasPrefix(ref, ":") {
		n := strings.TrimPrefix(ref, ":")
		_, ok := d.byName[n]
		return n, ok
	}
	parts := strings.Split(from, ":")
	for i := len(parts) - 1; i >= 1; i-- {
		n := strings.Join(parts[:i], ":") + ":" + ref
		if _, ok := d.byName[n]; ok {
			return n, true
		}
	}
	if _, ok := d.byName[ref]; ok {
		return ref, true
	}
	for _, t := range d.Tasks {
		for _, a := range t.Aliases {
			if a == ref {
				return t.Name, true
			}
		}
	}
	return "", false
}

var (
	gateRe = regexp.MustCompile(`agent-gate\.sh|agent_gate`)
	// scriptRe finds shell script paths in a task body or script: scripts/x.sh,
	// ./x.sh, tools/x.sh and a bare x.sh. Paths containing ".." are skipped.
	scriptRe = regexp.MustCompile(`(?:\./)?(?:[A-Za-z0-9_][A-Za-z0-9_.-]*/)*[A-Za-z0-9_][A-Za-z0-9_.-]*\.sh`)
)

// GateRefusal reports whether the task is gated by an agent-gate, directly or
// through referenced tasks and scripts, and why. It fails closed: a task that
// cannot be inspected is refused.
func (d *Discovery) GateRefusal(name string) (string, bool) {
	why, err := d.gateScan(name, map[string]bool{}, 0)
	if err != nil {
		return fmt.Sprintf("could not inspect task for agent-gate usage: %v", err), true
	}
	if why == "" {
		return "", false
	}
	return why + "; fleet-mcp-style callers have no terminal, so the gate would refuse them anyway" +
		" (detection is a text scan of task bodies and the .sh files they name; a gate reached any other way is only caught by the AGENT_SESSION marker the child receives)", true
}

func (d *Discovery) gateScan(name string, visited map[string]bool, depth int) (string, error) {
	if visited[name] || depth > 8 {
		return "", nil
	}
	visited[name] = true
	info, err := d.Inspect(name)
	if err != nil {
		return "", err
	}
	dt := d.byName[name]
	where := fmt.Sprintf("task %s (%s:%d)", name, dt.Location.Taskfile, dt.Location.Line)
	if gateRe.MatchString(info.Body) {
		return where + " mentions agent-gate", nil
	}
	for _, s := range scriptRe.FindAllString(info.Body, -1) {
		hit, err := d.scriptGate(s, filepath.Dir(dt.Location.Taskfile), map[string]bool{}, 0)
		if err != nil {
			return "", err
		}
		if hit != "" {
			return where + " runs " + hit, nil
		}
	}
	for _, ref := range info.Refs {
		n, ok := d.resolveRef(name, ref)
		if !ok {
			continue
		}
		why, err := d.gateScan(n, visited, depth+1)
		if err != nil || why != "" {
			if why != "" {
				why = where + " calls " + why
			}
			return why, err
		}
	}
	return "", nil
}

// scriptGate looks for agent-gate in a script and in scripts it references.
// It returns a description of the gated script or "". A script that exists but
// cannot be read is an error (fail closed); a name that resolves to no file is
// skipped, since it may be a plain string in a command.
func (d *Discovery) scriptGate(rel, tfDir string, visited map[string]bool, depth int) (string, error) {
	if visited[rel] || depth > 4 || strings.Contains(rel, "..") {
		return "", nil
	}
	visited[rel] = true
	for _, base := range []string{tfDir, d.Dir, filepath.Dir(d.Root)} {
		if base == "" || base == "." {
			continue
		}
		p := filepath.Join(base, rel)
		lines, err := d.readLines(p)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return "", fmt.Errorf("script %s: %v", p, err)
		}
		text := strings.Join(lines, "\n")
		if gateRe.MatchString(text) {
			return "script " + p + " which mentions agent-gate", nil
		}
		for _, s := range scriptRe.FindAllString(text, -1) {
			hit, err := d.scriptGate(s, tfDir, visited, depth+1)
			if err != nil {
				return "", err
			}
			if hit != "" {
				return "script " + p + " which runs " + hit, nil
			}
		}
		return "", nil
	}
	return "", nil
}
