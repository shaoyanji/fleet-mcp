package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// ---- toolsets and read-only mode -----------------------------------------

func TestToolsetsFilterAndReadonly(t *testing.T) {
	all := &Server{cfg: &Config{Toolsets: []string{"all"}}}
	if n := len(all.toolList()); n != 80 {
		t.Fatalf("all toolsets = %d tools, want 80", n)
	}
	mutating := 0
	for _, tl := range all.toolList() {
		if mutatingTools[tl.Name] {
			mutating++
		}
		if toolsetOf(tl.Name) == "" {
			t.Errorf("tool %s has no toolset", tl.Name)
		}
	}
	if mutating != 27 {
		t.Errorf("mutating tools = %d, want 27", mutating)
	}
	core := &Server{cfg: &Config{Toolsets: []string{"core"}}}
	names := map[string]bool{}
	for _, tl := range core.toolList() {
		names[tl.Name] = true
		if toolsetOf(tl.Name) != "core" {
			t.Errorf("core toolset leaked %s (%s)", tl.Name, toolsetOf(tl.Name))
		}
	}
	for _, want := range []string{"fleet_hosts", "fleet_host", "tailnet_status", "tailnet_ping", "fleet_sentinel", "fleet_services", "fleet_tree"} {
		if !names[want] {
			t.Errorf("core toolset missing %s", want)
		}
	}
	if len(names) != 7 {
		t.Errorf("core toolset = %d tools, want 7", len(names))
	}
	ro := &Server{cfg: &Config{Toolsets: []string{"all"}, ReadOnly: true}}
	if n := len(ro.toolList()); n != 53 {
		t.Errorf("read-only = %d tools, want 53 (80 - 27 mutating)", n)
	}
	for _, tl := range ro.toolList() {
		if mutatingTools[tl.Name] {
			t.Errorf("read-only mode exposed mutating tool %s", tl.Name)
		}
	}
	if list := ro.activeToolsetsList(); strings.Join(list, ",") != "appflow,core,deploy,leases,mail,nix,panes,power,sandbox,turns" {
		t.Errorf("active toolsets = %v", list)
	}
}

func TestHealthzAndReadyzClean(t *testing.T) {
	s := serverWith(t, "", "", "", "", "")
	s.cfg.Token = "super-secret-token-value"
	s.invFixture = directorInventory()
	mux := newMux(s)
	for _, path := range []string{"/healthz", "/readyz"} {
		req := httptest.NewRequest("GET", path, nil)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("%s = %d, body %s", path, w.Code, w.Body.String())
		}
		if strings.Contains(w.Body.String(), "super-secret-token-value") {
			t.Errorf("%s leaked a secret", path)
		}
		var doc map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &doc); err != nil {
			t.Fatalf("%s JSON: %v", path, err)
		}
		if doc["version"] != version || doc["service"] != "fleet-mcp" {
			t.Errorf("%s doc: %v", path, doc)
		}
	}
	// readyz reports unavailable when the inventory cannot be read
	bad := serverWith(t, "", "", "", "", "")
	bad.cfg.RepoDir = filepath.Join(t.TempDir(), "missing")
	req := httptest.NewRequest("GET", "/readyz", nil)
	w := httptest.NewRecorder()
	newMux(bad).ServeHTTP(w, req)
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("/readyz with missing inventory = %d, want 503", w.Code)
	}
}

// ---- bug 1: remote lane resolved through the control session ---------------

func TestPaneTailRemoteLaneResolvesControlSession(t *testing.T) {
	s, stub := newDirectorServer(t, "")
	// Declared lane declares a remote session, but on the control host it is
	// attached in the control session (agents:4), matching fleet_panes/dispatch.
	stub.windows = "agents:1\tpane-a\nagents:4\tpane-d\n"
	stub.tail["agents:4"] = "remote pane output\n"
	inv := directorInventory()
	inv["panes"].(map[string]any)["windows"] = append(inv["panes"].(map[string]any)["windows"].([]any),
		map[string]any{"window": 4, "name": "pane-d", "agent": "coder", "host": "host-b", "session": "remote-sess"},
	)
	s.invFixture = inv
	out, isErr, msg := callTool(t, s, "fleet_pane_tail", map[string]any{"pane": "pane-d", "lines": 5})
	if isErr {
		t.Fatalf("fleet_pane_tail remote lane: %s", msg)
	}
	if out["target"] != "agents:4" {
		t.Errorf("target = %v, want agents:4", out["target"])
	}
	if !strings.Contains(str(out, "text"), "remote pane output") {
		t.Errorf("text = %q", str(out, "text"))
	}
}

// ---- bug 2: shared-agent claim attribution --------------------------------

const v080SharedAgentFixture = `{"ts":"2026-12-24T12:00:00Z","host":"control","read_only":true,
 "hosts":[{"via":"local","status":"ok","host":"control","detail":""}],
 "panes":[{"host":"control","lane":"agents:2.1","cmd":"pane-b","cpu_pct":0,"alt_screen":false,"state":"STALL","quiet_s":1200,"flag":"unchanged 1200s+","last":"$","title":"t"}],
 "roster":{"source":"override","declared":2,"rows":[
   {"control":"control","session":"agents","window":"2","name":"pane-b","agent":"coder","state":"STALL","note":"","claim":"-","newest":"-"},
   {"control":"host-b","session":"agents","window":"4","name":"pane-d","agent":"coder","state":"STALL","note":"","claim":"-","newest":"-"}]},
 "xs":{"state":"unavailable:no-answer","meta":"","live":[]},
 "git":[],"counts":{"panes":1}}`

func TestSharedAgentClaimNotDoubled(t *testing.T) {
	fake := newFake(t, map[string]func(w http.ResponseWriter, r *http.Request){
		"GET /v1/events": func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(`{"count":1,"events":[
 {"_frame":"f1","ts":"2026-12-24T11:50:00Z","source":"coder","subject":"nixconfig:pane-b-work","action":"work","outcome":"in_progress","claims":["docs/pane-b"]}]}`))
		},
	})
	s, stub := newDirectorServer(t, fake.srv.URL)
	stub.fixture = v080SharedAgentFixture
	out, isErr, msg := callTool(t, s, "fleet_panes", map[string]any{"local_only": true})
	if isErr {
		t.Fatalf("fleet_panes: %s", msg)
	}
	rows := out["roster"].(map[string]any)["rows"].([]any)
	pb := rows[0].(map[string]any)
	pd := rows[1].(map[string]any)
	if pb["claim"] != "nixconfig:pane-b-work" {
		t.Errorf("pane-b claim = %v, want the matching turn", pb["claim"])
	}
	if c := str(pd, "claim"); c != "" && c != "-" {
		t.Errorf("shared agent turn must not be copied to pane-d: %v", pd)
	}
	if pd["claimed_on_xs"] != false {
		t.Errorf("pane-d claimed_on_xs = %v", pd["claimed_on_xs"])
	}
	// An ambiguous turn (matches neither lane name) attaches to neither row.
	fake2 := newFake(t, map[string]func(w http.ResponseWriter, r *http.Request){
		"GET /v1/events": func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(`{"count":1,"events":[
 {"_frame":"f2","ts":"2026-12-24T11:50:00Z","source":"coder","subject":"nixconfig:other","action":"work","outcome":"in_progress","claims":["docs/notes"]}]}`))
		},
	})
	s2, stub2 := newDirectorServer(t, fake2.srv.URL)
	stub2.fixture = v080SharedAgentFixture
	out2, isErr, msg := callTool(t, s2, "fleet_panes", map[string]any{"local_only": true})
	if isErr {
		t.Fatalf("fleet_panes ambiguous: %s", msg)
	}
	for _, raw := range out2["roster"].(map[string]any)["rows"].([]any) {
		r := raw.(map[string]any)
		if c := str(r, "claim"); c != "" && c != "-" {
			t.Errorf("ambiguous shared claim attached to %v: %v", r["name"], r)
		}
	}
}

func TestSharedAgentTreeAttribution(t *testing.T) {
	turns := newFake(t, map[string]func(w http.ResponseWriter, r *http.Request){
		"GET /v1/events": func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(`{"count":1,"events":[
 {"_frame":"f1","ts":"2026-12-24T11:55:00Z","source":"coder","subject":"nixconfig:pane-d-live","action":"work","outcome":"in_progress","claims":["docs/pane-d"]}]}`))
		},
	})
	s, _ := newDirectorServer(t, turns.srv.URL)
	inv := directorInventory()
	inv["hosts"].(map[string]any)["host-b"] = map[string]any{"kind": "nixos", "status": "active"}
	inv["panes"].(map[string]any)["windows"] = append(inv["panes"].(map[string]any)["windows"].([]any),
		map[string]any{"window": 4, "name": "pane-d", "agent": "coder", "host": "host-b"},
	)
	s.invFixture = inv
	urlA, urlB := treeSentinelFakes(t)
	s.cfg.SentinelURL, s.cfg.SentinelLocalURL = urlA, urlB
	out, isErr, msg := callTool(t, s, "fleet_tree", map[string]any{"depth": 2})
	if isErr {
		t.Fatalf("fleet_tree: %s", msg)
	}
	byHost := map[string]map[string]any{}
	for _, raw := range out["branches"].([]any) {
		b := raw.(map[string]any)
		byHost[str(b, "host")] = b
	}
	work := byHost["host-b"]["work"].([]any)
	if len(work) != 1 || str(work[0].(map[string]any), "subject") != "nixconfig:pane-d-live" {
		t.Errorf("host-b work = %v, want the pane-d turn", byHost["host-b"]["work"])
	}
	ctrlWork := byHost["control"]["work"].([]any)
	for _, raw := range ctrlWork {
		if str(raw.(map[string]any), "subject") == "nixconfig:pane-d-live" {
			t.Errorf("shared agent turn also attributed to control: %v", ctrlWork)
		}
	}
}

func TestLoadConfigEnvParameters(t *testing.T) {
	t.Setenv("FLEET_CONTROL_HOST", "mycontrol")
	t.Setenv("FLEET_RELAY_HOST", "myrelay")
	t.Setenv("FLEET_DENY_SHUTDOWN_HOSTS", "host-a, host-b")
	t.Setenv("FLEET_SENTINEL_PEER_NAME", "sentinel-peer")
	t.Setenv("FLEET_TOOLSETS", "core,power")
	t.Setenv("FLEET_READONLY", "true")
	t.Setenv("FLEET_LOG_FORMAT", "json")
	t.Setenv("FLEET_LOG_LEVEL", "debug")
	cfg := loadConfig()
	if cfg.HostName != "mycontrol" || cfg.RelayHost != "myrelay" {
		t.Errorf("hosts = %q/%q", cfg.HostName, cfg.RelayHost)
	}
	if len(cfg.DenyShutdownHosts) != 2 || cfg.DenyShutdownHosts[0] != "host-a" {
		t.Errorf("deny = %v", cfg.DenyShutdownHosts)
	}
	if cfg.SentinelPeerName != "sentinel-peer" || cfg.ReadOnly != true || cfg.LogFormat != "json" || cfg.LogLevel != "debug" {
		t.Errorf("cfg = %+v", cfg)
	}
	if strings.Join(cfg.Toolsets, ",") != "core,power" {
		t.Errorf("toolsets = %v", cfg.Toolsets)
	}
	// deny list plus self and relay always deny, even with force
	s := &Server{cfg: cfg}
	denied := map[string]map[string]any{
		"mycontrol": {"status": "active"},
		"myrelay":   {"status": "active"},
		"host-a":    {"status": "active"},
	}
	for host, h := range denied {
		if p, _ := s.powerPolicy(host, h); p != "deny" {
			t.Errorf("%s policy = %s, want deny", host, p)
		}
	}
}

// ---- sanitization gate -----------------------------------------------------

var bannedPersonalRe = regexp.MustCompile(`(?i)(` + strings.Join([]string{
	`\.ts\.` + `net`,
	`boun` + `tystash`,
	`cloud` + `forest`,
	`192\.168\.` + `3\.`,
	`100\.97\.` + `61\.`,
	`dev` + `ji`,
	`tipi` + `co-`,
	`hali` + `bel`,
	`mata` + `roa`,
	`\b(frie` + `ren|bur` + `gernas|ei` + `sen|del` + `phi)\b`,
	`\b(free` + `buff|devin-` + `local|lumi-` + `devin|vera-` + `free-pi)\b`,
}, "|") + `)`)

var emailLikeRe = regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}`)

func TestSanitizeGate(t *testing.T) {
	roots := []string{".", "skills", "docs"}
	seen := map[string]bool{}
	check := func(path string) {
		if seen[path] {
			return
		}
		seen[path] = true
		base := filepath.Base(path)
		if base == "go.mod" || base == "go.sum" || base == "check-sanitize.sh" {
			return
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return
		}
		text := string(b)
		if m := bannedPersonalRe.FindString(text); m != "" {
			t.Errorf("%s contains banned personal pattern %q", path, m)
		}
		for _, em := range emailLikeRe.FindAllString(text, -1) {
			lower := strings.ToLower(em)
			if strings.HasSuffix(lower, "@example.com") || strings.HasSuffix(lower, "@example.invalid") || strings.Contains(lower, "@example.") {
				continue
			}
			t.Errorf("%s contains an email-like string: %s", path, em)
		}
	}
	for _, root := range roots {
		_ = filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
			if err != nil {
				return nil
			}
			if info.IsDir() {
				if info.Name() == ".git" {
					return filepath.SkipDir
				}
				return nil
			}
			if strings.HasSuffix(path, ".go") || strings.HasPrefix(path, "skills/") || strings.HasPrefix(path, "docs/") || path == "README.md" {
				check(path)
			}
			return nil
		})
	}
	check("README.md")
}

// keep time import used if tests are trimmed
var _ = time.Now
