# Changelog

All notable changes to fleet-mcp are recorded here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and the project uses
[Semantic Versioning](https://semver.org/).

## [Unreleased]

### Added
- Opt-in `tasks` toolset: allowlisted go-task tasks as MCP tools through a
  vendored copy of tf2mcp (`internal/tf2mcp`, pinned in `VENDORED`, refreshed by
  `scripts/sync-tf2mcp.sh`). `FLEET_TOOLSETS=all` does not select it; list `tasks`
  explicitly. Configured by `FLEET_TASKS_ALLOWLIST` (default
  `$NIXCONFIG_DIR/tf2mcp.toml`) and `FLEET_TASKS_AUDIT_LOG`. Mutate tasks default
  to `dry_run=true` and are hidden and never built under `FLEET_READONLY=true`.
  A missing allowlist or `task` binary yields zero tools, retried with backoff.
  Failed tasks return `isError`; task timeouts are clamped under the HTTP write
  timeout; `FLEET_*` names are dropped from `pass_env`. See
  `docs/tasks-toolset.md` (includes migration candidates).
- Sandbox toolset: GitHub Codespaces lifecycle via `gh` on PATH.
  `sandbox_codespaces` and `sandbox_codespace_probe` are read-only;
  `sandbox_codespace_exec` (async job with `bagua` state), `sandbox_codespace_stop`
  (polls until `Shutdown`) and `sandbox_codespace_delete` (requires `confirm=true`)
  are mutating and default to `dry_run=true`. All are audited.
- `SANDBOX_GH_CODESPACE` accepts a comma-separated list; each codespace is a
  `gh-codespace` row in `sandbox_hosts` (a single name still maps to host `gh`).
- `sandbox_status` now includes a `bagua` field (kan running, li done, xun
  failed or timed out, gen cancelled).
- Sandbox audit records carry an `action` field for codespace operations.

## [0.8.0] - 2026-12-24

### Added
- Registered toolset filtering via `FLEET_TOOLSETS` (`core`, `nix`, `power`,
  `panes`, `leases`, `turns`, `mail`, `appflow`; default `all`).
- `FLEET_READONLY=true` hides every mutating tool at registration time.
- `/healthz` reports version, commit, active toolsets, read-only mode and tool
  count; `/readyz` reports inventory readiness.
- `FLEET_CONTROL_HOST`, `FLEET_RELAY_HOST`, `FLEET_DENY_SHUTDOWN_HOSTS`,
  `FLEET_SENTINEL_PEER_NAME` and `FLEET_TAILNET_DOMAIN` configuration.
- Structured logging (`log/slog`) with `FLEET_LOG_LEVEL` / `FLEET_LOG_FORMAT`,
  routed through the secret redactor.
- Automated sanitization gate (`scripts/check-sanitize.sh` plus
  `TestSanitizeGate`) and generated `docs/TOOLS.md` freshness test.
- `docs/SECURITY.md`, `LICENSE` (MIT), reusable generic `nixosModules.default`,
  release tarballs with `SHA256SUMS` for linux/amd64, linux/arm64 and
  darwin/arm64.

### Changed
- All site-specific values are environment/inventory driven; public repository is
  free of personal hosts, domains, usernames and captured pane text.
- Tool descriptions use generic roles (control host, relay host, declared pane,
  example host/slug).
- Public skill split into a concise contract plus `references/TOOLSETS.md`.
- Server hardening: explicit HTTP read/write/idle timeouts, 1 MiB body cap on
  all routes, graceful shutdown with bounded drain on SIGINT/SIGTERM.
- Module path is `github.com/shaoyanji/fleet-mcp`.

### Fixed
- `fleet_pane_tail` resolves remotely declared lanes through the control tmux
  session (`<control_session>:<window>`) before failing.
- `fleet_panes` and `fleet_tree` no longer copy one shared-agent turn to every
  lane of that agent type; attribution uses lane name, host and claim prefix,
  and an ambiguous turn attaches to no lane.

## [0.7.1] - 2026-12-24

### Fixed
- Tool-permission selectors (`❭ Allow` / `Bypass mode` / `Exec(` and the
  `↑↓ select · ←→ 1-4 scope` footer) are classified `MODAL` by dispatch.

## [0.7.0] - 2026-12-24

### Added
- `fleet_lease` time-bounded leases on `host:`, `pane:`, `path:` and `job:`
  resources with flock + atomic writes and audited force overrides.
- `fleet_tree` read-only dendritic view of hosts, lanes, work, leases and
  sentinel state, bounded by depth/limit and fully redacted.
- Lease guards on dispatch, wake and shutdown.

## [0.6.1] - 2026-12-24

### Added
- `fleet_panes` hydrates agent-turns claims directly from the turns API.
- Shared dispatch-eligibility rule between `fleet_panes` and
  `fleet_agent_dispatch` (`idle-prompt` vs `claimed-stall`).

### Fixed
- Missed task rows are ≤ 3.

## [0.6.0] - 2026-12-23

### Added
- `fleet_sentinel`, `fleet_services`, `nixconfig_tasks`, `nixconfig_read`,
  `nixconfig_flake`, `nixconfig_kg`, `nixconfig_check`, `fleet_wake`,
  `fleet_shutdown`.

## [0.5.0] - 2026-12-23

### Added
- Agent fleet director plane: `fleet_panes`, `fleet_pane_tail`,
  `agent_turns_queue`, `agent_turns_reap`, `agent_turns_note_post`,
  `fleet_agent_dispatch`, `agent_hermes`.

## [0.4.0] - 2026-12-23

### Added
- Bounded gate runner and read-only repo introspection tools.
- Power safety model: dry-run default, hard denials, active-work guards,
  forced-command relay and audit log.

## [0.3.0] - 2026-12-23

### Added
- Namespaced upstream tools: `mail_atlas_*`, `appflow_*`, `agent_turns_*`,
  each bounded, redacted and dry-run by default for writes.

## [0.1.0–0.2.0] - 2026-12-22

### Added
- Initial Streamable HTTP JSON-RPC MCP server with bearer/tailnet auth,
  inventory and tailnet tools (`fleet_hosts`, `fleet_host`, `tailnet_status`,
  `tailnet_ping`), repo status/sync and sops key-path listing/insertion.
