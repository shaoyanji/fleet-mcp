package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

func leaseServer(t *testing.T) (*Server, *tmuxStub) {
	t.Helper()
	turns := newFake(t, map[string]func(w http.ResponseWriter, r *http.Request){
		"GET /v1/events": func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(`{"count":0,"events":[]}`))
		},
	})
	s, stub := newDirectorServer(t, turns.srv.URL)
	s.cfg.AgentControlEnabled = true
	return s, stub
}

func leaseArgs(extra map[string]any) map[string]any {
	m := map[string]any{"dry_run": false}
	for k, v := range extra {
		m[k] = v
	}
	return m
}

func TestFleetLeaseValidationAndDryRunDefault(t *testing.T) {
	s, _ := leaseServer(t)
	// typed resource keys only
	for _, res := range []string{"", "pane-a", "host:no-such-host", "pane:no-such-pane",
		"path:/etc/passwd", "path:../secrets.yaml", "path:docs/../../x", "job:bad id", "cluster:x"} {
		_, isErr, _ := callTool(t, s, "fleet_lease", map[string]any{
			"action": "acquire", "resource": res, "holder": "tester", "dry_run": false,
		})
		if !isErr {
			t.Errorf("resource %q must be rejected", res)
		}
	}
	// valid forms are accepted; host/pane are canonicalized
	for _, res := range []string{"host:CONTROL", "pane:PANE-A", "path:./docs/", "job:job-1"} {
		out, isErr, msg := callTool(t, s, "fleet_lease", map[string]any{
			"action": "list", "resource": res,
		})
		if isErr {
			t.Errorf("valid resource %q rejected: %s", res, msg)
		}
		if out["ok"] != true {
			t.Errorf("list ok: %v", out)
		}
	}
	// mutation defaults to dry_run=true and must not create the store
	store := s.leasePath()
	out, isErr, msg := callTool(t, s, "fleet_lease", map[string]any{
		"action": "acquire", "resource": "host:control", "holder": "tester",
	})
	if isErr {
		t.Fatalf("dry-run acquire: %s", msg)
	}
	if out["dry_run"] != true || out["ttl_minutes"].(float64) != 30 {
		t.Errorf("default dry_run/ttl: %v", out)
	}
	if _, err := os.Stat(store); !os.IsNotExist(err) {
		t.Errorf("dry-run wrote the lease store: %v", err)
	}
	// execution gate: control disabled refuses real execution, dry-run still works
	s.cfg.AgentControlEnabled = false
	if _, isErr, _ := callTool(t, s, "fleet_lease", leaseArgs(map[string]any{
		"action": "acquire", "resource": "host:control", "holder": "tester",
	})); !isErr {
		t.Errorf("execution must be refused while FLEET_AGENT_CONTROL_ENABLED is false")
	}
	if out, isErr, _ := callTool(t, s, "fleet_lease", map[string]any{
		"action": "acquire", "resource": "host:control", "holder": "tester",
	}); isErr || out["control_enabled"] != false {
		t.Errorf("dry-run must still validate with control disabled: %v", out)
	}
	// ttl bounds
	s.cfg.AgentControlEnabled = true
	big, isErr, _ := callTool(t, s, "fleet_lease", map[string]any{
		"action": "acquire", "resource": "host:control", "holder": "tester", "ttl_minutes": 999,
	})
	if isErr || big["ttl_minutes"].(float64) != 240 || big["ttl_clamped"] != true {
		t.Errorf("ttl must clamp to 240: %v", big)
	}
	if _, isErr, _ := callTool(t, s, "fleet_lease", map[string]any{
		"action": "acquire", "resource": "host:control", "holder": "tester", "ttl_minutes": -1,
	}); !isErr {
		t.Errorf("negative ttl must be rejected")
	}
}

func TestFleetLeaseLifecycleIdempotencyForceAndAudit(t *testing.T) {
	s, _ := leaseServer(t)
	now := s.now()
	// acquire
	out, isErr, msg := callTool(t, s, "fleet_lease", leaseArgs(map[string]any{
		"action": "acquire", "resource": "host:control", "holder": "director", "reason": "deploy",
	}))
	if isErr {
		t.Fatalf("acquire: %s", msg)
	}
	if out["would_refuse"] != false || out["dry_run"] != false {
		t.Fatalf("unexpected refusal: %v", out)
	}
	if out["lease"].(map[string]any)["holder"] != "director" {
		t.Fatalf("lease: %v", out["lease"])
	}
	firstAcquired := str(out["lease"].(map[string]any), "acquired_at")
	if firstAcquired != now.UTC().Format(time.RFC3339) {
		t.Errorf("acquired_at = %q", firstAcquired)
	}
	// same holder acquire is idempotent: acquired_at kept, renewed_at/expires refreshed
	s.nowFn = func() time.Time { return now.Add(10 * time.Minute) }
	out2, isErr, msg := callTool(t, s, "fleet_lease", leaseArgs(map[string]any{
		"action": "acquire", "resource": "host:control", "holder": "director", "ttl_minutes": 60,
	}))
	if isErr {
		t.Fatalf("idempotent acquire: %s", msg)
	}
	l2 := out2["lease"].(map[string]any)
	if out2["idempotent"] != true || str(l2, "acquired_at") != firstAcquired || str(l2, "renewed_at") != now.Add(10*time.Minute).UTC().Format(time.RFC3339) {
		t.Errorf("idempotent acquire: %v", out2)
	}
	// renew same holder
	s.nowFn = func() time.Time { return now.Add(20 * time.Minute) }
	out3, isErr, msg := callTool(t, s, "fleet_lease", leaseArgs(map[string]any{
		"action": "renew", "resource": "host:control", "holder": "director", "ttl_minutes": 45,
	}))
	if isErr || out3["lease"].(map[string]any)["ttl_minutes"].(float64) != 45 {
		t.Fatalf("renew: %s %v", msg, out3)
	}
	// another holder: dry-run shows conflict; execute refused; force without reason refused
	s.nowFn = func() time.Time { return now.Add(25 * time.Minute) }
	conf, isErr, msg := callTool(t, s, "fleet_lease", map[string]any{
		"action": "acquire", "resource": "host:control", "holder": "other",
	})
	if isErr {
		t.Fatalf("dry conflict: %s", msg)
	}
	if conf["would_refuse"] != true || !containsStr(conf["guards"], "lease-conflict") {
		t.Errorf("conflict guards: %v", conf)
	}
	if c, ok := conf["conflict"].(map[string]any); !ok || c["holder"] != "director" {
		t.Errorf("conflict holder: %v", conf["conflict"])
	}
	if _, isErr, _ := callTool(t, s, "fleet_lease", leaseArgs(map[string]any{
		"action": "acquire", "resource": "host:control", "holder": "other",
	})); !isErr {
		t.Errorf("executing over another holder without force must fail")
	}
	noReason, isErr, _ := callTool(t, s, "fleet_lease", map[string]any{
		"action": "acquire", "resource": "host:control", "holder": "other", "force": true,
	})
	if isErr || noReason["would_refuse"] != true || !containsStr(noReason["guards"], "reason-required") {
		t.Errorf("force without reason: %v", noReason)
	}
	// force + reason overrides and is audited
	forced, isErr, msg := callTool(t, s, "fleet_lease", leaseArgs(map[string]any{
		"action": "acquire", "resource": "host:control", "holder": "other", "force": true, "reason": "director stalled",
	}))
	if isErr {
		t.Fatalf("force override: %s", msg)
	}
	if forced["overridden"] != true || forced["overridden_holder"] != "director" || forced["audit_logged"] != true {
		t.Errorf("force result: %v", forced)
	}
	b, _ := os.ReadFile(s.cfg.AgentAuditLog)
	if !strings.Contains(string(b), "fleet_lease_force_acquire") || !strings.Contains(string(b), "director stalled") {
		t.Errorf("force override not audited: %s", b)
	}
	// release by another holder needs force+reason too
	if _, isErr, _ := callTool(t, s, "fleet_lease", leaseArgs(map[string]any{
		"action": "release", "resource": "host:control", "holder": "director",
	})); !isErr {
		t.Errorf("release by non-holder without force must fail")
	}
	rel, isErr, msg := callTool(t, s, "fleet_lease", leaseArgs(map[string]any{
		"action": "release", "resource": "host:control", "holder": "other",
	}))
	if isErr || rel["released"] != true {
		t.Fatalf("holder release: %s %v", msg, rel)
	}
	// release is idempotent when no lease exists
	again, isErr, msg := callTool(t, s, "fleet_lease", leaseArgs(map[string]any{
		"action": "release", "resource": "host:control", "holder": "other",
	}))
	if isErr || again["released"] != false {
		t.Errorf("empty release: %s %v", msg, again)
	}
	// renew without a lease refuses
	rn, isErr, msg := callTool(t, s, "fleet_lease", map[string]any{
		"action": "renew", "resource": "host:control", "holder": "other",
	})
	if isErr || rn["would_refuse"] != true || !containsStr(rn["guards"], "lease-not-found") {
		t.Errorf("renew missing: %s %v", msg, rn)
	}
}

func TestFleetLeaseTTLExpiryPrunesAndAudits(t *testing.T) {
	s, _ := leaseServer(t)
	base := s.now()
	_, isErr, msg := callTool(t, s, "fleet_lease", leaseArgs(map[string]any{
		"action": "acquire", "resource": "job:nightly-1", "holder": "director", "ttl_minutes": 30,
	}))
	if isErr {
		t.Fatalf("acquire: %s", msg)
	}
	// still active at 29 minutes
	s.nowFn = func() time.Time { return base.Add(29 * time.Minute) }
	lst, _, _ := callTool(t, s, "fleet_lease", map[string]any{"action": "list"})
	if lst["count"].(float64) != 1 || lst["pruned_expired"].(float64) != 0 {
		t.Errorf("lease must still be active at 29m: %v", lst)
	}
	// expired at 31 minutes: list prunes it, audits the drop, and removes it from disk
	s.nowFn = func() time.Time { return base.Add(31 * time.Minute) }
	lst2, isErr, msg := callTool(t, s, "fleet_lease", map[string]any{"action": "list"})
	if isErr {
		t.Fatalf("list: %s", msg)
	}
	if lst2["count"].(float64) != 0 || lst2["pruned_expired"].(float64) != 1 || lst2["prune_audit_logged"] != true {
		t.Errorf("expiry prune: %v", lst2)
	}
	doc, err := readLeaseDoc(s.leasePath())
	if err != nil || len(doc.Leases) != 0 {
		t.Errorf("expired lease still on disk: %v %v", doc, err)
	}
	b, _ := os.ReadFile(s.cfg.AgentAuditLog)
	if !strings.Contains(string(b), "fleet_lease_expire") || !strings.Contains(string(b), "job:nightly-1") {
		t.Errorf("expiry not audited: %s", b)
	}
	// after expiry another holder can acquire without force
	out, isErr, msg := callTool(t, s, "fleet_lease", leaseArgs(map[string]any{
		"action": "acquire", "resource": "job:nightly-1", "holder": "other",
	}))
	if isErr || out["would_refuse"] != false {
		t.Errorf("acquire after expiry: %s %v", msg, out)
	}
}

func TestFleetLeaseConcurrentWrites(t *testing.T) {
	s, _ := leaseServer(t)
	const n = 12
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			args, _ := json.Marshal(leaseArgs(map[string]any{
				"action": "acquire", "resource": fmt.Sprintf("job:concurrent-%d", i),
				"holder": fmt.Sprintf("worker-%d", i),
			}))
			if _, err := s.toolFleetLease(args); err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("concurrent acquire: %v", err)
	}
	out, isErr, msg := callTool(t, s, "fleet_lease", map[string]any{"action": "list"})
	if isErr {
		t.Fatalf("list: %s", msg)
	}
	if out["count"].(float64) != n {
		t.Errorf("concurrent leases = %v, want %d", out["count"], n)
	}
	// the file on disk is valid JSON
	b, err := os.ReadFile(s.leasePath())
	if err != nil {
		t.Fatalf("read store: %v", err)
	}
	doc := &leaseDoc{}
	if err := json.Unmarshal(b, doc); err != nil || len(doc.Leases) != n {
		t.Errorf("store parse: %v leases=%d", err, len(doc.Leases))
	}

	// same resource, different holders: exactly one wins the race
	var wg2 sync.WaitGroup
	var mu sync.Mutex
	wins := 0
	for i := 0; i < n; i++ {
		wg2.Add(1)
		go func(i int) {
			defer wg2.Done()
			args, _ := json.Marshal(leaseArgs(map[string]any{
				"action": "acquire", "resource": "path:docs/race", "holder": fmt.Sprintf("racer-%d", i),
			}))
			if _, err := s.toolFleetLease(args); err == nil {
				mu.Lock()
				wins++
				mu.Unlock()
			}
		}(i)
	}
	wg2.Wait()
	if wins != 1 {
		t.Errorf("race winners = %d, want exactly 1", wins)
	}
}

func TestFleetTreeSurfacesLeases(t *testing.T) {
	s, _ := leaseServer(t)
	s.invFixture["hosts"].(map[string]any)["relay"] = map[string]any{"kind": "nixos", "status": "active"}
	s.cfg.SentinelURL, s.cfg.SentinelLocalURL = treeSentinelFakes(t)
	for _, res := range []string{"host:control", "host:relay", "pane:pane-a", "path:docs/plan.md", "job:j-42"} {
		if _, isErr, msg := callTool(t, s, "fleet_lease", leaseArgs(map[string]any{
			"action": "acquire", "resource": res, "holder": "director",
		})); isErr {
			t.Fatalf("acquire %s: %s", res, msg)
		}
	}
	out, isErr, msg := callTool(t, s, "fleet_tree", map[string]any{"depth": 2})
	if isErr {
		t.Fatalf("fleet_tree: %s", msg)
	}
	if out["sources"].(map[string]any)["leases"] != "ok" {
		t.Errorf("leases source: %v", out["sources"])
	}
	if out["counts"].(map[string]any)["leases"].(float64) != 5 {
		t.Errorf("lease count: %v", out["counts"])
	}
	byHost := map[string]map[string]any{}
	for _, raw := range out["branches"].([]any) {
		b := raw.(map[string]any)
		byHost[str(b, "host")] = b
	}
	controlLeases := byHost["control"]["leases"].([]any)
	if len(controlLeases) != 4 {
		t.Errorf("control leases = %v, want 4 (host:control, pane:pane-a, path, job)", controlLeases)
	}
	relayLeases := byHost["relay"]["leases"].([]any)
	if len(relayLeases) != 1 || str(relayLeases[0].(map[string]any), "resource") != "host:relay" {
		t.Errorf("relay leases: %v", relayLeases)
	}
	// depth 1 keeps counts only
	out1, _, _ := callTool(t, s, "fleet_tree", map[string]any{"depth": 1})
	b1 := out1["branches"].([]any)[0].(map[string]any)
	if _, ok := b1["leases"]; ok {
		t.Errorf("depth 1 must not include lease rows: %v", b1)
	}
	if b1["counts"].(map[string]any)["leases"].(float64) < 1 {
		t.Errorf("depth 1 counts leases: %v", b1["counts"])
	}
}

func TestFleetDispatchLeaseGuards(t *testing.T) {
	s, stub := leaseServer(t)
	stub.tail["agents:3"] = "ready>"
	// another holder leases the pane and a claim
	for _, res := range []string{"pane:pane-c", "path:docs/plan.md"} {
		if _, isErr, msg := callTool(t, s, "fleet_lease", leaseArgs(map[string]any{
			"action": "acquire", "resource": res, "holder": "human",
		})); isErr {
			t.Fatalf("acquire %s: %s", res, msg)
		}
	}
	out, isErr, msg := callTool(t, s, "fleet_agent_dispatch", dispatchArgs(map[string]any{"claims": []string{"docs/plan.md"}}))
	if isErr {
		t.Fatalf("dispatch: %s", msg)
	}
	if out["would_refuse"] != true || !containsStr(out["guards"], "lease-conflict") {
		t.Errorf("lease conflict guard: %v", out)
	}
	if len(out["lease_conflicts"].([]any)) != 2 {
		t.Errorf("lease_conflicts = %v, want pane + path", out["lease_conflicts"])
	}
	// force passes the lease guard
	forced, _, _ := callTool(t, s, "fleet_agent_dispatch", dispatchArgs(map[string]any{
		"claims": []string{"docs/plan.md"}, "force": true,
	}))
	if forced["would_refuse"] != false {
		t.Errorf("force should clear lease guard: %v", forced)
	}
	// same holder passes without force
	for _, res := range []string{"pane:pane-c", "path:docs/plan.md"} {
		if _, isErr, msg := callTool(t, s, "fleet_lease", leaseArgs(map[string]any{
			"action": "acquire", "resource": res, "holder": "fleet-director", "force": true, "reason": "take over smoke",
		})); isErr {
			t.Fatalf("force acquire %s: %s", res, msg)
		}
	}
	same, _, _ := callTool(t, s, "fleet_agent_dispatch", dispatchArgs(map[string]any{"claims": []string{"docs/plan.md"}}))
	if same["would_refuse"] != false || containsStr(same["guards"], "lease-conflict") {
		t.Errorf("same holder must pass: %v", same)
	}
}

func TestFleetPowerLeaseGuards(t *testing.T) {
	s := powerServer(t)
	s.cfg.AgentControlEnabled = true
	s.probe = func(host string) (bool, string) { return false, "100.64.0.2" }
	s.relay = func(ctx context.Context, cmd, host string) (string, error) {
		if cmd == "guards" {
			return `{"active_guards":[]}`, nil
		}
		return "ok", nil
	}
	if _, isErr, msg := callTool(t, s, "fleet_lease", leaseArgs(map[string]any{
		"action": "acquire", "resource": "host:host-a", "holder": "human",
	})); isErr {
		t.Fatalf("acquire host:host-a: %s", msg)
	}
	// wake dry-run refuses on another holder's lease; force clears it
	wk, isErr, msg := callTool(t, s, "fleet_wake", map[string]any{"host": "host-a"})
	if isErr {
		t.Fatalf("wake: %s", msg)
	}
	if wk["would_refuse"] != true || wk["lease_conflict"] == nil || !strings.Contains(str(wk, "reason"), "lease_conflict") {
		t.Errorf("wake lease guard: %v", wk)
	}
	wkf, isErr, msg := callTool(t, s, "fleet_wake", map[string]any{"host": "host-a", "force": true})
	if isErr || wkf["would_refuse"] != false {
		t.Errorf("wake force: %s %v", msg, wkf)
	}
	// shutdown dry-run refuses on the lease too
	s.probe = func(host string) (bool, string) { return true, "100.64.0.2" }
	sd, isErr, msg := callTool(t, s, "fleet_shutdown", map[string]any{"host": "host-a"})
	if isErr {
		t.Fatalf("shutdown: %s", msg)
	}
	if sd["would_refuse"] != true || sd["lease_conflict"] == nil || !strings.Contains(str(sd, "reason"), "lease_conflict") {
		t.Errorf("shutdown lease guard: %v", sd)
	}
	sdf, isErr, msg := callTool(t, s, "fleet_shutdown", map[string]any{"host": "host-a", "force": true})
	if isErr || sdf["would_refuse"] != false {
		t.Errorf("shutdown force: %s %v", msg, sdf)
	}
}
