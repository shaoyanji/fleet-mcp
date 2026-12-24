package main

// v5Tools is the v0.5.0 Agent Fleet Director plane: observe the live agent
// panes (fleet_panes, fleet_pane_tail), read and steward the xs queue
// (agent_turns_queue, agent_turns_reap, agent_turns_note_post), dispatch work
// safely (fleet_agent_dispatch), and delegate to Hermes / read the issue
// ledger (agent_hermes). Every mutating tool defaults dry_run=true and its
// execution is gated by FLEET_AGENT_CONTROL_ENABLED=true.

func v5Tools(s *Server) []tool {
	return []tool{
		{
			Name: "fleet_panes",
			Desc: "One read-only steward view of the live agent panes: runs scripts/task/fleetpane.sh --json with " +
				"TMUX_TMPDIR set so the user systemd unit sees delphi's tmux server, redacts every emitted string, and " +
				"enriches each declared [panes.windows] roster row with its backoff status {level, wait_s, remaining_s, " +
				"due} from PANE_BACKOFF_STATE plus eligible_for_dispatch (state IDLE/NEW, backoff due, not ABSENT). " +
				"Returns hosts, panes, roster, git, xs, notes, counts, health. Inputs: hosts (comma string or array), " +
				"local_only, include_offline, tail_lines 0-20 (default 6). Read-only.",
			Schema: obj(map[string]any{
				"hosts":           pStr("Only these hosts: comma-separated string or array (optional)."),
				"local_only":      pBool("Probe only the local tmux server, no ssh (default false)."),
				"include_offline": pBool("Include offline tailnet peers as offline rows (default false)."),
				"tail_lines":      pInt("Tail lines kept per pane, 0-20 (default 6)."),
			}),
			Run: s.toolFleetPanes,
		},
		{
			Name: "fleet_pane_tail",
			Desc: "Tail one agent pane by name (declared lane from inventory [panes.windows], e.g. freebuff, " +
				"devin-local, agy, lumi-devin, vera-free-pi) or by session:window validated against the live tmux " +
				"windows (TMUX_TMPDIR). Captures the last `lines` 1-200 (default 50), redacts credentials and secret " +
				"shapes, and caps the text at 16 KiB with truncated=true/false. Unknown panes answer INVALID_REQUEST " +
				"with the valid pane names. Read-only.",
			Schema: obj(map[string]any{
				"pane":  pStr("Declared pane name or session:window target (required)."),
				"lines": pInt("Lines to capture, 1-200 (default 50)."),
			}, "pane"),
			Run: s.toolFleetPaneTail,
		},
		{
			Name: "agent_turns_queue",
			Desc: "The steward read-model of the xs turn log, computed natively in Go (the xs-turn-query.jq semantics): " +
				"fetch GET /v1/events, compute newest-per-subject, split unresolved turns into live (fresh within " +
				"stale_days, default 7) and stale, detect dups (two live turns with one route and a shared claim) and " +
				"drift (edited files not covered by claims), and return weighted full-text search hits (q: subject=3, " +
				"action/claims/files=2, outcome/rationale/source=1; every token must match). Pass check_claims (array " +
				"of paths/areas) to get claim_conflicts and a live verdict before dispatching: a non-empty overlap " +
				"means another live turn holds that area. Filters: repo, source (display only), subject, live_only, " +
				"limit 1-100 (default 30). Read-only.",
			Schema: obj(map[string]any{
				"q":            pStr("Full-text AND search across turns."),
				"repo":         pStr("Repo prefix of subject."),
				"source":       pStr("Only turns from this source (display filter)."),
				"subject":      pStr("<repo>:<task-id> to test the verdict against."),
				"live_only":    pBool("Return only the open live queue (default false)."),
				"check_claims": pStrArr("Paths/areas to test overlap against live turns."),
				"stale_days":   pInt("Days before an unresolved turn is stale (default 7)."),
				"limit":        pInt("Rows to return, 1-100 (default 30)."),
			}),
			Run: s.toolTurnsQueue,
		},
		{
			Name: "agent_turns_reap",
			Desc: "Close the xs lanes a finished order left open, using the exact xs-reap-select.jq safety rule: a lane " +
				"is eligible ONLY when (1) the newest unresolved turn on that subject is older than cutoff_minutes " +
				"(min 15, default 60) AND (2) its OWNER has posted a newer turn on a different subject (preferring a " +
				"later done as evidence). A silent owner is a crashed lane and is NEVER reaped. dry_run defaults to " +
				"TRUE: returns candidates with age_min, evidence_ts, evidence_subj and the would_post payloads. " +
				"dry_run=false (requires FLEET_AGENT_CONTROL_ENABLED=true and AGENT_TURNS_TOKEN) posts one closing " +
				"done turn per subject. Inputs: cutoff_minutes, kinds (default [\"in_progress\"]), subjects (subset " +
				"filter), source (default fleet-director). Mutating: pass dry_run=false to post.",
			Schema: obj(map[string]any{
				"cutoff_minutes": pInt("Minimum age in minutes, >= 15 (default 60)."),
				"kinds":          pStrArr("Outcomes to consider (default [\"in_progress\"])."),
				"subjects":       pStrArr("Only these subject ids (optional)."),
				"source":         pStr("Source for closing turns (default fleet-director)."),
				"dry_run":        pBool("Dry run: list candidates and post nothing (default true)."),
			}),
			Run: s.toolTurnsReap,
		},
		{
			Name: "agent_turns_note_post",
			Desc: "Append one durable agent note to xs (POST /v1/notes, topic agent.notes), validated locally with the " +
				"shim's note schema (kind decision|proposal|open|experiment|handoff|reference; status PROPOSED|ACCEPTED|" +
				"IN FLIGHT|DELIVERED|CLOSED|SUPERSEDED|REJECTED|BLOCKED|OPEN; note slug [a-z0-9][a-z0-9-]*; title<=300, " +
				"summary<=400; refs keys docs|hosts|modules|tasks; links/from/supersedes note ids; key material refused). " +
				"Generates a client UUID + RFC3339 ts. dry_run defaults to TRUE and appends nothing; dry_run=false needs " +
				"AGENT_TURNS_TOKEN. Mutating: pass dry_run=false to post.",
			Schema: obj(map[string]any{
				"note":       pStr("Stable note slug ([a-z0-9][a-z0-9-]*, max 100)."),
				"kind":       pStr("decision|proposal|open|experiment|handoff|reference."),
				"title":      pStr("Note title (max 300)."),
				"status":     pStr("PROPOSED|ACCEPTED|IN FLIGHT|DELIVERED|CLOSED|SUPERSEDED|REJECTED|BLOCKED|OPEN."),
				"summary":    pStr("One-paragraph summary (max 400)."),
				"body":       pStr("Optional body text."),
				"priority":   pStr("Optional priority P0-P6."),
				"refs":       map[string]any{"type": "object", "description": "Optional refs: {docs, hosts, modules, tasks} string arrays."},
				"links":      pStrArr("Optional linked note ids."),
				"from":       pStrArr("Optional source note ids."),
				"supersedes": pStrArr("Optional superseded note ids."),
				"source":     pStr("Agent/source name (letters, digits, . _ -; max 64)."),
				"dry_run":    pBool("Validate and show the note; append nothing (default true)."),
			}, "note", "kind", "title", "status", "summary", "source"),
			Run: s.toolTurnsNotePost,
		},
		{
			Name: "fleet_agent_dispatch",
			Desc: "Assign one order to one agent pane through the canonical xs + pane-nudge protocol. ALWAYS runs " +
				"pre-flight guards: pane must be a declared lane and live in tmux; pane-modal / pane-busy (from the " +
				"tail); backoff-active (pane backoff not due); lane-claimed-stall (quiet pane still owns a live in_progress " +
				"turn); claim-conflict (a live xs turn holds a claimed path or " +
				"the same subject); nudge_only requires the subject to exist on xs; control-disabled when " +
				"FLEET_AGENT_CONTROL_ENABLED is not true. force=true overrides ONLY pane-busy/pane-modal/backoff — " +
				"never a missing pane, control-disabled, or claim conflicts unless allow_claim_overlap=true. dry_run " +
				"defaults to TRUE (returns would_refuse, guards, conflicts, nudge_line and touches nothing). dry_run=false: " +
				"in mode=dispatch it posts the xs in_progress direction turn FIRST (if that fails tmux is never touched), " +
				"then nudges with C-u -> named buffer load -> paste -> Enter (never Escape), escalates pane backoff, and " +
				"appends a JSONL audit record. Mutating: pass dry_run=false to dispatch.",
			Schema: obj(map[string]any{
				"pane":                pStr("Declared lane name, e.g. agy, devin-local, freebuff, lumi-devin, vera-free-pi."),
				"subject":             pStr("<repo>:<task-id> (max 200)."),
				"action":              pStr("Concise one-line order/gate for the nudge + xs action (max 500, no control chars)."),
				"rationale":           pStr("Optional detailed brief written into the xs turn (max 1000)."),
				"claims":              pStrArr("Required non-empty repo paths/areas being assigned."),
				"mode":                pStr("dispatch (default: post xs turn then nudge) or nudge_only (subject must exist)."),
				"source":              pStr("Source for the xs turn (default fleet-director)."),
				"force":               pBool("Override BUSY/MODAL/backoff guards only (default false)."),
				"allow_claim_overlap": pBool("Allow a dispatch that overlaps a live claim (default false)."),
				"dry_run":             pBool("Validate and show the plan; touch nothing (default true)."),
			}, "pane", "subject", "action", "claims"),
			Run: s.toolFleetAgentDispatch,
		},
		{
			Name: "agent_hermes",
			Desc: "Hermes delegation and the issue ledger, in one coarse tool. action=list_prompts (default, read-only): " +
				"GET /api/prompts from turns-dashboard (default FLEET_TURNS_DASHBOARD_URL http://127.0.0.1:8099), newest " +
				"first, filter by row, limit 1-100 (default 20), output bounded and redacted. action=prompt (mutating, " +
				"dry_run: true default): validates row ^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$ and prompt 1-4000; " +
				"dry_run=false (needs FLEET_AGENT_CONTROL_ENABLED=true) posts POST /api/prompt, reads the immediate " +
				"'▸ dispatched' SSE ack with a short timeout and returns — it does NOT wait for the 4-minute Hermes turn; " +
				"poll action=list_prompts with row for the answer. action=issues (read-only): reads the issue ledger " +
				"~/.local/state/nixconfig/issue-ledger.jsonl, class filter, limit 1-100 (default 30), per-class tally.",
			Schema: obj(map[string]any{
				"action":  pStr("list_prompts (default) | prompt | issues."),
				"limit":   pInt("Rows to return, 1-100 (default 20 prompts / 30 issues)."),
				"row":     pStr("Prompt row filter (list_prompts) or target row id (prompt)."),
				"prompt":  pStr("Prompt text 1-4000 (for action=prompt)."),
				"dry_run": pBool("Validate the prompt and dispatch nothing (default true)."),
				"class":   pStr("Issue class filter (for action=issues)."),
			}),
			Run: s.toolAgentHermes,
		},
	}
}
