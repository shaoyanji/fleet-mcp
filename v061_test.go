package main

import (
	"net/http"
	"strings"
	"testing"
)

// v0.6.1: fleet_panes hydrates xs + roster claim/newest from the agent-turns
// client directly (no `os xs` CLI/env dependency), and the dispatch
// eligibility rule is shared with fleet_agent_dispatch.

const v061TurnsBody = `{"count":4,"events":[
 {"_frame":"f4","ts":"2026-12-24T11:55:00Z","source":"coder","subject":"nixconfig:other","action":"older done","outcome":"done"},
 {"_frame":"f3","ts":"2026-12-24T11:50:00Z","source":"coder","subject":"nixconfig:dv-live","action":"still working","outcome":"in_progress","rationale":"token=SUPERSECRET123"},
 {"_frame":"f2","ts":"2026-12-24T11:40:00Z","source":"pane-a","subject":"nixconfig:fb-task","action":"work","outcome":"in_progress"},
 {"_frame":"f1","ts":"2026-12-24T10:00:00Z","source":"pane-a","subject":"nixconfig:fb-task","action":"old done","outcome":"done"}
]}`

func v061TurnsFake(t *testing.T) *fakeUpstream {
	t.Helper()
	return newFake(t, map[string]func(w http.ResponseWriter, r *http.Request){
		"GET /v1/events": func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(v061TurnsBody))
		},
	})
}

const v061PanesFixture = `{"ts":"2026-12-24T12:00:00Z","host":"control","read_only":true,
 "hosts":[{"via":"local","status":"ok","host":"control","detail":""}],
 "panes":[{"host":"control","lane":"agents:1.1","cmd":"pane-a","cpu_pct":0,"alt_screen":false,"state":"STALL","quiet_s":1200,"flag":"unchanged 1200s+","last":"$","title":"t"}],
 "roster":{"source":"override","declared":5,"rows":[
   {"control":"control","session":"agents","window":"1","name":"pane-a","agent":"pane-a","state":"STALL","note":"","claim":"-","newest":"-"},
   {"control":"control","session":"agents","window":"2","name":"pane-b","agent":"coder","state":"STALL","note":"","claim":"-","newest":"-"},
   {"control":"control","session":"agents","window":"3","name":"pane-c","agent":"pane-c","state":"MODAL","note":"","claim":"-","newest":"-"},
   {"control":"control","session":"agents","window":"4","name":"busy-lane","agent":"busy","state":"BUSY","note":"","claim":"-","newest":"-"},
   {"control":"control","session":"agents","window":"5","name":"absent-lane","agent":"x","state":"ABSENT","note":"quota","claim":"-","newest":"-"}]},
 "xs":{"state":"unavailable:no-answer","meta":"","live":[]},
 "git":[],"counts":{"panes":1}}`

func TestFleetPanesHydratesXsFromAgentTurns(t *testing.T) {
	fake := v061TurnsFake(t)
	s, stub := newDirectorServer(t, fake.srv.URL)
	stub.fixture = v061PanesFixture
	out, isErr, msg := callTool(t, s, "fleet_panes", map[string]any{"local_only": true})
	if isErr {
		t.Fatalf("fleet_panes: %s", msg)
	}
	xs := out["xs"].(map[string]any)
	if xs["state"] != "ok" {
		t.Errorf("xs.state = %v, want ok", xs["state"])
	}
	live, _ := xs["live"].([]any)
	if len(live) != 2 {
		t.Errorf("xs.live len = %d, want 2 (newest per subject, done excluded): %v", len(live), live)
	}
	rows := out["roster"].(map[string]any)["rows"].([]any)
	fb := rows[0].(map[string]any)
	if fb["claim"] != "nixconfig:fb-task" {
		t.Errorf("pane-a claim = %v", fb["claim"])
	}
	if n := str(fb, "newest"); !strings.Contains(n, "in_progress") || !strings.Contains(n, "11:40") {
		t.Errorf("pane-a newest = %q", n)
	}
	// rationale with a token shape is redacted
	for _, raw := range live {
		m := raw.(map[string]any)
		if strings.Contains(str(m, "rationale"), "SUPERSECRET123") {
			t.Errorf("xs rationale not redacted: %v", m)
		}
	}
}

func TestFleetPanesEligibilityParity(t *testing.T) {
	// Pure rule table.
	cases := []struct {
		state string
		due   bool
		claim bool
		want  bool
	}{
		{"IDLE", true, false, true},
		{"NEW", true, false, true},
		{"STALL", true, false, true},
		{"SHELL", true, false, true},
		{"STALL", true, true, false},
		{"IDLE", true, true, false},
		{"STALL", false, false, false},
		{"MODAL", true, false, false},
		{"BUSY", true, false, false},
		{"ABSENT", true, false, false},
		{"DEAD", true, false, false},
		{"MISSING", true, false, false},
		{"UNREAD", true, false, false},
	}
	for _, c := range cases {
		if got := laneEligible(c.state, c.due, c.claim); got != c.want {
			t.Errorf("laneEligible(%s,%v,%v)=%v want %v", c.state, c.due, c.claim, got, c.want)
		}
	}

	fake := newFake(t, map[string]func(w http.ResponseWriter, r *http.Request){
		"GET /v1/events": func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(`{"count":1,"events":[{"_frame":"f3","ts":"2026-12-24T11:50:00Z","source":"coder","subject":"nixconfig:dv-live","action":"still working","outcome":"in_progress"}]}`))
		},
	})
	s, stub := newDirectorServer(t, fake.srv.URL)
	stub.fixture = v061PanesFixture
	out, isErr, msg := callTool(t, s, "fleet_panes", map[string]any{"local_only": true})
	if isErr {
		t.Fatalf("fleet_panes: %s", msg)
	}
	rows := out["roster"].(map[string]any)["rows"].([]any)
	fb := rows[0].(map[string]any)    // unclaimed quiet STALL -> eligible idle prompt
	dv := rows[1].(map[string]any)    // quiet STALL with live claim -> not eligible
	paneC := rows[2].(map[string]any) // MODAL -> not eligible
	busy := rows[3].(map[string]any)  // BUSY -> not eligible
	abs := rows[4].(map[string]any)   // ABSENT -> not eligible
	if fb["eligible_for_dispatch"] != true || fb["stall_kind"] != "idle-prompt" {
		t.Errorf("unclaimed quiet lane: %v", fb)
	}
	if dv["eligible_for_dispatch"] != false || dv["stall_kind"] != "claimed-stall" {
		t.Errorf("claimed quiet lane: %v", dv)
	}
	if dv["claim"] != "nixconfig:dv-live" {
		t.Errorf("coder claim = %v", dv["claim"])
	}
	for name, row := range map[string]map[string]any{"pane-c": paneC, "busy": busy, "absent": abs} {
		if row["eligible_for_dispatch"] != false {
			t.Errorf("%s must not be eligible: %v", name, row)
		}
	}
	// active backoff clears eligibility on the otherwise idle pane-a lane
	writeBackoff(t, s, backoffEntryJSON("agents:1", 1, 10))
	out2, _, _ := callTool(t, s, "fleet_panes", map[string]any{"local_only": true})
	rows2 := out2["roster"].(map[string]any)["rows"].([]any)
	if rows2[0].(map[string]any)["eligible_for_dispatch"] != false {
		t.Errorf("active backoff must clear eligibility: %v", rows2[0])
	}
}

func TestDispatchLaneClaimedStallAndIdleParity(t *testing.T) {
	fake := newFake(t, map[string]func(w http.ResponseWriter, r *http.Request){
		"GET /v1/events": func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(`{"count":1,"events":[{"_frame":"f1","ts":"2026-12-24T11:50:00Z","source":"pane-c","subject":"nixconfig:paneC-live","action":"work","outcome":"in_progress","claims":["scripts/task/y.sh"]}]}`))
		},
	})
	s, stub := newDirectorServer(t, fake.srv.URL)
	s.cfg.AgentControlEnabled = true
	s.cfg.AgentTurnsToken = "turns-token"
	// paneC is quiet at an empty prompt but owns a live in_progress turn: claimed-stall.
	stub.tail["agents:3"] = "ready>"
	out, isErr, msg := callTool(t, s, "fleet_agent_dispatch", dispatchArgs(map[string]any{"claims": []string{"docs/"}}))
	if isErr {
		t.Fatalf("dispatch: %s", msg)
	}
	if out["would_refuse"] != true || !containsStr(out["guards"], "lane-claimed-stall") {
		t.Errorf("claimed quiet lane guard: %v", out)
	}
	// force overrides the quiet-claim guard like pane-busy/modal/backoff
	forced, _, _ := callTool(t, s, "fleet_agent_dispatch", dispatchArgs(map[string]any{"claims": []string{"docs/"}, "force": true}))
	if forced["would_refuse"] != false {
		t.Errorf("force should clear lane-claimed-stall: %v", forced)
	}
}
