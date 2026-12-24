package main

import (
	"net/http"
	"testing"
)

// v0.7.1: devin's tool-permission selector must read as MODAL in dispatch.
// Fixture is the real agents:2.1 tail (2026-12-24): option row `❭ Allow …
// Exec(task)`, `Bypass mode` / `Deny`, and footer `↑↓ select · ←→ 1-4 scope ·
// e edit · ↵ confirm · esc cancel`. Before v0.7.1 this read IDLE and dispatch
// said would_refuse=false — a real risk of Enter approving Allow.
const v071Devin2121Tail = `⠀⣤⣶⣦⣴⠿⢿⠿⠃  v3000.17.20
⠀⠻⢿⠿⠃⠀⠀⠀⠀
 Free plan, use /upgrade to access better models · 60% remaining (resets in 2d 22h)
│ xs nixconfig:fleet-power-helper-indent-1224 CLAIM=modules/services/fleet-power-relay.nix ACTION=deploy: deploy
│ frieren to 27921afb and verify the helper and the tailscale SSH guard, push, post done with commit+gate —
│ detail on the ledger
 ✓ Invoked skill xs-turns
 ✓ Invoked skill nixos-host-switch
 ✗ git status --short && git log --oneline -5 && git fetch origin && git rev-list --left-right --count HEAD...or…
 ✗ git cat-file -t 27921afb 2>/dev/null; git log --oneline -3 27921afb 2>/dev/null || echo "not local"
 ✱ Canceled. What should Devin do?
│ xs nixconfig:halibel-1224-100 CLAIM=published/wall/2026-12-24,mataroa NY draft ACTION=publish: halibel wall
│ plates + mataroa draft from the repo — detail on the ledger
 ● Running command
 │ $ task agents:xs:list SUBJECT=nixconfig:halibel-1224-100 CLAIM='published/wall/2026-12-24,mataroa' 2>&1 | tail
 └   -40
❭ Allow       ← ◼◼◼◼ → Once     Exec(task)
  Bypass mode
  Deny
↑↓ select · ←→ 1-4 scope · e edit · ↵ confirm · esc cancel
`

func TestDevinPermissionSelectorIsModalGuard(t *testing.T) {
	if !paneModalRe.MatchString(v071Devin2121Tail) {
		t.Fatal("paneModalRe must match the real agents:2.1 devin permission selector tail")
	}
	fake := newFake(t, map[string]func(w http.ResponseWriter, r *http.Request){
		"GET /v1/events": func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(`{"count":0,"events":[]}`))
		},
	})
	s, stub := newDirectorServer(t, fake.srv.URL)
	s.cfg.AgentControlEnabled = true
	stub.tail["agents:2"] = v071Devin2121Tail
	out, isErr, msg := callTool(t, s, "fleet_agent_dispatch", map[string]any{
		"pane":    "devin-local",
		"subject": "nixconfig:modal-smoke",
		"action":  "dry-run only",
		"claims":  []string{"docs/"},
		"dry_run": true,
		"source":  "fleet-director",
	})
	if isErr {
		t.Fatalf("fleet_agent_dispatch: %s", msg)
	}
	if out["would_refuse"] != true || !containsStr(out["guards"], "pane-modal") {
		t.Errorf("devin selector must refuse with pane-modal: %v", out)
	}
}
