# Architecture (v0.8.0)

fleet-mcp is a single Go binary (standard library only) that exposes a stateless
Streamable HTTP JSON-RPC 2.0 MCP server. It is deliberately a thin, guarded
adapter over compiled truth and existing host tooling — not a second source of
truth.

## Runtime topology

```
 MCP client
   │  HTTP / (JSON-RPC 2.0)
   ▼
 reverse proxy / tailscale serve / Cloudflare Tunnel
   │
   ▼
 fleet-mcp 127.0.0.1:$PORT   (loopback only)
   ├── toolsets (FLEET_TOOLSETS) · read-only switch (FLEET_READONLY)
   ├── compiled truth  : inventory.toml, repo files, flake.lock, Taskfile
   ├── upstream APIs   : sentinel, gatus, mail atlas, appflow, turns, jobs
   ├── local CLIs      : tmux, tailscale, task, git, sops, yq, nix
   └── power relay     : ssh forced-command helper on the relay host
```

Roles are configuration, not constants:

- **control host** (`FLEET_CONTROL_HOST`): runs fleet-mcp, owns the local tmux
  server and loopback upstreams; self-shutdown is hard-denied.
- **relay host** (`FLEET_RELAY_HOST`): LAN power relay and sentinel peer;
  shutdown is hard-denied.
- **inventory.toml**: hosts, networks, pane roster, services, policies.

## Request path

1. `newMux` caps bodies at 1 MiB and serves `/healthz`, `/readyz` and `/`.
2. `serveRoot` authenticates (bearer token or tailnet), decodes one JSON-RPC
   request, dispatches `initialize`, `tools/list` or `tools/call`.
3. `toolList()` filters the registered catalog by `FLEET_TOOLSETS` and hides
   mutating tools when `FLEET_READONLY=true`.
4. Each tool decodes and bounds its arguments, reads compiled truth or calls an
   upstream/CLI, redacts every string, and returns JSON text content.
5. Mutating tools default to `dry_run=true` and require explicit flags plus the
   relevant enable switch; real actions write structured audit logs.

## Toolsets (75 tools)

| Toolset | Count | Role |
| --- | --- | --- |
| `core` | 7 | hosts, tailnet, sentinel, services, `fleet_tree` |
| `nix` | 9 | repo status/sync/read/tasks/flake/kg/check, sops key paths/insert |
| `power` | 2 | wake/shutdown through the relay |
| `panes` | 3 | pane roster/tail and guarded dispatch |
| `leases` | 1 | time-bounded resource leases |
| `turns` | 9 | agent-turns ledger and Hermes delegation |
| `mail` | 19 | Mail Atlas archive reads and decisions |
| `appflow` | 15 | application pipeline and postings |
| `sandbox` | 10 | allowlisted offload hosts and GitHub Codespaces lifecycle |

25 of the 75 tools are mutating. `docs/TOOLS.md` is generated from the catalog
and checked for freshness in tests and CI.

## Dendritic harness

`fleet_tree` assembles one bounded, read-only tree:

- **branches**: inventory hosts with role/status/kind and tailnet state.
- **sentinel leaves**: the tailnet peer's sentinel plus the control host's
  loopback sentinel, joined by host.
- **twigs**: declared lanes from `[panes.windows]` plus live tmux presence and
  backoff state.
- **work leaves**: the newest unresolved turn per subject from the agent-turns
  ledger, attributed to the host whose lane it names. A shared agent type (for
  example two lanes on different hosts running the same agent) is attributed
  only when the turn names a lane or claim prefix; ambiguity falls back to the
  default host instead of duplicating work.
- **lease leaves**: active leases grouped under the matching host, the lane's
  host, or the control host.

`fleet_lease` stores leases in one JSON file protected by flock and atomic
tmp/fsync/rename. `fleet_agent_dispatch`, `fleet_wake` and `fleet_shutdown`
check leases before mutating; `force=true` overrides another holder only with a
reason and an audit record.

## Dispatch safety

`fleet_agent_dispatch` resolves a declared lane in tmux, captures its tail and
applies guards: `pane-modal`, `pane-busy`, `backoff-active`, `claim-conflict`,
`lane-claimed-stall`, `subject-not-found`, `lease-conflict`, `control-disabled`.
Modal detection mirrors the nixconfig `pane-watch` / `fleetpane` regexes (prompt
footers, numbered `❭ N.` rows, permission selector markers `❭ Allow`,
`Bypass mode`, `Exec(`). `fleet_pane_tail` resolves a declared lane against its
declared target and then the control tmux session at the same window index, so
remote lanes attached locally are readable.

## Hardening

- Explicit HTTP timeouts; 1 MiB body cap on all routes.
- Graceful shutdown with a bounded drain on SIGINT/SIGTERM.
- `log/slog` logging in text or JSON, routed through the redactor.
- `/healthz` liveness and `/readyz` inventory readiness.
- Sanitization gate (`scripts/check-sanitize.sh`, `TestSanitizeGate`) and
  generated tool docs freshness test in CI.
