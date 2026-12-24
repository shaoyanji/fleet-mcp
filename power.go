package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

var macRe = regexp.MustCompile(`^[0-9a-f]{2}(:[0-9a-f]{2}){5}$`)

// Power control is the one call that can end a session somebody is using, so
// the defaults point at safety: dry_run defaults to TRUE in both tools, the
// target must exist in the compiled inventory with a MAC (wake) and a policy
// that is not "deny", and the actual bytes leave through a locked-down relay
// host (an ssh forced-command helper with a strict host allowlist). The
// control and relay hosts, the extra deny list, status=preserved and
// power_policy=deny are ALWAYS denied; force cannot override them.

const relayUnavailable = "power relay unavailable"

// relay runs one command on the relay host's forced-command helper. Tests replace it.
type relayFunc func(ctx context.Context, cmd, host string) (string, error)

func (s *Server) powerRelay(ctx context.Context, cmd, host string) (string, error) {
	if s.cfg.RelayTarget == "" {
		return "", fmt.Errorf("%s: FLEET_POWER_RELAY is unset", relayUnavailable)
	}
	args := []string{
		"-i", s.cfg.RelayKey, "-o", "IdentitiesOnly=yes", "-o", "BatchMode=yes",
		"-o", "ConnectTimeout=8", "-o", "StrictHostKeyChecking=yes",
		"-o", "UserKnownHostsFile=" + s.cfg.RelayKnownHosts,
		s.cfg.RelayTarget, cmd, host,
	}
	ctx, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	c := exec.CommandContext(ctx, "ssh", args...)
	out, err := c.CombinedOutput()
	txt := strings.TrimSpace(string(out))
	if err != nil {
		return txt, fmt.Errorf("%s: %s", relayUnavailable, redactSecrets(truncateStr(txt, 300)))
	}
	return txt, nil
}

func (s *Server) relayCall(ctx context.Context, cmd, host string) (string, error) {
	fn := s.relay
	if fn == nil {
		fn = s.powerRelay
	}
	return fn(ctx, cmd, host)
}

// hostOnline reports the live tailnet state of an inventory host (peer lookup
// through the same join fleet_host uses). Tests replace probe.
func (s *Server) hostOnline(host string) (bool, string) {
	if s.probe != nil {
		return s.probe(host)
	}
	_, hosts, err := s.inventory()
	if err != nil {
		return false, ""
	}
	h, ok := hosts[host]
	if !ok {
		return false, ""
	}
	hm, _ := h.(map[string]any)
	ts, err := s.tailnet()
	if err != nil || ts == nil {
		return false, ""
	}
	p := s.joinPeer(ts, host, hm)
	if p == nil {
		return false, ""
	}
	ip := ""
	if len(p.TailscaleIPs) > 0 {
		ip = p.TailscaleIPs[0]
	}
	return p.Online, ip
}

// ---- shared validation ----------------------------------------------------

func (s *Server) powerTarget(host string) (map[string]any, error) {
	_, hosts, err := s.inventory()
	if err != nil {
		return nil, err
	}
	h, ok := hosts[host]
	if !ok {
		names := []string{}
		for n, hv := range hosts {
			hm, _ := hv.(map[string]any)
			if str(hm, "status") == "preserved" {
				continue
			}
			if str(mapOf(hm, "network"), "mac") != "" {
				names = append(names, n)
			}
		}
		sort.Strings(names)
		return nil, fmt.Errorf("unknown host %q (INVALID_REQUEST); hosts with a MAC (wakeable): %s", host, strings.Join(names, ", "))
	}
	hm, _ := h.(map[string]any)
	return hm, nil
}

// powerPolicy is the effective policy: inventory network.power_policy, with
// the hard denials (control host self, relay host, FLEET_DENY_SHUTDOWN_HOSTS,
// status=preserved) always applied on top.
func (s *Server) powerPolicy(host string, h map[string]any) (policy, reason string) {
	self := ""
	relay := ""
	deny := []string{}
	if s.cfg != nil {
		self = strings.ToLower(strings.TrimSpace(s.cfg.HostName))
		relay = strings.ToLower(strings.TrimSpace(s.cfg.RelayHost))
		deny = s.cfg.DenyShutdownHosts
	}
	if self != "" && host == self {
		return "deny", "self: fleet-mcp runs on " + self + " — a shutdown takes the server and every local upstream down with it"
	}
	if relay != "" && host == relay {
		return "deny", "the power relay host: shutting it down removes the relay itself"
	}
	for _, d := range deny {
		if strings.ToLower(strings.TrimSpace(d)) == host {
			return "deny", "policy deny list (FLEET_DENY_SHUTDOWN_HOSTS)"
		}
	}
	if str(h, "status") == "preserved" {
		return "deny", "inventory status=preserved: a host kept asleep by design is never powered"
	}
	net := mapOf(h, "network")
	if p := str(net, "power_policy"); p != "" {
		if p == "deny" {
			return "deny", "inventory network.power_policy=deny"
		}
		return p, ""
	}
	return "allow", ""
}

func (s *Server) wakeableHosts() []string {
	_, hosts, err := s.inventory()
	if err != nil {
		return nil
	}
	out := []string{}
	for n, hv := range hosts {
		hm, _ := hv.(map[string]any)
		if !macRe.MatchString(strings.ToLower(strings.TrimSpace(str(mapOf(hm, "network"), "mac")))) {
			continue
		}
		if p, _ := s.powerPolicy(n, hm); p == "deny" {
			continue
		}
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// ---- fleet_wake -----------------------------------------------------------

// powerLeaseGuard checks host:<host> against active leases. The power tools
// act as holder "fleet-mcp@<host>"; another holder's lease refuses unless
// force=true, and a forced bypass is audited by the caller.
func (s *Server) powerLeaseGuard(host string, force bool) (conflict map[string]any, reason string, err error) {
	actor := "fleet-mcp@" + s.cfg.HostName
	conflicts, _, _, lerr := s.leaseConflicts([]string{"host:" + host}, actor)
	if lerr != nil {
		return nil, "lease_unavailable: " + redactSecrets(truncateStr(lerr.Error(), 180)), lerr
	}
	if len(conflicts) == 0 {
		return nil, "", nil
	}
	conflict = conflicts[0]
	reason = fmt.Sprintf("lease_conflict: host:%s is leased by %s until %s; pass force=true to override (audited)", host, str(conflict, "holder"), str(conflict, "expires_at"))
	if force {
		reason = ""
	}
	return conflict, reason, nil
}

func (s *Server) toolFleetWake(args json.RawMessage) (any, error) {
	var a struct {
		Host        string `json:"host"`
		DryRun      *bool  `json:"dry_run"`
		WaitSeconds int    `json:"wait_seconds"`
		Force       bool   `json:"force"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("fleet_wake: %w", err)
	}
	dryRun := true
	if a.DryRun != nil {
		dryRun = *a.DryRun
	}
	host := strings.ToLower(strings.TrimSpace(a.Host))
	if host == "" {
		return nil, fmt.Errorf("fleet_wake: host is required (INVALID_REQUEST); wakeable: %s", strings.Join(s.wakeableHosts(), ", "))
	}
	if a.WaitSeconds < 0 || a.WaitSeconds > 120 {
		return nil, fmt.Errorf("fleet_wake: wait_seconds must be 0-120 (got %d)", a.WaitSeconds)
	}
	h, err := s.powerTarget(host)
	if err != nil {
		return nil, fmt.Errorf("fleet_wake: %w", err)
	}
	net := mapOf(h, "network")
	mac := strings.ToLower(strings.TrimSpace(str(net, "mac")))
	policy, reason := s.powerPolicy(host, h)
	res := map[string]any{
		"target": host, "dry_run": dryRun, "mac": mac, "lan_ip": str(net, "lan_ip"),
		"policy": policy, "relay": s.relayName(),
	}
	if policy == "deny" {
		res["would_refuse"] = true
		res["reason"] = "policy_deny: " + reason
		if dryRun {
			res["ok"] = true
			return res, nil
		}
		return nil, fmt.Errorf("fleet_wake: %s is power-denied: %s", host, reason)
	}
	if mac == "" || !macRe.MatchString(mac) {
		res["would_refuse"] = true
		res["reason"] = "no_mac: inventory.toml has no valid network.mac for this host"
		res["wakeable"] = s.wakeableHosts()
		if dryRun {
			res["ok"] = true
			return res, nil
		}
		return nil, fmt.Errorf("fleet_wake: %s has no valid network.mac in inventory.toml (cannot wake); wakeable: %s", host, strings.Join(s.wakeableHosts(), ", "))
	}
	online, ip := s.hostOnline(host)
	res["online_now"] = online
	if ip != "" {
		res["tailnet_ip"] = ip
	}
	if online {
		res["already_online"] = true
		res["packet_sent"] = false
		res["ok"] = true
		res["reason"] = "host is already online on the tailnet"
		return res, nil
	}
	leaseConflict, leaseReason, leaseErr := s.powerLeaseGuard(host, a.Force)
	if leaseErr != nil {
		res["would_refuse"] = true
		res["reason"] = leaseReason
		res["lease_unavailable"] = true
		if dryRun {
			res["ok"] = true
			return res, nil
		}
		return nil, fmt.Errorf("fleet_wake: %s: %s", host, leaseReason)
	}
	if leaseConflict != nil {
		res["lease_conflict"] = leaseConflict
		if !a.Force {
			res["would_refuse"] = true
			res["reason"] = leaseReason
			if dryRun {
				res["ok"] = true
				return res, nil
			}
			return nil, fmt.Errorf("fleet_wake: %s", leaseReason)
		}
	}
	res["command"] = "wake " + host
	if dryRun {
		res["ok"] = true
		res["would_refuse"] = false
		res["would_run"] = "ssh " + s.relayName() + " relay: wake " + host + " (magic packet from the LAN)"
		return res, nil
	}
	if !s.cfg.PowerEnabled {
		return nil, fmt.Errorf("fleet_wake: power execution is disabled on %s (FLEET_POWER_ENABLED is not true); dry_run=true still validates", s.cfg.HostName)
	}
	ctx := context.Background()
	out, rerr := s.relayCall(ctx, "wake", host)
	res["relay_output"] = truncateStr(out, 300)
	if rerr != nil {
		return nil, fmt.Errorf("fleet_wake: %w", rerr)
	}
	res["packet_sent"] = true
	res["ok"] = true
	res["would_refuse"] = false
	if a.WaitSeconds > 0 {
		start := time.Now()
		deadline := start.Add(time.Duration(a.WaitSeconds) * time.Second)
		for {
			if on, _ := s.hostOnline(host); on {
				res["status"] = "awake"
				res["reachable_after_sec"] = int(time.Since(start).Seconds())
				break
			}
			if time.Now().After(deadline) {
				res["status"] = "timeout_no_link"
				break
			}
			time.Sleep(5 * time.Second)
		}
	}
	if leaseConflict != nil && a.Force {
		res["lease_override_audited"] = s.leaseAudit(map[string]any{
			"action": "lease_override_guard", "tool": "fleet_wake",
			"actor": "fleet-mcp@" + s.cfg.HostName, "host": host,
			"lease_conflict": leaseConflict, "force": true,
		})
	}
	s.audit("wake", host, res)
	return res, nil
}

func init() {}

// ---- fleet_shutdown -------------------------------------------------------

func (s *Server) toolFleetShutdown(args json.RawMessage) (any, error) {
	var a struct {
		Host    string `json:"host"`
		DryRun  *bool  `json:"dry_run"`
		Confirm string `json:"confirm"`
		Force   bool   `json:"force"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("fleet_shutdown: %w", err)
	}
	dryRun := true
	if a.DryRun != nil {
		dryRun = *a.DryRun
	}
	host := strings.ToLower(strings.TrimSpace(a.Host))
	if host == "" {
		return nil, errors.New("fleet_shutdown: host is required (INVALID_REQUEST)")
	}
	h, err := s.powerTarget(host)
	if err != nil {
		return nil, fmt.Errorf("fleet_shutdown: %w", err)
	}
	policy, reason := s.powerPolicy(host, h)
	res := map[string]any{
		"target": host, "dry_run": dryRun, "policy": policy, "force": a.Force,
		"relay": s.relayName(), "command": "shutdown " + host,
	}
	if policy == "deny" {
		res["would_refuse"] = true
		res["reason"] = "policy_deny: " + reason
		if dryRun {
			res["ok"] = true
			return res, nil
		}
		return nil, fmt.Errorf("fleet_shutdown: %s is power-denied: %s (force cannot override policy)", host, reason)
	}
	online, _ := s.hostOnline(host)
	res["online_now"] = online
	if !online {
		res["already_offline"] = true
		res["ok"] = true
		res["reason"] = "host is already offline on the tailnet"
		return res, nil
	}
	if !dryRun {
		if strings.TrimSpace(a.Confirm) != host {
			return nil, fmt.Errorf("fleet_shutdown: confirm must equal the host name %q to issue a real shutdown (got %q)", host, a.Confirm)
		}
		if !s.cfg.PowerEnabled {
			return nil, fmt.Errorf("fleet_shutdown: power execution is disabled on %s (FLEET_POWER_ENABLED is not true); dry_run=true still validates", s.cfg.HostName)
		}
	}
	// active-work guards: asked of the relay, because only the LAN side can see
	// host-a's sessions and relay's restic units.
	guards := []string{}
	guardsChecked := false
	guardsErr := ""
	ctx := context.Background()
	out, gerr := s.relayCall(ctx, "guards", host)
	if gerr != nil {
		guardsErr = gerr.Error()
		res["guards_error"] = guardsErr
	} else {
		guardsChecked = true
		var gdoc struct {
			ActiveGuards []string `json:"active_guards"`
		}
		if jerr := json.Unmarshal([]byte(out), &gdoc); jerr != nil {
			guardsChecked = false
			// Never echo raw relay output unredacted or unbounded: a proxy HTML
			// page or stray credential must not reach the caller or the error.
			snippet := redactSecrets(strings.TrimSpace(out))
			if len(snippet) > 180 {
				snippet = truncateStr(snippet, 180)
			}
			guardsErr = truncateStr("relay guards answer was not JSON: "+snippet, 240)
			res["guards_error"] = guardsErr
		} else {
			guards = gdoc.ActiveGuards
			if guards == nil {
				guards = []string{}
			}
		}
	}
	if guardsErr != "" {
		guardsErr = truncateStr(redactSecrets(guardsErr), 240)
		res["guards_error"] = guardsErr
	}
	res["guards_checked"] = guardsChecked
	res["active_guards"] = guards
	if !guardsChecked {
		res["would_refuse"] = true
		res["reason"] = "guards_unavailable: cannot prove the host is idle (fail-closed)"
		if dryRun {
			res["ok"] = true
			return res, nil
		}
		return nil, fmt.Errorf("fleet_shutdown: %s: %s — refusing to power off a host whose active work cannot be checked", host, guardsErr)
	}
	// v0.7.0 pre-flight: active lease on host:<host> (same holder or force passes).
	leaseConflict, leaseReason, leaseErr := s.powerLeaseGuard(host, a.Force)
	if leaseErr != nil {
		res["would_refuse"] = true
		res["reason"] = leaseReason
		res["lease_unavailable"] = true
		if dryRun {
			res["ok"] = true
			return res, nil
		}
		return nil, fmt.Errorf("fleet_shutdown: %s: %s", host, leaseReason)
	}
	if leaseConflict != nil {
		res["lease_conflict"] = leaseConflict
		if !a.Force {
			res["would_refuse"] = true
			res["reason"] = leaseReason
			if dryRun {
				res["ok"] = true
				return res, nil
			}
			return nil, fmt.Errorf("fleet_shutdown: %s", leaseReason)
		}
	}
	if len(guards) > 0 && !a.Force {
		res["would_refuse"] = true
		res["reason"] = "active_guards: " + strings.Join(guards, ", ")
		if dryRun {
			res["ok"] = true
			return res, nil
		}
		return nil, fmt.Errorf("fleet_shutdown: %s has active guards (%s); pass force=true only after checking them", host, strings.Join(guards, ", "))
	}
	if dryRun {
		res["ok"] = true
		res["would_refuse"] = false
		res["would_run"] = "ssh " + s.relayName() + " relay: shutdown " + host
		return res, nil
	}
	out, rerr := s.relayCall(ctx, "shutdown", host)
	res["relay_output"] = truncateStr(out, 300)
	if rerr != nil {
		return nil, fmt.Errorf("fleet_shutdown: %w", rerr)
	}
	res["ok"] = true
	res["would_refuse"] = false
	res["shutdown_issued"] = true
	deadline := time.Now().Add(45 * time.Second)
	for {
		if on, _ := s.hostOnline(host); !on {
			res["status"] = "offline"
			break
		}
		if time.Now().After(deadline) {
			res["status"] = "still_online"
			break
		}
		time.Sleep(5 * time.Second)
	}
	if leaseConflict != nil && a.Force {
		res["lease_override_audited"] = s.leaseAudit(map[string]any{
			"action": "lease_override_guard", "tool": "fleet_shutdown",
			"actor": "fleet-mcp@" + s.cfg.HostName, "host": host,
			"lease_conflict": leaseConflict, "force": true,
		})
	}
	s.audit("shutdown", host, res)
	return res, nil
}

// audit appends one structured line to the power audit log (never a secret),
// and optionally records the turn on the xs agent-turns log when
// FLEET_POWER_AUDIT_TURNS=true.
func (s *Server) audit(action, host string, res map[string]any) {
	entry := map[string]any{
		"ts": time.Now().UTC().Format(time.RFC3339), "action": action, "host": host,
		"ok": res["ok"], "status": res["status"], "dry_run": res["dry_run"],
		"policy": res["policy"], "actor": "fleet-mcp@" + s.cfg.HostName,
	}
	if g, ok := res["active_guards"]; ok {
		entry["active_guards"] = g
	}
	line, _ := json.Marshal(entry)
	logged := false
	if s.cfg.PowerAuditLog != "" {
		_ = os.MkdirAll(filepath.Dir(s.cfg.PowerAuditLog), 0o700)
		if f, err := os.OpenFile(s.cfg.PowerAuditLog, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
			_, werr := f.Write(append(line, '\n'))
			cerr := f.Close()
			logged = werr == nil && cerr == nil
		}
	}
	res["audit"] = map[string]any{"log": s.cfg.PowerAuditLog, "logged": logged, "line": map[string]any{"action": action, "host": host, "ts": entry["ts"]}}
	if !s.cfg.PowerAuditTurns || s.cfg.AgentTurnsToken == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	status, _ := res["status"].(string)
	outcome := "done"
	if status == "" || status == "still_online" || status == "timeout_no_link" {
		outcome = "in_progress: " + action + " issued, outcome unconfirmed"
	}
	ev := map[string]any{
		"id": newUUID(), "ts": time.Now().UTC().Format(time.RFC3339), "source": "fleet-mcp",
		"kind": "turn", "subject": "nixconfig:power-" + action,
		"action": fmt.Sprintf("fleet_%s %s (%s)", action, host, outcome), "outcome": outcome,
	}
	var ans map[string]any
	if err := s.turnsClient().send(ctx, "POST", "/v1/events", ev, &ans); err == nil {
		res["audit"].(map[string]any)["turn_posted"] = true
	} else {
		res["audit"].(map[string]any)["turn_error"] = truncateStr(err.Error(), 200)
	}
}
