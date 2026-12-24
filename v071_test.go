package main

import (
	"net/http"
	"testing"
)

// v0.7.1: the tool-permission selector must read as MODAL in dispatch.
// Synthetic fixture preserves the exact UI chrome: option row
// `❭ Allow … Exec(task)`, `Bypass mode` / `Deny`, and footer
// `↑↓ select · ←→ 1-4 scope · e edit · ↵ confirm · esc cancel`. Before v0.7.1
// this read IDLE and dispatch said would_refuse=false — a real risk of Enter
// approving Allow.
const v071SelectorTail = `⠀⣤⣶⣦⣴⠿⢿⠿⠃  v3000.17.20
⠀⠻⢿⠿⠃⠀⠀⠀⠀
 Free plan, use /upgrade to access better models · 60% remaining (resets in 2d 22h)
│ xs repo:example-task CLAIM=modules/example.nix ACTION=deploy: build and verify the change — detail on the ledger
 ✓ Invoked skill example-skill
 ✗ git status --short && git log --oneline -5 && git fetch origin
 ✱ Canceled. What should the agent do?
│ xs repo:example-task-2 CLAIM=docs/example.md ACTION=publish: write the draft — detail on the ledger
 ● Running command
 │ $ task checks:quick 2>&1 | tail
 └   -40
❭ Allow       ← ◼◼◼◼ → Once     Exec(task)
  Bypass mode
  Deny
↑↓ select · ←→ 1-4 scope · e edit · ↵ confirm · esc cancel
`

func TestDevinPermissionSelectorIsModalGuard(t *testing.T) {
	if !paneModalRe.MatchString(v071SelectorTail) {
		t.Fatal("paneModalRe must match the permission selector tail")
	}
	fake := newFake(t, map[string]func(w http.ResponseWriter, r *http.Request){
		"GET /v1/events": func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(`{"count":0,"events":[]}`))
		},
	})
	s, stub := newDirectorServer(t, fake.srv.URL)
	s.cfg.AgentControlEnabled = true
	stub.tail["agents:2"] = v071SelectorTail
	out, isErr, msg := callTool(t, s, "fleet_agent_dispatch", map[string]any{
		"pane":    "pane-b",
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
		t.Errorf("selector must refuse with pane-modal: %v", out)
	}
}
