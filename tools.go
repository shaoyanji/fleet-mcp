package main

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// tool is one MCP tool: name, description, JSON schema and a handler that takes
// the raw arguments and returns a JSON-serialisable result.
type tool struct {
	Name   string
	Desc   string
	Schema map[string]any
	Run    func(args json.RawMessage) (any, error)
}

// allToolsets is the fixed toolset order (FLEET_TOOLSETS, comma list). The
// `tasks` toolset is opt-in: "all" and the empty default do not select it.
var allToolsets = []string{"core", "nix", "power", "panes", "leases", "turns", "mail", "appflow", "sandbox", "deploy", "tasks"}

// mutatingTools is the exact set of tools that can change state. They are
// hidden at registration time when FLEET_READONLY=true.
var mutatingTools = map[string]bool{
	"nixconfig_sync": true, "secrets_insert": true,
	"mail_atlas_act": true, "mail_atlas_box_set": true, "mail_atlas_close": true,
	"mail_atlas_command": true, "mail_atlas_view_save": true, "mail_atlas_view_delete": true,
	"appflow_update": true, "appflow_upsert": true, "appflow_link": true, "appflow_unlink": true,
	"agent_turns_post": true, "agent_turns_reap": true, "agent_turns_note_post": true,
	"agent_hermes": true, "fleet_agent_dispatch": true,
	"fleet_wake": true, "fleet_shutdown": true, "fleet_lease": true,
	"sandbox_exec": true, "sandbox_cancel": true,
	"sandbox_codespace_exec": true, "sandbox_codespace_stop": true, "sandbox_codespace_delete": true,
	"service_manifest_update": true, "service_deploy": true,
}

// toolsetOf maps every registered tool to its toolset.
func toolsetOf(name string) string {
	switch name {
	case "fleet_hosts", "fleet_host", "tailnet_status", "tailnet_ping", "fleet_sentinel", "fleet_services", "fleet_tree":
		return "core"
	case "nixconfig_status", "nixconfig_sync", "secrets_list", "secrets_insert", "nixconfig_tasks", "nixconfig_read", "nixconfig_flake", "nixconfig_kg", "nixconfig_check":
		return "nix"
	case "fleet_wake", "fleet_shutdown":
		return "power"
	case "fleet_panes", "fleet_pane_tail", "fleet_agent_dispatch":
		return "panes"
	case "fleet_lease":
		return "leases"
	case "service_manifest", "service_hash", "service_release_check", "service_manifest_update", "service_deploy":
		return "deploy"
	case "sandbox_hosts", "sandbox_exec", "sandbox_status", "sandbox_logs", "sandbox_cancel",
		"sandbox_codespaces", "sandbox_codespace_probe", "sandbox_codespace_exec", "sandbox_codespace_stop", "sandbox_codespace_delete":
		return "sandbox"
	case "mail_atlas_overview", "mail_atlas_next", "mail_atlas_search", "mail_atlas_message", "mail_atlas_thread", "mail_atlas_taxonomy", "mail_atlas_analytics", "mail_atlas_senders", "mail_atlas_newsletters", "mail_atlas_boxes", "mail_atlas_views", "mail_atlas_actions", "mail_atlas_commands", "mail_atlas_act", "mail_atlas_box_set", "mail_atlas_close", "mail_atlas_command", "mail_atlas_view_save", "mail_atlas_view_delete":
		return "mail"
	case "appflow_applications", "appflow_search", "appflow_pipeline", "appflow_application", "appflow_application_mail", "appflow_discovered", "appflow_analytics", "appflow_employer_check", "appflow_postings", "appflow_posting", "appflow_posting_stats", "appflow_update", "appflow_upsert", "appflow_link", "appflow_unlink":
		return "appflow"
	default:
		if isTaskTool(name) {
			return "tasks"
		}
		if strings.HasPrefix(name, "agent_turns_") || name == "agent_hermes" {
			return "turns"
		}
	}
	return "core"
}

func toolCatalog(s *Server) []tool {
	built := append(append(append(append(append(append(append(baseTools(s), extraTools(s)...), v4Tools(s)...), v5Tools(s)...), v6Tools(s)...), v7Tools(s)...), sandboxTools(s)...), deployTools(s)...)
	return append(built, taskTools(s, built)...)
}

// activeToolsets resolves FLEET_TOOLSETS (default all). Unknown names are
// ignored; "all" selects every toolset except the opt-in `tasks`, which only an
// explicit `tasks` entry enables.
func (s *Server) activeToolsets() map[string]bool {
	out := map[string]bool{}
	raw := []string{}
	if s.cfg != nil {
		raw = s.cfg.Toolsets
	}
	all := len(raw) == 0
	for _, t := range raw {
		if strings.EqualFold(strings.TrimSpace(t), "all") {
			all = true
		}
	}
	if all {
		for _, t := range allToolsets {
			if !optInToolsets[t] {
				out[t] = true
			}
		}
	}
	for _, t := range raw {
		t = strings.ToLower(strings.TrimSpace(t))
		for _, known := range allToolsets {
			if t == known {
				out[t] = true
			}
		}
	}
	return out
}

func (s *Server) activeToolsetsList() []string {
	active := s.activeToolsets()
	out := []string{}
	for _, t := range allToolsets {
		if active[t] {
			out = append(out, t)
		}
	}
	sort.Strings(out)
	return out
}

// toolList filters the registered catalog by active toolsets and read-only mode.
func (s *Server) toolList() []tool {
	active := s.activeToolsets()
	readonly := s.cfg != nil && s.cfg.ReadOnly
	out := []tool{}
	for _, tl := range toolCatalog(s) {
		if !active[toolsetOf(tl.Name)] {
			continue
		}
		if readonly && isMutatingTool(tl.Name) {
			continue
		}
		out = append(out, tl)
	}
	return out
}

func tools(s *Server) []tool { return s.toolList() }

func baseTools(s *Server) []tool {
	return []tool{
		{
			Name: "fleet_hosts",
			Desc: "List the fleet's hosts from inventory.toml (the compiled inventory: role, status, kind, arch, " +
				"managed, category, network), with the tailnet's online state when tailscale answers. A host whose " +
				"inventory says network.tailscale=true always carries tailnet_matched (true/false) once tailscale answered: " +
				"false means inventory claims a tailnet member that has no live peer (drift, e.g. a preserved host), never " +
				"silently omitted. Matched rows also carry online, tailnet_ip, tailnet_peer (MagicDNS label) and path " +
				"(direct|relay). Optional filters: status (active|wip|preserved), kind (nixos|darwin|debian|wsl|...), " +
				"managed (true|false), query (substring of name/role/category). Read-only.",
			Schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"status":  map[string]any{"type": "string", "description": "Filter by inventory status, e.g. \"active\"."},
					"kind":    map[string]any{"type": "string", "description": "Filter by kind, e.g. \"nixos\"."},
					"managed": map[string]any{"type": "boolean", "description": "Filter by managed (in the deploy/warm rotation)."},
					"query":   map[string]any{"type": "string", "description": "Substring match on host name, role or category."},
				},
			},
			Run: s.toolFleetHosts,
		},
		{
			Name: "fleet_host",
			Desc: "One host: the full inventory record (hardware, network, notes, role, status, kind, arch) plus its live " +
				"tailnet peer (online, last seen, addresses, tags, path; matched_by names the key that joined them — " +
				"tailscale_ip beats tailscale_hostname beats the inventory name). Required: name (e.g. \"control\"). Read-only.",
			Schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"name": map[string]any{"type": "string", "description": "Host name from inventory.toml, e.g. \"control\"."},
				},
				"required": []string{"name"},
			},
			Run: s.toolFleetHost,
		},
		{
			Name: "tailnet_status",
			Desc: "The tailnet as control sees it: this node, every peer with online/OS/addresses/tags/exit-node and the " +
				"direct-or-relay path (last_seen only for offline peers; tags is always a list), plus online/offline " +
				"counts. Read-only.",
			Schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"online_only": map[string]any{"type": "boolean", "description": "Only peers that are online."},
				},
			},
			Run: s.toolTailnetStatus,
		},
		{
			Name: "tailnet_ping",
			Desc: "tailscale ping a peer from control: pong samples, each with latency, latency_ms, via and direct " +
				"(true = direct path, false = DERP relay), plus top-level direct (any sample was direct) and sample_count. " +
				"count (1-5, default 3) is the number of probes requested (echoed as count_requested) and is honoured " +
				"(--until-direct=false, so it does not stop at the first direct pong). Required: host (a tailnet hostname). Read-only.",
			Schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"host":  map[string]any{"type": "string", "description": "Tailnet hostname to ping, e.g. \"host-c\"."},
					"count": map[string]any{"type": "integer", "minimum": 1, "maximum": 5, "description": "Pings to send (default 3)."},
				},
				"required": []string{"host"},
			},
			Run: s.toolTailnetPing,
		},
		{
			Name: "nixconfig_status",
			Desc: "The nixconfig checkout on this host: branch, HEAD sha and subject, commit time, dirty files, " +
				"ahead/behind its upstream, and the secrets submodule as an object {path, sha, state " +
				"(ok|dirty|uninitialized|conflict), in_sync, ref, raw}. Read-only.",
			Schema: map[string]any{"type": "object", "properties": map[string]any{}},
			Run:    s.toolNixconfigStatus,
		},
		{
			Name: "nixconfig_sync",
			Desc: "Sync the nixconfig checkout: `git fetch --prune` (mode=fetch, the default) reports ahead/behind; " +
				"mode=pull fast-forwards to the upstream when the tree is clean and strictly behind (refuses when dirty or " +
				"diverged), then optionally updates submodules (submodules=true). Returns before, after_fetch and after " +
				"(after = final state in every mode) plus action (fetched|up-to-date|fast-forwarded).",
			Schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"mode":       map[string]any{"type": "string", "enum": []string{"fetch", "pull"}, "description": "fetch (default) or pull (fast-forward only)."},
					"submodules": map[string]any{"type": "boolean", "description": "After a pull, run git submodule update --init --recursive."},
				},
			},
			Run: s.toolNixconfigSync,
		},
		{
			Name: "secrets_list",
			Desc: "List the key paths of a sops-encrypted secrets file (default apikeys.yaml, the apikeys plane). " +
				"Paths only — values are never read back out. Optional file: apikeys|secrets|taskfile|fullsecrets|pii.",
			Schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"file": map[string]any{"type": "string", "enum": []string{"apikeys", "secrets", "taskfile", "fullsecrets", "pii"}, "description": "Secrets file to list (default apikeys)."},
				},
			},
			Run: s.toolSecretsList,
		},
		{
			Name: "secrets_insert",
			Desc: "Insert a NEW secret through the fleet's own task (infra:secrets:insert:*): it writes the canonical file in " +
				"the secrets submodule, proves the write without printing the value, commits+pushes the submodule and the " +
				"parent (and the mirror for secrets.yaml). Mutating — it commits and pushes nixconfig. " +
				"shape=apikeys (apikeys.yaml, default) needs the sops path [\"FLEET\"][\"MCP\"][\"TOKEN\"] (one bracket per level) + value; " +
				"shape=outside (secrets.yaml, top-level/grouped key) needs path + value; shape=blob needs line KEY=VALUE " +
				"(ai-services-shared-env). value/line never appear in the result; dry_run=true validates, reports " +
				"already_exists for the target path/key (checked against the canonical sops file) and names the shape's " +
				"commit/push chain, without writing.",
			Schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"shape":      map[string]any{"type": "string", "enum": []string{"apikeys", "outside", "blob"}, "description": "Which insert task: apikeys (default) | outside | blob."},
					"path":       map[string]any{"type": "string", "description": "sops bracket path, one bracket per level: [\"FLEET\"][\"MCP\"][\"TOKEN\"] (NOT [\"A\",\"B\"], which sops reads as a single key name)."},
					"value":      map[string]any{"type": "string", "description": "The secret value (single line; never echoed back)."},
					"line":       map[string]any{"type": "string", "description": "For shape=blob: the full KEY=VALUE line."},
					"commit_msg": map[string]any{"type": "string", "description": "Optional git commit message for the submodule and parent commits."},
					"dry_run":    map[string]any{"type": "boolean", "description": "Validate the arguments and report what would be run without writing anything."},
				},
				"required": []string{"shape"},
			},
			Run: s.toolSecretsInsert,
		},
	}
}

func (s *Server) toolNames() []string {
	out := []string{}
	for _, t := range s.toolList() {
		out = append(out, t.Name)
	}
	return out
}

// ---- small map helpers ----------------------------------------------------

func str(m map[string]any, k string) string {
	if m == nil {
		return ""
	}
	if v, ok := m[k].(string); ok {
		return v
	}
	return ""
}

func boolOf(m map[string]any, k string) bool {
	if m == nil {
		return false
	}
	if v, ok := m[k].(bool); ok {
		return v
	}
	return false
}

func mapOf(m map[string]any, k string) map[string]any {
	if m == nil {
		return nil
	}
	if v, ok := m[k].(map[string]any); ok {
		return v
	}
	return nil
}

func listOf(m map[string]any, k string) []any {
	if m == nil {
		return nil
	}
	if v, ok := m[k].([]any); ok {
		return v
	}
	return nil
}

func firstString(v any) string {
	if xs, ok := v.([]any); ok && len(xs) > 0 {
		if s, ok := xs[0].(string); ok {
			return s
		}
	}
	return ""
}

func decodeArgs(args json.RawMessage, v any) error {
	if len(args) == 0 {
		return nil
	}
	return json.Unmarshal(args, v)
}

// ---- fleet_hosts ----------------------------------------------------------

func (s *Server) toolFleetHosts(args json.RawMessage) (any, error) {
	var a struct {
		Status  string `json:"status"`
		Kind    string `json:"kind"`
		Managed *bool  `json:"managed"`
		Query   string `json:"query"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("fleet_hosts: %w", err)
	}
	doc, hosts, err := s.inventory()
	if err != nil {
		return nil, err
	}
	ts, _ := s.tailnet()
	q := strings.ToLower(strings.TrimSpace(a.Query))
	rows := make([]map[string]any, 0, len(hosts))
	for name, hv := range hosts {
		h, ok := hv.(map[string]any)
		if !ok {
			continue
		}
		if a.Status != "" && str(h, "status") != a.Status {
			continue
		}
		if a.Kind != "" && str(h, "kind") != a.Kind {
			continue
		}
		if a.Managed != nil && boolOf(h, "managed") != *a.Managed {
			continue
		}
		if q != "" && !strings.Contains(strings.ToLower(name+" "+str(h, "role")+" "+str(h, "category")), q) {
			continue
		}
		row := map[string]any{
			"name": name, "role": str(h, "role"), "status": str(h, "status"), "kind": str(h, "kind"),
			"arch": str(h, "arch"), "managed": boolOf(h, "managed"), "category": str(h, "category"),
			"tailscale": boolOf(mapOf(h, "network"), "tailscale"),
		}
		if net := mapOf(h, "network"); net != nil {
			row["lan_ip"] = str(net, "lan_ip")
			row["tailscale"] = boolOf(net, "tailscale")
			if th := str(net, "tailscale_hostname"); th != "" {
				row["tailnet_hostname"] = th
			}
		}
		if ts != nil && boolOf(mapOf(h, "network"), "tailscale") {
			if p := s.joinPeer(ts, name, h); p != nil {
				pv := peerView(p)
				row["tailnet_matched"] = true
				row["online"] = p.Online
				row["tailnet_ip"] = firstString(anySlice(p.TailscaleIPs))
				row["tailnet_peer"] = normHost(p.DNSName)
				row["path"] = pv["path"]
			} else {
				row["tailnet_matched"] = false
			}
		}
		rows = append(rows, row)
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i]["name"].(string) < rows[j]["name"].(string) })
	return map[string]any{
		"count":    len(rows),
		"hosts":    rows,
		"metadata": doc["metadata"],
		"source":   "inventory.toml via yq",
	}, nil
}

func anySlice(xs []string) any {
	out := make([]any, len(xs))
	for i, x := range xs {
		out[i] = x
	}
	return out
}

// ---- fleet_host -----------------------------------------------------------

func (s *Server) toolFleetHost(args json.RawMessage) (any, error) {
	var a struct {
		Name string `json:"name"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("fleet_host: %w", err)
	}
	name := strings.ToLower(strings.TrimSpace(a.Name))
	if name == "" {
		return nil, fmt.Errorf("fleet_host: name is required")
	}
	_, hosts, err := s.inventory()
	if err != nil {
		return nil, err
	}
	hv, ok := hosts[name]
	if !ok {
		names := make([]string, 0, len(hosts))
		for k := range hosts {
			names = append(names, k)
		}
		sort.Strings(names)
		return nil, fmt.Errorf("fleet_host: no host %q in inventory.toml (known: %s)", a.Name, strings.Join(names, ", "))
	}
	hm, ok := hv.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("fleet_host: inventory entry for %q is not a table (malformed inventory.toml)", name)
	}
	out := map[string]any{"host": hm, "inventory_name": name}
	if ts, err := s.tailnet(); err == nil {
		if p := s.joinPeer(ts, name, hm); p != nil {
			pv := peerView(p)
			pv["present"] = true
			pv["matched_by"] = matchBy(ts, name, hm, p)
			out["tailnet"] = pv
		} else {
			out["tailnet"] = map[string]any{"present": false, "note": "no tailnet peer matches this host's tailscale_ip, tailscale_hostname or name"}
		}
	} else {
		out["tailnet"] = map[string]any{"error": err.Error()}
	}
	return out, nil
}

// matchBy names the inventory key that resolved the peer (for provenance).
func matchBy(ts *tsStatus, name string, h map[string]any, p *tsPeer) string {
	net := mapOf(h, "network")
	if ip := str(net, "tailscale_ip"); ip != "" {
		for _, have := range p.TailscaleIPs {
			if have == ip {
				return "tailscale_ip"
			}
		}
	}
	if th := str(net, "tailscale_hostname"); th != "" && (normHost(p.DNSName) == normHost(th) || normHost(p.HostName) == normHost(th)) {
		return "tailscale_hostname"
	}
	return "name"
}

// ---- tailnet_status -------------------------------------------------------

func (s *Server) toolTailnetStatus(args json.RawMessage) (any, error) {
	var a struct {
		OnlineOnly bool `json:"online_only"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("tailnet_status: %w", err)
	}
	ts, err := s.tailnet()
	if err != nil {
		return nil, err
	}
	peers := ts.peers()
	rows := make([]map[string]any, 0, len(peers))
	online := 0
	for _, p := range peers {
		if p.Online {
			online++
		}
		if a.OnlineOnly && !p.Online {
			continue
		}
		rows = append(rows, peerView(&p))
	}
	self := ts.Self
	self.Online = true
	sv := peerView(&self)
	return map[string]any{
		"backend_state":    ts.BackendState,
		"magic_dns_suffix": ts.MagicDNSSuffix,
		"self":             sv,
		"peers":            rows,
		"peer_count":       len(peers),
		"online":           online,
		"offline":          len(peers) - online,
		"listener_host":    s.cfg.HostName,
	}, nil
}

// ---- tailnet_ping ---------------------------------------------------------

var pongRe = regexp.MustCompile(`^pong from (.*?) \((.*?)\) via (.*?) in (.+)$`)

// parseLatency turns "112ms" / "1.2s" (tailscale's own formats) into a number.
func parseLatency(s string) (float64, bool) {
	s = strings.TrimSpace(s)
	if d, err := time.ParseDuration(s); err == nil {
		return float64(d.Microseconds()) / 1000, true
	}
	return 0, false
}

func (s *Server) toolTailnetPing(args json.RawMessage) (any, error) {
	var a struct {
		Host  string `json:"host"`
		Count int    `json:"count"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("tailnet_ping: %w", err)
	}
	host := strings.TrimSpace(a.Host)
	if host == "" {
		return nil, fmt.Errorf("tailnet_ping: host is required")
	}
	n := a.Count
	if n <= 0 {
		n = 3
	}
	if n > 5 {
		n = 5
	}
	start := time.Now()
	out, code, err := run(25*time.Second, "", nil, "tailscale", "ping", "-c", fmt.Sprint(n), "--timeout", "5s", "--until-direct=false", host)
	res := map[string]any{"host": host, "ok": code == 0, "count_requested": n, "elapsed_ms": time.Since(start).Milliseconds()}
	samples := []map[string]any{}
	last := ""
	anyDirect := false
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		last = line
		if m := pongRe.FindStringSubmatch(line); m != nil {
			direct := m[3] != "" && !strings.Contains(m[3], "DERP")
			s := map[string]any{"from": m[1], "ip": m[2], "via": m[3], "latency": m[4], "direct": direct}
			if ms, ok := parseLatency(m[4]); ok {
				s["latency_ms"] = ms
			}
			samples = append(samples, s)
			if direct {
				anyDirect = true
			}
		}
	}
	res["samples"] = samples
	res["sample_count"] = len(samples)
	res["direct"] = anyDirect
	res["last_line"] = last
	if code != 0 {
		res["error"] = err.Error()
	}
	return res, nil
}

// ---- nixconfig_status -----------------------------------------------------

func (s *Server) toolNixconfigStatus(args json.RawMessage) (any, error) {
	st, err := s.repoState()
	if err != nil {
		return nil, err
	}
	return map[string]any{"repo": st}, nil
}

// ---- nixconfig_sync -------------------------------------------------------

func (s *Server) toolNixconfigSync(args json.RawMessage) (any, error) {
	var a struct {
		Mode       string `json:"mode"`
		Submodules bool   `json:"submodules"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("nixconfig_sync: %w", err)
	}
	mode := strings.ToLower(strings.TrimSpace(a.Mode))
	if mode == "" {
		mode = "fetch"
	}
	if mode != "fetch" && mode != "pull" {
		return nil, fmt.Errorf("nixconfig_sync: mode must be fetch or pull")
	}
	before, err := s.repoState()
	if err != nil {
		return nil, err
	}
	if _, _, err := run(90*time.Second, s.cfg.RepoDir, nil, "git", "fetch", "--prune"); err != nil {
		return nil, fmt.Errorf("git fetch: %w", err)
	}
	afterFetch, err := s.repoState()
	if err != nil {
		return nil, err
	}
	// before / after_fetch / after: after is the final state in every mode, so
	// a caller reads res.after without branching on mode.
	res := map[string]any{"mode": mode, "before": before, "after_fetch": afterFetch, "after": afterFetch}
	if mode == "fetch" {
		res["action"] = "fetched"
		return res, nil
	}
	if afterFetch.Dirty {
		return nil, fmt.Errorf("nixconfig_sync: working tree is dirty (%d changes); commit or stash before pulling", len(afterFetch.DirtyList))
	}
	switch {
	case afterFetch.Ahead > 0 && afterFetch.Behind > 0:
		return nil, fmt.Errorf("nixconfig_sync: branch has diverged (ahead %d, behind %d); resolve manually", afterFetch.Ahead, afterFetch.Behind)
	case afterFetch.Behind == 0:
		res["action"] = "up-to-date"
		if afterFetch.Ahead > 0 {
			res["note"] = fmt.Sprintf("%d local commit(s) not pushed", afterFetch.Ahead)
		}
		return res, nil
	}
	out, _, err := run(120*time.Second, s.cfg.RepoDir, nil, "git", "merge", "--ff-only", "@{upstream}")
	if err != nil {
		return nil, fmt.Errorf("git merge --ff-only: %w: %s", err, out)
	}
	res["action"] = "fast-forwarded"
	res["output"] = out
	if a.Submodules {
		sub, _, err := run(120*time.Second, s.cfg.RepoDir, nil, "git", "submodule", "update", "--init", "--recursive")
		if err != nil {
			res["submodules"] = "error: " + err.Error()
		} else {
			res["submodules"] = "updated"
			_ = sub
		}
	}
	after, err := s.repoState()
	if err == nil {
		res["after"] = after
	}
	return res, nil
}

// ---- secrets_list ---------------------------------------------------------

// secretPaths walks the decrypted document and returns dotted key paths. It
// never returns values; a multi-line KEY=VALUE blob contributes its key names.
func secretPaths(prefix string, v any, out *[]string) {
	switch t := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			secretPaths(strings.TrimPrefix(prefix+"."+k, "."), t[k], out)
		}
	case []any:
		for i, x := range t {
			secretPaths(fmt.Sprintf("%s[%d]", prefix, i), x, out)
		}
	case string:
		trimmed := strings.TrimSpace(t)
		lines := strings.Split(trimmed, "\n")
		blobLike := len(lines) > 1
		for _, ln := range lines {
			if !blobLineRe.MatchString(ln) {
				blobLike = false
				break
			}
		}
		if blobLike {
			for _, ln := range lines {
				*out = append(*out, prefix+"."+strings.SplitN(ln, "=", 2)[0])
			}
			return
		}
		*out = append(*out, prefix)
	default:
		*out = append(*out, prefix)
	}
}

func (s *Server) toolSecretsList(args json.RawMessage) (any, error) {
	var a struct {
		File string `json:"file"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("secrets_list: %w", err)
	}
	name := strings.ToLower(strings.TrimSpace(a.File))
	if name == "" {
		name = "apikeys"
	}
	file, ok := s.secretFiles()[name]
	if !ok {
		return nil, fmt.Errorf("secrets_list: unknown file %q", a.File)
	}
	path := filepath.Join(s.cfg.RepoDir, "modules", "secrets", file)
	out, _, err := run(30*time.Second, s.cfg.RepoDir, nil, "bash", "-c", `sops -d "$1" | yq -o=json '.'`, "_", path)
	if err != nil {
		return nil, fmt.Errorf("secrets_list %s: %w", file, err)
	}
	var doc any
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		return nil, fmt.Errorf("secrets_list %s: parse: %w", file, err)
	}
	paths := []string{}
	secretPaths("", doc, &paths)
	sort.Strings(paths)
	return map[string]any{"file": file, "count": len(paths), "paths": paths, "note": "key paths only; values are never returned"}, nil
}

// insertChain is the commit/push step an insert shape runs, in its own words.
func insertChain(shape string) string {
	switch shape {
	case "apikeys":
		return "submodule commit+push, parent gitlink commit+push; apikeys.yaml has no mirror"
	case "blob":
		return "submodule commit+push, mirror sync to modules/secrets.yaml, drift gate, parent commit+push"
	case "outside":
		return "submodule commit+push, mirror sync to modules/secrets.yaml, drift gate, parent commit+push"
	}
	return ""
}

// secretExists is the pre-flight an agent wants before a mutating insert:
// does the target path (or blob KEY) already hold a value in the canonical file?
func (s *Server) secretExists(shape, path, line string) (bool, error) {
	file, xpath := "secrets.yaml", path
	if shape == "apikeys" {
		file = "apikeys.yaml"
	}
	if shape == "blob" {
		xpath = "[\"ai-services-shared-env\"]"
	}
	full := filepath.Join(s.cfg.RepoDir, "modules", "secrets", file)
	out, code, err := run(30*time.Second, s.cfg.RepoDir, nil, "sops", "-d", "--extract", xpath, full)
	if code != 0 {
		// sops exits non-zero when the path does not exist — that is "not present".
		if strings.Contains(err.Error(), "not found") {
			return false, nil
		}
		return false, err
	}
	if shape == "blob" {
		key := strings.SplitN(line, "=", 2)[0]
		for _, ln := range strings.Split(out, "\n") {
			if strings.HasPrefix(ln, key+"=") {
				return true, nil
			}
		}
		return false, nil
	}
	return strings.TrimSpace(out) != "", nil
}

// ---- secrets_insert -------------------------------------------------------

var blobLineRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)

// sopsPathRe is sops' bracket path: one bracket per nesting level, each a
// quoted key. ["A","B"] is not two levels — sops reads it as one key name.
var sopsPathRe = regexp.MustCompile(`^(\["[^"\]]+"\])+$`)

func redact(out, secret string) string {
	if secret != "" && len(secret) >= 4 {
		out = strings.ReplaceAll(out, secret, "<redacted>")
	}
	return out
}

func (s *Server) toolSecretsInsert(args json.RawMessage) (any, error) {
	var a struct {
		Shape     string `json:"shape"`
		Path      string `json:"path"`
		Value     string `json:"value"`
		Line      string `json:"line"`
		CommitMsg string `json:"commit_msg"`
		DryRun    bool   `json:"dry_run"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("secrets_insert: %w", err)
	}
	shape := strings.ToLower(strings.TrimSpace(a.Shape))
	if shape == "" {
		shape = "apikeys"
	}
	if shape != "apikeys" && shape != "outside" && shape != "blob" {
		return nil, fmt.Errorf("secrets_insert: shape must be apikeys, outside or blob")
	}
	secret := a.Value
	switch shape {
	case "blob":
		if a.Line == "" || strings.ContainsAny(a.Line, "\n\r") {
			return nil, fmt.Errorf("secrets_insert: shape=blob needs one line KEY=VALUE (no newlines)")
		}
		if !blobLineRe.MatchString(a.Line) {
			return nil, fmt.Errorf("secrets_insert: shape=blob line must start with KEY= (got no KEY= prefix)")
		}
		secret = a.Line
	default:
		if strings.TrimSpace(a.Path) == "" {
			return nil, fmt.Errorf("secrets_insert: path is required for shape=%s (sops bracket path, e.g. [\"FLEET\"][\"MCP\"][\"TOKEN\"])", shape)
		}
		if !sopsPathRe.MatchString(strings.TrimSpace(a.Path)) {
			return nil, fmt.Errorf("secrets_insert: path must be sops bracket syntax, one bracket per level: [\"FLEET\"][\"MCP\"][\"TOKEN\"] (a comma list like [\"A\",\"B\"] names one key, not two levels)")
		}
		if a.Value == "" || strings.ContainsAny(a.Value, "\n\r") {
			return nil, fmt.Errorf("secrets_insert: value is required, single line")
		}
	}
	if a.DryRun {
		exists, xerr := s.secretExists(shape, a.Path, a.Line)
		res := map[string]any{
			"ok": true, "dry_run": true, "shape": shape, "path": a.Path,
			"line_key":  strings.SplitN(a.Line, "=", 2)[0],
			"would_run": "task infra:secrets:insert:" + shape + " (" + insertChain(shape) + ")",
			"note":      "nothing was written",
		}
		if xerr != nil {
			res["existence"] = "unknown: " + xerr.Error()
		} else {
			res["already_exists"] = exists
			res["would_refuse"] = exists
			if exists {
				res["note"] = "nothing was written; the insert task would refuse (use an update task to change an existing key)"
			}
		}
		return res, nil
	}
	// The secret travels in the child's environment (never argv, never a
	// Taskfile template on the command line). PATH is not secret, so the
	// bracket path goes as a task variable: the taskfile's variable is literally
	// named PATH, and exporting PATH=<bracket path> would break command lookup.
	taskArgs := []string{"infra:secrets:insert:" + shape}
	if shape != "blob" {
		taskArgs = append(taskArgs, "PATH="+a.Path)
	}
	env := []string{"VALUE=" + a.Value, "LINE=" + a.Line}
	if a.CommitMsg != "" {
		env = append(env, "COMMIT_MSG="+a.CommitMsg)
	}
	out, code, err := run(240*time.Second, s.cfg.RepoDir, env, "task", taskArgs...)
	out = redact(out, secret)
	res := map[string]any{"ok": err == nil, "shape": shape, "path": a.Path, "exit_code": code, "output": out}
	if err != nil {
		res["error"] = redact(err.Error(), secret)
		return res, nil
	}
	return res, nil
}
