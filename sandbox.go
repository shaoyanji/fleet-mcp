package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ---- sandbox toolset ------------------------------------------------------

// The sandbox allowlist is configuration, never baked into the binary: set
// SANDBOX_HOSTS to a comma-separated list of host[:port] entries. A host whose
// name equals SANDBOX_HTTP_HOST is reached through the local HTTP runner
// (SANDBOX_HTTP_URL); every other host is an SSH offload host. An optional
// codespace host joins when SANDBOX_GH_CODESPACE is configured.

type sandboxHost struct {
	Name      string
	Transport string // http | ssh | gh-codespace
	Port      int
	Codespace string // gh-codespace only: the real codespace name
}

var (
	sandboxHostRe   = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{0,62}$`)
	sandboxCwdRe    = regexp.MustCompile(`^[^\x00-\x1f\x7f]{0,1000}$`)
	sandboxRunnerMu sync.Mutex
)

// sandboxHosts resolves the allowlist from config (SANDBOX_HOSTS) or defaults.
func (s *Server) sandboxHosts() ([]sandboxHost, error) {
	raw := []string{}
	httpHost := ""
	var codespaces []string
	if s.cfg != nil {
		raw = s.cfg.SandboxHosts
		httpHost = strings.ToLower(strings.TrimSpace(s.cfg.SandboxHTTPHost))
	}
	codespaces, err := s.sandboxConfiguredCodespaces()
	if err != nil {
		return nil, err
	}
	single := len(codespaces) == 1
	seen := map[string]bool{}
	out := []sandboxHost{}
	for _, item := range raw {
		item = strings.ToLower(strings.TrimSpace(item))
		if item == "" {
			continue
		}
		name, portStr, hasPort := item, "", false
		if i := strings.LastIndex(item, ":"); i >= 0 {
			name, portStr, hasPort = item[:i], item[i+1:], true
		}
		if !sandboxHostRe.MatchString(name) || strings.Contains(name, "..") {
			return nil, fmt.Errorf("sandbox: invalid host name %q in SANDBOX_HOSTS", item)
		}
		if seen[name] {
			continue
		}
		seen[name] = true
		h := sandboxHost{Name: name, Transport: "ssh", Port: 22}
		if httpHost != "" && name == httpHost {
			h.Transport = "http"
			h.Port = 0
		} else if name == "gh" && len(codespaces) > 0 {
			if !single {
				// several codespaces: "gh" expands into one row per codespace below
				seen[name] = true
				continue
			}
			h.Transport = "gh-codespace"
			h.Codespace = codespaces[0]
		}
		if hasPort {
			p, err := strconv.Atoi(portStr)
			if err != nil || p < 1 || p > 65535 {
				return nil, fmt.Errorf("sandbox: invalid port in SANDBOX_HOSTS entry %q", item)
			}
			h.Port = p
		}
		out = append(out, h)
	}
	if single && !seen["gh"] {
		out = append(out, sandboxHost{Name: "gh", Transport: "gh-codespace", Codespace: codespaces[0]})
	} else if !single {
		for _, cs := range codespaces {
			n := strings.ToLower(cs)
			if !sandboxHostRe.MatchString(n) || seen[n] {
				if seen[n] {
					continue
				}
				return nil, fmt.Errorf("sandbox: SANDBOX_GH_CODESPACE name %q cannot be used as a host name", cs)
			}
			seen[n] = true
			out = append(out, sandboxHost{Name: n, Transport: "gh-codespace", Codespace: cs})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (s *Server) sandboxHost(name string) (sandboxHost, error) {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" {
		return sandboxHost{}, errors.New("sandbox: host is required")
	}
	if !sandboxHostRe.MatchString(name) || strings.Contains(name, "..") {
		return sandboxHost{}, fmt.Errorf("sandbox: invalid host name %q", name)
	}
	hosts, err := s.sandboxHosts()
	if err != nil {
		return sandboxHost{}, err
	}
	for _, h := range hosts {
		if h.Name == name {
			return h, nil
		}
	}
	if len(hosts) == 0 {
		return sandboxHost{}, errors.New("sandbox: no hosts configured — set SANDBOX_HOSTS to a comma-separated host[:port] list")
	}
	names := make([]string, 0, len(hosts))
	for _, h := range hosts {
		names = append(names, h.Name)
	}
	return sandboxHost{}, fmt.Errorf("sandbox: host %q is not in the allowlist (configured: %s)", name, strings.Join(names, ", "))
}

func (s *Server) sandboxHTTPBase() string {
	if s.cfg != nil && strings.TrimSpace(s.cfg.SandboxHTTPURL) != "" {
		return strings.TrimRight(strings.TrimSpace(s.cfg.SandboxHTTPURL), "/")
	}
	return "http://127.0.0.1:8467"
}

func (s *Server) sandboxHTTPToken() string {
	if s.cfg != nil && strings.TrimSpace(s.cfg.SandboxHTTPToken) != "" {
		return strings.TrimSpace(s.cfg.SandboxHTTPToken)
	}
	return ""
}

func (s *Server) sandboxAuditPath() string {
	if s.cfg != nil && strings.TrimSpace(s.cfg.SandboxAuditLog) != "" {
		return expandHome(strings.TrimSpace(s.cfg.SandboxAuditLog))
	}
	return expandHome("~/.local/state/fleet-mcp/sandbox-audit.jsonl")
}

func sandboxCmdHash(cmd string) string {
	sum := sha256.Sum256([]byte(cmd))
	return hex.EncodeToString(sum[:])
}

func shellQuote(v string) string {
	return "'" + strings.ReplaceAll(v, "'", `'\''`) + "'"
}

// ---- job manager ----------------------------------------------------------

type sandboxJob struct {
	ID         string
	Host       string
	Transport  string
	CmdHash    string
	StartedAt  time.Time
	Done       chan struct{}
	Status     string
	ExitCode   *int
	Stdout     string
	Stderr     string
	DurationMs int64
	cancel     context.CancelFunc
}

type sandboxManager struct {
	mu   sync.Mutex
	jobs map[string]*sandboxJob
}

func (s *Server) sandboxManager() *sandboxManager {
	s.sbOnce.Do(func() { s.sb = &sandboxManager{jobs: map[string]*sandboxJob{}} })
	return s.sb
}

func (m *sandboxManager) add(j *sandboxJob) {
	m.mu.Lock()
	m.jobs[j.ID] = j
	m.mu.Unlock()
}

func (m *sandboxManager) get(id string) (*sandboxJob, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	j, ok := m.jobs[id]
	return j, ok
}

func newSandboxJobID() string {
	raw := make([]byte, 8)
	if _, err := rand.Read(raw); err == nil {
		return "sb-" + hex.EncodeToString(raw)
	}
	return fmt.Sprintf("sb-%d", time.Now().UnixNano())
}

type sandboxAuditRecord struct {
	TS         string `json:"ts"`
	Host       string `json:"host"`
	CmdHash    string `json:"cmd_hash"`
	ExitCode   *int   `json:"exit_code"`
	DurationMs int64  `json:"duration_ms"`
	DryRun     bool   `json:"dry_run,omitempty"`
	Action     string `json:"action,omitempty"`
}

func (s *Server) appendSandboxAudit(rec sandboxAuditRecord) {
	path := s.sandboxAuditPath()
	if path == "" {
		return
	}
	b, err := json.Marshal(rec)
	if err != nil {
		return
	}
	sandboxRunnerMu.Lock()
	defer sandboxRunnerMu.Unlock()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write(append(b, '\n'))
}

// ---- transports -----------------------------------------------------------

func defaultSandboxSSH(ctx context.Context, h sandboxHost, command string) (string, string, int, error) {
	args := []string{
		"-o", "BatchMode=yes",
		"-o", "ConnectTimeout=10",
		"-o", "ForwardAgent=no",
		"-o", "ClearAllForwardings=yes",
	}
	if h.Port > 0 {
		args = append(args, "-p", strconv.Itoa(h.Port))
	}
	args = append(args, h.Name, command)
	return runSandboxCmd(ctx, "ssh", args...)
}

func defaultSandboxGH(ctx context.Context, codespace, command string) (string, string, int, error) {
	args := []string{"cs", "ssh", "-c", codespace, "--", command}
	return runSandboxCmd(ctx, "gh", args...)
}

func runSandboxCmd(ctx context.Context, name string, args ...string) (string, string, int, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	code := 0
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			code = ee.ExitCode()
		} else {
			code = 127
		}
	}
	return stdout.String(), stderr.String(), code, err
}

func (s *Server) sandboxHTTPExec(ctx context.Context, host, command string) (string, string, int, error) {
	token := s.sandboxHTTPToken()
	if token != "" {
		registerSecret(token)
	}
	body, _ := json.Marshal(map[string]any{"command": command})
	base := s.sandboxHTTPBase()
	target := base + "/api/machines/" + url.PathEscape(host) + "/exec"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return "", "", 127, fmt.Errorf("runner: %s", redactPaneText(err.Error()))
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	client := &http.Client{}
	resp, err := client.Do(req)
	if err != nil {
		return "", "", 127, fmt.Errorf("runner: %s", redactPaneText(err.Error()))
	}
	defer resp.Body.Close()
	raw, rerr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if rerr != nil {
		return "", "", 127, fmt.Errorf("runner: read: %s", redactPaneText(rerr.Error()))
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		snippet := strings.TrimSpace(string(raw))
		if len(snippet) > 300 {
			snippet = snippet[:300] + "…"
		}
		return "", "", 127, fmt.Errorf("runner: POST exec → %d %s", resp.StatusCode, redactPaneText(snippet))
	}
	var out struct {
		Stdout   string `json:"stdout"`
		Stderr   string `json:"stderr"`
		ExitCode int    `json:"exitCode"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", "", 127, fmt.Errorf("runner: decode exec: %s", redactPaneText(err.Error()))
	}
	return out.Stdout, out.Stderr, out.ExitCode, nil
}

func (s *Server) runSandboxTransport(ctx context.Context, h sandboxHost, command string) (string, string, int, error) {
	switch h.Transport {
	case "http":
		return s.sandboxHTTPExec(ctx, h.Name, command)
	case "gh-codespace":
		gh := h.Codespace
		if gh == "" {
			return "", "", 127, errors.New("sandbox: SANDBOX_GH_CODESPACE is not configured")
		}
		if s.sandboxGH != nil {
			return s.sandboxGH(ctx, gh, command)
		}
		return defaultSandboxGH(ctx, gh, command)
	default:
		if s.sandboxSSH != nil {
			return s.sandboxSSH(ctx, h, command)
		}
		return defaultSandboxSSH(ctx, h, command)
	}
}

func (s *Server) sandboxReachable(ctx context.Context, h sandboxHost) (bool, string) {
	if s.sandboxReach != nil {
		return s.sandboxReach(ctx, h)
	}
	switch h.Transport {
	case "http":
		client := &http.Client{Timeout: 4 * time.Second}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.sandboxHTTPBase()+"/api/health", nil)
		if err != nil {
			return false, redactPaneText(err.Error())
		}
		resp, err := client.Do(req)
		if err != nil {
			return false, redactPaneText(err.Error())
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		if resp.StatusCode >= 200 && resp.StatusCode <= 299 {
			return true, "http ok"
		}
		return false, fmt.Sprintf("http %d", resp.StatusCode)
	case "gh-codespace":
		if h.Codespace == "" {
			return false, "codespace not configured"
		}
		_, _, code, err := s.runSandboxTransport(ctx, h, "true")
		if err != nil || code != 0 {
			if err != nil {
				return false, redactPaneText(err.Error())
			}
			return false, fmt.Sprintf("exit %d", code)
		}
		return true, "ssh ok"
	default:
		// Probe the SSH port without running a remote command on the host.
		addr := net.JoinHostPort(h.Name, strconv.Itoa(h.Port))
		d := net.Dialer{Timeout: 3 * time.Second}
		conn, err := d.DialContext(ctx, "tcp", addr)
		if err != nil {
			return false, redactPaneText(err.Error())
		}
		_ = conn.Close()
		return true, "tcp ok"
	}
}

// ---- tools ----------------------------------------------------------------

func sandboxTools(s *Server) []tool {
	return append([]tool{
		{
			Name: "sandbox_hosts",
			Desc: "List the allowlisted sandbox offload hosts configured through SANDBOX_HOSTS (a local runner host, " +
				"SSH offload hosts, and an optional codespace when configured), with each host's transport type and " +
				"reachability. Read-only; probes only and never wakes or changes a host.",
			Schema: obj(map[string]any{}),
			Run:    s.toolSandboxHosts,
		},
		{
			Name: "sandbox_exec",
			Desc: "Run a non-interactive command on one allowlisted sandbox offload host (host from sandbox_hosts). " +
				"Arguments: host, cmd, optional cwd, timeout_s (default 60, max 600), wait_s (default 15; returns " +
				"inline redacted output when finished, else a job_id) and dry_run (default true). Commands route " +
				"through the configured transport (local runner HTTP API or allowlisted SSH). Mutating: pass " +
				"dry_run=false to execute; every call appends an audit record.",
			Schema: obj(map[string]any{
				"host":      pStr("Allowlisted offload host from sandbox_hosts."),
				"cmd":       pStr("Non-interactive command to run on the host."),
				"cwd":       pStr("Optional working directory (quoted before use)."),
				"timeout_s": pInt("Execution timeout in seconds, 1-600 (default 60)."),
				"wait_s":    pInt("Seconds to wait for inline output before returning a job_id (default 15)."),
				"dry_run":   pBool("Defaults true; false executes the command."),
			}, "host", "cmd"),
			Run: s.toolSandboxExec,
		},
		{
			Name: "sandbox_status",
			Desc: "State of one sandbox job: job_id, host, transport, status (running|succeeded|failed|timed_out|cancelled), " +
				"exit_code, elapsed_ms. Read-only.",
			Schema: obj(map[string]any{
				"job_id": pStr("Job id returned by sandbox_exec."),
			}, "job_id"),
			Run: s.toolSandboxStatus,
		},
		{
			Name: "sandbox_logs",
			Desc: "Bounded tail of a sandbox job's stdout and stderr (16 KiB combined cap), passed through the secret " +
				"redactor. Read-only.",
			Schema: obj(map[string]any{
				"job_id": pStr("Job id returned by sandbox_exec."),
			}, "job_id"),
			Run: s.toolSandboxLogs,
		},
		{
			Name: "sandbox_cancel",
			Desc: "Cancel a running sandbox job cleanly by job_id. Mutating: dry_run defaults true; pass dry_run=false " +
				"to cancel (already-finished jobs report their final status).",
			Schema: obj(map[string]any{
				"job_id":  pStr("Job id returned by sandbox_exec."),
				"dry_run": pBool("Defaults true; false cancels the job."),
			}, "job_id"),
			Run: s.toolSandboxCancel,
		},
	}, sandboxCodespaceTools(s)...)
}

func (s *Server) toolSandboxHosts(args json.RawMessage) (any, error) {
	if err := decodeArgs(args, &struct{}{}); err != nil {
		return nil, fmt.Errorf("sandbox_hosts: %w", err)
	}
	hosts, err := s.sandboxHosts()
	if err != nil {
		return nil, err
	}
	type result struct {
		idx       int
		reachable bool
		detail    string
	}
	ch := make(chan result, len(hosts))
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	for i := range hosts {
		go func(i int) {
			ok, detail := s.sandboxReachable(ctx, hosts[i])
			ch <- result{idx: i, reachable: ok, detail: detail}
		}(i)
	}
	status := make([]result, len(hosts))
	for range hosts {
		r := <-ch
		status[r.idx] = r
	}
	rows := make([]map[string]any, 0, len(hosts))
	for i, h := range hosts {
		rows = append(rows, map[string]any{
			"name":      h.Name,
			"transport": h.Transport,
			"reachable": status[i].reachable,
			"detail":    redactPaneText(status[i].detail),
		})
	}
	out := map[string]any{
		"count":  len(rows),
		"hosts":  rows,
		"source": "SANDBOX_HOSTS",
	}
	if len(rows) == 0 {
		out["note"] = "no sandbox hosts configured — set SANDBOX_HOSTS to a comma-separated host[:port] list"
	}
	return out, nil
}

func (s *Server) toolSandboxExec(args json.RawMessage) (any, error) {
	var a struct {
		Host     string `json:"host"`
		Cmd      string `json:"cmd"`
		Cwd      string `json:"cwd"`
		TimeoutS int    `json:"timeout_s"`
		WaitS    int    `json:"wait_s"`
		DryRun   *bool  `json:"dry_run"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("sandbox_exec: %w", err)
	}
	h, err := s.sandboxHost(a.Host)
	if err != nil {
		return nil, err
	}
	cmd := a.Cmd
	if strings.TrimSpace(cmd) == "" {
		return nil, errors.New("sandbox_exec: cmd is required")
	}
	if len(cmd) > 64<<10 {
		return nil, errors.New("sandbox_exec: cmd is too long (max 64 KiB)")
	}
	cwd := a.Cwd
	if cwd != "" {
		if len(cwd) > 1024 || !sandboxCwdRe.MatchString(cwd) {
			return nil, errors.New("sandbox_exec: cwd contains control characters or is too long")
		}
	}
	timeoutS := a.TimeoutS
	if timeoutS <= 0 {
		timeoutS = 60
	}
	if timeoutS > 600 {
		timeoutS = 600
	}
	waitS := a.WaitS
	if waitS <= 0 {
		waitS = 15
	}
	dryRun := true
	if a.DryRun != nil {
		dryRun = *a.DryRun
	}
	cmdHash := sandboxCmdHash(cmd)
	fullCmd := cmd
	if cwd != "" {
		fullCmd = "cd -- " + shellQuote(cwd) + " && " + cmd
	}
	plan := map[string]any{
		"host":      h.Name,
		"transport": h.Transport,
		"cmd_hash":  cmdHash,
		"cwd":       cwd,
		"timeout_s": timeoutS,
		"wait_s":    waitS,
	}
	if dryRun {
		s.appendSandboxAudit(sandboxAuditRecord{
			TS: time.Now().UTC().Format(time.RFC3339Nano), Host: h.Name, CmdHash: cmdHash, ExitCode: nil, DurationMs: 0, DryRun: true,
		})
		return map[string]any{
			"ok":        true,
			"dry_run":   true,
			"host":      h.Name,
			"transport": h.Transport,
			"would_run": plan,
			"cmd_hash":  cmdHash,
			"note":      "nothing was run",
		}, nil
	}

	job := s.startSandboxJob(h, fullCmd, cmdHash, timeoutS)

	timer := time.NewTimer(time.Duration(waitS) * time.Second)
	defer timer.Stop()
	select {
	case <-job.Done:
		return s.sandboxInlineResult(job), nil
	case <-timer.C:
		return map[string]any{
			"ok":        true,
			"dry_run":   false,
			"done":      false,
			"status":    "running",
			"job_id":    job.ID,
			"host":      h.Name,
			"transport": h.Transport,
			"cmd_hash":  cmdHash,
			"wait_s":    waitS,
		}, nil
	}
}

// startSandboxJob runs fullCmd on h in the background and registers the job.
func (s *Server) startSandboxJob(h sandboxHost, fullCmd, cmdHash string, timeoutS int) *sandboxJob {
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(timeoutS)*time.Second)
	job := &sandboxJob{
		ID:        newSandboxJobID(),
		Host:      h.Name,
		Transport: h.Transport,
		CmdHash:   cmdHash,
		StartedAt: time.Now(),
		Done:      make(chan struct{}),
		Status:    "running",
		cancel:    cancel,
	}
	s.sandboxManager().add(job)
	go func() {
		defer close(job.Done)
		stdout, stderr, code, runErr := s.runSandboxTransport(ctx, h, fullCmd)
		dur := time.Since(job.StartedAt).Milliseconds()
		status := "succeeded"
		exit := code
		switch {
		case runErr != nil && errors.Is(ctx.Err(), context.DeadlineExceeded):
			status = "timed_out"
			exit = 124
		case runErr != nil && errors.Is(ctx.Err(), context.Canceled):
			status = "cancelled"
			exit = 130
		case runErr != nil:
			status = "failed"
			if exit == 0 {
				exit = 127
			}
		case code != 0:
			status = "failed"
		}
		s.sandboxManager().mu.Lock()
		job.Status = status
		job.ExitCode = &exit
		job.Stdout = stdout
		job.Stderr = stderr
		job.DurationMs = dur
		s.sandboxManager().mu.Unlock()
		s.appendSandboxAudit(sandboxAuditRecord{
			TS: time.Now().UTC().Format(time.RFC3339Nano), Host: h.Name, CmdHash: cmdHash, ExitCode: &exit, DurationMs: dur,
		})
		cancel()
	}()
	return job
}

func (s *Server) sandboxInlineResult(job *sandboxJob) map[string]any {
	s.sandboxManager().mu.Lock()
	status := job.Status
	exit := job.ExitCode
	dur := job.DurationMs
	stdout := job.Stdout
	stderr := job.Stderr
	s.sandboxManager().mu.Unlock()
	outTail, outCut := sandboxTail(stdout, 8<<10)
	errTail, errCut := sandboxTail(stderr, 8<<10)
	res := map[string]any{
		"ok":         status == "succeeded",
		"dry_run":    false,
		"done":       true,
		"job_id":     job.ID,
		"status":     status,
		"host":       job.Host,
		"transport":  job.Transport,
		"cmd_hash":   job.CmdHash,
		"elapsed_ms": dur,
		"stdout":     outTail,
		"stderr":     errTail,
		"truncated":  outCut || errCut,
		"exit_code":  nil,
	}
	if exit != nil {
		res["exit_code"] = *exit
	}
	return res
}

// sandboxTail keeps the last max bytes of redacted output on a rune boundary.
func sandboxTail(s string, max int) (string, bool) {
	s = redactPaneText(s)
	if len(s) <= max {
		return s, false
	}
	cut := len(s) - max
	for cut < len(s) && (s[cut]&0xC0) == 0x80 {
		cut++
	}
	return "…" + s[cut:], true
}

func (s *Server) toolSandboxStatus(args json.RawMessage) (any, error) {
	var a struct {
		JobID string `json:"job_id"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("sandbox_status: %w", err)
	}
	id := strings.TrimSpace(a.JobID)
	if id == "" {
		return nil, errors.New("sandbox_status: job_id is required")
	}
	job, ok := s.sandboxManager().get(id)
	if !ok {
		return nil, fmt.Errorf("sandbox_status: unknown job_id %q", id)
	}
	s.sandboxManager().mu.Lock()
	defer s.sandboxManager().mu.Unlock()
	elapsed := job.DurationMs
	if job.Status == "running" {
		elapsed = time.Since(job.StartedAt).Milliseconds()
	}
	out := map[string]any{
		"job_id":     job.ID,
		"host":       job.Host,
		"transport":  job.Transport,
		"status":     job.Status,
		"elapsed_ms": elapsed,
		"cmd_hash":   job.CmdHash,
		"started_at": job.StartedAt.UTC().Format(time.RFC3339),
		"bagua":      sandboxBagua(job.Status, job.ExitCode),
	}
	if job.ExitCode != nil {
		out["exit_code"] = *job.ExitCode
	} else {
		out["exit_code"] = nil
	}
	return out, nil
}

func (s *Server) toolSandboxLogs(args json.RawMessage) (any, error) {
	var a struct {
		JobID string `json:"job_id"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("sandbox_logs: %w", err)
	}
	id := strings.TrimSpace(a.JobID)
	if id == "" {
		return nil, errors.New("sandbox_logs: job_id is required")
	}
	job, ok := s.sandboxManager().get(id)
	if !ok {
		return nil, fmt.Errorf("sandbox_logs: unknown job_id %q", id)
	}
	s.sandboxManager().mu.Lock()
	stdout, stderr, status := job.Stdout, job.Stderr, job.Status
	s.sandboxManager().mu.Unlock()
	outTail, outCut := sandboxTail(stdout, 8<<10)
	errTail, errCut := sandboxTail(stderr, 8<<10)
	return map[string]any{
		"job_id":       job.ID,
		"status":       status,
		"stdout":       outTail,
		"stderr":       errTail,
		"truncated":    outCut || errCut,
		"max_bytes":    16 << 10,
		"stdout_bytes": len(stdout),
		"stderr_bytes": len(stderr),
	}, nil
}

func (s *Server) toolSandboxCancel(args json.RawMessage) (any, error) {
	var a struct {
		JobID  string `json:"job_id"`
		DryRun *bool  `json:"dry_run"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("sandbox_cancel: %w", err)
	}
	id := strings.TrimSpace(a.JobID)
	if id == "" {
		return nil, errors.New("sandbox_cancel: job_id is required")
	}
	job, ok := s.sandboxManager().get(id)
	if !ok {
		return nil, fmt.Errorf("sandbox_cancel: unknown job_id %q", id)
	}
	dryRun := true
	if a.DryRun != nil {
		dryRun = *a.DryRun
	}
	s.sandboxManager().mu.Lock()
	status := job.Status
	s.sandboxManager().mu.Unlock()
	if dryRun {
		return map[string]any{
			"ok": true, "dry_run": true, "job_id": id, "status": status,
			"would_cancel": status == "running", "note": "nothing was cancelled",
		}, nil
	}
	if status != "running" {
		return map[string]any{
			"ok": true, "dry_run": false, "job_id": id, "status": status,
			"cancelled": false, "note": "job already finished",
		}, nil
	}
	job.cancel()
	select {
	case <-job.Done:
	case <-time.After(2 * time.Second):
	}
	s.sandboxManager().mu.Lock()
	final := job.Status
	exit := job.ExitCode
	dur := job.DurationMs
	s.sandboxManager().mu.Unlock()
	res := map[string]any{
		"ok": true, "dry_run": false, "job_id": id, "status": final,
		"cancelled": final == "cancelled", "elapsed_ms": dur,
	}
	if exit != nil {
		res["exit_code"] = *exit
	}
	return res, nil
}
