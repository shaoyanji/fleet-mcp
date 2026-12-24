# fleet-mcp architecture — the dendritic harness

`fleet-mcp` is the trunk of a dendritic multiagent, multi-machine harness: one
MCP endpoint that joins the fleet's compiled states and live subjects into one
place. The model is a tree of four kinds of node, each backed by one source of
truth:

| node | meaning | source of truth |
| --- | --- | --- |
| **trunk** | this MCP server on delphi | `fleet-mcp` (Go, flake-built, nix-hosted) |
| **branches** | machines | compiled `inventory.toml` hosts (role, status, kind, arch, category) + tailnet online state |
| **twigs** | lanes / panes and services | compiled `[panes.windows]` roster, live tmux windows (`TMUX_TMPDIR`), backoff state; services from `software.services` / `network.links` via `fleet_services` |
| **leaves** | live subjects | agent-turns ledger (`/v1/events`: newest unresolved turn per subject), sentinel state (`/sentinel/status.json` self and peer views), gates (`nixconfig_check`, sentinel reasons, Gatus) |

The trunk never evaluates a host for metadata. It reads compiled data first
(`inventory.toml`, `Taskfile.yml`, `flake.lock`) and live subjects second
(turn log, sentinel, tmux, tailnet). A source that is down degrades its own
part of the tree and is named in `sources`; it never invents state.

## Slice 1 — `fleet_tree` (v0.6.0, read-only)

`fleet_tree` answers "who is working on what, across which machines" in one
call:

- **branches** = inventory hosts, ordered active first, filtered by `hosts`,
  bounded by `limit`.
- **twigs** = the host's lanes from the compiled pane roster. `live` reflects
  the local tmux window list; backoff is read from `PANE_BACKOFF_STATE`
  (depth 3).
- **leaves** = the newest unresolved turn per subject from the agent-turns
  ledger (`in_progress` / `blocked` / `failed`, fresh within `stale_days`).
  A turn attaches to the host of its matching lane (`host_basis: "lane"`), to
  an inventory host named by `source` (`"host"`), or to the control host
  (`"default"`). Sentinel state for the host (own document) and the peer view
  (from the other host's document) ride on each branch.
- **bounds**: `depth` 1-3 (default 2: hosts + lanes/work; 3 adds leaf detail:
  turn action/claims, lane backoff, sentinel reasons), `limit` 1-100 (default
  30 hosts and work rows per host), `stale_days` 1-90 (default 7). Any cut
  sets `truncated: true`; `counts` reports matched totals.
- **safety**: read-only by construction (no writes, no pane nudges, no
  commits), and every string is passed through the same redactor as
  `fleet_panes` (registered server secrets plus credential shapes) before it
  leaves the process.

The tool is built on Go stdlib only and reuses the existing readers:
`inventory()`, `paneDecls()`, `liveWindows()`, `backoffState()`,
`fetchTurnEvents()`, `fetchSentinel()`, `tailnet()`.

## Slice 2 — `fleet_lease` (v0.7.0, leases)

`fleet_lease(action: list|acquire|renew|release, resource, holder, ttl_minutes,
reason, force, dry_run)` is the harness-wide time-bounded claim:

- **resource keys** are typed only: `host:<name>`, `pane:<name>` (checked
  against `inventory.toml`), `path:<repo-rel>` (repo-relative, no escape) and
  `job:<id>`. At most one active lease per resource.
- **store**: `~/.local/state/fleet-mcp/leases.json` (or `FLEET_LEASE_STATE`),
  `flock` on `<state>.lock` around read-modify-write, atomic temp/fsync/rename.
- **expiry**: TTL defaults to 30 minutes, max 240; expired leases are pruned
  and each drop is audited on read and write. There is no daemon.
- **mutations** default `dry_run=true` and need
  `FLEET_AGENT_CONTROL_ENABLED=true`. Same-holder acquire/renew is idempotent
  (keeps `acquired_at`; refreshes `renewed_at`/`expires_at`). Another holder's
  lease needs `force=true` plus a non-empty `reason`; the override is audited.
- **tree**: `fleet_tree` shows active leases as leaves under the matching
  host, the lane's host, or the control host (`path:`/`job:`), with a `leases`
  source and count.
- **guards**: `fleet_agent_dispatch` checks `pane:<lane>` and `path:<claim>`;
  `fleet_wake` and `fleet_shutdown` check `host:<host>`. Same holder or
  `force=true` passes; a forced bypass is audited.

## Modal vocabulary (v0.7.1)

The pane modal regex (`paneModalRe` in `dispatch.go`) matches the same shapes
as `scripts/task/fleetpane.sh` `MODAL_RE` and `scripts/task/pane-watch.sh`
`modal_re`: y/N prompts, confirmation questions, numbered selection prompts
(`❭ N.`), `↑↓ select · ↵ confirm`, devin's `↑↓ select · ←→ 1-4 scope · e edit ·
↵ confirm · esc cancel` footer, `↑↓ navigate ... select`, `── Private input ──`,
and devin's selector markers `❭ Allow`, `Bypass mode` and `Exec(`. A pane
parked on devin's permission selector reads MODAL (not IDLE), so dispatch
dry-run returns `pane-modal` / `would_refuse: true` and never sends Enter.

## Later slices (named, not built yet)

- **`fleet_dispatch`** — hand one subject to a lane on a named machine. The
  director's `fleet_agent_dispatch` already does the pane half (guards, xs
  turn, nudge, backoff, audit); the harness slice lifts it to the tree: pick
  a leaf subject + branch host + twig lane, honour claim conflicts across the
  whole tree, and record the assignment on the ledger. Dry-run first, still
  gated by `FLEET_AGENT_CONTROL_ENABLED`.
- **deeper tree views** — per-branch service twigs joined from `fleet_services`
  and gate leaves from `nixconfig_check` results, if the operator asks for
  them. Slice 1 keeps the join cheap and the payload bounded.
