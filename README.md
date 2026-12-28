# fleet-mcp

A stateless JSON-RPC 2.0 (Streamable HTTP) MCP server for a small personal fleet.
It answers live fleet questions from compiled inventory and upstream APIs, and
runs controlled mutating actions (power, pane dispatch, leases, repo sync) with
dry-run defaults, hard guards, and audit logs.

- Zero personal defaults: every site-specific host, domain, secret and path comes
  from environment variables or `inventory.toml`.
- Read-first: mutations default to `dry_run=true`, and `FLEET_READONLY=true` hides
  every mutating tool at registration time.
- Toolsets: `FLEET_TOOLSETS` selects only the surface a client needs.
- Tool catalog: [docs/TOOLS.md](docs/TOOLS.md) is generated from the code and
  checked in CI.

## Architecture

```
 MCP client (Gemini CLI / Claude Code / Codex / HTTP)
        │  Bearer token, X-Fleet-Token, ?token=, or tailnet peer
        ▼
 ┌───────────────────────────────┐
 │  fleet-mcp (127.0.0.1:8108)   │  Go, zero dependencies
 │  toolsets · dry-run · guards  │
 └───────┬───────────────┬───────┘
         │               │
   compiled truth    upstream APIs / CLIs
   inventory.toml    sentinel · gatus · agent-turns · tasks
   repo + sops keys  tmux panes · ssh power relay (allowlisted)
```

Topology is role-based and configurable:

- **control host** (`FLEET_CONTROL_HOST`): where the server runs; always
  shutdown-denied.
- **relay host** (`FLEET_RELAY_HOST`): LAN power relay and sentinel peer; always
  shutdown-denied.
- **inventory** (`inventory.toml`): hosts, network, panes, services, policies.

Full design: [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md).
Security model: [docs/SECURITY.md](docs/SECURITY.md).

## Quickstart

### NixOS flake module

```nix
{
  inputs.fleet-mcp.url = "github:shaoyanji/fleet-mcp/v0.8.0";
  # in a NixOS configuration:
  imports = [ inputs.fleet-mcp.nixosModules.default ];
  services.fleetMcp = {
    enable = true;
    port = 8108;
    environmentFile = "/run/secrets/fleet-mcp.env"; # FLEET_MCP_TOKEN etc.
    environment = {
      NIXCONFIG_DIR = "/path/to/repo";
      FLEET_CONTROL_HOST = "my-control-host";
      FLEET_RELAY_HOST = "my-relay-host";
      FLEET_TOOLSETS = "all";
    };
  };
}
```

### `nix run`

```bash
nix run github:shaoyanji/fleet-mcp/v0.8.0 -- --version
```

### Go binary

```bash
go build -trimpath -ldflags "-s -w -X main.version=0.8.0 -X main.commit=$(git rev-parse --short HEAD) -X main.date=$(date -u +%Y-%m-%dT%H:%M:%SZ)" -o fleet-mcp .
./fleet-mcp
```

Release tarballs with `SHA256SUMS` are published for `linux/amd64`,
`linux/arm64` and `darwin/arm64`.

### MCP client configuration

Streamable HTTP endpoint `http://127.0.0.1:8108/` (or your reverse proxy URL).

Gemini CLI (`~/.gemini/settings.json`):

```json
{
  "mcpServers": {
    "fleet": {
      "httpUrl": "https://fleet.example.com/",
      "headers": { "Authorization": "Bearer ${FLEET_MCP_TOKEN}" }
    }
  }
}
```

Claude Code:

```bash
claude mcp add --transport http fleet https://fleet.example.com/ \
  --header "Authorization: Bearer $FLEET_MCP_TOKEN"
```

Codex (`~/.codex/config.toml`):

```toml
[mcp_servers.fleet]
url = "https://fleet.example.com/"
bearer_token_env_var = "FLEET_MCP_TOKEN"
```

Public exposure note: put the server behind a TLS reverse proxy (for example
Cloudflare Tunnel with Cloudflare Access / OAuth at the edge, or a tailnet
service). The server itself authenticates with a constant-time bearer token or
trusts a tailnet peer; it does not run OAuth. Requests that carry Cloudflare
headers (`CF-Connecting-IP`, `CF-Ray`) are never treated as tailnet peers even
when they arrive from loopback.

Endpoints:

- `GET /healthz` — liveness: service, version, active toolsets, read-only mode,
  tool count. No secrets.
- `GET /readyz` — readiness: 200 when the inventory loads, 503 otherwise.
- `POST /` — MCP JSON-RPC (`initialize`, `tools/list`, `tools/call`).
- `GET /` — authorized service info (auth mode, upstreams, tool names).

## Toolsets

`FLEET_TOOLSETS` is a comma-separated list; default `all`. The opt-in `tasks`
toolset is not part of `all`; list it explicitly (see below).

| Toolset | Tools | Purpose |
| --- | --- | --- |
| `core` | 7 | hosts, tailnet, sentinel, services, `fleet_tree` |
| `nix` | 9 | repo status/sync/read/tasks/flake/kg/check, sops key paths/insert |
| `power` | 2 | `fleet_wake`, `fleet_shutdown` |
| `panes` | 3 | `fleet_panes`, `fleet_pane_tail`, `fleet_agent_dispatch` |
| `leases` | 1 | `fleet_lease` (time-bounded resource leases) |
| `turns` | 9 | `agent_turns_*` and `agent_hermes` |
| `mail` | 19 | `mail_atlas_*` archive reads and decisions |
| `appflow` | 15 | `appflow_*` pipeline and postings |
| `sandbox` | 10 | allowlisted offload hosts (exec, status, logs, cancel) and GitHub Codespaces lifecycle (list, probe, exec, stop, delete) |
| `tasks` | opt-in | allowlisted go-task tasks as tools, not selected by `all` ([docs/tasks-toolset.md](docs/tasks-toolset.md)) |

75 tools total: 50 read-only, 25 mutating. See [docs/TOOLS.md](docs/TOOLS.md).

### Codespaces

The `sandbox_codespace_*` tools shell out to `gh` from `PATH`. Authentication
stays on the host's `gh auth` login; fleet-mcp never reads or forwards a token.
`gh` reports a stopped codespace as `Shutdown` (never "Stopped"). Codespace
clones have no git credential helper, so push and sync follow the nixconfig
`scripts/task/codespace.sh` flow; this toolset only offers exec. Mutating tools
default to `dry_run=true`, and `sandbox_codespace_delete` also needs
`confirm=true`. Without a `codespace` argument the tools use the single
configured or Available codespace, and otherwise return an error naming the
candidates. Config: `sandbox_gh_codespace` is the `SANDBOX_GH_CODESPACE`
variable below (one name or a comma-separated list).

## Environment variables

| Variable | Default | Purpose |
| --- | --- | --- |
| `PORT` | `8108` | Loopback listen port (`127.0.0.1:$PORT`) |
| `FLEET_MCP_TOKEN` | empty | Bearer token; empty allows every caller (tailnet-only) |
| `FLEET_MCP_TAILNET_ALLOW` | `1` | `0` disables tailnet source-address trust |
| `NIXCONFIG_DIR` | `~/Documents/nixconfig` | Repo checkout with `inventory.toml` |
| `PUBLIC_URL` / `TAILNET_URL` | empty | Advertised URLs in info output |
| `FLEET_CONTROL_HOST` | short hostname | Control host name (self, sentinel source) |
| `FLEET_RELAY_HOST` | empty | Power relay host name (hard shutdown deny) |
| `FLEET_DENY_SHUTDOWN_HOSTS` | empty | Extra comma-separated hard shutdown denies |
| `FLEET_SENTINEL_PEER_NAME` | `relay` | Name of the tailnet sentinel source |
| `FLEET_SENTINEL_URL` | empty | Peer sentinel status URL |
| `FLEET_SENTINEL_LOCAL_URL` | `http://127.0.0.1/sentinel/status.json` | Loopback sentinel URL |
| `FLEET_GATUS_URL` | `http://127.0.0.1:8181` | Gatus API base |
| `FLEET_TAILNET_DOMAIN` | `tailnet.example` | Default tailnet domain for service URLs |
| `FLEET_TOOLSETS` | `all` | Comma list of toolsets to register |
| `FLEET_READONLY` | empty | `true` hides all mutating tools |
| `FLEET_TASKS_ALLOWLIST` | `$NIXCONFIG_DIR/tf2mcp.toml` | Allowlist for the opt-in `tasks` toolset |
| `FLEET_TASKS_AUDIT_LOG` | `~/.local/state/fleet-mcp/tasks-audit.jsonl` | `tasks` toolset audit log |
| `FLEET_LOG_LEVEL` | `info` | `debug`, `info`, `warn`, `error` |
| `FLEET_LOG_FORMAT` | `text` | `text` or `json` (routed through the redactor) |
| `FLEET_MCP_TAILNET_ALLOW` | `1` | Tailnet peers allowed without token |
| `FLEET_MAIL_ATLAS_URL` | `http://127.0.0.1:8085` | Mail Atlas upstream |
| `FLEET_APPFLOW_URL` | `http://127.0.0.1:8462` | Appflow board upstream |
| `FLEET_APPFLOW_API_URL` | `http://127.0.0.1:8080` | Appflow archive API |
| `FLEET_JOBS_URL` | `http://127.0.0.1:8101` | Postings API |
| `FLEET_AGENT_TURNS_URL` | `http://127.0.0.1:8093` | Agent-turns shim |
| `APPFLOW_BOARD_BEARER` | empty | Board write bearer |
| `AGENT_TURNS_TOKEN` | empty | Agent-turns post token |
| `FLEET_POWER_ENABLED` | empty | `true` allows real relay execution |
| `FLEET_POWER_RELAY` | empty | SSH target for the forced-command relay |
| `FLEET_POWER_RELAY_KEY` | `~/.config/fleet-mcp/power_key` | Relay SSH key |
| `FLEET_POWER_RELAY_KNOWN_HOSTS` | `~/.config/fleet-mcp/power_known_hosts` | Relay known hosts |
| `FLEET_POWER_AUDIT_LOG` | `~/.local/state/fleet-mcp/power-audit.jsonl` | Power audit log |
| `FLEET_POWER_AUDIT_TURNS` | empty | `true` mirrors audits to agent turns |
| `TMUX_TMPDIR` | `/run/user/1000` | tmux server socket directory |
| `FLEET_TURNS_DASHBOARD_URL` | `http://127.0.0.1:8099` | Hermes/turns dashboard |
| `FLEET_AGENT_CONTROL_ENABLED` | empty | `true` allows dispatch/reap/lease mutations |
| `FLEET_AGENT_AUDIT_LOG` | `~/.local/state/fleet-mcp/agent-audit.jsonl` | Dispatch audit log |
| `PANE_BACKOFF_STATE` | `~/.local/state/agent-panes/backoff.json` | Pane backoff state |
| `FLEET_ISSUE_LEDGER` | `~/.local/state/nixconfig/issue-ledger.jsonl` | Issue ledger |
| `FLEET_LEASE_STATE` | `~/.local/state/fleet-mcp/leases.json` | Lease store |
| `SANDBOX_HOSTS` | empty (required) | Comma-separated sandbox allowlist (`name` or `name:port`); no host is enabled until this is set |
| `SANDBOX_AUDIT_LOG` | `~/.local/state/fleet-mcp/sandbox-audit.jsonl` | Sandbox audit log |
| `SANDBOX_HTTP_HOST` | empty | Host name from `SANDBOX_HOSTS` reached through the local HTTP runner instead of SSH |
| `SANDBOX_HTTP_URL` | `http://127.0.0.1:8467` | Local runner HTTP API base |
| `SANDBOX_HTTP_TOKEN` | empty | Runner API write bearer |
| `SANDBOX_GH_CODESPACE` | empty | Optional codespace name, or a comma-separated list. One name keeps the `gh` host; several appear in `sandbox_hosts` as one `gh-codespace` row each and also restrict which codespaces the `sandbox_codespace_*` tools accept |

## Safety model

- **Dry run defaults**: power, dispatch, lease, reap, note-post, secret insert and
  every upstream write default to `dry_run=true`.
- **Hard power denials**: control host, relay host, `FLEET_DENY_SHUTDOWN_HOSTS`,
  `status=preserved` and `network.power_policy=deny` are always refused; `force`
  cannot override them. Active-work guards and leases fail closed.
- **Forced-command relay**: real power commands traverse one SSH key restricted
  to a host allowlist on the relay host; the MCP server never gets a general
  shell there.
- **Secrets**: `secrets_list` returns key paths only; `nixconfig_read` denies
  secrets paths by path and by SOPS metadata content; every emitted string and
  log attribute passes the redactor.
- **Leases**: one active lease per `host:`/`pane:`/`path:`/`job:` resource with
  flock + atomic writes; conflicts refuse unless forced with a reason (audited).
- **Modal detection**: agent panes parked on confirmation/permission prompts are
  classified `MODAL` and refused by dispatch; `fleet_pane_tail` is read-only.

Details: [docs/SECURITY.md](docs/SECURITY.md).

## Development

```bash
gofmt -l .                 # must be empty
go vet ./...
go test -race ./...
bash scripts/check-sanitize.sh
UPDATE_DOCS=1 go test -run TestToolsDocsFresh ./...   # regenerate docs/TOOLS.md
```

History: [CHANGELOG.md](CHANGELOG.md). License: [LICENSE](LICENSE) (MIT).
