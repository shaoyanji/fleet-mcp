package main

// v4Tools: live observability (sentinel/gatus), nixconfig introspection
// (tasks, files, flake.lock, knowledge graph), the bounded gate runner, and
// the two power controls. Ten extra descriptions are where the safety rules
// are written down for the caller, because an agent reads the description
// before it calls the tool.

func v4Tools(s *Server) []tool {
	return []tool{
		{
			Name: "fleet_sentinel",
			Desc: "Live fleet sentinel state: relay's /sentinel/status.json over the tailnet and control's own copy on " +
				"loopback, plus control Gatus probe results when include_gatus=true (default). Per host: state, reasons, " +
				"unit_observer, failed_units (null = unit state UNOBSERVABLE, [] = looked and found none — the two are " +
				"never conflated), jobs, disk_pct, psi, queue, and peers with age_h vs budget_h (budget from relay's " +
				"peerMaxAgeHoursByHost, default 1.0 h). host=relay|control narrows to one source; degraded_only=true " +
				"keeps only hosts that are not ok. Read-only.",
			Schema: obj(map[string]any{
				"host":          pStr("Only this sentinel source: relay or control (optional)."),
				"degraded_only": pBool("Only return hosts whose state is not ok (default false)."),
				"include_gatus": pBool("Also read control Gatus /api/v1/endpoints/statuses (default true)."),
			}),
			Run: s.toolFleetSentinel,
		},
		{
			Name: "fleet_services",
			Desc: "The compiled service inventory: software.services and network.links from inventory.toml (host, source " +
				"service|link, name, port, scheme, path, note, url). with_health=true joins control Gatus probe state by " +
				"group + normalised name (health ok|failing|no_probe|unknown). Filters: host, port, query (substring). Read-only.",
			Schema: obj(map[string]any{
				"host":        pStr("Only this host (inventory name)."),
				"port":        pInt("Only entries on this port."),
				"query":       pStr("Substring over name, label and note."),
				"with_health": pBool("Join live Gatus probe state (default false)."),
			}),
			Run: s.toolFleetServices,
		},
		{
			Name: "nixconfig_tasks",
			Desc: "Introspect the Taskfile control plane without running anything: Taskfile.yml + taskfiles/*.yml parsed " +
				"with yq into name, desc, summary, shard, deps, var names, aliases and — for checks:* — the compiled kind " +
				"from flake/check-inventory.nix (leaf|host|cache). Filters: namespace (e.g. checks, infra, ops), query " +
				"(substring of name/desc), limit 1-100 (default 40). name=<exact task> returns that task's cmds too. " +
				"Never executes a task. Read-only.",
			Schema: obj(map[string]any{
				"namespace": pStr("Task prefix, e.g. checks, infra, ops, dev."),
				"query":     pStr("Substring match over task name and description."),
				"name":      pStr("Exact task name for full detail (deps, cmds, vars)."),
				"limit":     pInt("Tasks to return, 1-100 (default 40)."),
			}),
			Run: s.toolNixconfigTasks,
		},
		{
			Name: "nixconfig_read",
			Desc: "Read the nixconfig checkout read-only with hard confinement. mode=list|search|read|log; path is relative " +
				"to the repo root (default .). read honours start_line/max_lines (1-200, default 120) and caps output at " +
				"16 KiB (truncated flag). search needs query and walks the repo (max 20000 files, limit 1-50, default 20) " +
				"skipping secrets paths. log is git log for the path. HARD DENYLIST: modules/secrets/**, modules/secrets.yaml, " +
				"apikeys.yaml, secrets.yaml, *.age, *.key, .env*, id_* keys, and any file carrying sops metadata — refused " +
				"by path and again by content. Path traversal ('..', symlinks out of the repo) is refused. Read-only.",
			Schema: obj(map[string]any{
				"mode":       pStr("list|search|read|log (default read)."),
				"path":       pStr("Repo-relative path (default .)."),
				"query":      pStr("Search text (required for mode=search)."),
				"start_line": pInt("First line to return (default 1)."),
				"max_lines":  pInt("Lines to return, 1-200 (default 120)."),
				"limit":      pInt("Search hits, 1-50 (default 20); list entries also use it."),
			}),
			Run: s.toolNixconfigRead,
		},
		{
			Name: "nixconfig_flake",
			Desc: "flake.lock parsed in-process (no Nix eval, no network): every locked node with type, owner/repo, rev " +
				"(+ short), last_modified, age_days, nar_hash, follows topology, and held=true for the deliberately " +
				"pinned inputs (nixpkgs-netbook, nixpkgs-nvidia) with the reason. Filters: input (substring) and " +
				"held_only=true. Read-only.",
			Schema: obj(map[string]any{
				"input":     pStr("Substring of the input name."),
				"held_only": pBool("Only the deliberately held pins (default false)."),
			}),
			Run: s.toolNixconfigFlake,
		},
		{
			Name: "nixconfig_kg",
			Desc: "Query the repo knowledge graph through scripts/task/kg-query.sh under a single-flight lock (a cold stats " +
				"read is ~6 s of evaluation on control's a small CPU budget; a second concurrent call is refused, not queued). mode=" +
				"stats (counts + top out-degree; limit = top N) | host (docs and skills that mention host:<target>) | " +
				"module (who imports module:<target>) | blast (reverse closure of a prefixed id: host:, module:, doc:, " +
				"skill:, tag:; bare names are treated as host:) | node (a prefixed id: inbound closure plus, for a host, " +
				"its mentions). Results are capped at limit 1-100 (default 30) with count/returned/truncated. Read-only.",
			Schema: obj(map[string]any{
				"mode":   pStr("stats|host|module|blast|node (default stats)."),
				"target": pStr("Name or prefixed id (required except for stats)."),
				"limit":  pInt("Items to return, 1-100 (default 30)."),
			}),
			Run: s.toolNixconfigKg,
		},
		{
			Name: "nixconfig_check",
			Desc: "Run ONE allowlisted read-only gate on control, bounded: single-flight (a second concurrent gate is refused, " +
				"not queued), under scripts/task/oom-guard.sh with NIX_CONFIG=max-jobs = 0, output capped to an 8 KiB tail. " +
				"target is an allowlisted leaf gate (sops:drift, inventory:compiled, registry:compiled, tasks, policies, " +
				"notes, nix:lint, prose (alias docs:budget), flake:transitive, closure:budget, sentinel:ledger, ports, " +
				"intents, kg) or 'host' with host=<name> (evaluates checks:host HOST= MODE=eval; a status=preserved host " +
				"is refused unless allow_preserved=true). Refused by name: checks:flake, checks:boot, checks:build:route, " +
				"checks:nix:fix, checks:quick. Returns passed, exit_code, duration_ms, gate, head_sha, stdout_tail, stderr_tail.",
			Schema: obj(map[string]any{
				"target":          pStr("Allowlisted gate name (e.g. sops:drift) or 'host'."),
				"host":            pStr("Host name when target=host."),
				"allow_preserved": pBool("Allow a status=preserved host (default false)."),
			}, "target"),
			Run: s.toolNixconfigCheck,
		},
		{
			Name: "fleet_wake",
			Desc: "Wake one LAN host with a magic packet through the relay power relay (control has no L2 on 192.0.2.0/24). " +
				"VALIDATES: host must exist in inventory.toml with a valid network.mac and power_policy != deny; unknown " +
				"hosts are refused with the wakeable list. dry_run defaults to TRUE: it reports would_refuse, reason, mac, " +
				"command and never sends a packet. If the host is already online on the tailnet it returns already_online=true, " +
				"packet_sent=false. dry_run=false needs FLEET_POWER_ENABLED=true on control. wait_seconds 0-120 polls " +
				"tailnet reachability every 5 s and reports reachable_after_sec and status awake|timeout_no_link. " +
				"An active host:<host> lease held by another holder refuses (force=true overrides, audited). " +
				"Mutating: pass dry_run=false to actually wake.",
			Schema: obj(map[string]any{
				"host":         pStr("Inventory host name, e.g. host-a."),
				"dry_run":      pBool("Validate only (default true). false sends the magic packet."),
				"wait_seconds": pInt("Poll for reachability up to this many seconds, 0-120 (default 0)."),
				"force":        pBool("Override an active host:<host> lease held by another holder (audited)."),
			}, "host"),
			Run: s.toolFleetWake,
		},
		{
			Name: "fleet_shutdown",
			Desc: "Graceful power-off of one LAN host through the relay power relay, with policy and active-work guards. " +
				"ALWAYS DENIED (force cannot override): control (self), relay (DNS/NAS/backups/relay), any status=preserved " +
				"host, and power_policy=deny. Already offline → already_offline=true, ok=true, nothing issued. Guards via " +
				"the relay: host-a (interactive desktop sessions, workload load, interactive ssh sessions) and host-b (active " +
				"restic runs on relay) → would_refuse with active_guards unless force=true; if guards cannot be checked " +
				"the tool fails closed. dry_run defaults to TRUE (no command issued). dry_run=false requires confirm=<host> " +
				"and FLEET_POWER_ENABLED=true; it writes a structured audit line and, with FLEET_POWER_AUDIT_TURNS=true, " +
				"appends an agent_turns turn. Mutating: pass dry_run=false and confirm=<host> to actually power off.",
			Schema: obj(map[string]any{
				"host":    pStr("Inventory host name, e.g. host-a."),
				"dry_run": pBool("Validate only (default true). false issues the shutdown."),
				"confirm": pStr("Must equal host when dry_run=false."),
				"force":   pBool("Override active-work guards only (never policy deny or self-halt); default false."),
			}, "host"),
			Run: s.toolFleetShutdown,
		},
	}
}
