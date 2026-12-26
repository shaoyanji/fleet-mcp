package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeGH installs a fake `gh` in a temp PATH. It logs argv to calls.log, serves
// `cs list` from list.json, flips every codespace to Shutdown on `cs stop`,
// and exits with $FAKE_GH_SSH_EXIT for `cs ssh`.
func fakeGH(t *testing.T, listJSON string) (dir string) {
	t.Helper()
	dir = t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "list.json"), []byte(listJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
D="` + dir + `"
echo "$*" >> "$D/calls.log"
case "$1 $2" in
  "cs list") cat "$D/list.json" ;;
  "cs stop") sed -i 's/"Available"/"Shutdown"/g' "$D/list.json" ;;
  "cs delete") : ;;
  "cs ssh") [ -f "$D/ssh_fail" ] && { echo boom >&2; exit 3; }; [ -f "$D/ssh_sleep" ] && sleep 30; exit 0 ;;
  *) echo "unexpected: $*" >&2; exit 9 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return dir
}

func ghCalls(dir string) string {
	b, _ := os.ReadFile(filepath.Join(dir, "calls.log"))
	return string(b)
}

const twoCS = `[{"name":"cs-a","state":"Available","repository":"o/r","lastUsedAt":"2026-01-01T00:00:00Z"},` +
	`{"name":"cs-b","state":"Shutdown","repository":"o/r","lastUsedAt":"2025-01-01T00:00:00Z"}]`

func TestCodespacesListParseAndFilter(t *testing.T) {
	fakeGH(t, twoCS)
	s := sandboxServer(t)
	out, isErr, msg := callTool(t, s, "sandbox_codespaces", map[string]any{})
	if isErr || out["count"].(float64) != 2 {
		t.Fatalf("list: %v %s", isErr, msg)
	}
	out, _, _ = callTool(t, s, "sandbox_codespaces", map[string]any{"state": "shutdown"})
	if out["count"].(float64) != 1 || out["codespaces"].([]any)[0].(map[string]any)["name"] != "cs-b" {
		t.Fatalf("filter: %v", out)
	}
	out, _, _ = callTool(t, s, "sandbox_codespaces", map[string]any{"state": "Stopped"})
	if out["count"].(float64) != 1 {
		t.Fatalf("Stopped alias should map to Shutdown: %v", out)
	}
}

func TestCodespaceResolveAndAmbiguity(t *testing.T) {
	both := strings.Replace(twoCS, `"Shutdown"`, `"Available"`, 1)
	dir := fakeGH(t, both)
	s := sandboxServer(t)
	_, isErr, msg := callTool(t, s, "sandbox_codespace_probe", map[string]any{})
	if !isErr || !strings.Contains(msg, "cs-a") || !strings.Contains(msg, "cs-b") {
		t.Fatalf("ambiguity must list candidates: %v %s", isErr, msg)
	}
	if strings.Contains(ghCalls(dir), "cs ssh") {
		t.Fatal("must not ssh when ambiguous")
	}
	// configured list of two, no arg: error naming both
	s.cfg.SandboxGHCodeSpace = "cs-a, cs-b"
	_, isErr, msg = callTool(t, s, "sandbox_codespace_probe", map[string]any{})
	if !isErr || !strings.Contains(msg, "cs-a") || !strings.Contains(msg, "cs-b") {
		t.Fatalf("configured ambiguity: %s", msg)
	}
	// arg outside configured list refused
	_, isErr, msg = callTool(t, s, "sandbox_codespace_probe", map[string]any{"codespace": "other"})
	if !isErr || !strings.Contains(msg, "not in SANDBOX_GH_CODESPACE") {
		t.Fatalf("allowlist: %s", msg)
	}
}

func TestCodespaceProbeUniqueAvailable(t *testing.T) {
	dir := fakeGH(t, twoCS)
	s := sandboxServer(t)
	out, isErr, msg := callTool(t, s, "sandbox_codespace_probe", map[string]any{})
	if isErr || out["ok"] != true || out["codespace"] != "cs-a" {
		t.Fatalf("probe: %v %s", isErr, msg)
	}
	if !strings.Contains(ghCalls(dir), "cs ssh -c cs-a -- true") {
		t.Fatalf("calls: %s", ghCalls(dir))
	}
	// Shutdown codespace is not woken
	out, _, _ = callTool(t, s, "sandbox_codespace_probe", map[string]any{"codespace": "cs-b"})
	if out["reachable"] != false || strings.Contains(ghCalls(dir), "-c cs-b") {
		t.Fatalf("shutdown probe: %v", out)
	}
	os.WriteFile(filepath.Join(dir, "ssh_fail"), nil, 0o644)
	out, _, _ = callTool(t, s, "sandbox_codespace_probe", map[string]any{})
	if out["ok"] != false || out["exit_code"].(float64) != 3 {
		t.Fatalf("failing probe: %v", out)
	}
}

func TestCodespaceHostsMulti(t *testing.T) {
	s := sandboxServer(t)
	s.cfg.SandboxGHCodeSpace = "cs-a,cs-b"
	hosts, err := s.sandboxHosts()
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, h := range hosts {
		if h.Transport == "gh-codespace" {
			n++
		}
	}
	if n != 2 {
		t.Fatalf("want 2 gh-codespace hosts: %+v", hosts)
	}
	s.cfg.SandboxGHCodeSpace = "cs-a"
	hosts, _ = s.sandboxHosts()
	found := false
	for _, h := range hosts {
		if h.Name == "gh" && h.Transport == "gh-codespace" && h.Codespace == "cs-a" {
			found = true
		}
	}
	if !found {
		t.Fatalf("single name must stay host gh: %+v", hosts)
	}
}

func TestCodespaceMutatingDryRunDefaults(t *testing.T) {
	dir := fakeGH(t, twoCS)
	s := sandboxServer(t)
	for name, args := range map[string]map[string]any{
		"sandbox_codespace_exec":   {"codespace": "cs-a", "command": "echo hi"},
		"sandbox_codespace_stop":   {"codespace": "cs-a"},
		"sandbox_codespace_delete": {"codespace": "cs-a", "confirm": true},
	} {
		out, isErr, msg := callTool(t, s, name, args)
		if isErr || out["dry_run"] != true {
			t.Fatalf("%s: %v %s", name, isErr, msg)
		}
		if !mutatingTools[name] {
			t.Errorf("%s not mutating", name)
		}
	}
	c := ghCalls(dir)
	if strings.Contains(c, "cs stop") || strings.Contains(c, "cs delete") || strings.Contains(c, "cs ssh") {
		t.Fatalf("dry run executed something: %s", c)
	}
}

func TestCodespaceDeleteRequiresConfirm(t *testing.T) {
	dir := fakeGH(t, twoCS)
	s := sandboxServer(t)
	for _, args := range []map[string]any{
		{"codespace": "cs-a", "dry_run": false},
		{"codespace": "cs-a", "dry_run": false, "confirm": false},
	} {
		_, isErr, msg := callTool(t, s, "sandbox_codespace_delete", args)
		if !isErr || !strings.Contains(msg, "confirm") {
			t.Fatalf("must refuse: %v %s", isErr, msg)
		}
	}
	if strings.Contains(ghCalls(dir), "cs delete") {
		t.Fatal("delete ran without confirm")
	}
	out, isErr, msg := callTool(t, s, "sandbox_codespace_delete", map[string]any{"codespace": "cs-a", "confirm": true, "dry_run": false})
	if isErr || out["deleted"] != true || !strings.Contains(ghCalls(dir), "cs delete -c cs-a") {
		t.Fatalf("delete: %v %s", isErr, msg)
	}
}

func TestCodespaceStopPollsUntilShutdown(t *testing.T) {
	dir := fakeGH(t, twoCS)
	sandboxStopInterval, sandboxStopMaxWait = 10*time.Millisecond, 2*time.Second
	t.Cleanup(func() { sandboxStopInterval, sandboxStopMaxWait = 3*time.Second, 90*time.Second })
	s := sandboxServer(t)
	out, isErr, msg := callTool(t, s, "sandbox_codespace_stop", map[string]any{"codespace": "cs-a", "dry_run": false})
	if isErr || out["state"] != "Shutdown" || out["shutdown"] != true {
		t.Fatalf("stop: %v %s", isErr, msg)
	}
	if !strings.Contains(ghCalls(dir), "cs stop -c cs-a") {
		t.Fatal(ghCalls(dir))
	}
	// state never reaches Shutdown -> bounded, reports not ok
	os.WriteFile(filepath.Join(dir, "list.json"), []byte(twoCS), 0o644)
	os.WriteFile(filepath.Join(dir, "gh"), []byte("#!/bin/sh\ncase \"$1 $2\" in \"cs list\") cat \""+dir+"/list.json\";; esac\n"), 0o755)
	sandboxStopMaxWait = 100 * time.Millisecond
	out, _, _ = callTool(t, s, "sandbox_codespace_stop", map[string]any{"codespace": "cs-a", "dry_run": false})
	if out["ok"] != false || out["shutdown"] != false {
		t.Fatalf("bounded wait: %v", out)
	}
}

func TestCodespaceExecValidation(t *testing.T) {
	fakeGH(t, twoCS)
	s := sandboxServer(t)
	cases := map[string]map[string]any{
		"empty":  {"command": "  "},
		"nul":    {"command": "echo \x00hi"},
		"big":    {"command": strings.Repeat("a", 64<<10+1)},
		"badcwd": {"command": "ls", "cwd": "/tmp\nrm"},
	}
	for name, args := range cases {
		args["codespace"] = "cs-a"
		args["dry_run"] = false
		if _, isErr, _ := callTool(t, s, "sandbox_codespace_exec", args); !isErr {
			t.Errorf("%s accepted", name)
		}
	}
	if _, isErr, msg := callTool(t, s, "sandbox_codespace_exec", map[string]any{"codespace": "cs-a", "command": strings.Repeat("a", 64<<10)}); isErr {
		t.Errorf("64 KiB command must be allowed: %s", msg)
	}
}

func TestCodespaceExecJobLifecycleBagua(t *testing.T) {
	dir := fakeGH(t, twoCS)
	s := sandboxServer(t)
	run := func(args map[string]any) (map[string]any, string) {
		args["dry_run"] = false
		out, isErr, msg := callTool(t, s, "sandbox_codespace_exec", args)
		if isErr {
			t.Fatal(msg)
		}
		return out, out["job_id"].(string)
	}
	wait := func(id string) map[string]any {
		for i := 0; i < 200; i++ {
			st, _, _ := callTool(t, s, "sandbox_status", map[string]any{"job_id": id})
			if st["status"] != "running" {
				return st
			}
			time.Sleep(25 * time.Millisecond)
		}
		t.Fatal("job did not finish")
		return nil
	}
	tri := func(m map[string]any) string { return m["bagua"].(map[string]any)["trigram"].(string) }

	// success -> li
	out, id := run(map[string]any{"codespace": "cs-a", "command": "echo hi", "cwd": "/work space"})
	if tri(out) != "kan" || out["status"] != "running" {
		t.Fatalf("start bagua: %v", out)
	}
	st := wait(id)
	if tri(st) != "li" || st["exit_code"].(float64) != 0 {
		t.Fatalf("done: %v", st)
	}
	if !strings.Contains(ghCalls(dir), "cs ssh -c cs-a -- cd -- '/work space' && echo hi") {
		t.Fatalf("calls: %s", ghCalls(dir))
	}
	// failure -> xun
	os.WriteFile(filepath.Join(dir, "ssh_fail"), nil, 0o644)
	_, id = run(map[string]any{"codespace": "cs-a", "command": "false"})
	if st := wait(id); tri(st) != "xun" || st["exit_code"].(float64) != 3 {
		t.Fatalf("failed: %v", st)
	}
	// cancel -> gen
	os.Remove(filepath.Join(dir, "ssh_fail"))
	os.WriteFile(filepath.Join(dir, "ssh_sleep"), nil, 0o644)
	_, id = run(map[string]any{"codespace": "cs-a", "command": "sleep 30"})
	if _, isErr, msg := callTool(t, s, "sandbox_cancel", map[string]any{"job_id": id, "dry_run": false}); isErr {
		t.Fatal(msg)
	}
	if st := wait(id); tri(st) != "gen" || st["status"] != "cancelled" {
		t.Fatalf("cancelled: %v", st)
	}
}
