package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const stubTask = `#!BASH
# Stub go-task: prints a listing for --list-all --json, echoes arguments otherwise.
taskfile=Taskfile.yml dir=. list=0 json=0
args=("$@")
for ((i = 0; i < ${#args[@]}; i++)); do
  case "${args[i]}" in
    --taskfile) taskfile=${args[++i]} ;;
    --dir) dir=${args[++i]} ;;
    --list-all) list=1 ;;
    --json) json=1 ;;
  esac
done
if [ "$list" = 1 ] && [ "$json" = 1 ]; then
  case "$taskfile" in /*) path=$taskfile ;; *) path=$dir/$taskfile ;; esac
  awk -v path="$path" '
    function flush() { if (name != "") { printf "%s{\"name\":\"%s\",\"task\":\"%s\",\"desc\":\"%s\",\"summary\":\"\",\"aliases\":[],\"location\":{\"line\":%d,\"column\":3,\"taskfile\":\"%s\"}}", sep, name, name, desc, line, path; sep = "," } }
    BEGIN { printf "{\"tasks\":["; sep = "" }
    /^  [A-Za-z0-9:_-]+:[ \t]*$/ { flush(); name = $1; sub(/:$/, "", name); line = NR; desc = ""; next }
    /^    desc: /    { sub(/^    desc: /, ""); desc = $0 }
    END { flush(); printf "],\"location\":\"%s\"}\n", path }
  ' "$path"
  exit 0
fi
for last; do :; done
if [ "$last" = demo:fail ]; then echo "boom ran $*"; exit 3; fi
echo "stub ran $*"
`

const tasksTaskfile = `version: '3'

tasks:
  demo:status:
    desc: Show demo status
    cmds:
      - echo "status ok"

  demo:echo:
    desc: Echo a name
    requires:
      vars: [NAME]
    cmds:
      - echo "hello {{.NAME}}"

  demo:deploy:
    desc: Deploy to an environment
    requires:
      vars:
        - name: ENVV
          enum: [dev, prod]
    cmds:
      - echo "deploying to {{.ENVV}}"

  demo:fail:
    desc: Always fails
    cmds:
      - exit 3

  demo:gated:
    desc: Calls the gate script
    cmds:
      - bash scripts/task/lib/agent-gate.sh demo:gated "task demo:gated"

  demo:clash:
    desc: Name collides with a built-in tool
    cmds:
      - echo clash
`

const tasksAllowlist = `[server]
taskfile = "Taskfile.yml"

[[task]]
name = "demo:status"
mode = "read"

[[task]]
name = "demo:echo"
mode = "read"

[[task]]
name = "demo:deploy"
mode = "mutate"

[[task]]
name = "demo:fail"
mode = "read"

[[task]]
name = "demo:gated"
mode = "read"

[[task]]
name = "demo:clash"
mode = "read"
tool = "fleet_hosts"
`

// tasksServer sets up a stub `task` on PATH, a temp repo dir with a Taskfile
// and allowlist, and returns a server with the given FLEET_TOOLSETS list.
func tasksServer(t *testing.T, toolsets []string, readonly bool) (*Server, string) {
	t.Helper()
	// The stub needs bash and awk; skip where the build sandbox lacks them.
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not available")
	}
	if _, err := exec.LookPath("awk"); err != nil {
		t.Skip("awk not available")
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "task"), []byte(strings.Replace(stubTask, "#!BASH", "#!"+bash, 1)), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	repo := t.TempDir()
	if err := os.WriteFile(filepath.Join(repo, "Taskfile.yml"), []byte(tasksTaskfile), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "tf2mcp.toml"), []byte(tasksAllowlist), 0o644); err != nil {
		t.Fatal(err)
	}
	audit := filepath.Join(t.TempDir(), "tasks-audit.jsonl")
	return &Server{cfg: &Config{
		RepoDir: repo, Toolsets: toolsets, ReadOnly: readonly, TasksAuditLog: audit,
	}}, audit
}

func listedTaskTools(t *testing.T, s *Server) map[string]bool {
	t.Helper()
	res, rerr := s.handle("tools/list", nil)
	if rerr != nil {
		t.Fatalf("tools/list: %v", rerr)
	}
	b, _ := json.Marshal(res)
	var out struct {
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, tl := range out.Tools {
		names[tl.Name] = true
	}
	return names
}

func callTaskTool(t *testing.T, s *Server, name string, args map[string]any) (map[string]any, bool) {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{"name": name, "arguments": args})
	res, rerr := s.handle("tools/call", raw)
	if rerr != nil {
		t.Fatalf("tools/call %s: %v", name, rerr)
	}
	m := res.(map[string]any)
	isErr, _ := m["isError"].(bool)
	content := m["content"].([]map[string]string)
	var body map[string]any
	_ = json.Unmarshal([]byte(content[0]["text"]), &body)
	if body == nil {
		body = map[string]any{"text": content[0]["text"]}
	}
	return body, isErr
}

func TestTasksToolsetIsOptIn(t *testing.T) {
	for _, ts := range [][]string{nil, {"all"}, {"core"}, {"all", "core"}} {
		s, _ := tasksServer(t, ts, false)
		names := listedTaskTools(t, s)
		for _, n := range []string{"demo_status", "demo_echo", "demo_deploy"} {
			if names[n] {
				t.Errorf("FLEET_TOOLSETS=%v exposed %s without an explicit tasks entry", ts, n)
			}
		}
		if s.activeToolsets()["tasks"] {
			t.Errorf("FLEET_TOOLSETS=%v enabled tasks", ts)
		}
	}
}

func TestTasksToolsetExplicit(t *testing.T) {
	for _, ts := range [][]string{{"tasks"}, {"all", "tasks"}} {
		s, _ := tasksServer(t, ts, false)
		names := listedTaskTools(t, s)
		for _, n := range []string{"demo_status", "demo_echo", "demo_deploy"} {
			if !names[n] {
				t.Errorf("FLEET_TOOLSETS=%v missing %s (have %v)", ts, n, names)
			}
		}
		if s.toolsetFor("demo_status") != "tasks" {
			t.Errorf("toolsetFor(demo_status) = %s, want tasks", s.toolsetFor("demo_status"))
		}
		if names["demo_gated"] {
			t.Errorf("gate-sourcing task was exposed")
		}
	}
	only, _ := tasksServer(t, []string{"tasks"}, false)
	if names := listedTaskTools(t, only); names["fleet_hosts"] && len(names) != 5 {
		t.Errorf("tasks-only server lists %d tools: %v", len(names), names)
	}
}

func TestTasksCollisionSkipped(t *testing.T) {
	s, _ := tasksServer(t, []string{"core", "tasks"}, false)
	count := 0
	for _, tl := range s.toolList() {
		if tl.Name == "fleet_hosts" {
			count++
			if s.toolsetFor(tl.Name) != "core" {
				t.Errorf("fleet_hosts moved to toolset %s", s.toolsetFor(tl.Name))
			}
			if strings.Contains(tl.Desc, "Name collides") {
				t.Errorf("generated tool replaced the built-in fleet_hosts")
			}
		}
	}
	if count != 1 {
		t.Fatalf("fleet_hosts registered %d times, want 1", count)
	}
}

func TestTasksReadOnlyHidesMutators(t *testing.T) {
	s, _ := tasksServer(t, []string{"tasks"}, true)
	names := listedTaskTools(t, s)
	if !names["demo_status"] || !names["demo_echo"] {
		t.Fatalf("read tools missing in read-only mode: %v", names)
	}
	if names["demo_deploy"] {
		t.Fatalf("mutate tool visible under FLEET_READONLY=true")
	}
	if s.isMutatingTool("demo_deploy") || s.toolsetFor("demo_deploy") == "tasks" {
		t.Fatalf("mutate tool was built under read-only mode")
	}
	raw, _ := json.Marshal(map[string]any{"name": "demo_deploy", "arguments": map[string]any{"ENVV": "dev"}})
	if _, rerr := s.handle("tools/call", raw); rerr == nil {
		t.Fatalf("calling a hidden mutate tool did not fail")
	}
	// Same config without read-only exposes it, so the test is not vacuous.
	rw, _ := tasksServer(t, []string{"tasks"}, false)
	if !listedTaskTools(t, rw)["demo_deploy"] {
		t.Fatalf("mutate tool missing without read-only")
	}
	// The toolList filter alone must hide it: flip read-only after the tools
	// were built, so build-time omission cannot be what hides the tool.
	rw.cfg.ReadOnly = true
	if listedTaskTools(t, rw)["demo_deploy"] {
		t.Fatalf("toolList did not hide a built mutate tool under FLEET_READONLY=true")
	}
	if !listedTaskTools(t, rw)["demo_status"] {
		t.Fatalf("read tool vanished under read-only")
	}
}

func TestTasksMutateDefaultsToDryRun(t *testing.T) {
	s, audit := tasksServer(t, []string{"tasks"}, false)
	body, isErr := callTaskTool(t, s, "demo_deploy", map[string]any{"ENVV": "dev"})
	if isErr {
		t.Fatalf("dry run failed: %v", body)
	}
	if body["dry_run"] != true {
		t.Errorf("dry_run = %v, want true by default", body["dry_run"])
	}
	if out, _ := body["output"].(string); !strings.Contains(out, "--dry") {
		t.Errorf("child was not run with --dry: %q", out)
	}
	b, err := os.ReadFile(audit)
	if err != nil {
		t.Fatalf("audit log not written: %v", err)
	}
	if !strings.Contains(string(b), `"task":"demo:deploy"`) || !strings.Contains(string(b), `"dry_run":true`) {
		t.Errorf("audit line missing fields: %s", b)
	}
	if strings.Contains(string(b), `"dev"`) {
		t.Errorf("audit log recorded a raw argument value: %s", b)
	}
	if _, isErr := callTaskTool(t, s, "demo_deploy", map[string]any{"ENVV": "nope"}); !isErr {
		t.Errorf("enum violation was accepted")
	}
}

func TestTasksRejectsInjection(t *testing.T) {
	s, _ := tasksServer(t, []string{"tasks"}, false)
	for _, v := range []string{"x; echo PWNED", "x\" ; id", "a\nb", "$(id)"} {
		if body, isErr := callTaskTool(t, s, "demo_echo", map[string]any{"NAME": v}); !isErr {
			t.Errorf("payload %q was accepted: %v", v, body)
		}
	}
	if body, isErr := callTaskTool(t, s, "demo_echo", map[string]any{"NAME": "alice"}); isErr || body["ok"] != true {
		t.Errorf("benign value rejected: %v", body)
	}
}

func TestTasksMissingPrerequisitesYieldNoTools(t *testing.T) {
	s, _ := tasksServer(t, []string{"tasks"}, false)
	if err := os.Remove(filepath.Join(s.cfg.RepoDir, "tf2mcp.toml")); err != nil {
		t.Fatal(err)
	}
	if names := listedTaskTools(t, s); names["demo_status"] {
		t.Errorf("tools generated without an allowlist")
	}
	nobin, _ := tasksServer(t, []string{"tasks"}, false)
	t.Setenv("PATH", t.TempDir())
	if names := listedTaskTools(t, nobin); names["demo_status"] {
		t.Errorf("tools generated without a task binary")
	}
}

// The default catalog must not change: docs/TOOLS.md is built from "all".
func TestTasksAbsentFromDefaultCatalog(t *testing.T) {
	s := &Server{cfg: &Config{Toolsets: []string{"all"}}}
	for _, tl := range s.toolList() {
		if s.toolsetFor(tl.Name) == "tasks" {
			t.Errorf("default catalog contains tasks tool %s", tl.Name)
		}
	}
	if s.tasksBuilt != nil || s.tasksFails != 0 {
		t.Errorf("tasks tools were built although the toolset is inactive")
	}
}

// A task that runs and exits non-zero must reach the client as isError, with
// the result JSON still in the content.
func TestTasksFailedTaskIsErrorResult(t *testing.T) {
	s, audit := tasksServer(t, []string{"tasks"}, false)
	body, isErr := callTaskTool(t, s, "demo_fail", map[string]any{})
	if !isErr {
		t.Fatalf("failed task returned without isError: %v", body)
	}
	if body["ok"] != false || body["exit_code"] != float64(3) || !strings.Contains(body["output"].(string), "boom") {
		t.Errorf("failure payload lost: %v", body)
	}
	if b, _ := os.ReadFile(audit); !strings.Contains(string(b), `"exit_code":3`) {
		t.Errorf("audit missing exit code: %s", b)
	}
	if body, isErr := callTaskTool(t, s, "demo_status", map[string]any{}); isErr || body["ok"] != true {
		t.Errorf("successful task flagged: %v", body)
	}
}

func TestClampTaskTimeout(t *testing.T) {
	if got := clampTaskTimeout(10 * time.Minute); got >= httpWriteTimeout {
		t.Errorf("clamped to %s, not below the write timeout %s", got, httpWriteTimeout)
	}
	if got := clampTaskTimeout(30 * time.Second); got != 30*time.Second {
		t.Errorf("short timeout changed: %s", got)
	}
	s, _ := tasksServer(t, []string{"tasks"}, false)
	al := strings.Replace(tasksAllowlist, "taskfile = \"Taskfile.yml\"", "taskfile = \"Taskfile.yml\"\ntimeout = 600", 1)
	if err := os.WriteFile(filepath.Join(s.cfg.RepoDir, "tf2mcp.toml"), []byte(al), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := s.loadTaskAllowlist()
	if err != nil {
		t.Fatal(err)
	}
	if got.Server.Timeout >= httpWriteTimeout {
		t.Errorf("allowlist timeout %s not clamped below %s", got.Server.Timeout, httpWriteTimeout)
	}
}

func TestTasksPassEnvDropsFleetNames(t *testing.T) {
	s, _ := tasksServer(t, []string{"tasks"}, false)
	al := strings.Replace(tasksAllowlist, "taskfile = \"Taskfile.yml\"", "taskfile = \"Taskfile.yml\"\npass_env = [\"FLEET_MCP_TOKEN\", \"FLEET_X\", \"KEEP_ME\"]", 1)
	if err := os.WriteFile(filepath.Join(s.cfg.RepoDir, "tf2mcp.toml"), []byte(al), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := s.loadTaskAllowlist()
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Server.PassEnv) != 1 || got.Server.PassEnv[0] != "KEEP_ME" {
		t.Errorf("pass_env = %v, want only KEEP_ME", got.Server.PassEnv)
	}
}

// One failed build must not leave the toolset empty for the life of the
// process: after the backoff it is retried and the tools appear.
func TestTasksBuildRetriesAfterFailure(t *testing.T) {
	s, _ := tasksServer(t, []string{"tasks"}, false)
	path := filepath.Join(s.cfg.RepoDir, "tf2mcp.toml")
	good, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("not toml ["), 0o644); err != nil {
		t.Fatal(err)
	}
	if names := listedTaskTools(t, s); names["demo_status"] {
		t.Fatal("tools built from a broken allowlist")
	}
	if s.tasksFails != 1 {
		t.Fatalf("tasksFails = %d, want 1", s.tasksFails)
	}
	if err := os.WriteFile(path, good, 0o644); err != nil {
		t.Fatal(err)
	}
	// Inside the backoff window nothing is retried.
	if names := listedTaskTools(t, s); names["demo_status"] || s.tasksFails != 1 {
		t.Fatalf("retried inside the backoff window (fails=%d)", s.tasksFails)
	}
	s.tasksNext = time.Now().Add(-time.Second) // the window has passed
	if names := listedTaskTools(t, s); !names["demo_status"] {
		t.Fatalf("tools missing after the backoff window: %v", names)
	}
	if !s.tasksOK {
		t.Fatal("successful build not cached")
	}
}

// Generated-tool state is per Server: names built by one must not mark tools
// as task tools or mutating on another.
func TestTasksStateIsPerServer(t *testing.T) {
	a, _ := tasksServer(t, []string{"tasks"}, false)
	listedTaskTools(t, a)
	if !a.isMutatingTool("demo_deploy") || a.toolsetFor("demo_deploy") != "tasks" {
		t.Fatal("server a lost its own generated tool state")
	}
	b := &Server{cfg: &Config{Toolsets: []string{"core"}}}
	if b.isMutatingTool("demo_deploy") || b.toolsetFor("demo_deploy") == "tasks" {
		t.Errorf("server b sees names generated by server a")
	}
}
