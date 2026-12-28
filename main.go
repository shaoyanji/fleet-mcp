// fleet-mcp — a stateless JSON-RPC 2.0 (Streamable HTTP) MCP server that
// answers fleet questions (inventory, tailnet, repo, sops key paths) and runs
// controlled mutating tasks. All site-specific values come from the environment
// or the compiled inventory; the public binary carries no personal defaults.
//
// It can be reached behind two edges: a tailnet `tailscale serve` mount
// (tailnet peers are trusted by source address) and a public Cloudflare Tunnel
// (token required). Auth is one rule: a bearer token in a header or `?token=`
// for the internet, and the tailnet range 100.64.0.0/10 for peers; no OAuth,
// no session.
package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

var (
	version = "0.8.0"
	commit  = ""
	date    = ""
)

// Config is the runtime contract, all from the environment (the systemd unit
// writes them; nothing is a command-line secret).
type Config struct {
	Port         string
	Token        string
	AllowTailnet bool
	RepoDir      string
	PublicURL    string
	TailnetURL   string
	// HostName is the short control-host name (FLEET_CONTROL_HOST, default the
	// local hostname). RelayHost is the LAN power-relay host name
	// (FLEET_RELAY_HOST). DenyShutdownHosts is the extra hard deny list.
	HostName          string
	RelayHost         string
	DenyShutdownHosts []string
	SentinelPeerName  string
	TailnetDomain     string
	Toolsets          []string
	ReadOnly          bool
	LogLevel          string
	LogFormat         string
	// Upstream APIs on the control host that the namespaced tools read through.
	// Loopback defaults: the server never dials a caller-supplied URL.
	MailAtlasURL    string
	AppflowURL      string
	AppflowAPIURL   string
	JobsURL         string
	AgentTurnsURL   string
	AppflowBearer   string
	AgentTurnsToken string
	// Sentinel + gatus: the peer's sentinel over the tailnet and the control
	// host's own loopback mount.
	SentinelURL      string
	SentinelLocalURL string
	GatusURL         string
	// Power: the relay host, gated behind FLEET_POWER_ENABLED.
	PowerEnabled    bool
	RelayTarget     string
	RelayKey        string
	RelayKnownHosts string
	PowerAuditLog   string
	PowerAuditTurns bool
	// Agent fleet director plane (v0.5.0).
	TmuxTmpDir          string
	TurnsDashboardURL   string
	AgentControlEnabled bool
	AgentAuditLog       string
	PaneBackoffState    string
	IssueLedger         string
	// Dendritic harness slice 2 (v0.7.0): lease state file.
	LeaseState string
	// Sandbox toolset: allowlisted offload hosts and its transports/audit.
	SandboxHosts       []string
	SandboxAuditLog    string
	SandboxHTTPHost    string
	SandboxHTTPURL     string
	SandboxHTTPToken   string
	SandboxGHCodeSpace string
	// Deploy toolset: manifest-driven service deploy (env-gated mutating path).
	DeployEnabled  bool
	DeployHosts    []string
	DeployRepos    []string
	DeployAuditLog string
	// TasksAllowlist and TasksAuditLog configure the opt-in `tasks` toolset.
	TasksAllowlist string
	TasksAuditLog  string
	DeployActor    string
}

func envOr(k, def string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return def
}

func splitCSVCase(raw string) []string {
	out := []string{}
	for _, p := range strings.Split(raw, ",") {
		if v := strings.TrimSpace(p); v != "" {
			out = append(out, v)
		}
	}
	return out
}

func envCSV(k string) []string {
	out := []string{}
	for _, p := range strings.Split(os.Getenv(k), ",") {
		if v := strings.ToLower(strings.TrimSpace(p)); v != "" {
			out = append(out, v)
		}
	}
	return out
}

func loadConfig() *Config {
	h, _ := os.Hostname()
	control := envOr("FLEET_CONTROL_HOST", h)
	relayHost := strings.ToLower(strings.TrimSpace(os.Getenv("FLEET_RELAY_HOST")))
	toolsetsRaw := envOr("FLEET_TOOLSETS", "all")
	toolsets := []string{}
	for _, p := range strings.Split(toolsetsRaw, ",") {
		if v := strings.ToLower(strings.TrimSpace(p)); v != "" {
			toolsets = append(toolsets, v)
		}
	}
	return &Config{
		Port:              envOr("PORT", "8108"),
		Token:             strings.TrimSpace(os.Getenv("FLEET_MCP_TOKEN")),
		AllowTailnet:      envOr("FLEET_MCP_TAILNET_ALLOW", "1") != "0",
		RepoDir:           envOr("NIXCONFIG_DIR", expandHome("~/Documents/nixconfig")),
		PublicURL:         strings.TrimSpace(os.Getenv("PUBLIC_URL")),
		TailnetURL:        strings.TrimSpace(os.Getenv("TAILNET_URL")),
		HostName:          control,
		RelayHost:         relayHost,
		DenyShutdownHosts: envCSV("FLEET_DENY_SHUTDOWN_HOSTS"),
		SentinelPeerName:  strings.ToLower(envOr("FLEET_SENTINEL_PEER_NAME", "relay")),
		TailnetDomain:     envOr("FLEET_TAILNET_DOMAIN", "tailnet.example"),
		Toolsets:          toolsets,
		ReadOnly:          envOr("FLEET_READONLY", "") == "true",
		LogLevel:          envOr("FLEET_LOG_LEVEL", "info"),
		LogFormat:         envOr("FLEET_LOG_FORMAT", "text"),
		// Loopback upstream defaults: mail-atlas vhost, appflow board, its archive
		// API, the job postings API, and the agent-turns shim.
		MailAtlasURL:        envOr("FLEET_MAIL_ATLAS_URL", "http://127.0.0.1:8085"),
		AppflowURL:          envOr("FLEET_APPFLOW_URL", "http://127.0.0.1:8462"),
		AppflowAPIURL:       envOr("FLEET_APPFLOW_API_URL", "http://127.0.0.1:8080"),
		JobsURL:             envOr("FLEET_JOBS_URL", "http://127.0.0.1:8101"),
		AgentTurnsURL:       envOr("FLEET_AGENT_TURNS_URL", "http://127.0.0.1:8093"),
		AppflowBearer:       strings.TrimSpace(os.Getenv("APPFLOW_BOARD_BEARER")),
		AgentTurnsToken:     strings.TrimSpace(os.Getenv("AGENT_TURNS_TOKEN")),
		SentinelURL:         strings.TrimSpace(os.Getenv("FLEET_SENTINEL_URL")),
		SentinelLocalURL:    envOr("FLEET_SENTINEL_LOCAL_URL", "http://127.0.0.1/sentinel/status.json"),
		GatusURL:            envOr("FLEET_GATUS_URL", "http://127.0.0.1:8181"),
		PowerEnabled:        envOr("FLEET_POWER_ENABLED", "") == "true",
		RelayTarget:         strings.TrimSpace(os.Getenv("FLEET_POWER_RELAY")),
		RelayKey:            envOr("FLEET_POWER_RELAY_KEY", expandHome("~/.config/fleet-mcp/power_key")),
		RelayKnownHosts:     envOr("FLEET_POWER_RELAY_KNOWN_HOSTS", expandHome("~/.config/fleet-mcp/power_known_hosts")),
		PowerAuditLog:       envOr("FLEET_POWER_AUDIT_LOG", expandHome("~/.local/state/fleet-mcp/power-audit.jsonl")),
		PowerAuditTurns:     envOr("FLEET_POWER_AUDIT_TURNS", "") == "true",
		TmuxTmpDir:          envOr("TMUX_TMPDIR", "/run/user/1000"),
		TurnsDashboardURL:   envOr("FLEET_TURNS_DASHBOARD_URL", "http://127.0.0.1:8099"),
		AgentControlEnabled: envOr("FLEET_AGENT_CONTROL_ENABLED", "") == "true",
		AgentAuditLog:       envOr("FLEET_AGENT_AUDIT_LOG", expandHome("~/.local/state/fleet-mcp/agent-audit.jsonl")),
		PaneBackoffState:    envOr("PANE_BACKOFF_STATE", expandHome("~/.local/state/agent-panes/backoff.json")),
		IssueLedger:         envOr("FLEET_ISSUE_LEDGER", expandHome("~/.local/state/nixconfig/issue-ledger.jsonl")),
		LeaseState:          envOr("FLEET_LEASE_STATE", expandHome("~/.local/state/fleet-mcp/leases.json")),
		SandboxHosts:        envCSV("SANDBOX_HOSTS"),
		SandboxAuditLog:     envOr("SANDBOX_AUDIT_LOG", expandHome("~/.local/state/fleet-mcp/sandbox-audit.jsonl")),
		SandboxHTTPHost:     strings.TrimSpace(os.Getenv("SANDBOX_HTTP_HOST")),
		SandboxHTTPURL:      envOr("SANDBOX_HTTP_URL", "http://127.0.0.1:8467"),
		SandboxHTTPToken:    strings.TrimSpace(os.Getenv("SANDBOX_HTTP_TOKEN")),
		SandboxGHCodeSpace:  strings.TrimSpace(os.Getenv("SANDBOX_GH_CODESPACE")),
		DeployEnabled:       envOr("FLEET_DEPLOY_ENABLED", "") == "true",
		DeployHosts:         envCSV("FLEET_DEPLOY_HOSTS"),
		DeployRepos:         splitCSVCase(os.Getenv("FLEET_DEPLOY_REPOS")),
		TasksAllowlist:      strings.TrimSpace(os.Getenv("FLEET_TASKS_ALLOWLIST")),
		TasksAuditLog:       envOr("FLEET_TASKS_AUDIT_LOG", expandHome("~/.local/state/fleet-mcp/tasks-audit.jsonl")),
		DeployAuditLog:      envOr("FLEET_DEPLOY_AUDIT_LOG", expandHome("~/.local/state/fleet-mcp/deploy-audit.jsonl")),
		DeployActor:         strings.TrimSpace(os.Getenv("FLEET_DEPLOY_ACTOR")),
	}
}

// expandHome resolves a leading ~/ against the process HOME (systemd user
// units do not expand it in Environment= lines).
func expandHome(p string) string {
	if strings.HasPrefix(p, "~/") {
		if h, err := os.UserHomeDir(); err == nil {
			return filepath.Join(h, p[2:])
		}
	}
	return p
}

// Server holds the config and the small caches the tools read through.
type Server struct {
	cfg  *Config
	once sync.Once
	up   *upstreamSet
	// relay and probe are the two seams the power tools use to reach the LAN
	// side; nil means the real ssh relay / tailscale probe (tests inject).
	relay relayFunc
	probe func(host string) (bool, string)
	// invFixture is a test seam: when set, inventory() answers from it instead
	// of shelling out to yq (the CI runner has no yq).
	invFixture map[string]any
	// execFn and nowFn are test seams for the v0.5.0 director tools.
	execFn  func(timeout time.Duration, dir string, env []string, name string, args ...string) (string, int, error)
	nowFn   func() time.Time
	sleepFn func(time.Duration)
	// sandboxSSH, sandboxGH and sandboxReach are test seams for the sandbox
	// toolset transports; nil means the real ssh / gh / probe.
	sandboxSSH   func(ctx context.Context, host sandboxHost, command string) (string, string, int, error)
	sandboxGH    func(ctx context.Context, codespace, command string) (string, string, int, error)
	sandboxReach func(ctx context.Context, host sandboxHost) (bool, string)
	sbOnce       sync.Once
	sb           *sandboxManager
	// deployGate and deployProbe are test seams for the deploy toolset.
	// tasks* cache the tools generated from the tasks allowlist; see
	// tasks_toolset.go. They are per Server so two Servers never share names.
	tasksMu     sync.Mutex
	tasksBuilt  []tool
	tasksOK     bool
	tasksFails  int
	tasksNext   time.Time
	tasksNames  map[string]bool // generated tool name -> mutating
	deployGate  func(target, host string) (bool, map[string]any)
	deployProbe func(url string) (int, error)
	// deployGHBase is a test seam for the GitHub release watcher.
	deployGHBase string
}

func (s *Server) sleep(d time.Duration) {
	if s.sleepFn != nil {
		s.sleepFn(d)
		return
	}
	time.Sleep(d)
}

func (s *Server) now() time.Time {
	if s.nowFn != nil {
		return s.nowFn()
	}
	return time.Now()
}

func (s *Server) cmd(timeout time.Duration, dir string, env []string, name string, args ...string) (string, int, error) {
	if s.execFn != nil {
		return s.execFn(timeout, dir, env, name, args...)
	}
	return run(timeout, dir, env, name, args...)
}

var tailnetRange = func() *net.IPNet {
	_, n, err := net.ParseCIDR("100.64.0.0/10")
	if err != nil {
		panic(err)
	}
	return n
}()

func isTailnetIP(s string) bool {
	ip := net.ParseIP(strings.TrimSpace(s))
	return ip != nil && tailnetRange.Contains(ip)
}

func hostOnly(addr string) string {
	h, _, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	return h
}

// viaCloudflare is true for a request that arrived through the Cloudflare
// Tunnel: the tunnel's own header is present, so the caller is on the public
// internet no matter what source address the tunnel connected from (loopback).
func viaCloudflare(r *http.Request) bool {
	return r.Header.Get("CF-Connecting-IP") != "" || r.Header.Get("CF-Ray") != ""
}

// fromTailnet reports whether the request was made by a tailnet peer: a direct
// connection from 100.64.0.0/10, loopback (the operator on the host), or a
// `tailscale serve` proxy (loopback + X-Forwarded-For whose right-most entry
// is the client the nearest proxy saw — the one entry no caller can forge).
func fromTailnet(r *http.Request) bool {
	if viaCloudflare(r) {
		return false
	}
	peer := hostOnly(r.RemoteAddr)
	if isTailnetIP(peer) {
		return true
	}
	if ip := net.ParseIP(peer); ip != nil && ip.IsLoopback() {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			parts := strings.Split(xff, ",")
			return isTailnetIP(strings.TrimSpace(parts[len(parts)-1]))
		}
		return true
	}
	return false
}

func requestToken(r *http.Request) string {
	if h := r.Header.Get("Authorization"); len(h) > 7 && strings.EqualFold(h[:7], "bearer ") {
		return strings.TrimSpace(h[7:])
	}
	if t := strings.TrimSpace(r.Header.Get("X-Fleet-Token")); t != "" {
		return t
	}
	return strings.TrimSpace(r.URL.Query().Get("token"))
}

// authorize: token if one was sent (right or wrong), else tailnet if allowed.
func (s *Server) authorize(r *http.Request) (bool, string) {
	if s.cfg.Token == "" {
		return true, "open"
	}
	if t := requestToken(r); t != "" {
		if subtle.ConstantTimeCompare([]byte(t), []byte(s.cfg.Token)) == 1 {
			return true, "token"
		}
		return false, "bad-token"
	}
	if s.cfg.AllowTailnet && fromTailnet(r) {
		return true, "tailnet"
	}
	return false, ""
}

func (s *Server) relayName() string {
	if s.cfg != nil && strings.TrimSpace(s.cfg.RelayHost) != "" {
		return s.cfg.RelayHost
	}
	return "relay"
}

func (s *Server) sentinelPeerName() string {
	if s.cfg != nil && strings.TrimSpace(s.cfg.SentinelPeerName) != "" {
		return strings.ToLower(strings.TrimSpace(s.cfg.SentinelPeerName))
	}
	return "relay"
}

func (s *Server) sentinelControlName() string {
	if s.cfg != nil && strings.TrimSpace(s.cfg.HostName) != "" {
		return strings.ToLower(strings.TrimSpace(s.cfg.HostName))
	}
	return "control"
}

func (s *Server) info(how string) map[string]any {
	return map[string]any{
		"service": "fleet-mcp",
		"status":  "ok",
		"version": version,
		"commit":  commit,
		"host":    s.cfg.HostName,
		"auth": map[string]any{
			"token_required": s.cfg.Token != "",
			"tailnet_bypass": s.cfg.AllowTailnet,
			"allowed_via":    how,
			"how":            "Bearer token in Authorization / X-Fleet-Token / ?token=, or a tailnet peer (100.64.0.0/10)",
		},
		"public_url":  s.cfg.PublicURL,
		"tailnet_url": s.cfg.TailnetURL,
		"repo_dir":    s.cfg.RepoDir,
		"toolsets":    s.activeToolsetsList(),
		"read_only":   s.cfg.ReadOnly,
		"tool_count":  len(s.toolList()),
		"upstreams": map[string]any{
			"mail_atlas": s.cfg.MailAtlasURL, "appflow": s.cfg.AppflowURL, "appflow_api": s.cfg.AppflowAPIURL,
			"jobs": s.cfg.JobsURL, "agent_turns": s.cfg.AgentTurnsURL,
			"appflow_bearer": s.cfg.AppflowBearer != "", "agent_turns_token": s.cfg.AgentTurnsToken != "",
		},
		"tools": s.toolNames(),
		"how":   "POST JSON-RPC 2.0 to / : initialize, tools/list, tools/call",
	}
}

func jsonResp(w http.ResponseWriter, v any, status int) {
	w.Header().Set("content-type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

type jsonRPC struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

func (s *Server) serveRoot(w http.ResponseWriter, r *http.Request) {
	ok, how := s.authorize(r)
	if !ok {
		w.Header().Set("WWW-Authenticate", `Bearer realm="fleet-mcp"`)
		jsonResp(w, map[string]any{"jsonrpc": "2.0", "id": nil, "error": map[string]any{
			"code": -32001, "message": "unauthorized: send Authorization: Bearer <token> (or ?token=), or call from the tailnet"}}, http.StatusUnauthorized)
		return
	}
	switch r.Method {
	case http.MethodGet:
		jsonResp(w, s.info(how), http.StatusOK)
		return
	case http.MethodDelete:
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed: sessions are not used (stateless server)", http.StatusMethodNotAllowed)
		return
	case http.MethodPost:
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var req jsonRPC
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Method == "" {
		status := http.StatusBadRequest
		msg := "parse error"
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			status = http.StatusRequestEntityTooLarge
			msg = "request body exceeds 1 MiB"
		}
		jsonResp(w, map[string]any{"jsonrpc": "2.0", "id": nil, "error": map[string]any{"code": -32700, "message": msg}}, status)
		return
	}
	if strings.HasPrefix(req.Method, "notifications/") {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	slog.Info("rpc", "method", req.Method, "auth", how)
	res, rerr := s.handle(req.Method, req.Params)
	if rerr != nil {
		jsonResp(w, map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": rerr}, http.StatusOK)
		return
	}
	if res == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	jsonResp(w, map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": res}, http.StatusOK)
}

func rpcErr(code int, msg string) map[string]any {
	return map[string]any{"code": code, "message": msg}
}

func toolResult(v any) map[string]any {
	b, _ := json.Marshal(v)
	return map[string]any{"content": []map[string]string{{"type": "text", "text": string(b)}}}
}

func toolError(msg string) map[string]any {
	return map[string]any{
		"content": []map[string]string{{"type": "text", "text": msg}},
		"isError": true,
	}
}

func (s *Server) handle(method string, params json.RawMessage) (any, map[string]any) {
	switch method {
	case "initialize":
		pv := "2024-11-05"
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(params, &p)
		switch p.ProtocolVersion {
		case "2024-11-05", "2025-03-26", "2025-06-18":
			pv = p.ProtocolVersion
		}
		return map[string]any{
			"protocolVersion": pv,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "fleet-mcp", "version": version},
			"instructions": "The nixconfig fleet server on " + s.cfg.HostName + " (version " + version + "). Core tools: fleet_hosts (inventory: hosts, " +
				"roles, status), fleet_host (one host's full record + tailnet state), tailnet_status (peers, online, last seen), " +
				"tailnet_ping (tailscale ping to a host), nixconfig_status (branch, head, dirty, ahead/behind, submodule), " +
				"nixconfig_sync (fetch, or fast-forward pull when clean), secrets_list (sops key paths, never values), " +
				"secrets_insert (insert a key through the repo's own infra:secrets:insert:* task — commits and pushes; " +
				"set dry_run=true to check without writing). Namespaced tools: mail_atlas_*, appflow_*, agent_turns_* " +
				"(loopback upstreams, writes default dry_run=true). Fleet observability and repo introspection: fleet_sentinel, " +
				"fleet_services, nixconfig_tasks, nixconfig_read, nixconfig_flake, nixconfig_kg, nixconfig_check, fleet_wake, " +
				"fleet_shutdown (power tools default dry_run=true). Agent fleet director (v0.5.0): fleet_panes, " +
				"fleet_pane_tail, agent_turns_queue (check_claims), agent_turns_reap, agent_turns_note_post, " +
				"fleet_agent_dispatch, agent_hermes (mutating director tools default dry_run=true; execution needs " +
				"FLEET_AGENT_CONTROL_ENABLED=true). Dendritic harness (v0.7.0): fleet_tree returns one read-only tree of hosts, lanes, running work, leases and sentinel state (bounded by depth/limit, secrets redacted); fleet_lease manages time-bounded leases on host:/pane:/path:/job: resources (mutations default dry_run=true, gated by FLEET_AGENT_CONTROL_ENABLED; leases ride fleet_tree and guard dispatch, wake and shutdown); fleet_panes hydrates xs claims directly from agent-turns and shares one dispatch-eligibility rule with fleet_agent_dispatch. Call tools/list for the full set. Auth: bearer token, " +
				"or the tailnet. Read the tool description before a mutating call; secret values are never echoed back.",
		}, nil
	case "tools/list":
		t := []map[string]any{}
		for _, tl := range s.toolList() {
			t = append(t, map[string]any{"name": tl.Name, "description": tl.Desc, "inputSchema": tl.Schema})
		}
		return map[string]any{"tools": t}, nil
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, rpcErr(-32602, "invalid params: "+err.Error())
		}
		for _, tl := range s.toolList() {
			if tl.Name != p.Name {
				continue
			}
			if len(p.Arguments) == 0 || string(p.Arguments) == "null" {
				p.Arguments = json.RawMessage(`{}`)
			}
			out, err := tl.Run(p.Arguments)
			var failed *toolFailure
			if errors.As(err, &failed) {
				res := toolResult(failed.payload)
				res["isError"] = true
				return res, nil
			}
			if err != nil {
				return toolError(err.Error()), nil
			}
			return toolResult(out), nil
		}
		return nil, rpcErr(-32602, "unknown tool: "+p.Name)
	case "ping":
		return map[string]any{}, nil
	case "resources/list":
		return map[string]any{"resources": []any{}}, nil
	case "prompts/list":
		return map[string]any{"prompts": []any{}}, nil
	case "logging/setLevel":
		return map[string]any{}, nil
	}
	return nil, rpcErr(-32601, "method not found")
}

func newMux(s *Server) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		jsonResp(w, map[string]any{
			"status": "ok", "service": "fleet-mcp", "version": version, "commit": commit,
			"toolsets": s.activeToolsetsList(), "read_only": s.cfg.ReadOnly, "tools": len(s.toolList()),
		}, http.StatusOK)
	})
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, r *http.Request) {
		if _, _, err := s.inventory(); err != nil {
			jsonResp(w, map[string]any{"status": "unavailable", "service": "fleet-mcp", "version": version,
				"reason": redactPaneText(truncateStr(err.Error(), 200))}, http.StatusServiceUnavailable)
			return
		}
		jsonResp(w, map[string]any{"status": "ready", "service": "fleet-mcp", "version": version,
			"toolsets": s.activeToolsetsList(), "read_only": s.cfg.ReadOnly}, http.StatusOK)
	})
	mux.HandleFunc("/", s.serveRoot)
	return http.MaxBytesHandler(mux, 1<<20)
}

// setupLogging routes slog through the secret redactor: every string attribute
// is passed through redactPaneText before it is written.
func setupLogging(cfg *Config) {
	lvl := slog.LevelInfo
	switch strings.ToLower(strings.TrimSpace(cfg.LogLevel)) {
	case "debug":
		lvl = slog.LevelDebug
	case "warn", "warning":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	}
	opts := &slog.HandlerOptions{
		Level: lvl,
		ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			if a.Value.Kind() == slog.KindString {
				a.Value = slog.StringValue(redactPaneText(a.Value.String()))
			}
			return a
		},
	}
	var h slog.Handler
	if strings.EqualFold(strings.TrimSpace(cfg.LogFormat), "json") {
		h = slog.NewJSONHandler(os.Stderr, opts)
	} else {
		h = slog.NewTextHandler(os.Stderr, opts)
	}
	slog.SetDefault(slog.New(h))
}

func main() {
	if len(os.Args) > 1 && (os.Args[1] == "--version" || os.Args[1] == "-version") {
		if commit != "" {
			fmt.Printf("fleet-mcp %s (%s)\n", version, commit)
		} else {
			fmt.Println("fleet-mcp " + version)
		}
		return
	}
	cfg := loadConfig()
	setupLogging(cfg)
	if cfg.Token == "" {
		slog.Warn("FLEET_MCP_TOKEN is unset — every caller is allowed (tailnet-only deployment)")
	}
	if !cfg.AllowTailnet {
		slog.Info("tailnet bypass disabled (FLEET_MCP_TAILNET_ALLOW=0)")
	}
	s := &Server{cfg: cfg}
	// Build the tool list now, so the opt-in tasks toolset runs its discovery
	// (`task --list-all`, up to 60s) at startup and not inside the first request.
	toolCount := len(s.toolList())
	srv := &http.Server{
		Addr:              "127.0.0.1:" + cfg.Port,
		Handler:           newMux(s),
		ReadHeaderTimeout: 15 * time.Second,
		ReadTimeout:       60 * time.Second,
		WriteTimeout:      httpWriteTimeout,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	errCh := make(chan error, 1)
	go func() {
		slog.Info("listening", "version", version, "addr", srv.Addr, "repo", cfg.RepoDir,
			"toolsets", s.activeToolsetsList(), "read_only", cfg.ReadOnly, "tools", toolCount)
		errCh <- srv.ListenAndServe()
	}()
	select {
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("server stopped", "err", err)
			os.Exit(1)
		}
	case <-ctx.Done():
		slog.Info("shutdown signal received, draining")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			slog.Warn("graceful shutdown timed out", "err", err)
		}
		slog.Info("shutdown complete")
	}
}
