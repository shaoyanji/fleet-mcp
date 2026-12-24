package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"
)

// ---- agent_hermes: Hermes delegation + issue ledger ------------------------

var hermesRowRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)

func (s *Server) dashboardURL() string {
	if s.cfg.TurnsDashboardURL != "" {
		return s.cfg.TurnsDashboardURL
	}
	return "http://127.0.0.1:8099"
}

func (s *Server) dashboardUpstream() *upstream {
	return newUpstream("turns-dashboard", s.dashboardURL(), "", 1<<20)
}

func parsePromptLines(body []byte) ([]map[string]any, error) {
	trim := strings.TrimSpace(string(body))
	if trim == "" {
		return []map[string]any{}, nil
	}
	if strings.HasPrefix(trim, "[") {
		var rows []map[string]any
		if err := json.Unmarshal([]byte(trim), &rows); err != nil {
			return nil, err
		}
		return rows, nil
	}
	out := []map[string]any{}
	for _, ln := range strings.Split(trim, "\n") {
		ln = strings.TrimSpace(ln)
		if ln == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(ln), &m); err != nil {
			continue
		}
		out = append(out, m)
	}
	return out, nil
}

func (s *Server) toolAgentHermes(args json.RawMessage) (any, error) {
	var a struct {
		Action string `json:"action"`
		Limit  int    `json:"limit"`
		Row    string `json:"row"`
		Prompt string `json:"prompt"`
		DryRun *bool  `json:"dry_run"`
		Class  string `json:"class"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("agent_hermes: %w", err)
	}
	action := strings.TrimSpace(a.Action)
	if action == "" {
		action = "list_prompts"
	}
	switch action {
	case "list_prompts":
		lim, clamped := clampInt(a.Limit, 20, 100)
		row := strings.TrimSpace(a.Row)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		body, _, err := s.dashboardUpstream().do(ctx, "GET", "/api/prompts", nil, nil)
		if err != nil {
			return nil, fmt.Errorf("agent_hermes: %w", err)
		}
		recs, perr := parsePromptLines(body)
		if perr != nil {
			return nil, fmt.Errorf("agent_hermes: parse /api/prompts: %w", perr)
		}
		total := len(recs)
		rows := []map[string]any{}
		for i := len(recs) - 1; i >= 0; i-- {
			r := recs[i]
			if row != "" && evStr(r, "row") != row {
				continue
			}
			if len(rows) >= lim {
				break
			}
			rows = append(rows, map[string]any{
				"ts": evStr(r, "ts"), "row": evStr(r, "row"),
				"prompt":  redactPaneText(clipText(evStr(r, "prompt"), 300)),
				"status":  evStr(r, "status"),
				"seconds": intOfAny(r["seconds"]),
				"output":  redactPaneText(clipText(evStr(r, "output"), 600)),
			})
		}
		return map[string]any{
			"ok": true, "action": "list_prompts", "url": s.dashboardURL() + "/api/prompts",
			"total": total, "count": len(rows), "limit": lim, "limit_clamped": clamped,
			"row": row, "prompts": rows,
			"note": "newest first; a prompt's completed answer appears here after the agent turn finishes",
		}, nil

	case "prompt":
		dryRun := true
		if a.DryRun != nil {
			dryRun = *a.DryRun
		}
		row := strings.TrimSpace(a.Row)
		if !hermesRowRe.MatchString(row) {
			return nil, fmt.Errorf("agent_hermes: row is required and must match %s (e.g. a turn row id)", hermesRowRe.String())
		}
		prompt := strings.TrimSpace(a.Prompt)
		if prompt == "" || len(prompt) > 4000 || strings.ContainsRune(prompt, 0) {
			return nil, fmt.Errorf("agent_hermes: prompt is required (1-4000 characters, no NUL)")
		}
		if dryRun {
			return map[string]any{
				"ok": true, "dry_run": true, "action": "prompt", "row": row, "prompt": prompt,
				"would_run": "POST /api/prompt on turns-dashboard (one Hermes turn)",
				"note":      "nothing was dispatched",
			}, nil
		}
		if !s.cfg.AgentControlEnabled {
			return nil, fmt.Errorf("agent_hermes: refused — FLEET_AGENT_CONTROL_ENABLED is not true on %s; dry_run=true validates", s.cfg.HostName)
		}
		// The dashboard answers text/event-stream with an immediate "dispatched"
		// ack and starts the Hermes turn in the background. Read only the ack
		// (short timeout), never wait the full 4-minute turn in this request.
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		u := s.dashboardUpstream()
		body, _, err := u.do(ctx, "POST", "/api/prompt", nil, map[string]any{"row": row, "prompt": prompt})
		if err != nil {
			return nil, fmt.Errorf("agent_hermes: %w", err)
		}
		ack := string(body)
		return map[string]any{
			"ok": true, "dry_run": false, "action": "prompt", "row": row,
			"dispatched": strings.Contains(ack, "dispatched"),
			"ack":        redactPaneText(clipText(strings.TrimSpace(ack), 400)),
			"note":       "the Hermes turn runs in the background (up to 4 min); poll agent_hermes action=list_prompts with row to read the completed answer",
		}, nil

	case "issues":
		lim, clamped := clampInt(a.Limit, 30, 100)
		class := strings.TrimSpace(a.Class)
		path := s.cfg.IssueLedger
		res := map[string]any{
			"ok": true, "action": "issues", "path": path, "class": class,
			"limit": lim, "limit_clamped": clamped,
			"count": 0, "returned": 0, "classes": []map[string]any{}, "rows": []map[string]any{},
		}
		b, err := os.ReadFile(path)
		if err != nil {
			res["exists"] = false
			res["note"] = "issue ledger not found on this host; nothing filed yet"
			return res, nil
		}
		res["exists"] = true
		counts := map[string]int{}
		all := []map[string]any{}
		for _, ln := range strings.Split(string(b), "\n") {
			ln = strings.TrimSpace(ln)
			if ln == "" {
				continue
			}
			var m map[string]any
			if err := json.Unmarshal([]byte(ln), &m); err != nil {
				continue
			}
			cl := evStr(m, "class")
			counts[cl]++
			all = append(all, m)
		}
		tally := make([]map[string]any, 0, len(counts))
		keys := make([]string, 0, len(counts))
		for k := range counts {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			tally = append(tally, map[string]any{"class": k, "count": counts[k]})
		}
		rows := []map[string]any{}
		filtered := 0
		for i := len(all) - 1; i >= 0; i-- {
			m := all[i]
			if class != "" && evStr(m, "class") != class {
				continue
			}
			filtered++
			if len(rows) >= lim {
				continue
			}
			rm, _ := redactAny(m).(map[string]any)
			rows = append(rows, rm)
		}
		res["count"] = filtered
		res["returned"] = len(rows)
		res["classes"] = tally
		res["rows"] = rows
		res["note"] = "newest first; classes is the tally over the whole ledger"
		return res, nil
	}
	return nil, fmt.Errorf("agent_hermes: action must be list_prompts, prompt or issues (got %q)", a.Action)
}

func intOfAny(v any) int {
	switch t := v.(type) {
	case float64:
		return int(t)
	case int:
		return t
	case json.Number:
		i, _ := t.Int64()
		return int(i)
	}
	return 0
}
