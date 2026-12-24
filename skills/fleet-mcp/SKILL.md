---
name: fleet-mcp
description: Use when you need live fleet facts, repo reads, service health, agent-pane status or guarded dispatch, leases, or agent turns through the fleet-mcp MCP server; covers read-first discipline, the dry-run safety contract, the dendritic harness loop, power safety invariants, and common failure modes.
---

# fleet-mcp

fleet-mcp is a stateless Streamable HTTP MCP server for one fleet. It reads
compiled truth (`inventory.toml`, repo, upstream APIs) and runs guarded
mutations with `dry_run=true` by default.

## Read first

1. Call `fleet_tree` (or `fleet_hosts` / `fleet_panes`) for live state instead of
   ssh, grep or reading files on hosts.
2. Call `tools/list` when you are unsure what is registered: the server may
   expose only some toolsets (`FLEET_TOOLSETS`) or hide all mutating tools
   (`FLEET_READONLY=true`).
3. Read the tool description before every mutating call.
4. Quote tool output as the fact; if a tool refuses or is unavailable, report
   that state instead of guessing.

## Mutation safety contract

- Mutating tools default to `dry_run=true`. A live call needs an explicit
  `dry_run=false` (and for some tools an enable flag such as
  `FLEET_AGENT_CONTROL_ENABLED=true`, `FLEET_POWER_ENABLED=true`, or a
  `confirm=<host>` value).
- Before a live call, inspect the dry-run answer for:
  - `would_refuse` and `reason` — a guard or policy stopped it;
  - `already_exists` / `already_online` / `already_offline` — the action is
    unnecessary;
  - `guards` — named pre-flight blocks (modal, busy, backoff, claim conflict,
    lease conflict, unavailable);
  - `lease_conflicts` — another holder owns the pane/path/host/job.
- Never retry a live call with `force=true` or `allow_claim_overlap=true` unless
  the operator asked for the override and you understand the named guard.
- Secret values are never returned: `secrets_list` returns key paths only and
  `nixconfig_read` refuses secrets paths.

## Dendritic harness workflow

Observe → decide → dispatch → verify → reap:

1. **Observe**: `fleet_tree` gives branches (hosts), twigs (lanes from the pane
   roster and live tmux), leaves (newest unresolved turns), active leases and
   sentinel state in one bounded, read-only call. Narrow with `hosts`, `depth`
   1-3 and `limit`.
2. **Decide**: `agent_turns_queue` with `check_claims` shows open work and claim
   conflicts. `fleet_panes` shows per-lane state (`IDLE`, `BUSY`, `MODAL`,
   `STALL`, `ABSENT`, `DEAD`), backoff and `eligible_for_dispatch`; an unclaimed
   quiet lane is an idle prompt, a quiet lane that still owns a live turn is a
   claimed stall.
3. **Protect**: `fleet_lease` takes a time-bounded lease on `host:<name>`,
   `pane:<name>`, `path:<repo-rel>` or `job:<id>` before shared work. Leases
   ride `fleet_tree` and guard dispatch, wake and shutdown.
4. **Dispatch**: `fleet_agent_dispatch` with `dry_run=true` first; check
   `would_refuse`, `guards`, `conflicts` and `lease_conflicts`. A live dispatch
   posts the turn before touching tmux, then nudges with C-u, paste and Enter
   (never Escape) and escalates backoff.
5. **Verify**: read the pane with `fleet_pane_tail` and the ledger with
   `agent_turns_queue` / `agent_turns_list`. Confirm the turn and the pane
   agree before reporting done.
6. **Reap**: `agent_turns_reap` with `dry_run=true` lists candidates. A lane is
   reaped only when its newest unresolved turn is old and its owner has posted
   a newer turn elsewhere; a silent owner is never reaped.

## Power relay safety invariants

- `fleet_wake` and `fleet_shutdown` default to `dry_run=true`.
- Always denied (force cannot override): the control host, the relay host,
  hosts in `FLEET_DENY_SHUTDOWN_HOSTS`, `status=preserved` hosts and
  `network.power_policy=deny`.
- Real actions traverse a forced-command SSH helper on the relay host with a
  strict host allowlist; the MCP server never gets a general shell there.
- Shutdown needs active-work guards from the relay; if guards cannot be checked
  the call fails closed (`guards_unavailable`). `force=true` overrides active
  guards only — never policy deny or self-halt.
- Every real action writes an audit line.

## Common failure modes

- **Modal detection is duplicated**: the pane modal regex lives in more than one
  place (MCP dispatch, the fleet pane script, the pane watcher). When a new
  prompt style appears, update all copies together and add a fixture test; a
  missed modal reads as idle and a nudge can approve the prompt.
- **tmux needs an attached client or a known socket**: set `TMUX_TMPDIR` so the
  service sees the same tmux server as the user; `send-keys` to an unattached or
  wrong socket silently misses the pane.
- **`nixos-version` is not the running generation**: it can show the nixpkgs pin
  date rather than the generation you just switched. Compare the profile link or
  the running unit's executable path instead.
- **Shared agent types**: two lanes running the same agent type can both look
  like owners of one turn. Attribute by lane name or claim prefix; an ambiguous
  turn attaches to no lane.
- **Remote lane tail**: a lane declared with a remote session may be attached in
  the control tmux session on the control host; the tail tool resolves the
  control session at the same window index.

## References

- Tool and toolset map: [references/TOOLSETS.md](references/TOOLSETS.md).
- Full generated catalog and parameters: `docs/TOOLS.md` in the repository.
