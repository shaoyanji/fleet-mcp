// Code vendored from tf2mcp 344b37c22a2c66a86a14c955691a64f7956e6bd0 by scripts/sync-tf2mcp.sh. DO NOT EDIT; re-run the script.

package tf2mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

// Options tune Discover and Build. The zero value is usable.
type Options struct {
	Runner   Runner                 // default ExecRunner
	TaskBin  string                 // default "task"
	ReadOnly bool                   // omit mutate tools entirely
	Redact   func(string) string    // default DefaultRedact
	Audit    func(entry AuditEntry) // optional, called once per tool call
}

func (o Options) runner() Runner {
	if o.Runner != nil {
		return o.Runner
	}
	return ExecRunner
}

func (o Options) taskBin() string {
	if o.TaskBin != "" {
		return o.TaskBin
	}
	return "task"
}

// Tool is one generated MCP tool.
type Tool struct {
	Name        string
	Description string
	InputSchema map[string]any
	Mode        string
	Task        string
	Run         func(ctx context.Context, args json.RawMessage) (Result, error)
}

// Refusal explains why an allowlisted task was not turned into a tool.
type Refusal struct {
	Task   string
	Reason string
}

// Built is the outcome of Build.
type Built struct {
	Tools    []Tool
	Refused  []Refusal
	Warnings []string
}

var toolCharRe = regexp.MustCompile(`[^A-Za-z0-9_-]`)

// ToolName maps a go-task name to a tool name: every character outside
// [A-Za-z0-9_-] (so ':' too) becomes '_'. Names over 64 characters need a
// tool= override.
func ToolName(task string) (string, error) {
	n := toolCharRe.ReplaceAllString(task, "_")
	if len(n) > 64 {
		return "", fmt.Errorf("derived tool name %q is longer than 64 characters; set tool = \"...\"", n)
	}
	return n, nil
}

// Build turns the allowlisted tasks found in d into tools. Tasks that cannot be
// exposed safely (missing, gated, unusable variable names) are reported in
// Refused, not silently dropped.
func Build(al *Allowlist, d *Discovery, opts Options) (*Built, error) {
	if al == nil || d == nil {
		return nil, fmt.Errorf("Build needs an allowlist and a discovery")
	}
	if opts.Redact == nil {
		opts.Redact = DefaultRedact
	}
	e := &engine{srv: al.Server, dir: d.Dir, opts: opts, redact: opts.Redact}
	e.taskArgs = func(rest ...string) []string { return taskArgs(e.srv, e.dir, rest...) }
	out := &Built{}
	for _, entry := range al.Tasks {
		if entry.Mode == ModeMutate && opts.ReadOnly {
			continue
		}
		refuse := func(format string, a ...any) {
			out.Refused = append(out.Refused, Refusal{Task: entry.Name, Reason: fmt.Sprintf(format, a...)})
		}
		dt, ok := d.Lookup(entry.Name)
		if !ok {
			refuse("task not found by `task --list-all --json` (names are exact, aliases do not count)")
			continue
		}
		if why, gated := d.GateRefusal(entry.Name); gated {
			refuse("%s", why)
			continue
		}
		info, err := d.Inspect(entry.Name)
		if err != nil {
			refuse("%v", err)
			continue
		}
		out.Warnings = append(out.Warnings, info.Warnings...)
		spec, err := newToolSpec(entry, info)
		if err != nil {
			refuse("%v", err)
			continue
		}
		out.Tools = append(out.Tools, Tool{
			Name:        spec.tool,
			Description: describe(entry, dt),
			InputSchema: spec.schema(),
			Mode:        entry.Mode,
			Task:        entry.Name,
			Run: func(ctx context.Context, args json.RawMessage) (Result, error) {
				return e.call(ctx, spec, args)
			},
		})
	}
	return out, nil
}

func newToolSpec(entry TaskEntry, info *TaskInfo) (*toolSpec, error) {
	name := entry.Tool
	if name == "" {
		var err error
		if name, err = ToolName(entry.Name); err != nil {
			return nil, err
		}
	}
	patterns, err := entry.varPatterns()
	if err != nil {
		return nil, err
	}
	spec := &toolSpec{tool: name, task: entry.Name, mode: entry.Mode, vars: info.Vars,
		freeText: map[string]bool{}, patterns: patterns}
	have := map[string]bool{}
	for _, v := range info.Vars {
		if !identRe.MatchString(v.Name) {
			return nil, fmt.Errorf("required variable %q is not a plain identifier", v.Name)
		}
		if reservedEnv(v.Name) {
			return nil, fmt.Errorf("required variable %s is reserved (it would override the child environment)", v.Name)
		}
		if v.Name == "dry_run" && entry.Mode == ModeMutate {
			return nil, fmt.Errorf("required variable dry_run collides with the dry_run argument")
		}
		if have[v.Name] {
			return nil, fmt.Errorf("required variable %s is declared twice", v.Name)
		}
		have[v.Name] = true
	}
	for _, v := range entry.FreeText {
		if !have[v] {
			return nil, fmt.Errorf("free_text names %s, which is not a required variable of the task", v)
		}
		spec.freeText[v] = true
	}
	for v := range patterns {
		if !have[v] {
			return nil, fmt.Errorf("var_pattern names %s, which is not a required variable of the task", v)
		}
	}
	return spec, nil
}

func describe(entry TaskEntry, dt *DiscTask) string {
	var parts []string
	for _, p := range []string{dt.Desc, dt.Summary, entry.Description} {
		if p = strings.TrimSpace(p); p != "" {
			parts = append(parts, p)
		}
	}
	if entry.Mode == ModeMutate {
		parts = append(parts, "Mode: mutate (dry_run defaults to true; a dry run runs no commands but go-task still evaluates global sh: variables)")
	} else {
		parts = append(parts, "Mode: read")
	}
	return strings.Join(parts, "\n")
}

func (t *toolSpec) schema() map[string]any {
	props := map[string]any{}
	required := []string{}
	for _, v := range t.vars {
		p := map[string]any{"type": "string", "minLength": 1}
		switch {
		case len(v.Enum) > 0:
			p["enum"] = append([]string{}, v.Enum...)
			p["maxLength"] = maxValueLen
		case t.patterns[v.Name] != nil:
			p["maxLength"] = maxValueLen
			p["description"] = "Must match the regular expression " + t.patterns[v.Name].String()
		case t.freeText[v.Name]:
			p["maxLength"] = maxFreeTextLen
			p["description"] = "Free text (no control characters or newlines)."
		default:
			p["maxLength"] = maxValueLen
			p["description"] = "Allowed characters: " + defaultCharset + ". Must not start with '-' or contain a '..' path segment."
		}
		props[v.Name] = p
		required = append(required, v.Name)
	}
	if t.mode == ModeMutate {
		props["dry_run"] = map[string]any{
			"type": "boolean", "default": true,
			"description": "When true (the default) only prints the commands the task would run. Set false to run it for real.",
		}
	}
	s := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}
