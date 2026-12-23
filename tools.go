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

func tools(s *Server) []tool {
	return []tool{
		{
			Name: "fleet_hosts",
			Desc: "List the fleet's hosts from inventory.toml (the compiled inventory: role, status, kind, arch, " +
				"managed, category, network), with the tailnet's online state when tailscale answers. Optional filters: " +
				"status (active|wip|preserved), kind (nixos|darwin|debian|wsl|...), managed (true|false), query (substring of " +
				"name/role/category). Read-only.",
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
				"tailnet peer (online, last seen, addresses, tags, path). Required: name (e.g. \"delphi\"). Read-only.",
			Schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"name": map[string]any{"type": "string", "description": "Host name from inventory.toml, e.g. \"delphi\"."},
				},
				"required": []string{"name"},
			},
			Run: s.toolFleetHost,
		},
		{
			Name: "tailnet_status",
			Desc: "The tailnet as delphi sees it: this node, every peer with online/last_seen/OS/addresses/tags/exit-node " +
				"and the direct-or-relay path, plus online/offline counts. Read-only.",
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
			Desc: "tailscale ping a peer from delphi: pong samples with latency and whether the path is direct or via a DERP " +
				"relay. Required: host (a tailnet hostname). Optional count 1-5 (default 3). Read-only.",
			Schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"host":  map[string]any{"type": "string", "description": "Tailnet hostname to ping, e.g. \"lumi\"."},
					"count": map[string]any{"type": "integer", "minimum": 1, "maximum": 5, "description": "Pings to send (default 3)."},
				},
				"required": []string{"host"},
			},
			Run: s.toolTailnetPing,
		},
		{
			Name: "nixconfig_status",
			Desc: "The nixconfig checkout on this host: branch, HEAD sha and subject, commit time, dirty files, " +
				"ahead/behind its upstream, and the secrets submodule status. Read-only.",
			Schema: map[string]any{"type": "object", "properties": map[string]any{}},
			Run:    s.toolNixconfigStatus,
		},
		{
			Name: "nixconfig_sync",
			Desc: "Sync the nixconfig checkout: `git fetch --prune` (mode=fetch, the default) reports ahead/behind; " +
				"mode=pull fast-forwards to the upstream when the tree is clean and strictly behind (refuses when dirty or " +
				"diverged), then optionally updates submodules (submodules=true). Returns the state before and after.",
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
				"(ai-services-shared-env). value/line never appear in the result; dry_run=true validates without writing.",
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

func toolNames() []string {
	out := []string{}
	for _, t := range tools(&Server{cfg: &Config{}}) {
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
		}
		if net := mapOf(h, "network"); net != nil {
			row["lan_ip"] = str(net, "lan_ip")
			row["tailscale"] = boolOf(net, "tailscale")
			if th := str(net, "tailscale_hostname"); th != "" {
				row["tailnet_hostname"] = th
			}
		}
		if ts != nil {
			if p := ts.find(name); p != nil {
				row["online"] = p.Online
				row["tailnet_ip"] = firstString(anySlice(p.TailscaleIPs))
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
	out := map[string]any{"host": hv, "inventory_name": name}
	if ts, err := s.tailnet(); err == nil {
		if p := ts.find(name); p != nil {
			out["tailnet"] = map[string]any{
				"hostname": p.HostName, "dns_name": p.DNSName, "os": p.OS, "online": p.Online,
				"last_seen": p.LastSeen, "ips": p.TailscaleIPs, "tags": p.Tags,
				"exit_node": p.ExitNode, "cur_addr": p.CurAddr, "relay": p.Relay,
			}
		} else {
			out["tailnet"] = map[string]any{"present": false, "note": "no tailnet peer with this name"}
		}
	} else {
		out["tailnet"] = map[string]any{"error": err.Error()}
	}
	return out, nil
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
		path := "relay"
		if p.CurAddr != "" {
			path = "direct"
		}
		rows = append(rows, map[string]any{
			"host": p.HostName, "dns_name": p.DNSName, "os": p.OS, "online": p.Online,
			"last_seen": p.LastSeen, "ips": p.TailscaleIPs, "tags": p.Tags,
			"exit_node": p.ExitNode, "path": path, "cur_addr": p.CurAddr, "relay": p.Relay,
		})
	}
	selfOnline := ts.Self.Online
	return map[string]any{
		"backend_state":    ts.BackendState,
		"magic_dns_suffix": ts.MagicDNSSuffix,
		"self": map[string]any{
			"host": ts.Self.HostName, "dns_name": ts.Self.DNSName, "ips": ts.Self.TailscaleIPs,
			"online": selfOnline, "os": ts.Self.OS,
		},
		"peers":         rows,
		"peer_count":    len(peers),
		"online":        online,
		"offline":       len(peers) - online,
		"listener_host": s.cfg.HostName,
	}, nil
}

// ---- tailnet_ping ---------------------------------------------------------

var pongRe = regexp.MustCompile(`^pong from (.*?) \((.*?)\) via (.*?) in (.+)$`)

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
	out, code, err := run(25*time.Second, "", nil, "tailscale", "ping", "-c", fmt.Sprint(n), "--timeout", "5s", host)
	res := map[string]any{"host": host, "ok": code == 0, "elapsed_ms": time.Since(start).Milliseconds()}
	samples := []map[string]any{}
	last := ""
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		last = line
		if m := pongRe.FindStringSubmatch(line); m != nil {
			samples = append(samples, map[string]any{"from": m[1], "ip": m[2], "via": m[3], "latency": m[4]})
		}
	}
	res["samples"] = samples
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
	res := map[string]any{"mode": mode, "before": before, "after_fetch": afterFetch}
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
			if !regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`).MatchString(ln) {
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
		return map[string]any{
			"ok": true, "dry_run": true, "shape": shape, "path": a.Path, "line_key": strings.SplitN(a.Line, "=", 2)[0],
			"would_run": "task infra:secrets:insert:" + shape + " (submodule commit+push, mirror+drift for secrets.yaml, parent commit+push)",
			"note":      "nothing was written",
		}, nil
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
