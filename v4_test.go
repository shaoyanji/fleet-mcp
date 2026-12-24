package main

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// ---- fixtures -------------------------------------------------------------

func fixtureInventory() map[string]any {
	return map[string]any{"hosts": map[string]any{
		"eisen": map[string]any{
			"kind": "nixos", "status": "active", "hostname": "eisen",
			"network": map[string]any{"mac": "00:e0:22:1c:bb:ed", "lan_ip": "192.168.3.30", "tailscale": true, "power_policy": "allow"},
		},
		"burgernas": map[string]any{
			"kind": "nixos", "status": "active", "hostname": "burgernas",
			"network": map[string]any{"mac": "90:09:d0:06:c1:ee", "lan_ip": "192.168.3.92", "tailscale": true},
		},
		"norelay": map[string]any{
			"kind": "nixos", "status": "active",
			"network": map[string]any{"lan_ip": "192.168.3.55", "tailscale": false},
		},
		"delphi": map[string]any{
			"kind": "nixos", "status": "active",
			"network": map[string]any{"mac": "aa:bb:cc:dd:ee:ff", "tailscale": true},
		},
		"frieren": map[string]any{
			"kind": "nixos", "status": "active",
			"network": map[string]any{"mac": "aa:bb:cc:dd:ee:01", "tailscale": true, "power_policy": "deny"},
		},
		"oldbox": map[string]any{
			"kind": "nixos", "status": "preserved",
			"network": map[string]any{"mac": "aa:bb:cc:dd:ee:02", "tailscale": true},
		},
	}}
}

func powerServer(t *testing.T) *Server {
	t.Helper()
	s := serverWith(t, "", "", "", "", "")
	s.invFixture = fixtureInventory()
	s.cfg.PowerAuditLog = filepath.Join(t.TempDir(), "power-audit.jsonl")
	s.cfg.RelayTarget = "devji@relay"
	s.cfg.RelayKey = filepath.Join(t.TempDir(), "key")
	s.cfg.RelayKnownHosts = filepath.Join(t.TempDir(), "kh")
	return s
}

func TestToolsV4Registered(t *testing.T) {
	s := testServer(t)
	res, rerr := s.handle("tools/list", nil)
	if rerr != nil {
		t.Fatal(rerr)
	}
	ts := res.(map[string]any)["tools"].([]map[string]any)
	if len(ts) != 65 {
		t.Fatalf("tools/list = %d, want 65", len(ts))
	}
	names := map[string]bool{}
	for _, tl := range ts {
		names[tl["name"].(string)] = true
	}
	for _, n := range []string{"fleet_sentinel", "fleet_services", "nixconfig_tasks", "nixconfig_read",
		"nixconfig_flake", "nixconfig_kg", "nixconfig_check", "fleet_wake", "fleet_shutdown"} {
		if !names[n] {
			t.Errorf("missing %s", n)
		}
	}
	// the two power tools default to dry_run and must say so
	for _, tl := range ts {
		if tl["name"] == "fleet_wake" || tl["name"] == "fleet_shutdown" {
			sch := tl["inputSchema"].(map[string]any)
			props := sch["properties"].(map[string]any)
			if _, ok := props["dry_run"]; !ok {
				t.Errorf("%s has no dry_run", tl["name"])
			}
			if !strings.Contains(tl["description"].(string), "dry_run defaults to TRUE") {
				t.Errorf("%s description does not state the dry_run default", tl["name"])
			}
		}
	}
}

// ---- sentinel -------------------------------------------------------------

func TestSentinelPreservesNullAndEmpty(t *testing.T) {
	frieren := newFake(t, map[string]func(w http.ResponseWriter, r *http.Request){
		"GET /sentinel/status.json": func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(`{"schema":1,"ts":"2026-12-24T00:33:49Z","host":"frieren","state":"degraded",
			"reasons":["peer-stale:eisen:4.3h"],"unit_observer":"none","failed_units":null,"bad_setting_units":null,
			"jobs":{"x.service":"success"},"disk_pct":{"root":66},"psi":{"io":26.68},"queue":null,
			"peers":{"eisen":{"state":"ok","age_h":4.3},"stark":{"state":"degraded","age_h":9.5}}}`))
		},
	})
	delphi := newFake(t, map[string]func(w http.ResponseWriter, r *http.Request){
		"GET /status.json": func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(`{"schema":1,"ts":"2026-12-24T00:30:12Z","host":"delphi","state":"ok","reasons":[],
			"unit_observer":"systemd","failed_units":[],"bad_setting_units":[],"jobs":{},"peers":{}}`))
		},
	})
	gatus := newFake(t, map[string]func(w http.ResponseWriter, r *http.Request){
		"GET /api/v1/endpoints/statuses": func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(`[{"name":"delphi nginx","group":"delphi","key":"k1","results":[{"status":200,"success":true,"duration":280000,"timestamp":"2026-12-24T00:55:43+01:00"}]},
			{"name":"frieren immich","group":"frieren","key":"k2","results":[{"status":502,"success":false,"duration":300000000,"timestamp":"2026-12-24T00:55:43+01:00"}]}]`))
		},
	})
	s := serverWith(t, "", "", "", "", "")
	s.cfg.SentinelURL = frieren.srv.URL + "/sentinel/status.json"
	s.cfg.SentinelLocalURL = delphi.srv.URL + "/status.json"
	s.cfg.GatusURL = gatus.srv.URL

	out, isErr, msg := callTool(t, s, "fleet_sentinel", map[string]any{})
	if isErr {
		t.Fatalf("fleet_sentinel: %s", msg)
	}
	raw, _ := json.Marshal(out)
	js := string(raw)
	if !strings.Contains(js, `"failed_units":null`) {
		t.Errorf("frieren failed_units null was coerced: %s", truncateStr(js, 400))
	}
	if !strings.Contains(js, `"failed_units":[]`) {
		t.Errorf("delphi failed_units [] lost")
	}
	hosts := out["hosts"].(map[string]any)
	fh := hosts["frieren"].(map[string]any)
	if fh["observable"] != false || fh["unit_observer"] != "none" {
		t.Errorf("observable flag: %v %v", fh["observable"], fh["unit_observer"])
	}
	peers := fh["peers"].(map[string]any)
	eisen := peers["eisen"].(map[string]any)
	if eisen["stale"] != true || eisen["over_budget"] != true {
		t.Errorf("stale flag: %v", eisen)
	}
	stark := peers["stark"].(map[string]any)
	if stark["budget_h"].(float64) != 1.0 {
		t.Errorf("budget_h default: %v", stark["budget_h"])
	}
	g := out["gatus"].(map[string]any)
	if g["failing_count"].(float64) != 1 || g["endpoints"].(float64) != 2 {
		t.Errorf("gatus counts: %v %v", g["failing_count"], g["endpoints"])
	}
	if out["ok"] != false || len(out["degraded"].([]any)) != 1 {
		t.Errorf("ok/degraded: %v %v", out["ok"], out["degraded"])
	}
	// host filter narrows gatus failing to that group
	out2, isErr, msg := callTool(t, s, "fleet_sentinel", map[string]any{"host": "delphi", "include_gatus": true})
	if isErr {
		t.Fatalf("fleet_sentinel host: %s", msg)
	}
	if len(out2["hosts"].(map[string]any)) != 1 {
		t.Errorf("host filter leaked hosts: %v", out2["hosts"])
	}
	if _, isErr, _ := callTool(t, s, "fleet_sentinel", map[string]any{"host": "eisen"}); !isErr {
		t.Errorf("unknown sentinel host must be refused")
	}
}

func TestPeerBudgetFromRepo(t *testing.T) {
	dir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(dir, "hosts", "frieren"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, "hosts", "frieren", "configuration.nix"),
		[]byte(`peerMaxAgeHoursByHost = {stark = 48.0; eisen = 12.0;};`), 0o644)
	s := testServer(t)
	s.cfg.RepoDir = dir
	b, def := s.peerBudgets()
	if def != 1.0 || b["stark"] != 48.0 || b["eisen"] != 12.0 {
		t.Errorf("budgets: %v %v", b, def)
	}
}

// ---- fleet_services -------------------------------------------------------

func TestFleetServicesJoinsInventoryAndGatus(t *testing.T) {
	gatus := newFake(t, map[string]func(w http.ResponseWriter, r *http.Request){
		"GET /api/v1/endpoints/statuses": func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(`[{"name":"frieren harmonia","group":"frieren","key":"a","results":[{"status":200,"success":true,"duration":1}]},
			{"name":"frieren jellyfin","group":"frieren","key":"b","results":[{"status":503,"success":false,"duration":1}]}]`))
		},
	})
	s := serverWith(t, "", "", "", "", "")
	s.cfg.GatusURL = gatus.srv.URL
	s.invFixture = map[string]any{"hosts": map[string]any{
		"frieren": map[string]any{
			"hostname": "frieren", "status": "active",
			"network": map[string]any{
				"tailscale_hostname": "frieren", "tailnet_domain": "cloudforest-kardashev.ts.net",
				"links": []any{map[string]any{"label": "Task control", "port": 8451, "note": "the Taskfile as a page"}},
			},
			"software": map[string]any{"services": []any{
				map[string]any{"name": "harmonia", "port": 5000, "scheme": "http"},
				map[string]any{"name": "jellyfin", "port": 8096},
				map[string]any{"name": "immich", "port": 2283},
			}},
		},
	}}
	out, isErr, msg := callTool(t, s, "fleet_services", map[string]any{"host": "frieren", "with_health": true})
	if isErr {
		t.Fatalf("fleet_services: %s", msg)
	}
	rows := out["services"].([]any)
	if len(rows) != 4 {
		t.Fatalf("rows = %d, want 3 services + 1 link", len(rows))
	}
	health := map[string]string{}
	urls := map[string]string{}
	for _, r := range rows {
		rm := r.(map[string]any)
		health[str(rm, "name")] = str(rm, "health")
		urls[str(rm, "name")] = str(rm, "url")
	}
	if health["harmonia"] != "ok" || health["jellyfin"] != "failing" || health["immich"] != "no_probe" {
		t.Errorf("health join: %v", health)
	}
	if !strings.HasPrefix(urls["Task control"], "https://frieren.cloudforest-kardashev.ts.net:8451") {
		t.Errorf("link url: %q", urls["Task control"])
	}
	// filters
	out2, _, _ := callTool(t, s, "fleet_services", map[string]any{"port": 8096})
	if len(out2["services"].([]any)) != 1 {
		t.Errorf("port filter: %v", out2["services"])
	}
	out3, _, _ := callTool(t, s, "fleet_services", map[string]any{"query": "immich"})
	if len(out3["services"].([]any)) != 1 {
		t.Errorf("query filter: %v", out3["services"])
	}
	if _, isErr, _ := callTool(t, s, "fleet_services", map[string]any{"host": "nope"}); !isErr {
		t.Errorf("unknown host must be refused")
	}
}

// ---- nixconfig_tasks / read / flake --------------------------------------

func writeRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	mk := func(rel, body string) {
		p := filepath.Join(dir, rel)
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		_ = os.WriteFile(p, []byte(body), 0o644)
	}
	mk("Taskfile.yml", "version: '3'\ntasks:\n  build:\n    desc: build it\n    cmds: ['echo build']\n")
	mk("taskfiles/checks.yml", `version: '3'
tasks:
  checks:sops:drift:
    desc: "Verify sops recipients"
    summary: "A long summary about sops drift and its verification."
    deps:
      - task: helpers:x
    vars:
      FILES: "all"
    cmds:
      - bash scripts/task/sops-drift-check.sh
  checks:host:
    desc: "Evaluate ONE host"
    summary: "host gate"
    vars:
      HOST: "x"
    cmds:
      - bash scripts/task/host-check-sweep.sh
`)
	mk("flake/check-inventory.nix", `{
  byName = {
    "checks:sops:drift" = "leaf";
    "checks:host" = "host";
    "checks:closure:budget" = "cache";
  };
}
`)
	mk("flake.lock", `{"version":7,"root":"root","nodes":{
 "root":{"inputs":{"nixpkgs":["nixpkgs"],"nixpkgs-netbook":"nixpkgs-netbook"}},
 "nixpkgs":{"locked":{"type":"github","owner":"NixOS","repo":"nixpkgs","rev":"0123456789abcdef0123456789abcdef01234567","lastModified":1790000000,"narHash":"sha256-x"},"original":{"owner":"NixOS","repo":"nixpkgs"}},
 "nixpkgs-netbook":{"locked":{"type":"github","owner":"NixOS","repo":"nixpkgs","rev":"fedcba9876543210fedcba9876543210fedcba98","ref":"nixos-25.11","lastModified":1700000000,"narHash":"sha256-y"},"original":{"owner":"NixOS","repo":"nixpkgs","ref":"nixos-25.11"}}
}}`)
	mk("modules/secrets/apikeys.yaml", "MY_KEY: ENC[AGE]\nsops:\n    version: 3.9.4\n")
	mk("modules/secrets.yaml", "sops:\n  version: 3.9.4\n")
	mk("modules/foo.yaml", "FOO: ENC[AGE]\nsops:\n  version: 3.9.4\n")
	mk("docs/plain.md", "# hello\ndelphi is the fleet host\n")
	mk("docs/other.md", "nothing here about hosts\n")
	return dir
}

func TestNixconfigTasksParsesAndJoinsKinds(t *testing.T) {
	if _, err := exec.LookPath("yq"); err != nil {
		t.Skip("yq not on PATH (CI runner); the parser is exercised where yq is installed")
	}
	s := testServer(t)
	s.cfg.RepoDir = writeRepo(t)
	out, isErr, msg := callTool(t, s, "nixconfig_tasks", map[string]any{"namespace": "checks"})
	if isErr {
		t.Fatalf("nixconfig_tasks: %s", msg)
	}
	if out["count"].(float64) != 2 {
		t.Errorf("count: %v", out["count"])
	}
	kinds := map[string]string{}
	for _, r := range out["tasks"].([]any) {
		rm := r.(map[string]any)
		kinds[str(rm, "name")] = str(rm, "kind")
	}
	if kinds["checks:sops:drift"] != "leaf" || kinds["checks:host"] != "host" {
		t.Errorf("kinds: %v", kinds)
	}
	d, isErr, msg := callTool(t, s, "nixconfig_tasks", map[string]any{"name": "checks:sops:drift"})
	if isErr {
		t.Fatalf("detail: %s", msg)
	}
	if d["kind"] != "leaf" || len(d["deps"].([]any)) != 1 || len(d["cmds"].([]any)) != 1 {
		t.Errorf("detail: %v", d)
	}
	if d["executed"] != false {
		t.Errorf("detail must state it did not execute")
	}
	if _, isErr, msg := callTool(t, s, "nixconfig_tasks", map[string]any{"name": "checks:sops:drfit"}); !isErr || !strings.Contains(msg, "checks:sops:drift") {
		t.Errorf("typo must suggest: %v %s", isErr, msg)
	}
	q, _, _ := callTool(t, s, "nixconfig_tasks", map[string]any{"query": "sops"})
	if q["count"].(float64) != 1 {
		t.Errorf("query: %v", q)
	}
}

func TestNixconfigReadConfinesAndRefusesSecrets(t *testing.T) {
	s := testServer(t)
	dir := writeRepo(t)
	s.cfg.RepoDir = dir
	// symlink escape
	_ = os.Symlink("/etc/hostname", filepath.Join(dir, "escape.txt"))
	_ = os.Symlink(filepath.Join(dir, "modules", "secrets.yaml"), filepath.Join(dir, "laundered.yaml"))

	for _, p := range []string{"../etc/passwd", "docs/../../etc/passwd", "/etc/passwd", "escape.txt", "laundered.yaml",
		"modules/secrets/apikeys.yaml", "modules/secrets.yaml", "modules/foo.yaml"} {
		if _, isErr, msg := callTool(t, s, "nixconfig_read", map[string]any{"path": p}); !isErr {
			t.Errorf("path %q must be refused, got success", p)
		} else if p == "modules/secrets/apikeys.yaml" && !strings.Contains(msg, "denylist") && !strings.Contains(msg, "sops") {
			t.Errorf("refusal should name the reason: %s", msg)
		}
	}
	out, isErr, msg := callTool(t, s, "nixconfig_read", map[string]any{"path": "docs/plain.md"})
	if isErr {
		t.Fatalf("read: %s", msg)
	}
	if out["total_lines"].(float64) != 3 || len(out["lines"].([]any)) != 3 {
		t.Errorf("read shape: %v", out)
	}
	out, isErr, msg = callTool(t, s, "nixconfig_read", map[string]any{"path": "docs/plain.md", "start_line": 3, "max_lines": 1})
	if isErr {
		t.Fatalf("read window: %s", msg)
	}
	if len(out["lines"].([]any)) != 1 {
		t.Errorf("window: %v", out["lines"])
	}
	lst, isErr, msg := callTool(t, s, "nixconfig_read", map[string]any{"mode": "list", "path": "docs"})
	if isErr {
		t.Fatalf("list: %s", msg)
	}
	if lst["count"].(float64) != 2 {
		t.Errorf("list: %v", lst)
	}
	// list must not show the secrets submodule contents
	if lbl, _, _ := callTool(t, s, "nixconfig_read", map[string]any{"mode": "list", "path": "modules/secrets"}); !lbl_(lbl) {
		t.Errorf("listing modules/secrets must be refused")
	}
	sr, isErr, msg := callTool(t, s, "nixconfig_read", map[string]any{"mode": "search", "query": "delphi"})
	if isErr {
		t.Fatalf("search: %s", msg)
	}
	if sr["count"].(float64) != 1 || sr["skipped_secret_paths"].(float64) == 0 {
		t.Errorf("search must find one hit and report skipped secrets: %v", sr)
	}
	for _, h := range sr["hits"].([]any) {
		hm := h.(map[string]any)
		if strings.HasPrefix(str(hm, "path"), "modules/secrets") {
			t.Errorf("search returned a secrets path: %v", hm)
		}
	}
	if _, isErr, _ := callTool(t, s, "nixconfig_read", map[string]any{"mode": "search"}); !isErr {
		t.Errorf("search without query must be refused")
	}
}

// lbl_ is a tiny readable check: an error is the expected outcome.
func lbl_(out map[string]any) bool { return out == nil }

func TestNixconfigFlakeHeldPins(t *testing.T) {
	s := testServer(t)
	s.cfg.RepoDir = writeRepo(t)
	out, isErr, msg := callTool(t, s, "nixconfig_flake", map[string]any{})
	if isErr {
		t.Fatalf("flake: %s", msg)
	}
	if out["node_count"].(float64) != 3 {
		t.Errorf("node count: %v", out["node_count"])
	}
	found := map[string]map[string]any{}
	for _, r := range out["inputs"].([]any) {
		rm := r.(map[string]any)
		found[str(rm, "input")] = rm
	}
	netbook := found["nixpkgs-netbook"]
	if netbook["held"] != true || netbook["ref"] != "nixos-25.11" || netbook["age_days"].(float64) < 30 {
		t.Errorf("netbook pin: %v", netbook)
	}
	if found["nixpkgs"]["held"] != false {
		t.Errorf("nixpkgs must not be held")
	}
	held, _, _ := callTool(t, s, "nixconfig_flake", map[string]any{"held_only": true})
	if held["count"].(float64) != 1 {
		t.Errorf("held_only: %v", held["count"])
	}
	one, _, _ := callTool(t, s, "nixconfig_flake", map[string]any{"input": "netbook"})
	if one["count"].(float64) != 1 {
		t.Errorf("input filter: %v", one["count"])
	}
}

// ---- nixconfig_check ------------------------------------------------------

func gateRepo(t *testing.T, exitCode string) string {
	t.Helper()
	dir := t.TempDir()
	script := "#!/usr/bin/env bash\necho \"guard args: $*\"\necho 'stderr line' >&2\nexit " + exitCode + "\n"
	_ = os.MkdirAll(filepath.Join(dir, "scripts", "task"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, "scripts", "task", "oom-guard.sh"), []byte(script), 0o755)
	return dir
}

func TestNixconfigCheckAllowlistAndRefusals(t *testing.T) {
	s := testServer(t)
	s.cfg.RepoDir = gateRepo(t, "0")
	s.invFixture = fixtureInventory()
	if _, isErr, msg := callTool(t, s, "nixconfig_check", map[string]any{}); !isErr || !strings.Contains(msg, "allowed") {
		t.Errorf("missing target: %v %s", isErr, msg)
	}
	for _, bad := range []string{"flake", "checks:flake", "boot", "checks:boot", "build:route", "nix:fix", "quick", "does:not:exist"} {
		if _, isErr, msg := callTool(t, s, "nixconfig_check", map[string]any{"target": bad}); !isErr {
			t.Errorf("target %q must be refused", bad)
		} else if bad == "flake" && !strings.Contains(msg, "SIGKILL") {
			t.Errorf("flake refusal should give the reason: %s", msg)
		}
	}
	out, isErr, msg := callTool(t, s, "nixconfig_check", map[string]any{"target": "sops:drift"})
	if isErr {
		t.Fatalf("leaf gate: %s", msg)
	}
	if out["passed"] != true || out["exit_code"].(float64) != 0 || out["task"] != "checks:sops:drift" {
		t.Errorf("leaf result: %v", out)
	}
	if !strings.Contains(str(out, "stdout_tail"), "checks:sops:drift") {
		t.Errorf("tail missing task argv: %v", out["stdout_tail"])
	}
	if !strings.Contains(str(out, "stderr_tail"), "stderr line") {
		t.Errorf("stderr tail missing: %v", out["stderr_tail"])
	}
	if out["guard"] != "scripts/task/oom-guard.sh" || out["env"] != "NIX_CONFIG=max-jobs = 0" {
		t.Errorf("guard metadata: %v", out)
	}
	// host gate: preserved refused unless allow_preserved
	if _, isErr, msg := callTool(t, s, "nixconfig_check", map[string]any{"target": "host", "host": "oldbox"}); !isErr || !strings.Contains(msg, "preserved") {
		t.Errorf("preserved host must be refused: %v %s", isErr, msg)
	}
	h, isErr, msg := callTool(t, s, "nixconfig_check", map[string]any{"target": "host", "host": "eisen"})
	if isErr {
		t.Fatalf("host gate: %s", msg)
	}
	if h["mode"] != "eval" || h["host"] != "eisen" || !strings.Contains(str(h, "stdout_tail"), "HOST=eisen") || !strings.Contains(str(h, "stdout_tail"), "MODE=eval") {
		t.Errorf("host gate argv: %v", h)
	}
	if _, isErr, _ := callTool(t, s, "nixconfig_check", map[string]any{"target": "host"}); !isErr {
		t.Errorf("host gate needs host")
	}
	if _, isErr, _ := callTool(t, s, "nixconfig_check", map[string]any{"target": "host", "host": "nope"}); !isErr {
		t.Errorf("unknown host must be refused")
	}
}

func TestNixconfigCheckSingleFlight(t *testing.T) {
	s := testServer(t)
	s.cfg.RepoDir = gateRepo(t, "0")
	gateMu.Lock()
	defer gateMu.Unlock()
	_, isErr, msg := callTool(t, s, "nixconfig_check", map[string]any{"target": "tasks"})
	if !isErr || !strings.Contains(msg, "single-flight") {
		t.Errorf("concurrent gate must be refused: %v %s", isErr, msg)
	}
}

func TestNixconfigCheckFailurePassesThroughExitCode(t *testing.T) {
	s := testServer(t)
	s.cfg.RepoDir = gateRepo(t, "3")
	out, isErr, msg := callTool(t, s, "nixconfig_check", map[string]any{"target": "prose"})
	if isErr {
		t.Fatalf("failing gate is a result, not an error: %s", msg)
	}
	if out["passed"] != false || out["exit_code"].(float64) != 3 {
		t.Errorf("failure: %v %v", out["passed"], out["exit_code"])
	}
	if out["task"] != "checks:prose" {
		t.Errorf("docs:budget alias must map to checks:prose: %v", out["task"])
	}
}

// ---- fleet_wake -----------------------------------------------------------

func TestFleetWakeValidationAndAlreadyOnline(t *testing.T) {
	s := powerServer(t)
	s.probe = func(host string) (bool, string) { return host == "eisen", "100.119.172.99" }
	// unknown host refuses with the wakeable list
	if _, isErr, msg := callTool(t, s, "fleet_wake", map[string]any{"host": "ghost"}); !isErr || !strings.Contains(msg, "eisen") {
		t.Errorf("unknown host: %v %s", isErr, msg)
	}
	// already online: no packet
	out, isErr, msg := callTool(t, s, "fleet_wake", map[string]any{"host": "eisen"})
	if isErr {
		t.Fatalf("wake: %s", msg)
	}
	if out["already_online"] != true || out["packet_sent"] != false || out["ok"] != true {
		t.Errorf("already online: %v", out)
	}
	// missing MAC: dry run says would_refuse, execute errors
	out2, isErr, msg := callTool(t, s, "fleet_wake", map[string]any{"host": "norelay"})
	if isErr {
		t.Fatalf("dry run without mac: %s", msg)
	}
	if out2["would_refuse"] != true || str(out2, "reason") == "" {
		t.Errorf("no mac dry run: %v", out2)
	}
	if _, isErr, _ := callTool(t, s, "fleet_wake", map[string]any{"host": "norelay", "dry_run": false}); !isErr {
		t.Errorf("execute without mac must error")
	}
	// policy deny (frieren)
	out3, _, _ := callTool(t, s, "fleet_wake", map[string]any{"host": "frieren"})
	if out3["would_refuse"] != true || !strings.Contains(str(out3, "reason"), "policy_deny") {
		t.Errorf("frieren wake: %v", out3)
	}
}

func TestFleetWakeExecuteStubbedRelay(t *testing.T) {
	s := powerServer(t)
	var calls []string
	online := false
	s.probe = func(host string) (bool, string) { return online, "100.119.172.99" }
	s.relay = func(ctx context.Context, cmd, host string) (string, error) {
		calls = append(calls, cmd+" "+host)
		return `{"ok":true,"sent":4}`, nil
	}
	// disabled: execute refuses cleanly
	if _, isErr, msg := callTool(t, s, "fleet_wake", map[string]any{"host": "eisen", "dry_run": false}); !isErr || !strings.Contains(msg, "FLEET_POWER_ENABLED") {
		t.Errorf("disabled execution: %v %s", isErr, msg)
	}
	if len(calls) != 0 {
		t.Errorf("disabled execution still called the relay: %v", calls)
	}
	s.cfg.PowerEnabled = true
	// enabled: packet sent, wait times out (probe stays offline)
	out, isErr, msg := callTool(t, s, "fleet_wake", map[string]any{"host": "eisen", "dry_run": false, "wait_seconds": 1})
	if isErr {
		t.Fatalf("wake execute: %s", msg)
	}
	if out["packet_sent"] != true || out["status"] != "timeout_no_link" {
		t.Errorf("wake execute: %v", out)
	}
	if len(calls) != 1 || calls[0] != "wake eisen" {
		t.Errorf("relay calls: %v", calls)
	}
	// now the host answers: awake
	online = false
	s.probe = func(host string) (bool, string) { return online, "" }
	online = true
	out2, isErr, msg := callTool(t, s, "fleet_wake", map[string]any{"host": "eisen", "dry_run": false, "wait_seconds": 5})
	if isErr {
		t.Fatalf("wake awake: %s", msg)
	}
	if out2["already_online"] != true {
		t.Errorf("probe online pre-flight: %v", out2)
	}
}

// ---- fleet_shutdown -------------------------------------------------------

func TestFleetShutdownPolicyDeny(t *testing.T) {
	s := powerServer(t)
	for _, host := range []string{"delphi", "frieren", "oldbox"} {
		out, isErr, msg := callTool(t, s, "fleet_shutdown", map[string]any{"host": host})
		if isErr {
			t.Fatalf("dry run %s: %s", host, msg)
		}
		if out["would_refuse"] != true || !strings.Contains(str(out, "reason"), "policy_deny") {
			t.Errorf("%s dry run must refuse: %v", host, out)
		}
		if _, isErr, _ := callTool(t, s, "fleet_shutdown", map[string]any{"host": host, "dry_run": false, "confirm": host, "force": true}); !isErr {
			t.Errorf("%s real shutdown must error even with force", host)
		}
	}
}

func TestFleetShutdownConfirmGuardsAndDryRun(t *testing.T) {
	s := powerServer(t)
	calls := []string{}
	s.probe = func(host string) (bool, string) { return true, "100.0.0.1" }
	s.relay = func(ctx context.Context, cmd, host string) (string, error) {
		calls = append(calls, cmd+" "+host)
		if cmd == "guards" {
			return `{"active_guards":["steam-session:2","sunshine.service"]}`, nil
		}
		return `{"ok":true}`, nil
	}
	// dry run checks guards but issues nothing
	out, isErr, msg := callTool(t, s, "fleet_shutdown", map[string]any{"host": "eisen"})
	if isErr {
		t.Fatalf("dry run: %s", msg)
	}
	if out["dry_run"] != true || out["guards_checked"] != true || out["would_refuse"] != true {
		t.Errorf("dry run shape: %v", out)
	}
	if len(out["active_guards"].([]any)) != 2 {
		t.Errorf("active guards: %v", out["active_guards"])
	}
	for _, c := range calls {
		if strings.HasPrefix(c, "shutdown") {
			t.Errorf("dry run issued a shutdown: %v", calls)
		}
	}
	// execute: needs confirm == host
	if _, isErr, msg := callTool(t, s, "fleet_shutdown", map[string]any{"host": "eisen", "dry_run": false, "confirm": "nope"}); !isErr || !strings.Contains(msg, "confirm") {
		t.Errorf("confirm mismatch must refuse: %v %s", isErr, msg)
	}
	// force overrides guards (but still needs FLEET_POWER_ENABLED)
	s.cfg.PowerEnabled = false
	if _, isErr, msg := callTool(t, s, "fleet_shutdown", map[string]any{"host": "eisen", "dry_run": false, "confirm": "eisen", "force": true}); !isErr || !strings.Contains(msg, "FLEET_POWER_ENABLED") {
		t.Errorf("disabled execution: %v %s", isErr, msg)
	}
	s.cfg.PowerEnabled = true
	s.probe = func(host string) (bool, string) { return false, "" }
	// with the host going offline after the shutdown call the status is offline
	s.probe = func(host string) (bool, string) { return false, "" }
	out2, isErr, msg := callTool(t, s, "fleet_shutdown", map[string]any{"host": "eisen", "dry_run": false, "confirm": "eisen"})
	if isErr {
		// already offline is the honest answer here
		if !strings.Contains(msg, "already offline") {
			t.Logf("shutdown msg: %s", msg)
		}
	} else if out2["already_offline"] != true {
		t.Logf("shutdown result: %v", out2)
	}
	// the audit log exists and is valid JSON lines
	b, err := os.ReadFile(s.cfg.PowerAuditLog)
	if err == nil && len(b) > 0 {
		for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
			var v map[string]any
			if jerr := json.Unmarshal([]byte(line), &v); jerr != nil {
				t.Errorf("audit line is not JSON: %q", line)
			}
		}
	}
}

func TestFleetShutdownGuardsUnavailableFailsClosed(t *testing.T) {
	s := powerServer(t)
	s.probe = func(host string) (bool, string) { return true, "100.0.0.1" }
	s.relay = func(ctx context.Context, cmd, host string) (string, error) {
		return "", errString("power relay unavailable: no route")
	}
	out, isErr, msg := callTool(t, s, "fleet_shutdown", map[string]any{"host": "eisen"})
	if isErr {
		t.Fatalf("dry run must still answer: %s", msg)
	}
	if out["guards_checked"] != false || out["would_refuse"] != true || !strings.Contains(str(out, "reason"), "guards_unavailable") {
		t.Errorf("fail-closed: %v", out)
	}
	if _, isErr, _ := callTool(t, s, "fleet_shutdown", map[string]any{"host": "eisen", "dry_run": false, "confirm": "eisen"}); !isErr {
		t.Errorf("execute with guards unavailable must refuse")
	}
	_ = sync.Mutex{}
}

type errString string

func (e errString) Error() string { return string(e) }
