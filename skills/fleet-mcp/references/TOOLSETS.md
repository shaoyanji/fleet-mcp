# Toolsets and tool map (75 tools)

`FLEET_TOOLSETS` selects a comma-separated subset; default `all`.
`FLEET_READONLY=true` hides all mutating tools (marked *mutating*).

## core (7)

`fleet_hosts`, `fleet_host`, `tailnet_status`, `tailnet_ping`,
`fleet_sentinel`, `fleet_services`, `fleet_tree`.

## nix (9)

`nixconfig_status`, `nixconfig_sync` *(mutating)*, `secrets_list`,
`secrets_insert` *(mutating)*, `nixconfig_tasks`, `nixconfig_read`,
`nixconfig_flake`, `nixconfig_kg`, `nixconfig_check`.

## power (2)

`fleet_wake` *(mutating)*, `fleet_shutdown` *(mutating)*.

## panes (3)

`fleet_panes`, `fleet_pane_tail`, `fleet_agent_dispatch` *(mutating)*.

## leases (1)

`fleet_lease` *(mutating; `list` action is read-only)*.

## turns (9)

`agent_turns_list`, `agent_turns_get`, `agent_turns_notes`,
`agent_turns_health`, `agent_turns_post` *(mutating)*, `agent_turns_queue`,
`agent_turns_reap` *(mutating)*, `agent_turns_note_post` *(mutating)*,
`agent_hermes` *(mutating for `action=prompt`)*.

## mail (19)

Read: `mail_atlas_overview`, `mail_atlas_next`, `mail_atlas_search`,
`mail_atlas_message`, `mail_atlas_thread`, `mail_atlas_taxonomy`,
`mail_atlas_analytics`, `mail_atlas_senders`, `mail_atlas_newsletters`,
`mail_atlas_boxes`, `mail_atlas_views`, `mail_atlas_actions`,
`mail_atlas_commands`.

Mutating: `mail_atlas_act`, `mail_atlas_box_set`, `mail_atlas_close`,
`mail_atlas_command`, `mail_atlas_view_save`, `mail_atlas_view_delete`.

## appflow (15)

Read: `appflow_applications`, `appflow_search`, `appflow_pipeline`,
`appflow_application`, `appflow_application_mail`, `appflow_discovered`,
`appflow_analytics`, `appflow_employer_check`, `appflow_postings`,
`appflow_posting`, `appflow_posting_stats`.

Mutating: `appflow_update`, `appflow_upsert`, `appflow_link`,
`appflow_unlink`.

## sandbox (10)

`sandbox_hosts`, `sandbox_status`, `sandbox_logs`, `sandbox_exec`
*(mutating)*, `sandbox_cancel` *(mutating)*. Host allowlist from
`SANDBOX_HOSTS` (empty until configured); a host named by `SANDBOX_HTTP_HOST`
routes through the local HTTP runner, the rest over SSH. Commands default to
`dry_run=true` and are audited.

Codespaces: `sandbox_codespaces`, `sandbox_codespace_probe` (read-only);
`sandbox_codespace_exec`, `sandbox_codespace_stop`, `sandbox_codespace_delete`
*(mutating, delete also needs `confirm=true`)*. Codespace is optional only when
exactly one is configured or Available; otherwise the error lists candidates.
`sandbox_status` returns a `bagua` state (kan running, li done, xun failed, gen cancelled).

## Workflow shortcuts

- `fleet_tree` → `fleet_lease` → `fleet_agent_dispatch` →
  `agent_turns_queue` / `agent_turns_reap` is the observe → decide → dispatch →
  verify → reap loop.
- `fleet_panes` and `fleet_agent_dispatch` share one eligibility rule: a quiet
  unclaimed lane is an idle prompt; a quiet lane owning a live in-progress turn
  is a claimed stall.
- `fleet_sentinel` joins sentinel documents with Gatus probes; failed unit state
  is `null` when unobservable and `[]` when observed clean.
