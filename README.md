# fleet-mcp

The nixconfig fleet MCP server: a stateless JSON-RPC 2.0 (Streamable HTTP)
server hosted on **delphi** that answers fleet questions and runs the fleet's
own tasks.

Two edges, one binary:

- **tailnet** — `tailscale serve` mount on delphi (`https://delphi.cloudforest-kardashev.ts.net:8470/`),
  no token: a tailnet peer (100.64.0.0/10) is trusted by source address.
- **public** — `https://fleet.bountystash.com/` through a Cloudflare Tunnel,
  bearer token required (`Authorization: Bearer <token>`, `X-Fleet-Token`, or
  `?token=<token>` for clients whose URL field is the only input, e.g. Gemini's
  *Custom apps* connector).

The token is `FLEET_MCP_TOKEN` in the environment (the systemd unit reads it
from the sops secret `CLOUDFLARE`-style apikeys plane: `FLEET.MCP.TOKEN`).
`FLEET_MCP_TAILNET_ALLOW=0` disables the tailnet bypass.

Agent procedure (when to call, auth, dry-run safety, full tool map):
[`skills/fleet-mcp/SKILL.md`](skills/fleet-mcp/SKILL.md).

## Tools

| tool | what it does |
| --- | --- |
| `fleet_hosts` | inventory.toml: hosts, role, status, kind, arch, managed, network + live tailnet state (tailnet_matched, online, tailnet_ip, tailnet_peer, path); filters status/kind/managed/query |
| `fleet_host` | one host: full inventory record + its tailnet peer (online, last seen, addresses, tags, path) |
| `tailnet_status` | the tailnet as delphi sees it: self, every peer, online/offline counts, direct-or-relay path |
| `tailnet_ping` | `tailscale ping` a peer: pong samples with `latency_ms`, `via`, `direct` (probed with `--until-direct=false` so `count` is honoured) |
| `nixconfig_status` | the nixconfig checkout: branch, HEAD, subject, dirty files, ahead/behind upstream, secrets submodule object `{path, sha, state, in_sync, ref}` |
| `nixconfig_sync` | `git fetch --prune`; `mode=pull` fast-forwards when clean and strictly behind (refuses dirty/diverged), optional submodule update |
| `secrets_list` | key paths of a sops file (never values) — `apikeys`, `secrets`, `taskfile`, `fullsecrets`, `pii` |
| `secrets_insert` | insert a NEW secret through the repo's own `infra:secrets:insert:*` task (submodule commit+push, mirror+drift for secrets.yaml, parent commit+push); `dry_run` validates only; values are never echoed |

Peer joins use the inventory's `tailscale_ip` first, then `tailscale_hostname`, then the
inventory name; a Tailscale duplicate node (`penguin` vs `penguin-1`, same HostName) is
resolved by exact MagicDNS label, then online, then most recent `last_seen`. `last_seen`
is omitted for online peers (their Go zero time) and `tags` is always a list.

Read-only tools never mutate. `secrets_insert` is the only mutating tool: it
runs the same task a person runs, so the write proof, the commit, the mirror
drift gate and the push come with it.

## Auth model

1. A token sent by the caller is checked first (constant-time); a wrong token
   is refused even from the tailnet.
2. Otherwise a tailnet peer is allowed: a direct connection from
   `100.64.0.0/10`, loopback on the host (the operator), or a `tailscale serve`
   proxy (loopback + `X-Forwarded-For` whose right-most entry is the peer).
3. A request carrying Cloudflare's `CF-Connecting-IP` / `CF-Ray` is on the
   public path and never counts as tailnet — whatever source address the
   tunnel used.

## Build

```sh
CGO_ENABLED=0 go build -ldflags "-s -w -X main.version=$(git describe --tags)" -o fleet-mcp .
go test ./...
```

Or with Nix (flake, `x86_64-linux` and `aarch64-linux`):

```sh
nix build .#fleet-mcp            # packages.<system>.default / .fleet-mcp
./result/bin/fleet-mcp --version
nix run .#                     # apps.<system>.default
nix build .#checks.x86_64-linux.test
nix develop                    # go + gopls
```

Dependencies at runtime: `tailscale`, `git`, `yq`, `sops`, `task` on PATH;
`NIXCONFIG_DIR` pointing at the nixconfig checkout (default
`/home/devji/Documents/nixconfig`).

## Namespaced tools (v0.3.0)

Three upstream surfaces on delphi's loopback, each behind a namespace. Base URLs
come from the environment with loopback defaults — no tool takes a URL, so there
is no SSRF surface; tokens (`APPFLOW_BOARD_BEARER`, `AGENT_TURNS_TOKEN`) stay
server-side and are redacted from every error text.

### mail_atlas_* — Mail Atlas (127.0.0.1:8085, `modules/services/mail-atlas/openapi.json`)

| tool | OpenAPI operation(s) | notes |
| --- | --- | --- |
| `mail_atlas_overview` | GET /api/atlas-facets + GET /api/atlas-stats | one call, two ops |
| `mail_atlas_next` | GET /api/atlas-next | lim 1-100 |
| `mail_atlas_search` | GET /api/atlas-search | q required; box default inbox; snippet capped (snippet_chars) |
| `mail_atlas_message` | GET /api/atlas-message | bodyPlain capped (max_chars, body_truncated/body_length) |
| `mail_atlas_thread` | GET /api/atlas-thread | lim 1-200 |
| `mail_atlas_taxonomy` | GET /api/atlas-taxonomy · GET /api/atlas-tags (with q) | taxonomy or tag completion |
| `mail_atlas_analytics` | GET /api/atlas-analytics | days 0-3650 |
| `mail_atlas_senders` | GET /api/atlas-senders | |
| `mail_atlas_newsletters` | GET /api/atlas-newsletters | |
| `mail_atlas_boxes` | GET /api/atlas-boxes | bounded here (box filter, off/lim, truncated) |
| `mail_atlas_views` | GET /api/atlas-views · GET /api/atlas-view-run (with run_id) | |
| `mail_atlas_actions` | GET /api/atlas-actions | status default pending |
| `mail_atlas_commands` | GET /api/atlas-commands | |
| `mail_atlas_act` *(mutating)* | POST /api/atlas-act | kind archive\|delete\|hermes; dry_run |
| `mail_atlas_box_set` *(mutating)* | POST /api/atlas-box-set | dry_run |
| `mail_atlas_close` *(mutating)* | POST /api/atlas-close · POST /api/atlas-command-close (target=command) | dry_run |
| `mail_atlas_command` *(mutating)* | POST /api/atlas-command | dry_run |
| `mail_atlas_view_save` *(mutating)* | POST /api/atlas-view-save | dry_run |
| `mail_atlas_view_delete` *(mutating)* | DELETE /api/atlas-view-delete | dry_run |
| `GET /openapi.json` | — | not a tool (the contract document itself) |

### appflow_* — job pipeline (board 127.0.0.1:8462; API 127.0.0.1:8080; postings 8101)

| tool | upstream | notes |
| --- | --- | --- |
| `appflow_applications` | GET /api/applications (board) | lim 1-500 |
| `appflow_search` | GET /api/application-search (API directly — the board does not proxy it) | q required |
| `appflow_pipeline` | GET /api/application-pipeline | |
| `appflow_application` | GET /api/application-get?id= | id validated |
| `appflow_application_mail` | GET /api/application-mail?applicationId= | |
| `appflow_discovered` | GET /api/applications-discovered | |
| `appflow_analytics` | GET /api/application-analytics | |
| `appflow_employer_check` | GET /api/application-search + local normalisation | verdict new\|employer_exists\|duplicate_role |
| `appflow_postings` | GET /api/postings (job-db-scraper) | limit 1-100 |
| `appflow_posting` | GET /api/postings/{id} | description capped |
| `appflow_posting_stats` | GET /api/stats (+ /api/sources) | |
| `appflow_update` *(mutating)* | POST /api/application-update (bearer) | dry_run |
| `appflow_upsert` *(mutating)* | POST /api/application-upsert (bearer) | dry_run |
| `appflow_link` *(mutating)* | POST /api/application-link (bearer) | dry_run |
| `appflow_unlink` *(mutating)* | POST /api/application-unlink (bearer) | dry_run |

### agent_turns_* — xs agent-turns shim (127.0.0.1:8093)

| tool | route | notes |
| --- | --- | --- |
| `agent_turns_list` | GET /v1/events | repo/subject/source filters, limit 1-200, since filter; scanned/truncated passthrough |
| `agent_turns_get` | GET /v1/events?limit=200 + prefix match | frame id or client UUID prefix |
| `agent_turns_notes` | GET /v1/notes | note/kind/status filters |
| `agent_turns_health` | GET /healthz | no auth |
| `agent_turns_post` *(mutating)* | POST /v1/events | fleet token (AGENT_TURNS_TOKEN), field rules checked locally, dry_run |

The shim exposes no streaming route to adapt: the log is a snapshot read, so
every call is bounded and terminates.


## v0.4.0 — observability, introspection, gates, power (56 tools)

Nine tools on top of v0.3.0's 47. Read-only unless marked mutating; both power
tools default to `dry_run: true`.

| tool | what | mutating |
| --- | --- | --- |
| `fleet_sentinel` | frieren sentinel (tailnet) + delphi sentinel (loopback) + delphi Gatus; `failed_units` keeps `null` (unobservable) vs `[]` (observed none); peer age vs budget (frieren's `peerMaxAgeHoursByHost`, default 1.0 h) | no |
| `fleet_services` | `software.services` + `network.links` from inventory, optional Gatus health join | no |
| `nixconfig_tasks` | Taskfile.yml + taskfiles/*.yml via yq: desc, summary, deps, var names, shard, and `kind` from flake/check-inventory.nix; never executes | no |
| `nixconfig_read` | list/search/read/log confined to the repo; 16 KiB cap; **secrets denylist** by path and by sops metadata; traversal and symlink escapes refused | no |
| `nixconfig_flake` | flake.lock parsed in-process: nodes, rev, age_days, follows, held pins (`nixpkgs-netbook`, `nixpkgs-nvidia`) | no |
| `nixconfig_kg` | kg-query.sh stats/host/module/blast/node under a single-flight lock, results capped with truncated flag | no |
| `nixconfig_check` | ONE allowlisted read-only gate (or `host` with MODE=eval) under oom-guard.sh and `NIX_CONFIG=max-jobs = 0`, single-flight, 8 KiB output tail; `checks:flake`, `checks:boot`, `checks:build:route`, `checks:nix:fix`, `checks:quick` refused by name | no |
| `fleet_wake` | WoL via the frieren forced-command relay; needs compiled MAC and policy != deny; already-online short-circuits | **yes** (`dry_run` default true) |
| `fleet_shutdown` | graceful power-off via the relay with policy deny (delphi, frieren, preserved), guards (eisen: steam/gamescope/sunshine/strata/ssh/load; burgernas: restic units), `confirm=<host>`, audit line | **yes** (`dry_run` default true) |

Power execution is gated by `FLEET_POWER_ENABLED=true`; unset means `dry_run:
false` refuses cleanly while `dry_run: true` still validates. The relay is
`modules/services/fleet-power-relay.nix` on frieren: one restricted authorized
key (`command=".../fleet-power-helper",restrict`) that can only run
`wake|probe|guards|shutdown <host>` against the compiled inventory table.


## v0.5.0 / v0.6.0 — agent fleet director and the dendritic harness (63 -> 64 tools, now 65)

v0.5.0 added the director plane (7 tools): `fleet_panes`, `fleet_pane_tail`,
`agent_turns_queue`, `agent_turns_reap`, `agent_turns_note_post`,
`fleet_agent_dispatch`, `agent_hermes`. Mutating director tools default
`dry_run: true` and need `FLEET_AGENT_CONTROL_ENABLED=true`.

v0.6.0 adds the first dendritic harness slice, `fleet_tree` (64th tool, read-only):

| tool | what |
| --- | --- |
| `fleet_tree` | one tree assembled server-side: branches = compiled inventory hosts (+ tailnet online), twigs = pane roster lanes + live tmux windows (+ backoff at depth 3), leaves = newest unresolved agent turn per subject from the xs ledger and the sentinel self/peer state. Bounds: `depth` 1-3 (default 2), `limit` 1-100 (default 30, also the work rows per host cap), `stale_days` 1-90, optional `hosts`. `truncated=true` when a bound cuts rows; `sources` names any unreachable input; every string is redacted and nothing is written. Design notes: [`docs/ARCHITECTURE.md`](docs/ARCHITECTURE.md). |

## v0.7.1 — devin permission selector reads as MODAL (65 tools)

`paneModalRe` now matches devin's tool-permission selector: footer
`↑↓ select · ←→ 1-4 scope · e edit · ↵ confirm · esc cancel`, `↑↓ select · ↵ confirm`,
`↑↓ navigate ... select`, `── Private input ──`, `❭ N.` rows, and the selector
markers `❭ Allow`, `Bypass mode` and `Exec(`. `fleet_agent_dispatch` dry-run on a
pane parked on that selector now returns guard `pane-modal` and
`would_refuse: true` instead of typing Enter into Allow. Kept in step with
`scripts/task/fleetpane.sh` and `scripts/task/pane-watch.sh`.

## v0.7.0 — dendritic harness slice 2: leases (65 tools)

`fleet_lease` (65th tool) manages time-bounded leases across the harness:

| argument | meaning |
| --- | --- |
| `action` | `list` (default, read-only) \| `acquire` \| `renew` \| `release` |
| `resource` | typed keys only: `host:<name>`, `pane:<name>`, `path:<repo-rel>`, `job:<id>`; host and pane names are checked against `inventory.toml` |
| `holder` | who holds the lease (required for mutations) |
| `ttl_minutes` | 1-240, default 30 |
| `reason` | why; required with `force=true` to override another holder |
| `force` | override another holder's lease (audit-logged) |
| `dry_run` | mutations default `true` and need `FLEET_AGENT_CONTROL_ENABLED=true` to execute |

One active lease per resource, stored in `~/.local/state/fleet-mcp/leases.json`
(`FLEET_LEASE_STATE` overrides the path) with `flock` around read-modify-write
and atomic temp/fsync/rename. Expired TTLs are pruned and audited on every read
and write. The same holder's acquire/renew is idempotent (keeps `acquired_at`,
refreshes `renewed_at`/`expires_at`); overriding or releasing another holder
needs `force=true` plus a non-empty `reason`, and the override is written to the
audit log.

Integration: `fleet_tree` surfaces active leases as leaves under the matching
host, the lane's host, or the control host (`path:`/`job:`); `fleet_agent_dispatch`
guards `pane:<lane>` and `path:<claim>`; `fleet_wake` and `fleet_shutdown` guard
`host:<host>`. Same holder or `force=true` passes (a forced bypass is audited).

## v0.6.1 — director polish and intent parity (64 tools)

- `fleet_panes` hydrates `xs` and `roster.rows[].claim` / `newest` directly in
  Go from the agent-turns client (`GET /v1/events`), the same source
  `agent_turns_queue` reads. It no longer runs the external `os xs` CLI or
  needs `XS_TURNS_URL`; `xs.state` is `ok` when the client answers.
- One dispatch-eligibility rule is shared by `fleet_panes` and
  `fleet_agent_dispatch`: a declared lane is eligible when it is not ABSENT,
  BUSY, MODAL, DEAD, MISSING or UNREAD, backoff is due, and no live in_progress
  turn on xs belongs to the lane. A quiet lane without a claim is an idle
  prompt (`stall_kind: "idle-prompt"`); a quiet lane that still owns a live
  claim is `claimed-stall` and triggers the `lane-claimed-stall` guard.
- `agent_turns_reap` and `fleet_agent_dispatch` default to the one canonical
  source `fleet-director`, declared in nixconfig `flake/intents.nix`.
- `FLEET_POWER_ENABLED` is now a typed NixOS option
  `services.fleetMcp.powerEnabled` (default `false`).
