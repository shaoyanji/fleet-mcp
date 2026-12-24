package main

import (
	"net/http"
	"strings"
	"testing"
)

func treeSentinelFakes(t *testing.T) (relayURL, controlURL string) {
	t.Helper()
	relay := newFake(t, map[string]func(w http.ResponseWriter, r *http.Request){
		"GET /sentinel/status.json": func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(`{"schema":1,"ts":"2026-12-24T11:59:00Z","host":"relay","state":"degraded",
			"reasons":["peer-stale:host-a:4.3h"],"unit_observer":"systemd","failed_units":[],"bad_setting_units":[],
			"jobs":{},"disk_pct":{},"psi":{},"queue":null,"peers":{"control":{"state":"ok","age_h":0.1},"host-a":{"state":"degraded","age_h":4.3}}}`))
		},
	})
	control := newFake(t, map[string]func(w http.ResponseWriter, r *http.Request){
		"GET /status.json": func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(`{"schema":1,"ts":"2026-12-24T11:59:30Z","host":"control","state":"ok","reasons":[],
			"unit_observer":"systemd","failed_units":[],"bad_setting_units":[],"jobs":{},"peers":{}}`))
		},
	})
	return relay.srv.URL + "/sentinel/status.json", control.srv.URL + "/status.json"
}

func TestFleetTreeJoinsSourcesAndRedacts(t *testing.T) {
	turns := newFake(t, map[string]func(w http.ResponseWriter, r *http.Request){
		"GET /v1/events": func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(`{"count":4,"scanned":4,"truncated":false,"events":[
 {"_frame":"f1","id":"u1","ts":"2026-12-24T11:55:00Z","source":"pane-a","subject":"nixconfig:a","action":"route|work token=SECRETSECRETSECRET","outcome":"in_progress","claims":["scripts/task"],"files_changed":[]},
 {"_frame":"f2","id":"u2","ts":"2026-12-24T11:40:00Z","source":"pane-c","subject":"nixconfig:b","action":"fix","outcome":"blocked: waiting","claims":["docs/"]},
 {"_frame":"f3","id":"u3","ts":"2026-12-24T11:00:00Z","source":"pane-c","subject":"nixconfig:c","action":"done","outcome":"done","claims":["docs/"]},
 {"_frame":"f4","id":"u4","ts":"2026-12-10T11:00:00Z","source":"luna","subject":"nixconfig:d","action":"old","outcome":"in_progress","claims":["hosts/"]}
]}`))
		},
	})
	s, stub := newDirectorServer(t, turns.srv.URL)
	_ = stub
	s.invFixture = map[string]any{
		"hosts": map[string]any{
			"control": map[string]any{"kind": "nixos", "status": "active", "role": "control", "arch": "aarch64-linux"},
			"relay":   map[string]any{"kind": "nixos", "status": "active", "role": "media", "arch": "x86_64-linux"},
		},
		"panes": map[string]any{
			"host": "control", "session": "agents",
			"windows": []any{
				map[string]any{"window": 1, "name": "pane-a", "agent": "pane-a", "host": "control"},
				map[string]any{"window": 2, "name": "pane-b", "agent": "coder", "host": "control"},
			},
		},
	}
	s.cfg.SentinelURL, s.cfg.SentinelLocalURL = treeSentinelFakes(t)

	out, isErr, msg := callTool(t, s, "fleet_tree", map[string]any{})
	if isErr {
		t.Fatalf("fleet_tree: %s", msg)
	}
	if out["read_only"] != true || out["ok"] != true {
		t.Errorf("tree flags: %v %v", out["read_only"], out["ok"])
	}
	branches := out["branches"].([]any)
	if len(branches) != 2 {
		t.Fatalf("branches = %d, want 2", len(branches))
	}
	byHost := map[string]map[string]any{}
	for _, raw := range branches {
		b := raw.(map[string]any)
		byHost[str(b, "host")] = b
	}
	control := byHost["control"]
	if control == nil {
		t.Fatal("control branch missing")
	}
	lanes := control["lanes"].([]any)
	if len(lanes) != 2 {
		t.Fatalf("control lanes = %d, want 2", len(lanes))
	}
	live := false
	for _, raw := range lanes {
		l := raw.(map[string]any)
		if str(l, "name") == "pane-a" && l["live"] == true {
			live = true
		}
	}
	if !live {
		t.Errorf("pane-a lane should be live: %v", lanes)
	}
	work := control["work"].([]any)
	if len(work) != 2 {
		t.Fatalf("control work = %v, want 2 live unresolved", work)
	}
	w0 := work[0].(map[string]any)
	if str(w0, "subject") != "nixconfig:a" || str(w0, "outcome") != "in_progress" || str(w0, "host_basis") != "lane" {
		t.Errorf("work row: %v", w0)
	}
	// pane-c is not a declared lane here, so its work falls back to the control host
	w1 := work[1].(map[string]any)
	if str(w1, "subject") != "nixconfig:b" || str(w1, "host_basis") != "default" {
		t.Errorf("fallback work attach: %v", w1)
	}
	// stale unresolved is counted, not rendered
	if out["counts"].(map[string]any)["stale_unresolved"].(float64) != 1 {
		t.Errorf("stale count: %v", out["counts"])
	}
	// sentinel leaf: relay self degraded, control self ok
	fs := byHost["relay"]["sentinel"].(map[string]any)
	if fs["self"].(map[string]any)["state"] != "degraded" {
		t.Errorf("relay sentinel: %v", fs)
	}
	ds := control["sentinel"].(map[string]any)
	if ds["self"].(map[string]any)["state"] != "ok" {
		t.Errorf("control sentinel: %v", ds)
	}
	if ds["peer"].(map[string]any)["state"] != "ok" {
		t.Errorf("control peer view: %v", ds)
	}
	// deep detail is off at depth 2
	if _, ok := w0["action"]; ok {
		t.Errorf("depth 2 must not include action detail: %v", w0)
	}
	// secrets never echoed: token shape in the depth-3 turn action is redacted
	out3, isErr3, msg3 := callTool(t, s, "fleet_tree", map[string]any{"depth": 3, "hosts": "control"})
	if isErr3 {
		t.Fatalf("fleet_tree depth 3: %s", msg3)
	}
	if strings.Contains(msg3, "SECRETSECRETSECRET") {
		t.Errorf("tree leaked a secret shape: %s", truncateStr(msg3, 400))
	}
	act := str(out3["branches"].([]any)[0].(map[string]any)["work"].([]any)[0].(map[string]any), "action")
	if !strings.Contains(act, "<redacted>") || strings.Contains(act, "SECRETSECRETSECRET") {
		t.Errorf("depth-3 action not redacted: %q", act)
	}
	_ = msg
}

func TestFleetTreeDepthAndLimit(t *testing.T) {
	s, _ := newDirectorServer(t, "")
	s.invFixture["hosts"].(map[string]any)["relay"] = map[string]any{"kind": "nixos", "status": "active"}
	s.cfg.SentinelURL, s.cfg.SentinelLocalURL = treeSentinelFakes(t)
	out, isErr, msg := callTool(t, s, "fleet_tree", map[string]any{"depth": 1, "limit": 1})
	if isErr {
		t.Fatalf("fleet_tree: %s", msg)
	}
	if out["truncated"] != true {
		t.Errorf("limit=1 must mark truncated: %v", out["counts"])
	}
	branches := out["branches"].([]any)
	if len(branches) != 1 {
		t.Fatalf("branches = %d, want 1", len(branches))
	}
	b := branches[0].(map[string]any)
	if _, ok := b["lanes"]; ok {
		t.Errorf("depth 1 must not include lanes: %v", b)
	}
	if _, ok := b["work"]; ok {
		t.Errorf("depth 1 must not include work: %v", b)
	}
	if b["counts"].(map[string]any)["lanes"].(float64) != 3 {
		t.Errorf("depth 1 still counts lanes: %v", b["counts"])
	}
	// depth 3 includes the leaf detail
	out3, _, _ := callTool(t, s, "fleet_tree", map[string]any{"depth": 3, "hosts": "control"})
	b3 := out3["branches"].([]any)
	if len(b3) != 1 {
		t.Fatalf("host filter: %v", b3)
	}
	if out3["limits"].(map[string]any)["depth"].(float64) != 3 {
		t.Errorf("depth echo: %v", out3["limits"])
	}
}

func TestFleetTreeDegradesWithoutTurnSource(t *testing.T) {
	s, _ := newDirectorServer(t, "http://127.0.0.1:1")
	s.cfg.SentinelURL, s.cfg.SentinelLocalURL = treeSentinelFakes(t)
	out, isErr, msg := callTool(t, s, "fleet_tree", map[string]any{"hosts": "control"})
	if isErr {
		t.Fatalf("fleet_tree must answer with turns down: %s", msg)
	}
	if out["ok"] != true {
		t.Errorf("ok flag: %v", out["ok"])
	}
	src := out["sources"].(map[string]any)
	if src["turns"] == "ok" || !strings.Contains(str(src, "turns"), "") {
		// non-"ok" string expected
		if str(src, "turns") == "" {
			t.Errorf("turns source should name the failure: %v", src)
		}
	}
	if str(src, "turns") == "ok" {
		t.Errorf("turns source must not claim ok: %v", src)
	}
	b := out["branches"].([]any)[0].(map[string]any)
	if len(b["work"].([]any)) != 0 {
		t.Errorf("work must be empty when turns are down: %v", b["work"])
	}
}
