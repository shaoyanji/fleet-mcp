---
name: fleet-mcp
description: Use when you need live fleet facts, nixconfig tree reads, agent-pane dispatch, Agent Turns or the fleet ledger through the fleet-mcp MCP server on delphi (65 tools); covers auth, dry-run safety and the tool map.
---

# fleet-mcp

## When to use

- Use it for live fleet state (hosts, tailnet, nixconfig checkout, sentinel,
  services, tasks) instead of ssh, grep or reading files on hosts.
- Use `fleet_tree` first for "who is working on what, across which machines":
  one bounded read of host -> lanes -> running work and sentinel state.
- Use it to read or post Agent Turns, inspect agent panes, or hand a task to a
  lane (`fleet_agent_dispatch`, `agent_hermes`). `fleet_panes` reads xs claims
  directly from the agent-turns API and uses the same dispatch-eligibility rule
  as `fleet_agent_dispatch` (unclaimed quiet lane = idle prompt; claimed quiet
  lane = claimed-stall).
- Do not use it for secret values (`secrets_list` returns key paths only).
- Prefer a read tool before a mutating tool. Use the narrowest filter.

## Endpoints and auth

- Tailnet edge: `https://delphi.cloudforest-kardashev.ts.net:8470/` — loopback
  and tailnet peers (`100.64.0.0/10`) are trusted by source address when
  `FLEET_MCP_TAILNET_ALLOW` is not `0`.
- Public edge: `https://fleet.bountystash.com/` — a bearer token is required:
  `Authorization: Bearer <token>`, `X-Fleet-Token: <token>`, or `?token=<token>`
  for clients that only accept a URL. The token is `FLEET_MCP_TOKEN` on
  delphi; never print, log, echo or commit it.
- A wrong token is refused even from the tailnet. Requests with Cloudflare
  headers (`CF-Connecting-IP`, `CF-Ray`) are never trusted as tailnet.
- Upstream tokens (`APPFLOW_BOARD_BEARER`, `AGENT_TURNS_TOKEN`) stay server
  side and are redacted from every error and upstream body.

## Safety rules

- Every mutating tool defaults to `dry_run: true`. Call it in dry-run first,
  read the plan/guards/refusal, then call again with `dry_run: false` only when
  the operator or current task authorises the write. A refusal is a clean
  result, not an error to route around.
- Execution gates: director tools need `FLEET_AGENT_CONTROL_ENABLED=true`;
  power tools need `FLEET_POWER_ENABLED=true`. Unset means real execution
  refuses while dry-run still validates.
- Never pass model text into a shell. Tools use fixed argv; do not ask a tool
  to run an arbitrary command.
- Never wake or shut down a live host, and never nudge a live agent pane, just
  to test. Use `dry_run: true` for smoke checks.
- MODAL detection (v0.7.1) covers devin's permission selector (`❭ Allow`,
  `Bypass mode`, `Exec(`, `↑↓ select · ←→ 1-4 scope`): dispatch dry-run on such a
  pane returns `pane-modal` and `would_refuse: true`. Do not force or type into
  it; a human must choose.
- Power policy denies delphi, frieren and preserved hosts. Shutdown needs
  `confirm=<host>` plus passing guards; check the dry-run result first.
- Secrets: never put a secret value in a tool argument, turn, note, commit or
  report. `secrets_insert` accepts a value but never echoes it.
- Outputs are bounded and empty lists are `[]`. Keep calls tight (host, limit,
  subject) and do not loop over unbounded lists.
- Shared work: log with `agent_turns_post` before and after, state paths in
  `claims`, and use `OUTCOME` `done` only with a commit and gate.

## Procedure

1. Pick the surface from the tool map. Read-only first.
2. For a mutating action: dry-run, inspect guards/refusals, execute when
   authorised, then verify the resulting state (pane tail, turn, ledger).
3. For an agent dispatch: `fleet_panes` -> `fleet_agent_dispatch` dry-run ->
   check guards (`pane-busy`, backoff) -> execute -> `fleet_pane_tail`.
4. For Agent Turns: `agent_turns_queue` for open work/conflicts, `agent_turns_post`
   to claim or land, `agent_turns_reap` dry-run before any expiry cleanup.
5. Quote store/tool facts, not memory. If a tool refuses or is unavailable,
   report that state.

## Tool map (65)

### Fleet and tailnet (4)

`fleet_hosts`, `fleet_host`, `tailnet_status`, `tailnet_ping`.

### nixconfig and secrets (9)

`nixconfig_status`, `nixconfig_sync` *(mutating)*, `secrets_list`,
`secrets_insert` *(mutating)*, `nixconfig_tasks`, `nixconfig_read`,
`nixconfig_flake`, `nixconfig_kg`, `nixconfig_check`.

### Mail Atlas (19)

Read: `mail_atlas_overview`, `mail_atlas_next`, `mail_atlas_search`,
`mail_atlas_message`, `mail_atlas_thread`, `mail_atlas_taxonomy`,
`mail_atlas_analytics`, `mail_atlas_senders`, `mail_atlas_newsletters`,
`mail_atlas_boxes`, `mail_atlas_views`, `mail_atlas_actions`,
`mail_atlas_commands`.
Mutating: `mail_atlas_act`, `mail_atlas_box_set`, `mail_atlas_close`,
`mail_atlas_command`, `mail_atlas_view_save`, `mail_atlas_view_delete`.

### Appflow (15)

Read: `appflow_applications`, `appflow_search`, `appflow_pipeline`,
`appflow_application`, `appflow_application_mail`, `appflow_discovered`,
`appflow_analytics`, `appflow_employer_check`, `appflow_postings`,
`appflow_posting`, `appflow_posting_stats`.
Mutating: `appflow_update`, `appflow_upsert`, `appflow_link`, `appflow_unlink`.

### Agent Turns and observability (9)

`agent_turns_list`, `agent_turns_get`, `agent_turns_notes`,
`agent_turns_health`, `agent_turns_post` *(mutating)*, `fleet_sentinel`,
`fleet_services`, `fleet_wake` *(mutating)*, `fleet_shutdown` *(mutating)*.

### Dendritic harness (2)

`fleet_tree`: the whole harness as one read-only tree (branches = inventory
hosts, twigs = lanes from the pane roster + live tmux, leaves = newest
unresolved turn per subject, active leases + sentinel state). Bounds: depth
1-3 (default 2), limit 1-100 (default 30), stale_days 1-90; `truncated` says
a bound cut rows; `hosts` filters. Secrets are redacted; nothing is written.

`fleet_lease` *(mutating; default dry_run)*: time-bounded leases on typed
resources only (`host:<name>`, `pane:<name>`, `path:<repo-rel>`, `job:<id>`).
Actions `list` (read-only) \| `acquire` \| `renew` \| `release`; `ttl_minutes`
default 30, max 240. Same holder acquire/renew is idempotent; another holder
needs `force=true` + `reason` (audited). Store:
`~/.local/state/fleet-mcp/leases.json`; expired TTLs prune on read/write.
Leases ride `fleet_tree` as leaves and guard `fleet_agent_dispatch`
(`pane:<lane>` + `path:<claim>`), `fleet_wake` and `fleet_shutdown`
(`host:<host>`); same holder or `force=true` passes.

### Agent fleet director (7)

`fleet_panes`, `fleet_pane_tail`, `agent_turns_queue`, `agent_turns_reap`
*(mutating)*, `agent_turns_note_post` *(mutating)*, `fleet_agent_dispatch`
*(mutating)*, `agent_hermes`.
