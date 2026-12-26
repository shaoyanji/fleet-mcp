package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func sandboxServer(t *testing.T) *Server {
	t.Helper()
	s := serverWith(t, "", "", "", "", "")
	s.cfg.SandboxHosts = []string{"host-a", "host-b:2222", "runner"}
	s.cfg.SandboxAuditLog = filepath.Join(t.TempDir(), "sandbox-audit.jsonl")
	s.cfg.SandboxHTTPHost = "runner"
	s.cfg.SandboxHTTPURL = "http://127.0.0.1:1"
	s.cfg.SandboxHTTPToken = "runner-admin-secret-token"
	return s
}

func TestSandboxToolsetRegisteredAndReadonly(t *testing.T) {
	all := &Server{cfg: &Config{Toolsets: []string{"sandbox"}}}
	names := map[string]bool{}
	for _, tl := range all.toolList() {
		names[tl.Name] = true
		if toolsetOf(tl.Name) != "sandbox" {
			t.Errorf("tool %s toolset = %s", tl.Name, toolsetOf(tl.Name))
		}
	}
	for _, want := range []string{"sandbox_hosts", "sandbox_exec", "sandbox_status", "sandbox_logs", "sandbox_cancel"} {
		if !names[want] {
			t.Errorf("sandbox toolset missing %s", want)
		}
	}
	if len(names) != 10 {
		t.Errorf("sandbox toolset = %d tools, want 10", len(names))
	}
	if !mutatingTools["sandbox_exec"] || !mutatingTools["sandbox_cancel"] {
		t.Error("sandbox_exec and sandbox_cancel must be mutating")
	}
	if mutatingTools["sandbox_hosts"] || mutatingTools["sandbox_status"] || mutatingTools["sandbox_logs"] {
		t.Error("read-only sandbox tools must not be mutating")
	}
	ro := &Server{cfg: &Config{Toolsets: []string{"sandbox"}, ReadOnly: true}}
	if n := len(ro.toolList()); n != 5 {
		t.Errorf("read-only sandbox = %d tools, want 5", n)
	}
	for _, tl := range ro.toolList() {
		if tl.Name == "sandbox_exec" || tl.Name == "sandbox_cancel" {
			t.Errorf("read-only mode exposed %s", tl.Name)
		}
	}
}

func TestSandboxHostAllowlistRefusal(t *testing.T) {
	s := sandboxServer(t)
	_, isErr, msg := callTool(t, s, "sandbox_exec", map[string]any{
		"host": "not-allowlisted", "cmd": "echo hi", "dry_run": false,
	})
	if !isErr || !strings.Contains(msg, "not in the allowlist") {
		t.Fatalf("non-allowlisted host must be refused: isErr=%v msg=%s", isErr, msg)
	}
	// malformed host names are refused even before the allowlist check
	for _, bad := range []string{"../evil", "host;rm", "-oProxyCommand=x", "a..b"} {
		_, isErr, _ := callTool(t, s, "sandbox_exec", map[string]any{"host": bad, "cmd": "echo hi"})
		if !isErr {
			t.Errorf("invalid host %q was accepted", bad)
		}
	}
}

func TestSandboxHostsListing(t *testing.T) {
	s := sandboxServer(t)
	s.sandboxReach = func(ctx context.Context, h sandboxHost) (bool, string) {
		return h.Name == "host-a", "probe " + h.Name
	}
	out, isErr, msg := callTool(t, s, "sandbox_hosts", map[string]any{})
	if isErr {
		t.Fatalf("sandbox_hosts: %s", msg)
	}
	if out["count"].(float64) != 3 {
		t.Fatalf("count = %v", out["count"])
	}
	byName := map[string]map[string]any{}
	for _, raw := range out["hosts"].([]any) {
		row := raw.(map[string]any)
		byName[row["name"].(string)] = row
	}
	if byName["runner"]["transport"] != "http" {
		t.Errorf("runner transport = %v", byName["runner"]["transport"])
	}
	if byName["host-b"]["transport"] != "ssh" || byName["host-b"]["reachable"] != false {
		t.Errorf("host-b row = %v", byName["host-b"])
	}
	if byName["host-a"]["reachable"] != true {
		t.Errorf("host-a row = %v", byName["host-a"])
	}
}

func TestSandboxExecDryRunDefault(t *testing.T) {
	s := sandboxServer(t)
	called := false
	s.sandboxSSH = func(ctx context.Context, h sandboxHost, cmd string) (string, string, int, error) {
		called = true
		return "ran", "", 0, nil
	}
	out, isErr, msg := callTool(t, s, "sandbox_exec", map[string]any{"host": "host-a", "cmd": "echo hi"})
	if isErr {
		t.Fatalf("sandbox_exec dry_run: %s", msg)
	}
	if called {
		t.Fatal("dry_run=true must not call the transport")
	}
	if out["dry_run"] != true {
		t.Errorf("dry_run = %v, want true by default", out["dry_run"])
	}
	if _, ok := out["job_id"]; ok {
		t.Errorf("dry run must not create a job: %v", out)
	}
	// audit record appended with required fields
	raw, err := os.ReadFile(s.cfg.SandboxAuditLog)
	if err != nil {
		t.Fatalf("audit log: %v", err)
	}
	var rec map[string]any
	line := strings.TrimSpace(string(raw))
	if err := json.Unmarshal([]byte(line), &rec); err != nil {
		t.Fatalf("audit record: %v (%s)", err, line)
	}
	for _, k := range []string{"ts", "host", "cmd_hash", "exit_code", "duration_ms"} {
		if _, ok := rec[k]; !ok {
			t.Errorf("audit record missing %s: %v", k, rec)
		}
	}
	if rec["host"] != "host-a" {
		t.Errorf("audit host = %v", rec["host"])
	}
}

func TestSandboxExecSSHInlineAndRedaction(t *testing.T) {
	s := sandboxServer(t)
	var gotCmd, gotHost string
	var gotPort int
	s.sandboxSSH = func(ctx context.Context, h sandboxHost, cmd string) (string, string, int, error) {
		gotCmd, gotHost, gotPort = cmd, h.Name, h.Port
		return "token ghp_abcdefghijklmnopqrstuvwxyz0123456789\n", "warn", 0, nil
	}
	out, isErr, msg := callTool(t, s, "sandbox_exec", map[string]any{
		"host": "host-b", "cmd": "echo hi", "cwd": "/tmp/my dir", "dry_run": false, "wait_s": 5,
	})
	if isErr {
		t.Fatalf("sandbox_exec: %s", msg)
	}
	if out["done"] != true || out["status"] != "succeeded" || out["exit_code"].(float64) != 0 {
		t.Errorf("result = %v", out)
	}
	if gotHost != "host-b" || gotPort != 2222 {
		t.Errorf("transport host/port = %s/%d", gotHost, gotPort)
	}
	if gotCmd != "cd -- '/tmp/my dir' && echo hi" {
		t.Errorf("transport command = %q", gotCmd)
	}
	if strings.Contains(str(out, "stdout"), "ghp_abcdefghijklmnopqrstuvwxyz0123456789") {
		t.Errorf("stdout was not redacted: %v", out["stdout"])
	}
	if !strings.Contains(str(out, "stdout"), "<redacted-gh>") {
		t.Errorf("expected redaction marker, got %q", out["stdout"])
	}
}

func TestSandboxHTTPTransport(t *testing.T) {
	var gotPath, gotAuth, gotCmd string
	fake := newFake(t, map[string]func(w http.ResponseWriter, r *http.Request){
		"POST /api/machines/runner/exec": func(w http.ResponseWriter, r *http.Request) {
			gotPath = r.URL.Path
			gotAuth = r.Header.Get("Authorization")
			var body struct {
				Command string `json:"command"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			gotCmd = body.Command
			jsonOK(w, map[string]any{"stdout": "runner stdout\n", "stderr": "", "exitCode": 0})
		},
	})
	s := sandboxServer(t)
	s.cfg.SandboxHTTPURL = fake.srv.URL
	out, isErr, msg := callTool(t, s, "sandbox_exec", map[string]any{
		"host": "runner", "cmd": "uname -a", "dry_run": false, "wait_s": 5,
	})
	if isErr {
		t.Fatalf("sandbox_exec runner: %s", msg)
	}
	if out["done"] != true || out["status"] != "succeeded" {
		t.Errorf("result = %v", out)
	}
	if gotPath != "/api/machines/runner/exec" {
		t.Errorf("path = %q", gotPath)
	}
	if gotAuth != "Bearer runner-admin-secret-token" {
		t.Errorf("auth = %q", gotAuth)
	}
	if gotCmd != "uname -a" {
		t.Errorf("command = %q", gotCmd)
	}
	if !strings.Contains(str(out, "stdout"), "runner stdout") {
		t.Errorf("stdout = %v", out["stdout"])
	}
	if fake.auth[0] != "Bearer runner-admin-secret-token" {
		t.Errorf("recorded auth = %v", fake.auth)
	}
}

func TestSandboxJobRunningThenCancel(t *testing.T) {
	s := sandboxServer(t)
	started := make(chan struct{})
	s.sandboxSSH = func(ctx context.Context, h sandboxHost, cmd string) (string, string, int, error) {
		close(started)
		<-ctx.Done()
		return "", "", 0, ctx.Err()
	}
	out, isErr, msg := callTool(t, s, "sandbox_exec", map[string]any{
		"host": "host-a", "cmd": "sleep 999", "dry_run": false, "wait_s": 1,
	})
	if isErr {
		t.Fatalf("sandbox_exec: %s", msg)
	}
	if out["done"] != false || out["status"] != "running" {
		t.Fatalf("expected running job, got %v", out)
	}
	jobID := out["job_id"].(string)
	<-started

	st, isErr, msg := callTool(t, s, "sandbox_status", map[string]any{"job_id": jobID})
	if isErr {
		t.Fatalf("sandbox_status: %s", msg)
	}
	if st["status"] != "running" || st["host"] != "host-a" {
		t.Errorf("status = %v", st)
	}
	if st["exit_code"] != nil {
		t.Errorf("running exit_code = %v, want nil", st["exit_code"])
	}

	// cancel defaults to dry_run=true: job keeps running
	dr, isErr, msg := callTool(t, s, "sandbox_cancel", map[string]any{"job_id": jobID})
	if isErr {
		t.Fatalf("sandbox_cancel dry: %s", msg)
	}
	if dr["dry_run"] != true || dr["would_cancel"] != true {
		t.Errorf("dry cancel = %v", dr)
	}
	st, _, _ = callTool(t, s, "sandbox_status", map[string]any{"job_id": jobID})
	if st["status"] != "running" {
		t.Errorf("dry-run cancel changed status: %v", st["status"])
	}

	// real cancel
	dr, isErr, msg = callTool(t, s, "sandbox_cancel", map[string]any{"job_id": jobID, "dry_run": false})
	if isErr {
		t.Fatalf("sandbox_cancel: %s", msg)
	}
	if dr["cancelled"] != true || dr["status"] != "cancelled" {
		t.Errorf("cancel = %v", dr)
	}
	st, _, _ = callTool(t, s, "sandbox_status", map[string]any{"job_id": jobID})
	if st["status"] != "cancelled" || st["exit_code"].(float64) != 130 {
		t.Errorf("final status = %v", st)
	}
	// cancelling a finished job is a no-op
	again, _, _ := callTool(t, s, "sandbox_cancel", map[string]any{"job_id": jobID, "dry_run": false})
	if again["cancelled"] != false {
		t.Errorf("cancel finished = %v", again)
	}
}

func TestSandboxTimeout(t *testing.T) {
	s := sandboxServer(t)
	s.sandboxSSH = func(ctx context.Context, h sandboxHost, cmd string) (string, string, int, error) {
		<-ctx.Done()
		return "", "", 0, ctx.Err()
	}
	start := time.Now()
	out, isErr, msg := callTool(t, s, "sandbox_exec", map[string]any{
		"host": "host-a", "cmd": "sleep 999", "timeout_s": 1, "wait_s": 5, "dry_run": false,
	})
	if isErr {
		t.Fatalf("sandbox_exec timeout: %s", msg)
	}
	if out["done"] != true || out["status"] != "timed_out" || out["exit_code"].(float64) != 124 {
		t.Errorf("timeout result = %v", out)
	}
	if time.Since(start) > 4*time.Second {
		t.Errorf("timeout took too long: %v", time.Since(start))
	}
}

func TestSandboxLogsBoundedAndRedacted(t *testing.T) {
	s := sandboxServer(t)
	big := strings.Repeat("sandbox output line\n", 3000) // ~57 KiB
	s.sandboxSSH = func(ctx context.Context, h sandboxHost, cmd string) (string, string, int, error) {
		return big + " ghp_abcdefghijklmnopqrstuvwxyz0123456789", big, 0, nil
	}
	out, isErr, msg := callTool(t, s, "sandbox_exec", map[string]any{
		"host": "host-a", "cmd": "big", "dry_run": false, "wait_s": 5,
	})
	if isErr {
		t.Fatalf("sandbox_exec: %s", msg)
	}
	jobID := out["job_id"].(string)
	logs, isErr, msg := callTool(t, s, "sandbox_logs", map[string]any{"job_id": jobID})
	if isErr {
		t.Fatalf("sandbox_logs: %s", msg)
	}
	stdout := str(logs, "stdout")
	stderr := str(logs, "stderr")
	if len(stdout) > (8<<10)+8 || len(stderr) > (8<<10)+8 {
		t.Errorf("logs not bounded: stdout=%d stderr=%d", len(stdout), len(stderr))
	}
	if logs["truncated"] != true {
		t.Errorf("truncated = %v, want true", logs["truncated"])
	}
	if strings.Contains(stdout, "ghp_abcdefghijklmnopqrstuvwxyz0123456789") {
		t.Error("logs leaked a github token")
	}
}

func TestSandboxCLICancelPath(t *testing.T) {
	s := sandboxServer(t)
	s.sandboxSSH = func(ctx context.Context, h sandboxHost, cmd string) (string, string, int, error) {
		return "", "", 0, fmt.Errorf("unused")
	}
	_, isErr, _ := callTool(t, s, "sandbox_status", map[string]any{"job_id": "missing"})
	if !isErr {
		t.Error("unknown job_id must fail")
	}
}

func TestSandboxNoHostsConfigured(t *testing.T) {
	s := serverWith(t, "", "", "", "", "")
	out, isErr, msg := callTool(t, s, "sandbox_hosts", map[string]any{})
	if isErr {
		t.Fatalf("sandbox_hosts: %s", msg)
	}
	if out["count"] != float64(0) || out["note"] == nil {
		t.Errorf("empty allowlist should report count 0 and a note, got %v", out)
	}
	_, isErr, msg = callTool(t, s, "sandbox_exec", map[string]any{"host": "host-a", "cmd": "echo hi", "dry_run": false})
	if !isErr || !strings.Contains(msg, "no hosts configured") {
		t.Fatalf("unconfigured allowlist must refuse: isErr=%v msg=%s", isErr, msg)
	}
}
