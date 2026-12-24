package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// ---- fleet_agent_dispatch --------------------------------------------------

var (
	paneModalRe = regexp.MustCompile(`(?im)(\(|\[)[yY]/[nN](\)|\])|\(yes/no\)|do you want to (proceed|continue|allow|overwrite|delete|run)|are you sure|press (enter|any key) to (continue|exit|confirm)|(proceed|continue|overwrite|confirm)\?[ \t]*$|^[ \t]*[❯›»]?[ \t]*[0-9]+[.)][ \t]+(yes|no)|waiting for (approval|confirmation|input)|allow .* to (access|run|write)|(approve|grant).*(permission|access)\?|permission required|trust the files in this (folder|workspace)|↑↓ select · ↵ confirm|↑↓ select · ←→ 1-4 scope|↑↓ navigate.*select|↑↓ navigate[ \t]+enter select|↑↓ navigate[ \t]*•[ \t]*Enter[ \t]+select|── Private input ──|^[ \t]*❭[ \t]+[0-9]+[.)][ \t]|❭[ \t]+Allow|Bypass mode|Exec\(`)
	paneBusyRe  = regexp.MustCompile(`(?i)esc to interrupt|ctrl\+c to (cancel|interrupt)|press esc to stop|Working ·|Working…|Working\.\.\.|Thinking ·|Running tools ·|Typing ·|editing files`)
)

type dispatchGuard struct {
	Pane       string
	Target     string
	Session    string
	Claims     []string
	Subject    string
	Action     string
	Rationale  string
	Mode       string
	Source     string
	Force      bool
	AllowClaim bool
	DryRun     bool
}

func (s *Server) dispatchPreflight(d dispatchGuard, decl *paneDecl) (guards []string, conflicts []map[string]any, nudgeLine string, reason string, leaseConflicts []map[string]any) {
	guards = []string{}
	conflicts = []map[string]any{}
	leaseConflicts = []map[string]any{}
	if !s.cfg.AgentControlEnabled {
		guards = append(guards, "control-disabled")
	}
	// probe the pane tail for a modal prompt or active work
	tail, code, err := s.tmux("capture-pane", "-p", "-S", "-20", "-t", d.Target)
	paneBusyOrModal := false
	if err != nil || code != 0 {
		guards = append(guards, "pane-unreadable")
		if err == nil {
			err = fmt.Errorf("tmux exited %d", code)
		}
		reason = "pane-unreadable: " + redactPaneText(truncateStr(err.Error(), 160))
	} else {
		txt := tail
		switch {
		case paneModalRe.MatchString(txt):
			paneBusyOrModal = true
			if !d.Force {
				guards = append(guards, "pane-modal")
				reason = "pane-modal: the pane is showing a prompt that waits for a human"
			}
		case paneBusyRe.MatchString(txt):
			paneBusyOrModal = true
			if !d.Force {
				guards = append(guards, "pane-busy")
				reason = "pane-busy: the agent is working"
			}
		}
	}
	// backoff gate: key is session:window
	if !d.Force {
		be, has := s.backoffState()[d.Target]
		bo := backoffStatus(be, has, s.now())
		if bo["due"] != true {
			guards = append(guards, fmt.Sprintf("backoff-active:%ds", bo["remaining_s"]))
			if reason == "" {
				reason = fmt.Sprintf("backoff-active: this pane is cooling down for %ds", bo["remaining_s"])
			}
		}
	}
	// xs live-claim conflicts and subject existence
	events, _, ferr := s.fetchTurnEvents(200, "", "")
	if ferr != nil {
		guards = append(guards, "xs-unavailable")
		if reason == "" {
			reason = "xs-unavailable: could not read the turn log"
		}
	} else {
		seen := map[string]bool{}
		live := []map[string]any{}
		for _, e := range events {
			subj := evStr(e, "subject")
			if seen[subj] {
				continue
			}
			seen[subj] = true
			switch evKind(e) {
			case "in_progress", "blocked", "failed":
				live = append(live, e)
			}
		}
		if d.Mode == "nudge_only" {
			found := false
			for _, e := range events {
				if evStr(e, "subject") == d.Subject {
					found = true
					break
				}
			}
			if !found {
				guards = append(guards, "subject-not-found")
				if reason == "" {
					reason = "subject-not-found: nudge_only needs an existing subject on xs"
				}
			}
		}
		for _, e := range live {
			ov := evOverlap(e, d.Claims)
			sameSubj := evStr(e, "subject") == d.Subject
			if len(ov) == 0 && !sameSubj {
				continue
			}
			conflicts = append(conflicts, map[string]any{
				"subject": evStr(e, "subject"), "source": evStr(e, "source"),
				"outcome": evKind(e), "overlap": ov, "same_subject": sameSubj,
			})
		}
		if len(conflicts) > 0 && !d.AllowClaim {
			guards = append(guards, "claim-conflict")
			if reason == "" {
				reason = "claim-conflict: a live xs turn holds one of the requested claims"
			}
		}
		// Shared eligibility rule: a quiet lane that still owns a live
		// in_progress turn is a real stall (claimed-stall), not idle-prompt.
		if decl != nil && !paneBusyOrModal && !d.Force {
			for _, e := range live {
				if evKind(e) != "in_progress" {
					continue
				}
				src := evStr(e, "source")
				if src != decl.Name && src != decl.Agent {
					continue
				}
				guards = append(guards, "lane-claimed-stall")
				if reason == "" {
					reason = "lane-claimed-stall: the pane is quiet but still holds a live in_progress turn on xs"
				}
				break
			}
		}
	}
	// v0.7.0 pre-flight: active leases on pane:<lane> and path:<claim>.
	// Same holder passes; force=true bypasses and the bypass is audited.
	paneResource := "pane:" + strings.ToLower(strings.TrimSpace(d.Pane))
	if decl != nil && decl.Name != "" {
		paneResource = "pane:" + decl.Name
	}
	leaseResources := []string{paneResource}
	for _, c := range d.Claims {
		clean := path.Clean(c)
		if !strings.HasPrefix(c, "/") && clean != "." && clean != ".." && !strings.HasPrefix(clean, "../") {
			leaseResources = append(leaseResources, "path:"+clean)
		}
	}
	if lc, _, _, lerr := s.leaseConflicts(leaseResources, d.Source); lerr != nil {
		guards = append(guards, "lease-unavailable")
		if reason == "" {
			reason = "lease-unavailable: could not read the lease store"
		}
	} else {
		leaseConflicts = lc
		if len(leaseConflicts) > 0 && !d.Force {
			guards = append(guards, "lease-conflict")
			if reason == "" {
				reason = "lease-conflict: an active lease on the pane or a claim belongs to another holder"
			}
		}
	}
	nudgeLine = fmt.Sprintf("xs %s CLAIM=%s ACTION=%s — detail on the ledger", d.Subject, strings.Join(d.Claims, ","), d.Action)
	return guards, conflicts, nudgeLine, reason, leaseConflicts
}

func (s *Server) appendAgentAudit(entry map[string]any) bool {
	path := s.cfg.AgentAuditLog
	if path == "" {
		return false
	}
	line, err := json.Marshal(entry)
	if err != nil {
		return false
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return false
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return false
	}
	_, werr := f.Write(append(line, '\n'))
	cerr := f.Close()
	return werr == nil && cerr == nil
}

func (s *Server) toolFleetAgentDispatch(args json.RawMessage) (any, error) {
	var a struct {
		Pane              string      `json:"pane"`
		Subject           string      `json:"subject"`
		Action            string      `json:"action"`
		Rationale         string      `json:"rationale"`
		Claims            flexStrings `json:"claims"`
		Mode              string      `json:"mode"`
		Source            string      `json:"source"`
		Force             bool        `json:"force"`
		AllowClaimOverlap bool        `json:"allow_claim_overlap"`
		DryRun            *bool       `json:"dry_run"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("fleet_agent_dispatch: %w", err)
	}
	dryRun := true
	if a.DryRun != nil {
		dryRun = *a.DryRun
	}
	pane := strings.TrimSpace(a.Pane)
	if pane == "" || hasControl(pane) {
		return nil, fmt.Errorf("fleet_agent_dispatch: pane is required (a declared lane name from inventory [panes.windows])")
	}
	subject := strings.TrimSpace(a.Subject)
	if subject == "" || len(subject) > 200 || hasControl(subject) {
		return nil, fmt.Errorf("fleet_agent_dispatch: subject is required as <repo>:<task-id> (max 200, no control chars)")
	}
	head, tail, found := strings.Cut(subject, ":")
	if !found || strings.TrimSpace(head) == "" || strings.TrimSpace(tail) == "" {
		return nil, fmt.Errorf("fleet_agent_dispatch: subject must be <repo>:<task-id> (got %q)", a.Subject)
	}
	action := strings.TrimSpace(a.Action)
	if action == "" || len(action) > 500 || hasControl(action) {
		return nil, fmt.Errorf("fleet_agent_dispatch: action is required (one line, max 500, no control characters)")
	}
	rationale := strings.TrimSpace(a.Rationale)
	if len(rationale) > 1000 || hasControl(rationale) {
		return nil, fmt.Errorf("fleet_agent_dispatch: rationale must be at most 1000 characters with no control characters")
	}
	claims := []string{}
	for _, c := range a.Claims {
		c = strings.TrimSpace(c)
		if c == "" {
			continue
		}
		if len(c) > 300 || hasControl(c) {
			return nil, fmt.Errorf("fleet_agent_dispatch: claim %q is too long or has control characters", clipText(c, 40))
		}
		claims = append(claims, c)
	}
	if len(claims) == 0 {
		return nil, fmt.Errorf("fleet_agent_dispatch: claims must be a non-empty array of repo paths/areas")
	}
	mode := strings.TrimSpace(a.Mode)
	if mode == "" {
		mode = "dispatch"
	}
	if mode != "dispatch" && mode != "nudge_only" {
		return nil, fmt.Errorf("fleet_agent_dispatch: mode must be dispatch or nudge_only (got %q)", a.Mode)
	}
	source := strings.TrimSpace(a.Source)
	if source == "" {
		source = "fleet-director"
	}
	if !turnSourceRe.MatchString(source) {
		return nil, fmt.Errorf("fleet_agent_dispatch: source must be letters, digits, . _ - (max 64)")
	}
	// Resolve the pane strictly against the compiled roster + live tmux.
	target, decl, valid, rerr := s.resolvePane(pane)
	if rerr != nil {
		res := map[string]any{
			"ok": true, "dry_run": dryRun, "pane": pane, "would_refuse": true,
			"guards": []string{"pane-absent"}, "reason": redactPaneText(rerr.Error()),
			"conflicts": []any{}, "valid_panes": valid,
		}
		if dryRun {
			return res, nil
		}
		return nil, fmt.Errorf("fleet_agent_dispatch: %s", redactPaneText(rerr.Error()))
	}
	session := ""
	if decl != nil {
		session = decl.Session
	} else if i := strings.Index(target, ":"); i > 0 {
		session = target[:i]
	}
	d := dispatchGuard{
		Pane: pane, Target: target, Session: session, Claims: claims, Subject: subject,
		Action: action, Rationale: rationale, Mode: mode, Source: source,
		Force: a.Force, AllowClaim: a.AllowClaimOverlap, DryRun: dryRun,
	}
	guards, conflicts, nudgeLine, reason, leaseConflicts := s.dispatchPreflight(d, decl)
	wouldRefuse := len(guards) > 0
	res := map[string]any{
		"ok": true, "dry_run": dryRun, "pane": pane, "target_window": target,
		"mode": mode, "subject": subject, "claims": claims, "action": action,
		"source": source, "force": a.Force, "allow_claim_overlap": a.AllowClaimOverlap,
		"guards": guards, "conflicts": conflicts, "lease_conflicts": leaseConflicts, "would_refuse": wouldRefuse,
		"nudge_line": nudgeLine, "control_enabled": s.cfg.AgentControlEnabled,
	}
	if reason != "" {
		res["reason"] = reason
	}
	if dryRun {
		return res, nil
	}
	if wouldRefuse {
		return nil, fmt.Errorf("fleet_agent_dispatch: refused (%s): %s", strings.Join(guards, ", "), reason)
	}
	// 1) xs direction turn FIRST; a failed post must leave tmux untouched.
	xsFrameID := ""
	if mode == "dispatch" {
		ev := map[string]any{
			"id": newUUID(), "ts": s.now().UTC().Format(time.RFC3339),
			"source": source, "kind": "turn", "subject": subject,
			"action": action, "outcome": "in_progress", "claims": toAnyStrings(claims),
		}
		if rationale != "" {
			ev["rationale"] = rationale
		}
		ctx, cancel := turnsCtx()
		var out map[string]any
		err := s.turnsClient().send(ctx, "POST", "/v1/events", ev, &out)
		cancel()
		if err != nil {
			return nil, fmt.Errorf("fleet_agent_dispatch: xs post failed; tmux was NOT touched: %w", err)
		}
		if out != nil {
			if id, ok := out["id"]; ok {
				xsFrameID = fmt.Sprint(id)
			}
		}
	}
	// 2) pane-nudge protocol: C-u, named buffer load, paste, Enter (never Escape).
	buf := fmt.Sprintf("fleet-mcp-%d", time.Now().UnixNano())
	tmp, terr := os.CreateTemp("", "fleet-nudge-*")
	if terr != nil {
		return nil, fmt.Errorf("fleet_agent_dispatch: temp buffer: %w", terr)
	}
	tmpPath := tmp.Name()
	_, _ = tmp.WriteString(nudgeLine + "\n")
	_ = tmp.Chmod(0o600)
	_ = tmp.Close()
	defer os.Remove(tmpPath)
	defer func() { _, _, _ = s.tmux("delete-buffer", "-b", buf) }()
	steps := [][]string{
		{"send-keys", "-t", target, "C-u"},
		{"load-buffer", "-b", buf, tmpPath},
		{"paste-buffer", "-b", buf, "-t", target},
		{"send-keys", "-t", target, "Enter"},
	}
	delays := []time.Duration{200 * time.Millisecond, 0, 400 * time.Millisecond, 0}
	for i, step := range steps {
		if delays[i] > 0 {
			s.sleep(delays[i])
		}
		out, code, cerr := s.tmux(step...)
		if cerr != nil || code != 0 {
			if cerr == nil {
				cerr = fmt.Errorf("tmux exited %d", code)
			}
			return nil, fmt.Errorf("fleet_agent_dispatch: tmux %s failed (xs_frame_id=%s): %s", step[0], xsFrameID,
				redactPaneText(truncateStr(strings.TrimSpace(out+" "+cerr.Error()), 200)))
		}
	}
	// 3) escalate the pane backoff rung and write the audit record.
	backoffOK := false
	if s.cfg.RepoDir != "" {
		script := filepath.Join(s.cfg.RepoDir, "scripts", "task", "pane-backoff.sh")
		if _, err := os.Stat(script); err == nil {
			benv := []string{"PANE_BACKOFF_STATE=" + s.cfg.PaneBackoffState}
			if _, code, err := s.cmd(10*time.Second, s.cfg.RepoDir, benv, "bash", script, "act", target); err == nil && code == 0 {
				backoffOK = true
			}
		}
	}
	entry := map[string]any{
		"ts": s.now().UTC().Format(time.RFC3339), "action": "fleet_agent_dispatch",
		"pane": pane, "target_window": target, "subject": subject, "mode": mode,
		"source": source, "nudged": true, "xs_frame_id": xsFrameID,
		"nudge_line": nudgeLine, "claims": claims, "force": a.Force,
		"backoff_escalated": backoffOK,
	}
	auditLogged := s.appendAgentAudit(entry)
	if len(leaseConflicts) > 0 && a.Force {
		res["lease_override_audited"] = s.leaseAudit(map[string]any{
			"action": "lease_override_guard", "tool": "fleet_agent_dispatch",
			"actor": source, "pane": pane, "subject": subject,
			"lease_conflicts": leaseConflicts, "force": true,
		})
	}
	res["dry_run"] = false
	res["nudged"] = true
	res["xs_frame_id"] = xsFrameID
	res["backoff_escalated"] = backoffOK
	res["audit_logged"] = auditLogged
	res["audit_log"] = s.cfg.AgentAuditLog
	return res, nil
}
