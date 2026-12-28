# The `tasks` toolset

An opt-in toolset that exposes an allowlisted subset of [go-task](https://taskfile.dev)
tasks as MCP tools. It uses a vendored copy of the `tf2mcp` library
(`internal/tf2mcp`, source commit in `internal/tf2mcp/VENDORED`, refreshed with
`scripts/sync-tf2mcp.sh /path/to/tf2mcp`). The copy is vendored because
`flake.nix` sets `vendorHash = null`, so `go.mod` cannot require modules.

## Enabling

`FLEET_TOOLSETS=all` (and the empty default) does **not** select `tasks`. List it
explicitly: `FLEET_TOOLSETS=core,tasks` or `FLEET_TOOLSETS=all,tasks`.

| Variable | Default | Purpose |
| --- | --- | --- |
| `FLEET_TASKS_ALLOWLIST` | `$NIXCONFIG_DIR/tf2mcp.toml` | tf2mcp allowlist (TOML) naming the tasks to expose |
| `FLEET_TASKS_AUDIT_LOG` | `~/.local/state/fleet-mcp/tasks-audit.jsonl` | JSONL audit of every call (argument values are hashed, never stored) |

Tasks run in `NIXCONFIG_DIR` (`server.dir` from the allowlist is overridden).
Tools are built at startup (the first `tools/list` in the process, which `main`
issues before listening) and cached after a successful build. A missing or
invalid allowlist, no `task` binary on PATH or a failed `task --list-all` logs a
warning and yields zero tools; the build is then retried on later calls with
backoff (30s, doubling to 5m), so a transient failure heals without a restart.
A retry runs inside whichever request comes first after the backoff, and
discovery can take up to 60s. Changing the allowlist after a successful build
needs a restart.

The default allowlist path is inside the managed nixconfig checkout, which
`nixconfig_sync` fast-forwards: a pushed change alters the exposed tasks at the
next restart. Set `FLEET_TASKS_ALLOWLIST` to a path outside the checkout to avoid
that.

## Behaviour

- Tool names come from the task name (`:` becomes `_`) or the allowlist `tool` key.
  A name that collides with an existing tool is skipped with a warning.
- Mutate-mode tools default to `dry_run=true` (`task --dry`). `FLEET_READONLY=true`
  hides them and they are never generated.
- Inputs are only the task's `requires.vars`, validated against a conservative
  charset, enum or per-variable pattern before they reach the child environment.
- Tasks that source the agent gate are refused, because fleet-mcp has no terminal.
  The scan is textual (task bodies and the `.sh` files they name); a gate reached
  any other way is only stopped by the `AGENT_SESSION` marker in the child env.
- A task that exits non-zero, times out or is killed is returned with
  `isError: true`; the result JSON (exit code, output) is still the content.
- The per-call task timeout is clamped to 110s, under the 120s HTTP write
  timeout. Real mutations keep running if the client disconnects.
- The default charset rejects a leading `-` and `..` path segments. A task that
  needs either must use `var_pattern`.
- `free_text` and permissive `var_pattern` variables allow shell injection into
  the task line and are not stopped by `FLEET_READONLY=true`. Use them only for
  tasks where you accept that.
- `pass_env` entries starting with `FLEET_` are dropped.
- Task mutators have no extra enable flag: `tasks` in `FLEET_TOOLSETS`, an
  allowlist entry with `mode = "mutate"`, and not `FLEET_READONLY`. See
  [SECURITY.md](SECURITY.md).
- Output is capped and passes `redactPaneText`.
- The allowlist format and the full safety model are in the tf2mcp README.

## Migration candidates (not migrated)

Only two hand-written tools call `task` directly. The rest call scripts that a
task also wraps. These are the best 3 to 5 candidates, with how well they fit.

| Tool | Code | Wraps | Fit |
| --- | --- | --- | --- |
| `nixconfig_kg` | `nixintro.go:896` (script `scripts/task/kg-query.sh`) | Tasks `ops:kg`, `ops:kg:host`, `ops:kg:module`, `ops:kg:blast`, `ops:kg:skill`, `ops:kg:doc` (nixconfig `taskfiles/ops.yml:341-467`) | Good. Read-only, one identifier variable each. The tool also has single-flight and prefix rules that tf2mcp would not carry. |
| `nixconfig_check` | `gate.go:150`, gate map `gate.go:24-39` | `task checks:<gate>` for 15 gates, run under `scripts/task/oom-guard.sh` | Partial. Each gate is a plain read task, but the oom-guard wrapper, single-flight and host mode are not in tf2mcp. |
| `fleet_panes` | `panes.go:499` (script `scripts/task/fleetpane.sh`) | Task `agents:fleetpane` (`taskfiles/agents.yml:622`) | Poor today. The task takes `CLI_ARGS`, not `requires` variables, so tf2mcp exposes no inputs. |
| `secrets_insert` | `tools.go:864` | `task infra:secrets:insert:<shape>` | Do not migrate. The value is a secret and free text; the hand-written tool passes it by environment and redacts it. |
| pane backoff in `fleet_agent_dispatch` | `dispatch.go:373` (script `scripts/task/pane-backoff.sh`) | Task `agents:pane:backoff` (`taskfiles/agents.yml:668`) | Poor. It is an internal guard inside a larger tool, and the task uses defaulted vars, not `requires`. |
