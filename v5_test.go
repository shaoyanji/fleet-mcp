package main

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// ---- v0.5.0 test helpers ---------------------------------------------------

func directorInventory() map[string]any {
	return map[string]any{
		"hosts": map[string]any{
			"delphi": map[string]any{"kind": "nixos", "status": "active", "network": map[string]any{"tailscale": true}},
		},
		"panes": map[string]any{
			"host":    "delphi",
			"session": "agents",
			"windows": []any{
				map[string]any{"window": 1, "name": "freebuff", "agent": "freebuff", "host": "delphi"},
				map[string]any{"window": 2, "name": "devin-local", "agent": "devin", "host": "delphi"},
				map[string]any{"window": 3, "name": "agy", "agent": "agy", "host": "delphi"},
			},
		},
	}
}

type tmuxStub struct {
	calls   []string
	order   *[]string
	windows string
	tail    map[string]string
	loadBuf string
	failOn  string
	fixture string
}

func newDirectorServer(t *testing.T, turnsURL string) (*Server, *tmuxStub) {
	t.Helper()
	s := serverWith(t, "", "", "", "", turnsURL)
	s.invFixture = directorInventory()
	s.cfg.PaneBackoffState = filepath.Join(t.TempDir(), "backoff.json")
	s.cfg.AgentAuditLog = filepath.Join(t.TempDir(), "agent-audit.jsonl")
	s.cfg.IssueLedger = filepath.Join(t.TempDir(), "issue-ledger.jsonl")
	s.cfg.TurnsDashboardURL = "http://127.0.0.1:1"
	s.cfg.TmuxTmpDir = "/run/user/1000"
	s.nowFn = func() time.Time { return time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC) }
	s.sleepFn = func(time.Duration) {}
	stub := &tmuxStub{
		windows: "agents:1\tfreebuff\nagents:2\tdevin-local\nagents:3\tagy\n",
		tail:    map[string]string{},
	}
	s.execFn = func(timeout time.Duration, dir string, env []string, name string, args ...string) (string, int, error) {
		line := name + " " + strings.Join(args, " ")
		stub.calls = append(stub.calls, line)
		if stub.order != nil {
			label := name
			if name == "tmux" && len(args) > 0 {
				label = "tmux:" + args[0]
			}
			*stub.order = append(*stub.order, label)
		}
		switch name {
		case "tmux":
			if stub.failOn != "" && strings.Contains(line, stub.failOn) {
				return "boom", 1, fmt.Errorf("tmux failure")
			}
			if len(args) == 0 {
				return "", 0, nil
			}
			switch args[0] {
			case "list-windows":
				return stub.windows, 0, nil
			case "capture-pane":
				target := args[len(args)-1]
				if v, ok := stub.tail[target]; ok {
					return v, 0, nil
				}
				return "idle prompt\n", 0, nil
			case "load-buffer":
				if len(args) >= 4 {
					b, _ := os.ReadFile(args[3])
					stub.loadBuf = string(b)
				}
				return "", 0, nil
			}
			return "", 0, nil
		case "bash":
			if len(args) > 0 && strings.HasSuffix(args[0], "fleetpane.sh") {
				if stub.fixture != "" {
					return stub.fixture, 0, nil
				}
				return fleetpaneFixture, 0, nil
			}
			return "", 0, nil
		}
		return "", 0, nil
	}
	return s, stub
}

const fleetpaneFixture = `{"ts":"2026-12-24T12:00:00Z","host":"delphi","read_only":true,
 "hosts":[{"via":"local","status":"ok","host":"delphi","detail":""}],
 "panes":[{"host":"delphi","lane":"agents:1.1","cmd":"freebuff","cpu_pct":1,"alt_screen":false,"state":"IDLE","quiet_s":5,"flag":"-","last":"token=ABCDEF123456","title":"t"}],
 "roster":{"source":"override","declared":2,"rows":[
   {"control":"delphi","session":"agents","window":"1","name":"freebuff","agent":"freebuff","state":"IDLE","note":"","claim":"-","newest":"-"},
   {"control":"delphi","session":"agents","window":"2","name":"devin-local","agent":"devin","state":"BUSY","note":"","claim":"-","newest":"-"}]},
 "xs":{"state":"ok","meta":"0 scanned","live":[]},
 "git":[],"counts":{"panes":1}}`

func writeBackoff(t *testing.T, s *Server, body string) {
	t.Helper()
	if err := os.WriteFile(s.cfg.PaneBackoffState, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func backoffEntryJSON(key string, level int, agoSeconds int64) string {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC).Unix()
	return fmt.Sprintf(`{%q:{"level":%d,"last":%d}}`, key, level, now-agoSeconds)
}

// ---- fleet_panes / fleet_pane_tail ----------------------------------------

func TestFleetPanesEnrichesBackoffAndRedacts(t *testing.T) {
	s, stub := newDirectorServer(t, "")
	// agents:2 is cooling down (wait 60s, last 10s ago); agents:1 has no entry (due)
	writeBackoff(t, s, backoffEntryJSON("agents:2", 1, 10))
	out, isErr, msg := callTool(t, s, "fleet_panes", map[string]any{"local_only": true, "tail_lines": 4})
	if isErr {
		t.Fatalf("fleet_panes: %s", msg)
	}
	if out["read_only"] != true {
		t.Errorf("read_only missing")
	}
	roster := out["roster"].(map[string]any)
	rows := roster["rows"].([]any)
	r0 := rows[0].(map[string]any)
	r1 := rows[1].(map[string]any)
	if r0["eligible_for_dispatch"] != true {
		t.Errorf("freebuff should be eligible: %v", r0)
	}
	bo0 := r0["backoff"].(map[string]any)
	if bo0["due"] != true {
		t.Errorf("freebuff backoff should be due: %v", bo0)
	}
	if r1["eligible_for_dispatch"] != false {
		t.Errorf("busy devin-local must not be eligible: %v", r1)
	}
	bo1 := r1["backoff"].(map[string]any)
	if bo1["due"] != false || bo1["remaining_s"].(float64) <= 0 {
		t.Errorf("devin-local backoff should be cooling down: %v", bo1)
	}
	// redaction of emitted strings (map value, before JSON HTML escaping)
	last := str(out["panes"].([]any)[0].(map[string]any), "last")
	if strings.Contains(last, "ABCDEF123456") || !strings.Contains(last, "<redacted>") {
		t.Errorf("fleet_panes did not redact: %q", last)
	}
	// script invocation carried the tmux tmpdir and options
	foundBash := false
	for _, c := range stub.calls {
		if strings.Contains(c, "fleetpane.sh") {
			foundBash = true
			for _, want := range []string{"--json", "--no-color", "--local-only", "--tail 4"} {
				if !strings.Contains(c, want) {
					t.Errorf("fleetpane call missing %q: %s", want, c)
				}
			}
		}
	}
	if !foundBash {
		t.Errorf("fleetpane.sh was not called: %v", stub.calls)
	}
}

func TestFleetPaneTailRedactsTruncatesAndValidates(t *testing.T) {
	s, stub := newDirectorServer(t, "")
	stub.tail["agents:1"] = "hello\nAuthorization: Bearer sk-abcdefghijklmnopqrstuvwx\n"
	out, isErr, msg := callTool(t, s, "fleet_pane_tail", map[string]any{"pane": "freebuff", "lines": 5})
	if isErr {
		t.Fatalf("fleet_pane_tail: %s", msg)
	}
	txt := str(out, "text")
	if strings.Contains(txt, "sk-abcdefghijklmnopqrstuvwx") || !strings.Contains(txt, "<redacted>") {
		t.Errorf("tail not redacted: %q", txt)
	}
	if out["target"] != "agents:1" || out["truncated"] != false {
		t.Errorf("tail shape: %v", out)
	}
	// invalid pane lists valid names
	if _, isErr, msg := callTool(t, s, "fleet_pane_tail", map[string]any{"pane": "ghost"}); !isErr ||
		!strings.Contains(msg, "freebuff") || !strings.Contains(msg, "devin-local") {
		t.Errorf("unknown pane must list valid names: %v %s", isErr, msg)
	}
	// oversize tail truncates on a rune boundary within 16 KiB
	stub.tail["agents:1"] = strings.Repeat("é", 12000)
	out2, isErr, msg := callTool(t, s, "fleet_pane_tail", map[string]any{"pane": "freebuff"})
	if isErr {
		t.Fatalf("tail truncate: %s", msg)
	}
	if out2["truncated"] != true {
		t.Errorf("expected truncated=true")
	}
	t2 := str(out2, "text")
	if len(t2) > paneTailByteCap || !utf8.ValidString(t2) {
		t.Errorf("truncated text invalid: len=%d valid=%v", len(t2), utf8.ValidString(t2))
	}
}

// ---- agent_turns_queue -----------------------------------------------------

func turnsFixture() string {
	return `{"count":5,"scanned":5,"truncated":false,"events":[
 {"_frame":"f1","id":"u1","ts":"2026-12-24T11:55:00Z","source":"freebuff","subject":"nixconfig:e","action":"route|work e","outcome":"in_progress","claims":["scripts/task"],"files_changed":["scripts/task/new.sh"]},
 {"_frame":"f2","id":"u2","ts":"2026-12-24T11:40:00Z","source":"devin","subject":"nixconfig:b","action":"route|work b","outcome":"blocked: waiting","claims":["scripts/task/x.sh"],"files_changed":[]},
 {"_frame":"f3","id":"u3","ts":"2026-12-24T11:50:00Z","source":"agy","subject":"nixconfig:a","action":"fix thing","outcome":"in_progress","claims":["docs/"],"files_changed":["scripts/task/drift.sh"]},
 {"_frame":"f4","id":"u4","ts":"2026-12-10T10:00:00Z","source":"luna","subject":"nixconfig:c","action":"old work","outcome":"in_progress","claims":["hosts/"]},
 {"_frame":"f5","id":"u5","ts":"2026-12-24T11:00:00Z","source":"agy","subject":"nixconfig:d","action":"finished","outcome":"done","claims":["docs/"]}
]}`
}

func TestTurnsQueueLiveStaleDupsDriftSearch(t *testing.T) {
	fake := newFake(t, map[string]func(w http.ResponseWriter, r *http.Request){
		"GET /v1/events": func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(turnsFixture()))
		},
	})
	s, _ := newDirectorServer(t, fake.srv.URL)
	out, isErr, msg := callTool(t, s, "agent_turns_queue", map[string]any{
		"check_claims": []string{"scripts/task"},
	})
	if isErr {
		t.Fatalf("agent_turns_queue: %s", msg)
	}
	live := out["live"].([]any)
	if len(live) != 3 {
		t.Errorf("live = %d, want 3: %v", len(live), live)
	}
	stale := out["stale"].([]any)
	if len(stale) != 1 || str(stale[0].(map[string]any), "subj") != "nixconfig:c" {
		t.Errorf("stale = %v", stale)
	}
	dups := out["dups"].([]any)
	if len(dups) != 1 {
		t.Fatalf("dups = %v", dups)
	}
	dp := dups[0].(map[string]any)
	if dp["route"] != "route" || dp["subjects"] != "nixconfig:b,nixconfig:e" {
		t.Errorf("dup pair: %v", dp)
	}
	// drift on nixconfig:a
	foundDrift := false
	for _, raw := range live {
		m := raw.(map[string]any)
		if m["subj"] == "nixconfig:a" && strings.Contains(str(m, "drift"), "scripts/task/drift.sh") {
			foundDrift = true
		}
	}
	if !foundDrift {
		t.Errorf("nixconfig:a drift missing: %v", live)
	}
	conflicts := out["claim_conflicts"].([]any)
	if len(conflicts) != 3 {
		t.Errorf("claim_conflicts = %d, want 3: %v", len(conflicts), conflicts)
	}
	v := out["verdict"].(map[string]any)
	if v["state"] != "live" || !strings.Contains(str(v, "text"), "overlaps your CLAIM") {
		t.Errorf("verdict = %v", v)
	}
	// weighted q search: both tokens in e and b
	q, isErr, msg := callTool(t, s, "agent_turns_queue", map[string]any{"q": "work route", "limit": 10})
	if isErr {
		t.Fatalf("queue q: %s", msg)
	}
	turns := q["turns"].([]any)
	if q["matched"].(float64) != 2 {
		t.Errorf("matched = %v, want 2", q["matched"])
	}
	if len(turns) == 0 {
		t.Errorf("no turns")
	}
	top := turns[0].(map[string]any)
	if str(top, "hit") == "" || str(top, "snip") == "" {
		t.Errorf("q hit/snippet missing: %v", top)
	}
	// subject verdict
	sv, isErr, msg := callTool(t, s, "agent_turns_queue", map[string]any{"subject": "nixconfig:a"})
	if isErr {
		t.Fatalf("queue subject: %s", msg)
	}
	v2 := sv["verdict"].(map[string]any)
	if v2["state"] != "live" || !strings.Contains(str(v2, "text"), "agy is in_progress on nixconfig:a") {
		t.Errorf("subject verdict = %v", v2)
	}
}

// ---- agent_turns_reap ------------------------------------------------------

func reapFixture(now string) string {
	return `{"count":4,"scanned":4,"truncated":false,"events":[
 {"_frame":"r1","id":"u1","ts":"2026-12-24T10:00:00Z","source":"agy","subject":"nixconfig:new","action":"finished the new thing","outcome":"done","claims":["x"]},
 {"_frame":"r2","id":"u2","ts":"2026-12-24T09:00:00Z","source":"agy","subject":"nixconfig:old","action":"old order","outcome":"in_progress","claims":["x"]},
 {"_frame":"r3","id":"u3","ts":"2026-12-24T08:00:00Z","source":"devin","subject":"nixconfig:crashed","action":"silent order","outcome":"in_progress","claims":["y"]}
]}`
}

func TestTurnsReapSelectsOnlySuperseded(t *testing.T) {
	posts := []string{}
	fake := newFake(t, map[string]func(w http.ResponseWriter, r *http.Request){
		"GET /v1/events": func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(reapFixture("2026-12-24T12:00:00Z")))
		},
		"POST /v1/events": func(w http.ResponseWriter, r *http.Request) {
			posts = append(posts, "post")
			jsonOK(w, map[string]any{"id": "frame9", "duplicate": false})
		},
	})
	s, _ := newDirectorServer(t, fake.srv.URL)
	out, isErr, msg := callTool(t, s, "agent_turns_reap", map[string]any{})
	if isErr {
		t.Fatalf("reap dry: %s", msg)
	}
	if out["dry_run"] != true || out["count"].(float64) != 1 {
		t.Fatalf("dry run shape: %v", out)
	}
	c := out["candidates"].([]any)[0].(map[string]any)
	if c["subj"] != "nixconfig:old" {
		t.Errorf("selected subject = %v, want nixconfig:old (crashed must never be reaped)", c)
	}
	if c["evidence_subj"] != "nixconfig:new" || c["evidence_ts"] != "2026-12-24T10:00" || c["age_min"].(float64) != 180 {
		t.Errorf("evidence/age: %v", c)
	}
	if len(posts) != 0 {
		t.Errorf("dry run posted")
	}
	// execution refused while control is disabled
	if _, isErr, msg := callTool(t, s, "agent_turns_reap", map[string]any{"dry_run": false}); !isErr || !strings.Contains(msg, "FLEET_AGENT_CONTROL_ENABLED") {
		t.Errorf("disabled execute: %v %s", isErr, msg)
	}
	// enabled execution posts one done turn
	s.cfg.AgentControlEnabled = true
	out2, isErr, msg := callTool(t, s, "agent_turns_reap", map[string]any{"dry_run": false})
	if isErr {
		t.Fatalf("reap execute: %s", msg)
	}
	if len(posts) != 1 {
		t.Errorf("expected one post, got %d", len(posts))
	}
	posted := out2["posted"].([]any)
	if len(posted) != 1 || posted[0].(map[string]any)["frame_id"] != "frame9" {
		t.Errorf("posted: %v", posted)
	}
}

// ---- agent_turns_note_post -------------------------------------------------

func TestTurnsNotePostValidateAndDryRun(t *testing.T) {
	posted := 0
	fake := newFake(t, map[string]func(w http.ResponseWriter, r *http.Request){
		"POST /v1/notes": func(w http.ResponseWriter, r *http.Request) {
			posted++
			jsonOK(w, map[string]any{"id": "frameN"})
		},
	})
	s, _ := newDirectorServer(t, fake.srv.URL)
	base := map[string]any{
		"note": "director-test-note", "kind": "decision", "title": "A title",
		"status": "ACCEPTED", "summary": "A summary.", "source": "fleet-director",
	}
	out, isErr, msg := callTool(t, s, "agent_turns_note_post", base)
	if isErr {
		t.Fatalf("note dry: %s", msg)
	}
	if out["dry_run"] != true || posted != 0 {
		t.Errorf("dry run wrote: %v posted=%d", out, posted)
	}
	noteDoc := out["note"].(map[string]any)
	if !strings.Contains(str(noteDoc, "id"), "-") || noteDoc["body"] != "" {
		t.Errorf("note shape: %v", noteDoc)
	}
	// invalid kind
	bad := map[string]any{"note": "x", "kind": "rumor", "title": "t", "status": "ACCEPTED", "summary": "s", "source": "s"}
	if _, isErr, _ := callTool(t, s, "agent_turns_note_post", bad); !isErr {
		t.Errorf("invalid kind must refuse")
	}
	// key material refused
	leak := map[string]any{"note": "x", "kind": "decision", "title": "t", "status": "ACCEPTED", "summary": "s", "source": "s", "body": "token ghp_" + strings.Repeat("a", 30)}
	if _, isErr, msg := callTool(t, s, "agent_turns_note_post", leak); !isErr || !strings.Contains(msg, "key material") {
		t.Errorf("key material must refuse: %v %s", isErr, msg)
	}
	// execute
	execArgs := map[string]any{}
	for k, v := range base {
		execArgs[k] = v
	}
	execArgs["dry_run"] = false
	out2, isErr, msg := callTool(t, s, "agent_turns_note_post", execArgs)
	if isErr {
		t.Fatalf("note execute: %s", msg)
	}
	if posted != 1 || out2["dry_run"] != false {
		t.Errorf("note execute: %v posted=%d", out2, posted)
	}
}

// ---- fleet_agent_dispatch --------------------------------------------------

func dispatchArgs(extra map[string]any) map[string]any {
	a := map[string]any{
		"pane": "agy", "subject": "nixconfig:task-1", "action": "implement the thing",
		"claims": []string{"scripts/task"}, "source": "fleet-director",
	}
	for k, v := range extra {
		a[k] = v
	}
	return a
}

func TestFleetAgentDispatchGuards(t *testing.T) {
	fake := newFake(t, map[string]func(w http.ResponseWriter, r *http.Request){
		"GET /v1/events": func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(`{"count":1,"events":[{"_frame":"f1","ts":"2026-12-24T11:50:00Z","source":"devin","subject":"nixconfig:other","action":"work","outcome":"in_progress","claims":["scripts/task/x.sh"]}]}`))
		},
		"POST /v1/events": func(w http.ResponseWriter, r *http.Request) { jsonOK(w, map[string]any{"id": "f"}) },
	})
	s, stub := newDirectorServer(t, fake.srv.URL)
	free := []string{}

	// idle pane, control enabled, no conflict when claims don't overlap
	s.cfg.AgentControlEnabled = true
	s.cfg.AgentTurnsToken = "turns-token"
	// backoff due (no state file)
	stub.tail["agents:3"] = "ready>"
	out, isErr, msg := callTool(t, s, "fleet_agent_dispatch", dispatchArgs(map[string]any{"claims": []string{"docs/"}}))
	if isErr {
		t.Fatalf("dispatch clean: %s", msg)
	}
	if out["would_refuse"] != false || len(out["guards"].([]any)) != 0 {
		t.Errorf("clean dispatch refused: %v", out)
	}
	_ = free

	// pane-busy
	stub.tail["agents:3"] = "esc to interrupt the work"
	b, _, _ := callTool(t, s, "fleet_agent_dispatch", dispatchArgs(map[string]any{"claims": []string{"docs/"}}))
	if b["would_refuse"] != true || !containsStr(b["guards"], "pane-busy") {
		t.Errorf("busy guard: %v", b)
	}
	// force overrides busy
	bf, _, _ := callTool(t, s, "fleet_agent_dispatch", dispatchArgs(map[string]any{"claims": []string{"docs/"}, "force": true}))
	if bf["would_refuse"] != false {
		t.Errorf("force should override busy: %v", bf)
	}
	// pane-modal
	stub.tail["agents:3"] = "Are you sure you want to continue"
	m, _, _ := callTool(t, s, "fleet_agent_dispatch", dispatchArgs(map[string]any{"claims": []string{"docs/"}}))
	if m["would_refuse"] != true || !containsStr(m["guards"], "pane-modal") {
		t.Errorf("modal guard: %v", m)
	}
	// backoff active
	stub.tail["agents:3"] = "ready>"
	writeBackoff(t, s, backoffEntryJSON("agents:3", 1, 10))
	bo, _, _ := callTool(t, s, "fleet_agent_dispatch", dispatchArgs(map[string]any{"claims": []string{"docs/"}}))
	if bo["would_refuse"] != true || !containsStrPrefix(bo["guards"], "backoff-active:") {
		t.Errorf("backoff guard: %v", bo)
	}
	// claim conflict (claims overlap the live turn scripts/task/x.sh)
	writeBackoff(t, s, `{}`)
	cc, _, _ := callTool(t, s, "fleet_agent_dispatch", dispatchArgs(nil))
	if cc["would_refuse"] != true || !containsStr(cc["guards"], "claim-conflict") || len(cc["conflicts"].([]any)) == 0 {
		t.Errorf("claim conflict guard: %v", cc)
	}
	// allow_claim_overlap overrides
	ca, _, _ := callTool(t, s, "fleet_agent_dispatch", dispatchArgs(map[string]any{"allow_claim_overlap": true}))
	if ca["would_refuse"] != false {
		t.Errorf("allow_claim_overlap should clear claim conflict: %v", ca)
	}
	// control disabled guard
	s.cfg.AgentControlEnabled = false
	cd, _, _ := callTool(t, s, "fleet_agent_dispatch", dispatchArgs(map[string]any{"claims": []string{"docs/"}}))
	if cd["would_refuse"] != true || !containsStr(cd["guards"], "control-disabled") {
		t.Errorf("control guard: %v", cd)
	}
	// nudge_only missing subject
	s.cfg.AgentControlEnabled = true
	n, _, _ := callTool(t, s, "fleet_agent_dispatch", dispatchArgs(map[string]any{
		"claims": []string{"docs/"}, "mode": "nudge_only", "subject": "nixconfig:missing",
	}))
	if n["would_refuse"] != true || !containsStr(n["guards"], "subject-not-found") {
		t.Errorf("nudge_only missing subject: %v", n)
	}
	// missing pane cannot be forced
	gh, _, _ := callTool(t, s, "fleet_agent_dispatch", dispatchArgs(map[string]any{"pane": "ghost", "force": true, "claims": []string{"docs/"}}))
	if gh["would_refuse"] != true || !containsStr(gh["guards"], "pane-absent") {
		t.Errorf("missing pane: %v", gh)
	}
	if _, isErr, _ := callTool(t, s, "fleet_agent_dispatch", dispatchArgs(map[string]any{"pane": "ghost", "force": true, "dry_run": false, "claims": []string{"docs/"}})); !isErr {
		t.Errorf("missing pane execute must error even with force")
	}
	// control characters rejected
	if _, isErr, _ := callTool(t, s, "fleet_agent_dispatch", dispatchArgs(map[string]any{"action": "do\nit", "claims": []string{"docs/"}})); !isErr {
		t.Errorf("newline in action must be rejected")
	}
}

func containsStr(v any, want string) bool {
	arr, _ := v.([]any)
	for _, x := range arr {
		if s, _ := x.(string); s == want {
			return true
		}
	}
	return false
}

func containsStrPrefix(v any, prefix string) bool {
	arr, _ := v.([]any)
	for _, x := range arr {
		if s, _ := x.(string); strings.HasPrefix(s, prefix) {
			return true
		}
	}
	return false
}

func TestFleetAgentDispatchAtomicityAndNudge(t *testing.T) {
	order := []string{}
	fake := newFake(t, map[string]func(w http.ResponseWriter, r *http.Request){
		"GET /v1/events": func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(`{"count":0,"events":[]}`))
		},
		"POST /v1/events": func(w http.ResponseWriter, r *http.Request) {
			order = append(order, "xs-post")
			jsonOK(w, map[string]any{"id": "frame7"})
		},
	})
	s, stub := newDirectorServer(t, fake.srv.URL)
	stub.order = &order
	s.cfg.AgentControlEnabled = true
	s.cfg.AgentTurnsToken = "turns-token"
	writeBackoff(t, s, `{}`)

	// xs failure: tmux must never be touched
	failFake := newFake(t, map[string]func(w http.ResponseWriter, r *http.Request){
		"GET /v1/events": func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(`{"count":0,"events":[]}`))
		},
		"POST /v1/events": func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "upstream down", 500)
		},
	})
	sFail, stubFail := newDirectorServer(t, failFake.srv.URL)
	sFail.cfg.AgentControlEnabled = true
	sFail.cfg.AgentTurnsToken = "turns-token"
	writeBackoff(t, sFail, `{}`)
	if _, isErr, msg := callTool(t, sFail, "fleet_agent_dispatch", dispatchArgs(map[string]any{"dry_run": false, "claims": []string{"docs/"}})); !isErr || !strings.Contains(msg, "tmux was NOT touched") {
		t.Errorf("xs failure must abort before tmux: %v %s", isErr, msg)
	}
	for _, c := range stubFail.calls {
		if strings.Contains(c, "load-buffer") || strings.Contains(c, "paste-buffer") || strings.Contains(c, "send-keys") {
			t.Errorf("tmux was touched after xs failure: %s", c)
		}
	}

	// success path
	out, isErr, msg := callTool(t, s, "fleet_agent_dispatch", dispatchArgs(map[string]any{"dry_run": false, "claims": []string{"docs/"}}))
	if isErr {
		t.Fatalf("dispatch execute: %s", msg)
	}
	if out["nudged"] != true || out["xs_frame_id"] != "frame7" || out["dry_run"] != false {
		t.Errorf("dispatch result: %v", out)
	}
	if out["audit_logged"] != true {
		t.Errorf("audit not logged: %v", out)
	}
	wantLine := "xs nixconfig:task-1 CLAIM=docs/ ACTION=implement the thing — detail on the ledger"
	if !strings.Contains(stub.loadBuf, wantLine) {
		t.Errorf("nudge line = %q, want %q", stub.loadBuf, wantLine)
	}
	// xs post ordered before the first nudge step (load-buffer)
	xsIdx, nudgeIdx := -1, -1
	for i, o := range order {
		if o == "xs-post" && xsIdx < 0 {
			xsIdx = i
		}
		if o == "tmux:load-buffer" && nudgeIdx < 0 {
			nudgeIdx = i
		}
	}
	if xsIdx < 0 || nudgeIdx < 0 || xsIdx > nudgeIdx {
		t.Errorf("order wrong: %v", order)
	}
	for _, c := range stub.calls {
		if strings.Contains(c, "Escape") {
			t.Errorf("nudge used Escape: %s", c)
		}
	}
	// audit file is JSONL
	b, err := os.ReadFile(s.cfg.AgentAuditLog)
	if err != nil || !strings.Contains(string(b), "fleet_agent_dispatch") {
		t.Errorf("audit log missing/bad: %v %s", err, string(b))
	}
}

// ---- agent_hermes ----------------------------------------------------------

func TestAgentHermesPromptsAndIssues(t *testing.T) {
	proxy := newFake(t, map[string]func(w http.ResponseWriter, r *http.Request){
		"GET /api/prompts": func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(`{"ts":"2026-12-24T10:00:00Z","row":"r1","prompt":"first","status":"done","output":"answer one","seconds":5}` + "\n" +
				`{"ts":"2026-12-24T10:05:00Z","row":"r2","prompt":"second token=SUPERSECRET","status":"running"}` + "\n"))
		},
		"POST /api/prompt": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Write([]byte("event: datastar-patch-elements\ndata: elements <span class=\"live\">▸ dispatched</span>\n\n"))
		},
	})
	s, _ := newDirectorServer(t, "")
	s.cfg.TurnsDashboardURL = proxy.srv.URL
	out, isErr, msg := callTool(t, s, "agent_hermes", map[string]any{"action": "list_prompts"})
	if isErr {
		t.Fatalf("list_prompts: %s", msg)
	}
	if out["count"].(float64) != 2 {
		t.Errorf("count = %v", out["count"])
	}
	prompts := out["prompts"].([]any)
	first := prompts[0].(map[string]any)
	if first["row"] != "r2" {
		t.Errorf("newest first expected r2, got %v", first["row"])
	}
	if strings.Contains(first["prompt"].(string), "SUPERSECRET") {
		t.Errorf("prompt output not redacted: %v", first)
	}
	// row filter
	rf, _, _ := callTool(t, s, "agent_hermes", map[string]any{"action": "list_prompts", "row": "r1"})
	if rf["count"].(float64) != 1 || rf["prompts"].([]any)[0].(map[string]any)["output"] != "answer one" {
		t.Errorf("row filter: %v", rf)
	}
	// prompt dry run never posts
	before := len(proxy.hits)
	pd, isErr, msg := callTool(t, s, "agent_hermes", map[string]any{"action": "prompt", "row": "r1", "prompt": "ask hermes"})
	if isErr {
		t.Fatalf("prompt dry: %s", msg)
	}
	if pd["dry_run"] != true || len(proxy.hits) != before {
		t.Errorf("prompt dry run wrote: %v", pd)
	}
	// disabled execute refuses
	if _, isErr, msg := callTool(t, s, "agent_hermes", map[string]any{"action": "prompt", "row": "r1", "prompt": "ask", "dry_run": false}); !isErr || !strings.Contains(msg, "FLEET_AGENT_CONTROL_ENABLED") {
		t.Errorf("disabled prompt: %v %s", isErr, msg)
	}
	// enabled execute reads the immediate ack
	s.cfg.AgentControlEnabled = true
	pe, isErr, msg := callTool(t, s, "agent_hermes", map[string]any{"action": "prompt", "row": "r1", "prompt": "ask hermes", "dry_run": false})
	if isErr {
		t.Fatalf("prompt execute: %s", msg)
	}
	if pe["dispatched"] != true || pe["dry_run"] != false {
		t.Errorf("prompt ack: %v", pe)
	}
	// invalid row refused
	if _, isErr, _ := callTool(t, s, "agent_hermes", map[string]any{"action": "prompt", "row": "bad row!", "prompt": "x"}); !isErr {
		t.Errorf("bad row must refuse")
	}
	// issues ledger tally + filter
	ledger := `{"ts":"2026-12-24T09:00:00Z","class":"trust","source":"a","subject":"s1","evidence":"e","fix":"f"}` + "\n" +
		`{"ts":"2026-12-24T09:10:00Z","class":"lint","source":"b","subject":"s2","evidence":"e","fix":"f"}` + "\n" +
		`{"ts":"2026-12-24T09:20:00Z","class":"trust","source":"c","subject":"s3","evidence":"e","fix":"f"}` + "\n"
	if err := os.WriteFile(s.cfg.IssueLedger, []byte(ledger), 0o600); err != nil {
		t.Fatal(err)
	}
	is, isErr, msg := callTool(t, s, "agent_hermes", map[string]any{"action": "issues"})
	if isErr {
		t.Fatalf("issues: %s", msg)
	}
	if is["count"].(float64) != 3 || is["returned"].(float64) != 3 {
		t.Errorf("issues count: %v", is)
	}
	tally := map[string]float64{}
	for _, raw := range is["classes"].([]any) {
		m := raw.(map[string]any)
		tally[m["class"].(string)] = m["count"].(float64)
	}
	if tally["trust"] != 2 || tally["lint"] != 1 {
		t.Errorf("tally: %v", tally)
	}
	it, _, _ := callTool(t, s, "agent_hermes", map[string]any{"action": "issues", "class": "trust"})
	if it["count"].(float64) != 2 {
		t.Errorf("class filter count: %v", it["count"])
	}
}
