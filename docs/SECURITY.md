# Security model

fleet-mcp is the only network-reachable process that can mutate a fleet. This
document states what it trusts, what it refuses, and what it guarantees.

## Threats considered

1. An unauthenticated internet caller reaches the HTTP endpoint.
2. An authenticated caller asks for a destructive action by mistake or by
   prompt injection into an agent.
3. A compromised or buggy agent calls dispatch/power tools against a busy,
   modal or leased host/pane.
4. Secret material leaks through tool output, logs, errors or pane captures.
5. A caller tries path traversal or arbitrary command execution through repo or
   gate tools.

## Authentication modes

- **Bearer token**: `Authorization: Bearer <token>`, `X-Fleet-Token: <token>` or
  `?token=<token>`. Compared in constant time.
- **Tailnet peer**: a direct connection from `100.64.0.0/10` (or loopback with
  an `X-Forwarded-For` whose right-most entry is in that range, as written by a
  local `tailscale serve` proxy).
- **Cloudflare Tunnel**: any request carrying `CF-Connecting-IP` or `CF-Ray` is
  always treated as public, even from loopback; it must present the token.
- **No token configured** (`FLEET_MCP_TOKEN` empty): every caller is allowed;
  intended only for loopback/tailnet-only deployments.
- **OAuth** is not implemented in the server. Use a reverse proxy or Cloudflare
  Access at the edge when a browser OAuth flow is required.

## Power relay and forced-command SSH

- `fleet_wake` and `fleet_shutdown` default to `dry_run=true`.
- Hard denials that `force` cannot override:
  - the control host (`FLEET_CONTROL_HOST`),
  - the relay host (`FLEET_RELAY_HOST`),
  - every host in `FLEET_DENY_SHUTDOWN_HOSTS`,
  - `status=preserved` hosts,
  - hosts with `network.power_policy=deny`.
- Real execution requires `FLEET_POWER_ENABLED=true`; shutdown additionally
  requires `confirm` equal to the host name.
- Real commands leave through one SSH invocation (`BatchMode`, strict host key
  checking, a dedicated identity) to a forced-command helper on the relay host
  that accepts only `wake`, `shutdown` and `guards` for allowlisted hosts. The
  MCP server never gets a general shell on the relay.
- Active-work guards are asked from the relay; if they cannot be checked the
  shutdown fails closed (`guards_unavailable`, `would_refuse=true`).
- Every real action appends a JSONL audit line; `FLEET_POWER_AUDIT_TURNS=true`
  also posts an agent turn.

## Dispatch, panes and leases

- `fleet_agent_dispatch` defaults to `dry_run=true`; mutations need
  `FLEET_AGENT_CONTROL_ENABLED=true`.
- Pre-flight guards: declared live pane, `pane-modal` (prompts/permission
  selectors), `pane-busy`, `backoff-active`, `claim-conflict`,
  `lane-claimed-stall`, `subject-not-found`, `lease-conflict`,
  `control-disabled`. `force` overrides only busy/modal/backoff/lease, never a
  missing pane, control-disabled, or claim conflicts without
  `allow_claim_overlap=true`.
- Pane text and nudge lines are redacted; nudges use C-u, buffer paste and Enter
  and never Escape.
- `fleet_lease`: one active lease per typed resource (`host:`, `pane:`, `path:`,
  `job:`), flock-protected store with atomic write+fsync+rename. Another
  holder's lease refuses unless `force=true` with a reason (audited).
- `fleet_panes` and `fleet_tree` attribute a shared-agent turn only to the lane
  it names; an ambiguous turn attaches to no lane.

## Secrets and repo access

- `secrets_list` returns key paths only, never values.
- `secrets_insert` sends the value through the child process environment (never
  argv), redacts it from output and errors, defaults to `dry_run=true` and
  reports `already_exists`.
- `nixconfig_read` confines reads to the repo checkout (no `..`, no symlink
  escape) and denies `modules/secrets/**`, `*secrets*.yaml`, `apikeys.yaml`,
  `*.age`, `*.key`, `.env*`, `id_*` and any file carrying SOPS metadata, by path
  and by content.
- `nixconfig_sync` only fast-forwards a clean tree; it refuses dirty or diverged
  checkouts.
- `nixconfig_check` runs one allowlisted read-only gate under a single-flight
  lock and time bound.

## Tasks toolset (opt-in)

- Off by default: `FLEET_TOOLSETS=all` does not select it, and nothing is built
  or executed until `tasks` is listed explicitly.
- Only tasks named in the allowlist (`FLEET_TASKS_ALLOWLIST`) become tools.
  Tasks that call the agent gate are refused, and tool names that collide with
  an existing tool are skipped.
- Inputs are the task's `requires` variables only. Values are validated (charset,
  enum, length, no control characters) and passed through the child environment,
  because go-task expands templates textually and unvalidated values would
  allow shell injection. The child is started without a shell.
- Mutate-mode tools default to `dry_run=true`. `FLEET_READONLY=true` hides them
  and they are never generated. Calls are single-flight, time-bounded, output
  capped and redacted with `redactPaneText`.
- Every call is appended to `FLEET_TASKS_AUDIT_LOG` with hashed argument values.
- The allowlist is trusted configuration: whoever edits it chooses what the
  server can run. Treat `tf2mcp.toml` like deployment config.

## Redaction guarantees

- Every string returned by pane, tree, service and error paths passes
  `redactPaneText`: registered secret values plus shape patterns (bearer/token
  assignments, API keys, GitHub/Slack/AWS tokens, JWTs, private keys, long hex
  and base64 blobs).
- Structured logs pass string attributes through the same redactor.
- `/healthz` and `/readyz` expose no secret values or environment contents.

## Operational hardening

- Explicit `ReadHeaderTimeout`, `ReadTimeout`, `WriteTimeout` and `IdleTimeout`.
- Request bodies capped at 1 MiB (`http.MaxBytesReader` / `MaxBytesHandler`).
- Graceful shutdown on SIGINT/SIGTERM with a bounded 10-second drain so
  in-flight MCP calls and lease writes finish before unit restart.
- The server listens on loopback only; put a TLS proxy/tunnel in front.
