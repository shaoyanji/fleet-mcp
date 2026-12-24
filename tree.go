package main

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

// fleet_tree — one read-only tree of the dendritic harness, assembled on the
// server from four compiled/live sources: the compiled inventory (branches =
// hosts, lane roster = twigs), the live tmux window list (twig presence), the
// agent-turns ledger (running work = leaves) and the sentinel peers (host and
// peer state). Bounded by depth and limit; secrets are redacted before every
// string leaves. No writes.

var treeWorkKinds = map[string]bool{"in_progress": true, "blocked": true, "failed": true}

func (s *Server) toolFleetTree(args json.RawMessage) (any, error) {
	var a struct {
		Hosts     flexStrings `json:"hosts"`
		Depth     int         `json:"depth"`
		Limit     int         `json:"limit"`
		StaleDays int         `json:"stale_days"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("fleet_tree: %w", err)
	}
	for _, h := range a.Hosts {
		if err := checkText("host", h, 100); err != nil {
			return nil, fmt.Errorf("fleet_tree: %w", err)
		}
	}
	_ = s.upstreams()

	depth := a.Depth
	if depth <= 0 {
		depth = 2
	}
	if depth > 3 {
		depth = 3
	}
	limit, limitClamped := clampInt(a.Limit, 30, 100)
	staleDays := a.StaleDays
	if staleDays <= 0 {
		staleDays = 7
	}
	if staleDays > 90 {
		staleDays = 90
	}

	doc, hosts, err := s.inventory()
	if err != nil {
		return nil, fmt.Errorf("fleet_tree: %w", err)
	}
	panesBlock := mapOf(doc, "panes")
	defaultHost := str(panesBlock, "host")
	if defaultHost == "" {
		defaultHost = s.cfg.HostName
	}
	_, decls, declsErr := s.paneDecls()

	liveWindows, tmuxErr := s.liveWindows()
	backoff := s.backoffState()
	now := s.now().UTC()

	// Sentinel documents: the peer over the tailnet and the control host on
	// loopback, fetched concurrently so one slow edge does not double the wait.
	type sentinelResult struct {
		name string
		doc  map[string]any
	}
	peerName := s.sentinelPeerName()
	controlName := s.sentinelControlName()
	sentCh := make(chan sentinelResult, 2)
	go func() {
		sentCh <- sentinelResult{peerName, s.fetchSentinel(peerName, s.cfg.SentinelURL)}
	}()
	go func() {
		sentCh <- sentinelResult{controlName, s.fetchSentinel(controlName, s.cfg.SentinelLocalURL)}
	}()
	sentinelSources := map[string]any{}
	sentinelSelf := map[string]map[string]any{}
	sentinelPeer := map[string]map[string]any{}
	for i := 0; i < 2; i++ {
		r := <-sentCh
		if reach, _ := r.doc["reachable"].(bool); !reach {
			sentinelSources[r.name] = "unreachable: " + str(r.doc, "error")
			continue
		}
		sentinelSources[r.name] = "ok"
		self := map[string]any{
			"source": r.name, "state": str(r.doc, "state"),
			"degraded": r.doc["degraded"] == true, "age_s": r.doc["age_s"],
			"unit_observer": str(r.doc, "unit_observer"),
		}
		if depth >= 3 {
			reasons := listOf(r.doc, "reasons")
			if reasons != nil {
				self["reasons"] = reasons
			}
		}
		sentinelSelf[r.name] = self
		for peer, raw := range mapOf(r.doc, "peers") {
			pm, _ := raw.(map[string]any)
			if pm == nil {
				continue
			}
			if _, taken := sentinelPeer[peer]; taken {
				continue
			}
			sentinelPeer[peer] = map[string]any{
				"source": r.name, "state": str(pm, "state"),
				"age_h": pm["age_h"], "budget_h": pm["budget_h"],
				"stale": pm["stale"] == true, "over_budget": pm["over_budget"] == true,
				"degraded": pm["degraded"] == true,
			}
		}
	}

	// Tailnet online state (soft: inventory still builds the branches).
	ts, tsErr := s.tailnet()
	tailnetSource := "ok"
	if tsErr != nil {
		tailnetSource = truncateStr(tsErr.Error(), 160)
	}

	// Running work: newest unresolved turn per subject from the xs ledger.
	turnsSource := "ok"
	workByHost := map[string][]map[string]any{}
	staleUnresolved := 0
	subjectCount := 0
	workTruncated := false
	// laneHosts maps a lane name / agent type to every host that declares it.
	// A shared agent type has multiple hosts; work is attributed only when the
	// turn names a specific lane (or the lane is unambiguous).
	laneHosts := map[string][]string{}
	addLaneHost := func(key, lh string) {
		if key == "" || lh == "" {
			return
		}
		for _, have := range laneHosts[key] {
			if have == lh {
				return
			}
		}
		laneHosts[key] = append(laneHosts[key], lh)
	}
	for _, d := range decls {
		lh := d.Host
		if lh == "" {
			lh = defaultHost
		}
		addLaneHost(strings.ToLower(d.Name), lh)
		addLaneHost(strings.ToLower(d.Agent), lh)
	}
	laneMatchHost := func(src, subj string, evClaims []string) string {
		matched := ""
		for _, d := range decls {
			dk, da := strings.ToLower(d.Name), strings.ToLower(d.Agent)
			if dk != src && da != src {
				continue
			}
			lh := d.Host
			if lh == "" {
				lh = defaultHost
			}
			hit := false
			if dk != "" && strings.Contains(strings.ToLower(subj), dk) {
				hit = true
			}
			if !hit {
				for _, cl := range evClaims {
					if dk != "" && strings.Contains(strings.ToLower(cl), dk) {
						hit = true
						break
					}
				}
			}
			if hit {
				if matched == "" {
					matched = lh
				} else if matched != lh {
					matched = "__ambiguous__"
				}
			}
		}
		if matched == "__ambiguous__" {
			return ""
		}
		return matched
	}
	// Active leases: leaves under the matching host, the lane's host, or the
	// control host (path:/job: and unmatched resources).
	leaseSource := "ok"
	leaseRecs, _, leaseErr := s.listAllLeases()
	if leaseErr != nil {
		leaseSource = truncateStr(leaseErr.Error(), 160)
		leaseRecs = nil
	}
	leasesByHost := map[string][]map[string]any{}
	leaseCountByHost := map[string]int{}
	leaseTotal := 0
	for _, rec := range leaseRecs {
		hn := defaultHost
		kind, val, _ := strings.Cut(rec.Resource, ":")
		switch kind {
		case "host":
			for name := range hosts {
				if strings.EqualFold(name, val) {
					hn = name
					break
				}
			}
		case "pane":
			if hs := laneHosts[strings.ToLower(val)]; len(hs) > 0 && hs[0] != "" {
				hn = hs[0]
			}
		}
		if _, ok := hosts[hn]; !ok {
			hn = defaultHost
		}
		leasesByHost[hn] = append(leasesByHost[hn], leaseView(rec, now))
		leaseCountByHost[hn]++
		leaseTotal++
	}

	events, _, turnsErr := s.fetchTurnEvents(200, "", "")
	if turnsErr != nil {
		turnsSource = truncateStr(turnsErr.Error(), 160)
	} else {
		cutoff := now.Add(-time.Duration(staleDays) * 24 * time.Hour)
		seenSubj := map[string]bool{}
		for _, e := range events {
			subj := evStr(e, "subject")
			if subj == "" || seenSubj[subj] {
				continue
			}
			seenSubj[subj] = true
			subjectCount++
			kind := evKind(e)
			if !treeWorkKinds[kind] {
				continue
			}
			tsStr := evStr(e, "ts")
			t, perr := time.Parse(time.RFC3339, tsStr)
			if perr == nil && t.Before(cutoff) {
				staleUnresolved++
				continue
			}
			src := strings.ToLower(strings.TrimSpace(evStr(e, "source")))
			hostName := ""
			basis := "default"
			if hs, ok := laneHosts[src]; ok && len(hs) > 0 {
				if len(hs) == 1 {
					hostName, basis = hs[0], "lane"
				} else if mh := laneMatchHost(src, subj, evStrs(e, "claims")); mh != "" {
					hostName, basis = mh, "lane"
				}
			}
			if hostName == "" {
				if _, ok := hosts[src]; ok {
					hostName, basis = src, "host"
				} else if src != "" {
					for hn := range hosts {
						if strings.EqualFold(hn, src) {
							hostName, basis = hn, "host"
							break
						}
					}
				}
			}
			if hostName == "" {
				hostName = defaultHost
			}
			if _, ok := hosts[hostName]; !ok {
				hostName = defaultHost
			}
			row := map[string]any{
				"subject": subj, "source": evStr(e, "source"), "outcome": kind,
				"ts": tsStr, "host_basis": basis,
			}
			if depth >= 3 {
				row["action"] = clipText(evStr(e, "action"), 160)
				row["claims"] = clipText(strings.Join(evStrs(e, "claims"), ","), 160)
				row["files_changed"] = len(evStrs(e, "files_changed"))
				if r := evStr(e, "rationale"); r != "" {
					row["rationale"] = clipText(r, 160)
				}
			}
			if len(workByHost[hostName]) >= limit {
				workTruncated = true
				continue
			}
			workByHost[hostName] = append(workByHost[hostName], row)
		}
	}

	// Branch selection: filter, order active first then by name, bound by limit.
	wanted := map[string]bool{}
	for _, h := range a.Hosts {
		wanted[strings.ToLower(strings.TrimSpace(h))] = true
	}
	names := make([]string, 0, len(hosts))
	for name := range hosts {
		if len(wanted) > 0 && !wanted[strings.ToLower(name)] {
			continue
		}
		names = append(names, name)
	}
	sort.Slice(names, func(i, j int) bool {
		hi, _ := hosts[names[i]].(map[string]any)
		hj, _ := hosts[names[j]].(map[string]any)
		ai, aj := str(hi, "status") == "active", str(hj, "status") == "active"
		if ai != aj {
			return ai
		}
		return names[i] < names[j]
	})
	hostsMatched := len(names)
	truncated := false
	if len(names) > limit {
		names = names[:limit]
		truncated = true
	}
	if workTruncated {
		truncated = true
	}

	lanesTotal := 0
	workReturned := 0
	branches := make([]map[string]any, 0, len(names))
	for _, name := range names {
		h, _ := hosts[name].(map[string]any)
		branch := map[string]any{
			"host": name, "role": str(h, "role"), "status": str(h, "status"),
			"kind": str(h, "kind"), "arch": str(h, "arch"), "category": str(h, "category"),
		}
		if ts != nil {
			if peer := s.joinPeer(ts, name, h); peer != nil {
				branch["online"] = peer.Online
				if ip := firstString(peer.TailscaleIPs); ip != "" {
					branch["tailnet_ip"] = ip
				}
			}
		}
		// Sentinel leaf for this host (own document + peer view from the other).
		leaf := map[string]any{}
		if v, ok := sentinelSelf[name]; ok {
			leaf["self"] = v
		}
		if v, ok := sentinelPeer[name]; ok {
			leaf["peer"] = v
		}
		if len(leaf) > 0 {
			branch["sentinel"] = leaf
		}

		// Lane twigs declared for this host in the compiled roster.
		lanes := []map[string]any{}
		for i := range decls {
			d := decls[i]
			lh := d.Host
			if lh == "" {
				lh = defaultHost
			}
			if !strings.EqualFold(lh, name) {
				continue
			}
			if depth >= 2 {
				lane := map[string]any{
					"name": d.Name, "agent": d.Agent, "session": d.Session,
					"window": d.Window, "host": lh,
				}
				if tmuxErr == nil {
					live := false
					for tgt, wname := range liveWindows {
						if tgt == fmt.Sprintf("%s:%d", d.Session, d.Window) || wname == d.Name {
							live = true
							break
						}
					}
					lane["live"] = live
				}
				if depth >= 3 {
					key := fmt.Sprintf("%s:%d", d.Session, d.Window)
					be, has := backoff[key]
					lane["backoff"] = backoffStatus(be, has, now)
				}
				lanes = append(lanes, lane)
			}
			lanesTotal++
		}
		workRows := workByHost[name]
		if workRows == nil {
			workRows = []map[string]any{}
		}
		workReturned += len(workRows)
		leaseRows := leasesByHost[name]
		if leaseRows == nil {
			leaseRows = []map[string]any{}
		}

		switch depth {
		case 1:
			branch["counts"] = map[string]any{"lanes": numberOfLanes(decls, name, defaultHost), "work": len(workRows), "leases": leaseCountByHost[name]}
		default:
			branch["lanes"] = lanes
			branch["work"] = workRows
			branch["leases"] = leaseRows
			branch["counts"] = map[string]any{"lanes": len(lanes), "work": len(workRows), "leases": len(leaseRows)}
		}
		branches = append(branches, branch)
	}

	sources := map[string]any{
		"inventory": "ok", "tailnet": tailnetSource,
		"turns": turnsSource, "sentinel": sentinelSources,
		"leases": leaseSource,
	}
	panesSource := map[string]any{}
	if declsErr != nil {
		panesSource["roster"] = truncateStr(declsErr.Error(), 160)
	} else {
		panesSource["roster"] = "ok"
	}
	if tmuxErr != nil {
		panesSource["tmux"] = truncateStr(tmuxErr.Error(), 160)
	} else {
		panesSource["tmux"] = "ok"
	}
	sources["panes"] = panesSource

	out := map[string]any{
		"ok": true, "read_only": true,
		"generated_at": now.Format(time.RFC3339),
		"trunk": map[string]any{
			"name": "fleet-mcp", "version": version, "host": s.cfg.HostName,
		},
		"limits": map[string]any{
			"depth": depth, "limit": limit, "limit_clamped": limitClamped,
			"work_per_host": limit, "stale_days": staleDays,
		},
		"truncated": truncated,
		"counts": map[string]any{
			"hosts_in_inventory": len(hosts), "hosts_matched": hostsMatched,
			"branches": len(branches), "lanes": lanesTotal, "work": workReturned,
			"leases": leaseTotal, "subjects": subjectCount, "stale_unresolved": staleUnresolved,
		},
		"sources":  sources,
		"branches": branches,
	}
	// Secrets never leave: redact every string in the assembled tree.
	out = redactAny(out).(map[string]any)
	return out, nil
}

func v6Tools(s *Server) []tool {
	return []tool{
		{
			Name: "fleet_tree",
			Desc: "The dendritic harness as one read-only tree, assembled server-side from the compiled inventory " +
				"(branches = hosts), the pane roster and live tmux windows (twigs = lanes), the agent-turns ledger " +
				"(running work = the newest unresolved turn per subject, fresh within stale_days) and the sentinel " +
				"peers (host and peer state as leaves). Bounded: depth 1-3 (default 2 = host -> lanes and work; 3 adds " +
				"lane backoff, sentinel reasons and turn action/claims), limit 1-100 (default 30 hosts, also the work rows " +
				"per host cap), stale_days 1-90 (default 7); truncated=true when a bound cut rows. Invalid sources " +
				"(turns, sentinel, tmux, tailscale, leases) degrade per source and are named in sources. Active leases " +
				"(fleet_lease) ride each branch as leaves under the matching host, the lane's host or the control host. " +
				"Every string is redacted: secrets are never echoed, and this tool writes nothing. Optional hosts filter (comma string or array).",
			Schema: obj(map[string]any{
				"hosts":      pStr("Only these hosts: comma-separated string or array (optional)."),
				"depth":      pInt("Tree depth 1-3 (default 2): 1 hosts only, 2 + lanes/work, 3 + leaf detail."),
				"limit":      pInt("Max hosts (and work rows per host), 1-100 (default 30)."),
				"stale_days": pInt("Days before an unresolved turn is stale, 1-90 (default 7)."),
			}),
			Run: s.toolFleetTree,
		},
	}
}

func numberOfLanes(decls []paneDecl, host, defaultHost string) int {
	n := 0
	for i := range decls {
		lh := decls[i].Host
		if lh == "" {
			lh = defaultHost
		}
		if strings.EqualFold(lh, host) {
			n++
		}
	}
	return n
}
