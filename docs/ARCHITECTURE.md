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

## Later slices (named, not built yet)

- **`fleet_dispatch`** — hand one subject to a lane on a named machine. The
  director's `fleet_agent_dispatch` already does the pane half (guards, xs
  turn, nudge, backoff, audit); the harness slice lifts it to the tree: pick
  a leaf subject + branch host + twig lane, honour claim conflicts across the
  whole tree, and record the assignment on the ledger. Dry-run first, still
  gated by `FLEET_AGENT_CONTROL_ENABLED`.
- **harness-wide leases** — a lease is a time-bounded claim on a subject or
  path held across hosts, so two lanes on two machines cannot take the same
  work. Stored on the ledger (or a lease record beside it), read by
  `fleet_tree` as a leaf state, enforced by `fleet_dispatch` and
  `agent_turns_post`/`agent_turns_queue`. No new external dependency is
  planned; the ledger is the store.
- **deeper tree views** — per-branch service twigs joined from `fleet_services`
  and gate leaves from `nixconfig_check` results, if the operator asks for
  them. Slice 1 keeps the join cheap and the payload bounded.
