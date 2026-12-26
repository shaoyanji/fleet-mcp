package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
)

// ---- sandbox codespace lifecycle -------------------------------------------
//
// These tools drive GitHub Codespaces through the `gh` CLI found on PATH.
// Authentication stays on the host running fleet-mcp (gh's own login); no
// token is read, stored or forwarded. Codespace clones have no credential
// helper, so pushing or syncing from inside one follows the nixconfig
// scripts/task/codespace.sh flow rather than anything in this toolset.

var (
	sandboxCodespaceRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)

	// Bounds for sandbox_codespace_stop polling; variables so tests can shrink them.
	sandboxStopMaxWait  = 90 * time.Second
	sandboxStopInterval = 3 * time.Second
)

const (
	sandboxCodespaceListTimeout = 30 * time.Second
	sandboxCodespaceCmdMax      = 64 << 10
)

type sandboxCodespace struct {
	Name       string `json:"name"`
	State      string `json:"state"`
	Repository string `json:"repository"`
	LastUsedAt string `json:"lastUsedAt"`
}

// sandboxConfiguredCodespaces parses SANDBOX_GH_CODESPACE (comma-separated).
func (s *Server) sandboxConfiguredCodespaces() ([]string, error) {
	if s.cfg == nil {
		return nil, nil
	}
	var out []string
	seen := map[string]bool{}
	for _, item := range strings.Split(s.cfg.SandboxGHCodeSpace, ",") {
		item = strings.TrimSpace(item)
		if item == "" || seen[item] {
			continue
		}
		if !sandboxCodespaceRe.MatchString(item) || strings.Contains(item, "..") {
			return nil, errors.New("sandbox: invalid SANDBOX_GH_CODESPACE name")
		}
		seen[item] = true
		out = append(out, item)
	}
	return out, nil
}

func sandboxBagua(status string, exit *int) map[string]any {
	tri, sym, meaning := "xun", "☴", "failed"
	switch status {
	case "queued", "running":
		tri, sym, meaning = "kan", "☵", "in progress"
	case "cancelled", "canceled":
		tri, sym, meaning = "gen", "☶", "stopped"
	case "succeeded":
		if exit == nil || *exit == 0 {
			tri, sym, meaning = "li", "☲", "done"
		}
	}
	return map[string]any{"trigram": tri, "symbol": sym, "meaning": meaning, "status": status}
}

func (s *Server) ghList(ctx context.Context) ([]sandboxCodespace, error) {
	ctx, cancel := context.WithTimeout(ctx, sandboxCodespaceListTimeout)
	defer cancel()
	stdout, stderr, code, err := runSandboxCmd(ctx, "gh", "cs", "list", "--json", "name,state,repository,lastUsedAt")
	if err != nil || code != 0 {
		msg := strings.TrimSpace(stderr)
		if msg == "" && err != nil {
			msg = err.Error()
		}
		return nil, fmt.Errorf("gh cs list failed (exit %d): %s", code, redactPaneText(msg))
	}
	var list []sandboxCodespace
	if err := json.Unmarshal([]byte(stdout), &list); err != nil {
		return nil, fmt.Errorf("gh cs list: cannot parse output: %w", err)
	}
	return list, nil
}

func sandboxStateIs(state, want string) bool {
	return strings.EqualFold(strings.TrimSpace(state), want)
}

// resolveCodespace picks the codespace for a tool call and never guesses:
// explicit arg (must be in SANDBOX_GH_CODESPACE when that is set), else the
// only configured one, else the only Available one among the candidates.
func (s *Server) resolveCodespace(arg string, needAvailable bool) (string, error) {
	configured, err := s.sandboxConfiguredCodespaces()
	if err != nil {
		return "", err
	}
	arg = strings.TrimSpace(arg)
	if arg != "" {
		if !sandboxCodespaceRe.MatchString(arg) || strings.Contains(arg, "..") {
			return "", fmt.Errorf("sandbox: invalid codespace name %q", arg)
		}
		if len(configured) > 0 {
			for _, c := range configured {
				if c == arg {
					return arg, nil
				}
			}
			return "", fmt.Errorf("sandbox: codespace %q is not in SANDBOX_GH_CODESPACE (configured: %s)", arg, strings.Join(configured, ", "))
		}
		return arg, nil
	}
	if len(configured) == 1 {
		return configured[0], nil
	}
	list, err := s.ghList(context.Background())
	if err != nil {
		if len(configured) > 1 {
			return "", fmt.Errorf("sandbox: codespace is required, candidates: %s (%v)", strings.Join(configured, ", "), err)
		}
		return "", fmt.Errorf("sandbox: codespace is required: %w", err)
	}
	cands := []string{}
	avail := []string{}
	for _, c := range list {
		if len(configured) > 0 {
			in := false
			for _, n := range configured {
				in = in || n == c.Name
			}
			if !in {
				continue
			}
		}
		cands = append(cands, fmt.Sprintf("%s (%s)", c.Name, c.State))
		if sandboxStateIs(c.State, "Available") {
			avail = append(avail, c.Name)
		}
	}
	sort.Strings(cands)
	if needAvailable && len(avail) == 1 {
		return avail[0], nil
	}
	if !needAvailable && len(cands) == 1 {
		return strings.Fields(cands[0])[0], nil
	}
	if len(cands) == 0 {
		return "", errors.New("sandbox: no codespace found; pass codespace or set SANDBOX_GH_CODESPACE")
	}
	return "", fmt.Errorf("sandbox: codespace is ambiguous or not Available, pass codespace explicitly; candidates: %s", strings.Join(cands, ", "))
}

func sandboxCodespaceTools(s *Server) []tool {
	dry := pBool("Defaults true; false executes.")
	return []tool{
		{
			Name: "sandbox_codespaces",
			Desc: "List GitHub codespaces visible to the host's gh login (gh cs list), returning count and codespaces " +
				"(name, state, repository, lastUsedAt). Optional state filter (case-insensitive, e.g. Available, Shutdown; " +
				"'stopped' is accepted as Shutdown). Read-only.",
			Schema: obj(map[string]any{"state": pStr("Optional state filter, e.g. Available or Shutdown.")}),
			Run:    s.toolSandboxCodespaces,
		},
		{
			Name: "sandbox_codespace_probe",
			Desc: "Check that a codespace accepts SSH (gh cs ssh -c NAME -- true). codespace is optional when exactly one " +
				"is configured or exactly one is Available; otherwise an error lists the candidates. Does not wake a " +
				"codespace that is not Available. Read-only.",
			Schema: obj(map[string]any{"codespace": pStr("Codespace name; optional when unambiguous.")}),
			Run:    s.toolSandboxCodespaceProbe,
		},
		{
			Name: "sandbox_codespace_exec",
			Desc: "Run a command in a codespace as an async sandbox job (gh cs ssh -c NAME -- \"cd CWD && COMMAND\"). " +
				"Arguments: codespace (optional when unambiguous), command (max 64 KiB, no NUL), cwd, timeout_seconds " +
				"(default 60, max 600), dry_run (default true). Returns the job with a bagua state; poll with " +
				"sandbox_status and sandbox_logs. Mutating: pass dry_run=false to execute; audited.",
			Schema: obj(map[string]any{
				"codespace":       pStr("Codespace name; optional when unambiguous."),
				"command":         pStr("Non-interactive command to run."),
				"cwd":             pStr("Optional working directory (quoted before use)."),
				"timeout_seconds": pInt("Execution timeout in seconds, 1-600 (default 60)."),
				"dry_run":         dry,
			}, "command"),
			Run: s.toolSandboxCodespaceExec,
		},
		{
			Name: "sandbox_codespace_stop",
			Desc: "Stop a codespace (gh cs stop -c NAME) and poll gh cs list until its state is Shutdown (bounded wait). " +
				"Mutating: dry_run defaults true; pass dry_run=false to stop; audited.",
			Schema: obj(map[string]any{
				"codespace": pStr("Codespace name."),
				"dry_run":   dry,
			}, "codespace"),
			Run: s.toolSandboxCodespaceStop,
		},
		{
			Name: "sandbox_codespace_delete",
			Desc: "Permanently delete a codespace (gh cs delete -c NAME -f). Refused unless confirm=true. Mutating: " +
				"dry_run defaults true; pass dry_run=false and confirm=true to delete; audited.",
			Schema: obj(map[string]any{
				"codespace": pStr("Codespace name."),
				"confirm":   pBool("Must be true; deletion is irreversible."),
				"dry_run":   dry,
			}, "codespace", "confirm"),
			Run: s.toolSandboxCodespaceDelete,
		},
	}
}

func (s *Server) toolSandboxCodespaces(args json.RawMessage) (any, error) {
	var a struct {
		State string `json:"state"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("sandbox_codespaces: %w", err)
	}
	list, err := s.ghList(context.Background())
	if err != nil {
		return nil, fmt.Errorf("sandbox_codespaces: %w", err)
	}
	want := strings.TrimSpace(a.State)
	if sandboxStateIs(want, "stopped") {
		want = "Shutdown"
	}
	rows := []sandboxCodespace{}
	for _, c := range list {
		if want == "" || sandboxStateIs(c.State, want) {
			rows = append(rows, c)
		}
	}
	return map[string]any{"count": len(rows), "codespaces": rows}, nil
}

func (s *Server) toolSandboxCodespaceProbe(args json.RawMessage) (any, error) {
	var a struct {
		Codespace string `json:"codespace"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("sandbox_codespace_probe: %w", err)
	}
	name, err := s.resolveCodespace(a.Codespace, true)
	if err != nil {
		return nil, fmt.Errorf("sandbox_codespace_probe: %w", err)
	}
	// ssh would start a stopped codespace; probe only Available ones.
	if list, lerr := s.ghList(context.Background()); lerr == nil {
		for _, c := range list {
			if c.Name == name && !sandboxStateIs(c.State, "Available") {
				return map[string]any{"ok": false, "codespace": name, "reachable": false, "state": c.State,
					"detail": "codespace is not Available; probe skipped so it is not woken"}, nil
			}
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, stderr, code, runErr := runSandboxCmd(ctx, "gh", "cs", "ssh", "-c", name, "--", "true")
	ok := runErr == nil && code == 0
	detail := "ssh ok"
	if !ok {
		detail = redactPaneText(strings.TrimSpace(stderr))
		if detail == "" && runErr != nil {
			detail = redactPaneText(runErr.Error())
		}
	}
	return map[string]any{"ok": ok, "codespace": name, "reachable": ok, "exit_code": code, "detail": detail}, nil
}

func dryRunFlag(p *bool) bool { return p == nil || *p }

func (s *Server) toolSandboxCodespaceExec(args json.RawMessage) (any, error) {
	var a struct {
		Codespace string `json:"codespace"`
		Command   string `json:"command"`
		Cwd       string `json:"cwd"`
		TimeoutS  int    `json:"timeout_seconds"`
		DryRun    *bool  `json:"dry_run"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("sandbox_codespace_exec: %w", err)
	}
	if strings.TrimSpace(a.Command) == "" {
		return nil, errors.New("sandbox_codespace_exec: command is required")
	}
	if len(a.Command) > sandboxCodespaceCmdMax {
		return nil, errors.New("sandbox_codespace_exec: command is too long (max 64 KiB)")
	}
	if strings.ContainsRune(a.Command, 0) {
		return nil, errors.New("sandbox_codespace_exec: command must not contain NUL")
	}
	if a.Cwd != "" && (len(a.Cwd) > 1024 || !sandboxCwdRe.MatchString(a.Cwd)) {
		return nil, errors.New("sandbox_codespace_exec: cwd contains control characters or is too long")
	}
	timeoutS := a.TimeoutS
	if timeoutS <= 0 {
		timeoutS = 60
	}
	if timeoutS > 600 {
		timeoutS = 600
	}
	name, err := s.resolveCodespace(a.Codespace, true)
	if err != nil {
		return nil, fmt.Errorf("sandbox_codespace_exec: %w", err)
	}
	full := a.Command
	if a.Cwd != "" {
		full = "cd -- " + shellQuote(a.Cwd) + " && " + a.Command
	}
	hash := sandboxCmdHash(a.Command)
	h := sandboxHost{Name: name, Transport: "gh-codespace", Codespace: name}
	if dryRunFlag(a.DryRun) {
		s.appendSandboxAudit(sandboxAuditRecord{TS: time.Now().UTC().Format(time.RFC3339Nano), Host: name, CmdHash: hash, DryRun: true, Action: "codespace_exec"})
		return map[string]any{
			"ok": true, "dry_run": true, "codespace": name, "cmd_hash": hash,
			"would_run": map[string]any{"codespace": name, "cwd": a.Cwd, "timeout_seconds": timeoutS},
			"note":      "nothing was run",
		}, nil
	}
	job := s.startSandboxJob(h, full, hash, timeoutS)
	s.sandboxManager().mu.Lock()
	status, exit := job.Status, job.ExitCode
	s.sandboxManager().mu.Unlock()
	return map[string]any{
		"ok": true, "dry_run": false, "codespace": name, "job_id": job.ID, "status": status,
		"transport": job.Transport, "cmd_hash": hash, "timeout_seconds": timeoutS,
		"bagua": sandboxBagua(status, exit),
		"note":  "poll with sandbox_status / sandbox_logs",
	}, nil
}

func (s *Server) toolSandboxCodespaceStop(args json.RawMessage) (any, error) {
	var a struct {
		Codespace string `json:"codespace"`
		DryRun    *bool  `json:"dry_run"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("sandbox_codespace_stop: %w", err)
	}
	if strings.TrimSpace(a.Codespace) == "" {
		return nil, errors.New("sandbox_codespace_stop: codespace is required")
	}
	name, err := s.resolveCodespace(a.Codespace, false)
	if err != nil {
		return nil, fmt.Errorf("sandbox_codespace_stop: %w", err)
	}
	hash := sandboxCmdHash("gh cs stop -c " + name)
	if dryRunFlag(a.DryRun) {
		s.appendSandboxAudit(sandboxAuditRecord{TS: time.Now().UTC().Format(time.RFC3339Nano), Host: name, CmdHash: hash, DryRun: true, Action: "codespace_stop"})
		return map[string]any{"ok": true, "dry_run": true, "codespace": name, "would_run": "gh cs stop -c " + name, "note": "nothing was stopped"}, nil
	}
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), sandboxStopMaxWait+30*time.Second)
	defer cancel()
	_, stderr, code, runErr := runSandboxCmd(ctx, "gh", "cs", "stop", "-c", name)
	exit := code
	finish := func() {
		s.appendSandboxAudit(sandboxAuditRecord{TS: time.Now().UTC().Format(time.RFC3339Nano), Host: name, CmdHash: hash, ExitCode: &exit, DurationMs: time.Since(start).Milliseconds(), Action: "codespace_stop"})
	}
	if runErr != nil || code != 0 {
		finish()
		return nil, fmt.Errorf("sandbox_codespace_stop: gh cs stop failed (exit %d): %s", code, redactPaneText(strings.TrimSpace(stderr)))
	}
	deadline := time.Now().Add(sandboxStopMaxWait)
	state := ""
	for {
		list, lerr := s.ghList(ctx)
		if lerr == nil {
			state = ""
			for _, c := range list {
				if c.Name == name {
					state = c.State
				}
			}
			if sandboxStateIs(state, "Shutdown") {
				break
			}
		}
		if time.Now().Add(sandboxStopInterval).After(deadline) {
			break
		}
		time.Sleep(sandboxStopInterval)
	}
	finish()
	done := sandboxStateIs(state, "Shutdown")
	res := map[string]any{"ok": done, "dry_run": false, "codespace": name, "state": state, "shutdown": done, "waited_ms": time.Since(start).Milliseconds()}
	if !done {
		res["note"] = "stop requested but state did not reach Shutdown within the wait bound"
	}
	return res, nil
}

func (s *Server) toolSandboxCodespaceDelete(args json.RawMessage) (any, error) {
	var a struct {
		Codespace string `json:"codespace"`
		Confirm   *bool  `json:"confirm"`
		DryRun    *bool  `json:"dry_run"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("sandbox_codespace_delete: %w", err)
	}
	if strings.TrimSpace(a.Codespace) == "" {
		return nil, errors.New("sandbox_codespace_delete: codespace is required")
	}
	if a.Confirm == nil || !*a.Confirm {
		return nil, errors.New("sandbox_codespace_delete: refused: confirm must be true to delete a codespace")
	}
	name, err := s.resolveCodespace(a.Codespace, false)
	if err != nil {
		return nil, fmt.Errorf("sandbox_codespace_delete: %w", err)
	}
	hash := sandboxCmdHash("gh cs delete -c " + name)
	if dryRunFlag(a.DryRun) {
		s.appendSandboxAudit(sandboxAuditRecord{TS: time.Now().UTC().Format(time.RFC3339Nano), Host: name, CmdHash: hash, DryRun: true, Action: "codespace_delete"})
		return map[string]any{"ok": true, "dry_run": true, "codespace": name, "would_run": "gh cs delete -c " + name + " -f", "note": "nothing was deleted"}, nil
	}
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	_, stderr, code, runErr := runSandboxCmd(ctx, "gh", "cs", "delete", "-c", name, "-f")
	exit := code
	s.appendSandboxAudit(sandboxAuditRecord{TS: time.Now().UTC().Format(time.RFC3339Nano), Host: name, CmdHash: hash, ExitCode: &exit, DurationMs: time.Since(start).Milliseconds(), Action: "codespace_delete"})
	if runErr != nil || code != 0 {
		return nil, fmt.Errorf("sandbox_codespace_delete: gh cs delete failed (exit %d): %s", code, redactPaneText(strings.TrimSpace(stderr)))
	}
	return map[string]any{"ok": true, "dry_run": false, "codespace": name, "deleted": true}, nil
}
