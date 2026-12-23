package main

// extraTools is the namespaced surface added in v0.3.0: mail_atlas_* (the
// reading surface over the email archive), appflow_* (the job pipeline and its
// postings database) and agent_turns_* (the xs turns shim). Each tool is a thin,
// bounded wrapper over one upstream operation on delphi's loopback; mutating
// tools take dry_run and are listed as mutating in the hub manifest.

func obj(props map[string]any, required ...string) map[string]any {
	s := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func pStr(desc string) map[string]any  { return map[string]any{"type": "string", "description": desc} }
func pInt(desc string) map[string]any  { return map[string]any{"type": "integer", "description": desc} }
func pBool(desc string) map[string]any { return map[string]any{"type": "boolean", "description": desc} }
func pNum(desc string) map[string]any  { return map[string]any{"type": "number", "description": desc} }
func pStrArr(desc string) map[string]any {
	return map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": desc}
}

func extraTools(s *Server) []tool {
	const mut = " Mutating: writes to the archive. Pass dry_run=true to validate and see the exact request without writing."
	return []tool{
		// ---- Mail Atlas: reads ----
		{
			Name: "mail_atlas_overview",
			Desc: "Mail Atlas at a glance: the working set as counts (facets: letters, inbox, queued, untagged, boxes, " +
				"categories, tiers) and the header numbers (stats). Combines GET /api/atlas-facets and GET /api/atlas-stats. Read-only.",
			Schema: obj(map[string]any{}),
			Run:    s.toolAtlasOverview,
		},
		{
			Name: "mail_atlas_next",
			Desc: "Where to start: letters ranked by why they need a decision (pending, no-sender-rule, new-thread, " +
				"untagged). GET /api/atlas-next. lim 1-100 (default 20). Read-only.",
			Schema: obj(map[string]any{"lim": pInt("Letters to return, 1-100 (default 20).")}),
			Run:    s.toolAtlasNext,
		},
		{
			Name: "mail_atlas_search",
			Desc: "Fuzzy finding over the archive (trigram + full-text): returns hits with id, messageId, sender, subject, " +
				"sentAt, box, tags, categories, score and a snippet capped at snippet_chars (default 240; 0 = no cap). " +
				"GET /api/atlas-search. q is required; cat filters a taxonomy category; box is inbox|queued|done|all " +
				"(default inbox); off/lim page (lim 1-100, default 20). Read-only.",
			Schema: obj(map[string]any{
				"q":             pStr("Query text (required, max 200 chars)."),
				"cat":           pStr("Taxonomy category id, e.g. finance (optional)."),
				"box":           pStr("inbox|queued|done|all (default inbox)."),
				"off":           pInt("Offset into the result set (default 0)."),
				"lim":           pInt("Hits to return, 1-100 (default 20)."),
				"snippet_chars": pInt("Cap snippet length (default 240, max 2000; 0 = no cap)."),
			}, "q"),
			Run: s.toolAtlasSearch,
		},
		{
			Name: "mail_atlas_message",
			Desc: "One message in full by row id: sender, recipients, subject, sentAt, bodyPlain (truncated to max_chars, " +
				"default 4000, with body_length and body_truncated), attachmentPath, box, tags, boxHistory, actions. " +
				"GET /api/atlas-message. Read-only.",
			Schema: obj(map[string]any{
				"id":        pInt("Message row id (integer, from search/next results)."),
				"max_chars": pInt("Cap bodyPlain length (default 4000, max 20000)."),
			}, "id"),
			Run: s.toolAtlasMessage,
		},
		{
			Name: "mail_atlas_thread",
			Desc: "One conversation in chronological order by row id: letters with sender, subject, sentAt, threadCount, " +
				"attachments, participants, box, tags, triage. GET /api/atlas-thread. lim 1-200 (default 30). Read-only.",
			Schema: obj(map[string]any{
				"id":  pInt("A message row id in the thread."),
				"lim": pInt("Letters to return, 1-200 (default 30)."),
			}, "id"),
			Run: s.toolAtlasThread,
		},
		{
			Name: "mail_atlas_taxonomy",
			Desc: "The curated taxonomy as compiled data (categories with glyph, label, description, mailCount and tags) " +
				"via GET /api/atlas-taxonomy; with q, fuzzy tag completion instead (GET /api/atlas-tags?q=&lim=). Read-only.",
			Schema: obj(map[string]any{
				"q":   pStr("Optional tag text to complete (omit for the whole taxonomy)."),
				"lim": pInt("Suggestions to return when q is given, 1-100 (default 20)."),
			}),
			Run: s.toolAtlasTaxonomy,
		},
		{
			Name: "mail_atlas_analytics",
			Desc: "The atlas as aggregates over the last `days` (0 = whole archive, default 90): triage summary, handling, " +
				"deal and career surfaces, coverage. GET /api/atlas-analytics. lim 1-50 (default 12). Read-only.",
			Schema: obj(map[string]any{
				"days": pInt("Window in days, 0-3650 (0 = whole archive; default 90)."),
				"lim":  pInt("Rows per block, 1-50 (default 12)."),
			}),
			Run: s.toolAtlasAnalytics,
		},
		{
			Name: "mail_atlas_senders",
			Desc: "Who writes to you, by sender domain: domain, letters, addresses, untagged, oldest, newest. " +
				"GET /api/atlas-senders. q and lim are required by the API and both are sent. Read-only.",
			Schema: obj(map[string]any{
				"q":   pStr("Domain query (may be empty)."),
				"lim": pInt("Rows, 1-200 (default 20)."),
			}),
			Run: s.toolAtlasSenders,
		},
		{
			Name: "mail_atlas_newsletters",
			Desc: "The newsletter batch by tag over the last `days`: messageId, sentAt, sender, subject, bodyLength, tier, box. " +
				"GET /api/atlas-newsletters. Read-only.",
			Schema: obj(map[string]any{
				"days": pInt("Window in days, 0-3650 (default 90)."),
				"lim":  pInt("Rows, 1-200 (default 20)."),
			}),
			Run: s.toolAtlasNewsletters,
		},
		{
			Name: "mail_atlas_boxes",
			Desc: "The flat box table (every letter and its box) read in full and bounded here: optional box filter " +
				"(inbox|queued|archived|trashed|gone|done|all), off/lim window (lim 1-1000, default 100), with total/matched/" +
				"truncated metadata. GET /api/atlas-boxes. Read-only.",
			Schema: obj(map[string]any{
				"box": pStr("Filter by box (optional; done = archived)."),
				"off": pInt("Offset (default 0)."),
				"lim": pInt("Rows, 1-1000 (default 100)."),
			}),
			Run: s.toolAtlasBoxes,
		},
		{
			Name: "mail_atlas_views",
			Desc: "Saved operator views, pinned first (GET /api/atlas-views?lim=) — or, with run_id, replay one saved view " +
				"(GET /api/atlas-view-run?id=&off=&lim=). Read-only.",
			Schema: obj(map[string]any{
				"run_id": pInt("Saved view id to run (omit to list views)."),
				"off":    pInt("Offset when running a view (default 0)."),
				"lim":    pInt("Rows, 1-100 (default 20)."),
			}),
			Run: s.toolAtlasViews,
		},
		{
			Name: "mail_atlas_actions",
			Desc: "The decision queue an agent drains (letters a person marked archive/delete/hermes, with instruction, " +
				"status, result). GET /api/atlas-actions. status pending|done|dismissed|all (default pending), lim 1-200 (default 20). Read-only.",
			Schema: obj(map[string]any{
				"status": pStr("pending|done|dismissed|all (default pending)."),
				"lim":    pInt("Rows, 1-200 (default 20)."),
			}),
			Run: s.toolAtlasActions,
		},
		{
			Name: "mail_atlas_commands",
			Desc: "Commands about the mailbox rather than a letter (a person's own words), waiting on an agent. " +
				"GET /api/atlas-commands. status pending|done|dismissed|all (default pending), lim 1-200 (default 20). Read-only.",
			Schema: obj(map[string]any{
				"status": pStr("pending|done|dismissed|all (default pending)."),
				"lim":    pInt("Rows, 1-200 (default 20)."),
			}),
			Run: s.toolAtlasCommands,
		},
		// ---- Mail Atlas: writes ----
		{
			Name: "mail_atlas_act",
			Desc: "Record one decision about one message: kind archive|delete|hermes (hermes needs an instruction sentence). " +
				"POST /api/atlas-act — a request for the drain, not an effect (the archive never deletes mail itself)." + mut,
			Schema: obj(map[string]any{
				"message_id":  pStr("The RFC Message-ID string (not a row id)."),
				"kind":        pStr("archive|delete|hermes."),
				"instruction": pStr("One sentence for Hermes; empty for archive and delete."),
				"dry_run":     pBool("Validate and show the request; write nothing."),
			}, "message_id", "kind"),
			Run: s.toolAtlasAct,
		},
		{
			Name: "mail_atlas_box_set",
			Desc: "Set one letter's box from outside a decision (inbox|queued|archived|trashed|gone) with an optional reason. " +
				"POST /api/atlas-box-set." + mut,
			Schema: obj(map[string]any{
				"message_id": pStr("The RFC Message-ID string."),
				"box":        pStr("inbox|queued|archived|trashed|gone."),
				"reason":     pStr("Recorded on the trail (optional; 'reconcile' when empty)."),
				"dry_run":    pBool("Validate and show the request; write nothing."),
			}, "message_id", "box"),
			Run: s.toolAtlasBoxSet,
		},
		{
			Name: "mail_atlas_close",
			Desc: "Close a queued decision (target=action, POST /api/atlas-close) or a general command (target=command, " +
				"POST /api/atlas-command-close) as done|dismissed with one line of result." + mut,
			Schema: obj(map[string]any{
				"target":  pStr("action (default) or command."),
				"id":      pInt("Row id of the action or command."),
				"status":  pStr("done|dismissed."),
				"result":  pStr("One line of what happened (optional)."),
				"dry_run": pBool("Validate and show the request; write nothing."),
			}, "id", "status"),
			Run: s.toolAtlasClose,
		},
		{
			Name: "mail_atlas_command",
			Desc: "Record a command about the mailbox, not a letter (a person's words, must not be blank). POST /api/atlas-command." + mut,
			Schema: obj(map[string]any{
				"instruction": pStr("The command text (required, max 1000 chars)."),
				"dry_run":     pBool("Validate and show the request; write nothing."),
			}, "instruction"),
			Run: s.toolAtlasCommand,
		},
		{
			Name: "mail_atlas_view_save",
			Desc: "Save or replace a named operator view (name, q, cat, box, sender, tier, pinned). POST /api/atlas-view-save." + mut,
			Schema: obj(map[string]any{
				"name":    pStr("View name (required)."),
				"q":       pStr("Query text."),
				"cat":     pStr("Category id."),
				"box":     pStr("inbox|queued|done|all (default all)."),
				"sender":  pStr("Sender filter."),
				"tier":    pStr("person|action|digest|robot|review|ignore or empty."),
				"pinned":  pBool("Pin the view."),
				"dry_run": pBool("Validate and show the request; write nothing."),
			}, "name"),
			Run: s.toolAtlasViewSave,
		},
		{
			Name: "mail_atlas_view_delete",
			Desc: "Remove one saved view by id. DELETE /api/atlas-view-delete." + mut,
			Schema: obj(map[string]any{
				"id":      pInt("Saved view id."),
				"dry_run": pBool("Validate and show the request; delete nothing."),
			}, "id"),
			Run: s.toolAtlasViewDelete,
		},

		// ---- Appflow: reads ----
		{
			Name: "appflow_applications",
			Desc: "The job-application pipeline, newest activity first: id, company, role, stage, status, fit, nextAction, " +
				"origin, updatedAt, linkedMail. GET /api/applications on the appflow board. lim 1-500 (default 50). Read-only.",
			Schema: obj(map[string]any{"lim": pInt("Rows, 1-500 (default 50).")}),
			Run:    s.toolAppflowApplications,
		},
		{
			Name: "appflow_search",
			Desc: "Search applications by employer, role, id, status or notes (case-insensitive substring). " +
				"GET /api/application-search on the archive API. q is required, lim 1-200 (default 20). Read-only.",
			Schema: obj(map[string]any{
				"q":   pStr("Substring to match (required)."),
				"lim": pInt("Rows, 1-200 (default 20)."),
			}, "q"),
			Run: s.toolAppflowSearch,
		},
		{
			Name:   "appflow_pipeline",
			Desc:   "Pipeline counts by stage: applications and how many carry a next action. GET /api/application-pipeline. Read-only.",
			Schema: obj(map[string]any{}),
			Run:    s.toolAppflowPipeline,
		},
		{
			Name: "appflow_application",
			Desc: "One application by id: every column a packet or follow-up needs (company, role, category, language, " +
				"fit, status, stage, nextAction, urls, notes, origin, recruiterEmail, timestamps, linkedMail). " +
				"GET /api/application-get?id=. Read-only.",
			Schema: obj(map[string]any{"id": pStr("Application id (slug, e.g. tipico-site-reliability-engineer-m-f-x).")}, "id"),
			Run:    s.toolAppflowApplication,
		},
		{
			Name: "appflow_application_mail",
			Desc: "The mail behind one application, newest first, with the verdict each message carries (matchedBy, " +
				"confidence, tier, owner, resolvedAt). GET /api/application-mail?applicationId=&lim=. Read-only.",
			Schema: obj(map[string]any{
				"application_id": pStr("Application id."),
				"lim":            pInt("Rows, 1-200 (default 20)."),
			}, "application_id"),
			Run: s.toolAppflowApplicationMail,
		},
		{
			Name: "appflow_discovered",
			Desc: "Applications the mail hub found on its own (origin=discovered) with the message that named them. " +
				"GET /api/applications-discovered?lim=. lim 1-200 (default 20). Read-only.",
			Schema: obj(map[string]any{"lim": pInt("Rows, 1-200 (default 20).")}),
			Run:    s.toolAppflowDiscovered,
		},
		{
			Name: "appflow_analytics",
			Desc: "Job-search outcome analytics: funnel, channel effectiveness, response timing, reconstructed from linked mail. " +
				"GET /api/application-analytics. Read-only.",
			Schema: obj(map[string]any{}),
			Run:    s.toolAppflowAnalytics,
		},
		{
			Name: "appflow_employer_check",
			Desc: "Employer dedupe check: searches the tracker for `company` (and optional `role`) and returns verdict " +
				"new | employer_exists | duplicate_role with the matching rows. Read-only — it never writes.",
			Schema: obj(map[string]any{
				"company": pStr("Employer name to check (required)."),
				"role":    pStr("Role title to compare (optional)."),
				"lim":     pInt("Search rows inspected, 1-200 (default 50)."),
			}, "company"),
			Run: s.toolAppflowEmployerCheck,
		},
		{
			Name: "appflow_postings",
			Desc: "The scraped job postings database (job-db-scraper): search postings with q and filters source, company, " +
				"location, lane, stage, remote, active, days, offset, sort; limit 1-100 (default 20). GET /api/postings. Read-only.",
			Schema: obj(map[string]any{
				"q":        pStr("Full-text / relevance query."),
				"source":   pStr("Source name, e.g. arbeitnow."),
				"company":  pStr("Company filter."),
				"location": pStr("Location filter."),
				"lane":     pStr("Lane filter."),
				"stage":    pStr("Stage filter."),
				"remote":   pBool("Only remote postings."),
				"active":   pBool("Only active postings (default true; false includes all)."),
				"days":     pInt("Only postings from the last N days."),
				"limit":    pInt("Rows, 1-100 (default 20)."),
				"offset":   pInt("Offset (default 0)."),
				"sort":     pStr("Sort key the upstream accepts."),
			}),
			Run: s.toolAppflowPostings,
		},
		{
			Name: "appflow_posting",
			Desc: "One posting in full by id: posting fields with description truncated to max_chars (default 4000, with " +
				"description_length/description_truncated), similar postings, notes, stage_history. GET /api/postings/{id}. Read-only.",
			Schema: obj(map[string]any{
				"id":        pInt("Posting id (integer)."),
				"max_chars": pInt("Cap description length (default 4000, max 20000)."),
			}, "id"),
			Run: s.toolAppflowPosting,
		},
		{
			Name: "appflow_posting_stats",
			Desc: "Postings database stats (total/active postings, companies, sources, remote, last 7 days, top sources); " +
				"include_sources=true adds the configured sources and their last run. GET /api/stats (+ /api/sources). Read-only.",
			Schema: obj(map[string]any{"include_sources": pBool("Also read /api/sources.")}),
			Run:    s.toolAppflowPostingStats,
		},
		// ---- Appflow: writes (bearer-gated on the board) ----
		{
			Name: "appflow_update",
			Desc: "Update an application's status, stage, next action (or role) by id — the write the pipeline is kept " +
				"current with. POST /api/application-update (board write route, bearer)." + mut,
			Schema: obj(map[string]any{
				"id":          pStr("Application id."),
				"status":      pStr("New status string (required)."),
				"stage":       pStr("New stage bucket (required)."),
				"next_action": pStr("Next action text (optional)."),
				"role":        pStr("Role title (optional; empty keeps the current value)."),
				"dry_run":     pBool("Validate and show the request; write nothing."),
			}, "id", "status", "stage"),
			Run: s.toolAppflowUpdate,
		},
		{
			Name: "appflow_upsert",
			Desc: "Insert or update one application record (id, company, role, fit 0-5, status, stage required; optional " +
				"category, language, next_action, apply_url, origin, notes). POST /api/application-upsert (board write route, bearer)." + mut,
			Schema: obj(map[string]any{
				"id":          pStr("Application id."),
				"company":     pStr("Employer name."),
				"role":        pStr("Role title."),
				"fit":         pInt("Fit score 0-5 (required)."),
				"status":      pStr("Status string."),
				"stage":       pStr("Stage bucket."),
				"category":    pStr("Category."),
				"language":    pStr("Language code, e.g. en."),
				"next_action": pStr("Next action text."),
				"apply_url":   pStr("Posting URL."),
				"origin":      pStr("Origin, e.g. scouted."),
				"notes":       pStr("Notes."),
				"dry_run":     pBool("Validate and show the request; write nothing."),
			}, "id", "company", "role", "fit", "status", "stage"),
			Run: s.toolAppflowUpsert,
		},
		{
			Name: "appflow_link",
			Desc: "Attach one message to one application (matched_by, confidence 0-1); a repeat refreshes the evidence. " +
				"POST /api/application-link (board write route, bearer)." + mut,
			Schema: obj(map[string]any{
				"message_id":     pStr("The RFC Message-ID string."),
				"application_id": pStr("Application id."),
				"matched_by":     pStr("How it was matched (default agent)."),
				"confidence":     pNum("Confidence 0-1."),
				"dry_run":        pBool("Validate and show the request; write nothing."),
			}, "message_id", "application_id"),
			Run: s.toolAppflowLink,
		},
		{
			Name: "appflow_unlink",
			Desc: "Sever one message from one application — the one write a second link cannot fix (a message attributed " +
				"to two rows); the archive cannot reconstruct a cut link. POST /api/application-unlink (board write route, bearer)." + mut,
			Schema: obj(map[string]any{
				"message_id":     pStr("The RFC Message-ID string."),
				"application_id": pStr("Application id."),
				"dry_run":        pBool("Validate and show the request; write nothing."),
			}, "message_id", "application_id"),
			Run: s.toolAppflowUnlink,
		},

		// ---- Agent Turns (xs shim) ----
		{
			Name: "agent_turns_list",
			Desc: "The fleet's turn log (xs agent.turns) as a bounded snapshot, newest first: filter by repo, subject or " +
				"source; optional since (RFC3339) filter; limit 1-200 (default 20). Returns events plus count, scanned, " +
				"truncated. GET /v1/events on the agent-turns shim. Read-only.",
			Schema: obj(map[string]any{
				"repo":    pStr("Repo prefix of subject (the part before ':')."),
				"subject": pStr("Subject filter."),
				"source":  pStr("Source/agent filter."),
				"since":   pStr("Only turns at/after this RFC3339 time (client-side filter)."),
				"limit":   pInt("Events to return, 1-200 (default 20)."),
			}),
			Run: s.toolTurnsList,
		},
		{
			Name: "agent_turns_get",
			Desc: "One turn by xs frame id or client UUID prefix (at least 4 chars), matched in the newest 200 events " +
				"(the shim has no by-id route). Read-only.",
			Schema: obj(map[string]any{"id": pStr("Frame id or client UUID prefix, e.g. 03h6jh.")}, "id"),
			Run:    s.toolTurnsGet,
		},
		{
			Name: "agent_turns_notes",
			Desc: "The durable notes log (xs agent.notes): newest version of each note, newest-updated first; filter by " +
				"note (stable id), kind or status; limit 1-200 (default 20). GET /v1/notes. Read-only.",
			Schema: obj(map[string]any{
				"note":   pStr("Note id."),
				"kind":   pStr("decision|proposal|open|experiment|handoff|reference."),
				"status": pStr("PROPOSED|ACCEPTED|IN FLIGHT|DELIVERED|CLOSED|SUPERSEDED|REJECTED|BLOCKED|OPEN."),
				"limit":  pInt("Rows, 1-200 (default 20)."),
			}),
			Run: s.toolTurnsNotes,
		},
		{
			Name:   "agent_turns_health",
			Desc:   "Health of the agent-turns shim (GET /healthz, no auth) plus this host's tailnet state. Read-only.",
			Schema: obj(map[string]any{}),
			Run:    s.toolTurnsHealth,
		},
		{
			Name: "agent_turns_post",
			Desc: "Append one turn to the xs turn log (POST /v1/events) as this server's fleet identity (AGENT_TURNS_TOKEN — " +
				"never a holder token). Required: source, subject, action, outcome (done|in_progress|blocked|failed, blocked/" +
				"failed need ': note'). Optional: rationale, claims, files_changed, commits, branch, base_commit. " +
				"id and ts are generated here; a dry_run validates every field with the shim's own rules and appends nothing.",
			Schema: obj(map[string]any{
				"source":        pStr("Agent/source name (letters, digits, . _ -; max 64)."),
				"subject":       pStr("<repo>:<task-id> (max 200)."),
				"action":        pStr("What the turn did (max 500)."),
				"outcome":       pStr("done|in_progress|blocked: note|failed: note."),
				"rationale":     pStr("Why / continuation (max 1000)."),
				"claims":        pStrArr("Claimed areas."),
				"files_changed": pStrArr("Edited paths."),
				"commits":       pStrArr("7-40 char lowercase hex commit hashes."),
				"branch":        pStr("Branch name."),
				"base_commit":   pStr("Base commit hash."),
				"dry_run":       pBool("Validate and show the event; append nothing."),
			}, "source", "subject", "action", "outcome"),
			Run: s.toolTurnsPost,
		},
	}
}
