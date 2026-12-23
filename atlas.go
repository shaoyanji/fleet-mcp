package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// atlasContext bounds every Mail Atlas upstream call.
func atlasContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 20*time.Second)
}

// atlasGet fetches one Mail Atlas read route and decodes its array body.
func (s *Server) atlasGet(path string, q url.Values) ([]map[string]any, error) {
	ctx, cancel := atlasContext()
	defer cancel()
	cl := s.atlasClient()
	if cl == nil || cl.base == "" {
		return nil, errNoUpstream
	}
	var rows []map[string]any
	if err := cl.get(ctx, path, q, &rows); err != nil {
		return nil, err
	}
	return rows, nil
}

func atlasBoxes() []string {
	return []string{"inbox", "queued", "done", "all"}
}

func atlasBoxesStrict() []string { return []string{"inbox", "queued", "archived", "trashed", "gone"} }

func oneOf(v string, allowed []string) bool {
	for _, a := range allowed {
		if v == a {
			return true
		}
	}
	return false
}

// ---- reads ---------------------------------------------------------------

func (s *Server) toolAtlasOverview(args json.RawMessage) (any, error) {
	if err := decodeArgs(args, &struct{}{}); err != nil {
		return nil, fmt.Errorf("mail_atlas_overview: %w", err)
	}
	ctx, cancel := atlasContext()
	defer cancel()
	cl := s.atlasClient()
	var facets, stats any
	if err := cl.get(ctx, "/api/atlas-facets", nil, &facets); err != nil {
		return nil, err
	}
	if err := cl.get(ctx, "/api/atlas-stats", nil, &stats); err != nil {
		return nil, err
	}
	return map[string]any{"facets": facets, "stats": stats, "operations": []string{"GET /api/atlas-facets", "GET /api/atlas-stats"}}, nil
}

func (s *Server) toolAtlasNext(args json.RawMessage) (any, error) {
	var a struct {
		Lim int `json:"lim"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("mail_atlas_next: %w", err)
	}
	lim, clamped := clampInt(a.Lim, 20, 100)
	rows, err := s.atlasGet("/api/atlas-next", url.Values{"lim": {fmt.Sprint(lim)}})
	if err != nil {
		return nil, err
	}
	return map[string]any{"lim": lim, "limit_clamped": clamped, "count": len(rows), "letters": rows, "operation": "GET /api/atlas-next"}, nil
}

func (s *Server) toolAtlasSearch(args json.RawMessage) (any, error) {
	var a struct {
		Q            string `json:"q"`
		Cat          string `json:"cat"`
		Box          string `json:"box"`
		Off          int    `json:"off"`
		Lim          int    `json:"lim"`
		SnippetChars int    `json:"snippet_chars"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("mail_atlas_search: %w", err)
	}
	q := strings.TrimSpace(a.Q)
	if q == "" {
		return nil, fmt.Errorf("mail_atlas_search: q is required (INVALID_REQUEST)")
	}
	if err := checkText("q", q, 200); err != nil {
		return nil, fmt.Errorf("mail_atlas_search: %w", err)
	}
	if a.Cat != "" {
		if err := checkSeg("cat", a.Cat); err != nil {
			return nil, fmt.Errorf("mail_atlas_search: %w", err)
		}
	}
	box := a.Box
	if box == "" {
		box = "inbox"
	}
	if !oneOf(box, atlasBoxes()) {
		return nil, fmt.Errorf("mail_atlas_search: box must be one of inbox|queued|done|all (got %q)", a.Box)
	}
	if a.Off < 0 {
		return nil, fmt.Errorf("mail_atlas_search: off must be >= 0")
	}
	lim, clamped := clampInt(a.Lim, 20, 100)
	snip := a.SnippetChars
	if snip == 0 {
		snip = 240
	}
	if snip < 0 || snip > 2000 {
		return nil, fmt.Errorf("mail_atlas_search: snippet_chars must be 0-2000")
	}
	rows, err := s.atlasGet("/api/atlas-search", url.Values{
		"q": {q}, "cat": {a.Cat}, "box": {box}, "off": {fmt.Sprint(a.Off)}, "lim": {fmt.Sprint(lim)},
	})
	if err != nil {
		return nil, err
	}
	n := 0
	for _, r := range rows {
		if sn, ok := r["snippet"].(string); ok {
			cut, trunc := truncateText(sn, snip)
			r["snippet"] = cut
			if trunc {
				r["snippet_truncated"] = true
				n++
			}
		}
	}
	return map[string]any{"q": q, "box": box, "off": a.Off, "lim": lim, "limit_clamped": clamped, "count": len(rows),
		"snippets_truncated": n, "hits": rows, "operation": "GET /api/atlas-search"}, nil
}

func (s *Server) toolAtlasMessage(args json.RawMessage) (any, error) {
	var a struct {
		ID       json.RawMessage `json:"id"`
		MaxChars int             `json:"max_chars"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("mail_atlas_message: %w", err)
	}
	id, err := idArg(a.ID)
	if err != nil {
		return nil, fmt.Errorf("mail_atlas_message: %w", err)
	}
	max := a.MaxChars
	if max == 0 {
		max = 4000
	}
	if max < 0 || max > 20000 {
		return nil, fmt.Errorf("mail_atlas_message: max_chars must be 0-20000")
	}
	rows, err := s.atlasGet("/api/atlas-message", url.Values{"id": {fmt.Sprint(id)}})
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("mail_atlas_message: no message with id %d", id)
	}
	m := rows[0]
	if body, ok := m["bodyPlain"].(string); ok {
		cut, trunc := truncateText(body, max)
		m["bodyPlain"] = cut
		m["body_length"] = len(body)
		m["body_truncated"] = trunc
	}
	return map[string]any{"message": m, "operation": "GET /api/atlas-message"}, nil
}

func (s *Server) toolAtlasThread(args json.RawMessage) (any, error) {
	var a struct {
		ID  json.RawMessage `json:"id"`
		Lim int             `json:"lim"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("mail_atlas_thread: %w", err)
	}
	id, err := idArg(a.ID)
	if err != nil {
		return nil, fmt.Errorf("mail_atlas_thread: %w", err)
	}
	lim, clamped := clampInt(a.Lim, 30, 200)
	rows, err := s.atlasGet("/api/atlas-thread", url.Values{"id": {fmt.Sprint(id)}, "lim": {fmt.Sprint(lim)}})
	if err != nil {
		return nil, err
	}
	return map[string]any{"id": id, "lim": lim, "limit_clamped": clamped, "count": len(rows), "letters": rows,
		"operation": "GET /api/atlas-thread"}, nil
}

func (s *Server) toolAtlasTaxonomy(args json.RawMessage) (any, error) {
	var a struct {
		Q   string `json:"q"`
		Lim int    `json:"lim"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("mail_atlas_taxonomy: %w", err)
	}
	if q := strings.TrimSpace(a.Q); q != "" {
		if err := checkText("q", q, 100); err != nil {
			return nil, fmt.Errorf("mail_atlas_taxonomy: %w", err)
		}
		lim, clamped := clampInt(a.Lim, 20, 100)
		rows, err := s.atlasGet("/api/atlas-tags", url.Values{"q": {q}, "lim": {fmt.Sprint(lim)}})
		if err != nil {
			return nil, err
		}
		return map[string]any{"mode": "tags", "q": q, "lim": lim, "limit_clamped": clamped, "count": len(rows),
			"suggestions": rows, "operation": "GET /api/atlas-tags"}, nil
	}
	rows, err := s.atlasGet("/api/atlas-taxonomy", nil)
	if err != nil {
		return nil, err
	}
	return map[string]any{"mode": "taxonomy", "count": len(rows), "categories": rows, "operation": "GET /api/atlas-taxonomy"}, nil
}

func (s *Server) toolAtlasAnalytics(args json.RawMessage) (any, error) {
	var a struct {
		Days int `json:"days"`
		Lim  int `json:"lim"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("mail_atlas_analytics: %w", err)
	}
	days := a.Days
	if days < 0 || days > 3650 {
		return nil, fmt.Errorf("mail_atlas_analytics: days must be 0-3650 (0 = whole archive)")
	}
	if days == 0 && !strings.Contains(string(args), `"days"`) {
		days = 90
	}
	lim, clamped := clampInt(a.Lim, 12, 50)
	rows, err := s.atlasGet("/api/atlas-analytics", url.Values{"days": {fmt.Sprint(days)}, "lim": {fmt.Sprint(lim)}})
	if err != nil {
		return nil, err
	}
	return map[string]any{"days": days, "lim": lim, "limit_clamped": clamped, "analytics": rows,
		"operation": "GET /api/atlas-analytics"}, nil
}

func (s *Server) toolAtlasSenders(args json.RawMessage) (any, error) {
	var a struct {
		Q   string `json:"q"`
		Lim int    `json:"lim"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("mail_atlas_senders: %w", err)
	}
	q := strings.TrimSpace(a.Q)
	if err := checkText("q", q, 100); err != nil {
		return nil, fmt.Errorf("mail_atlas_senders: %w", err)
	}
	lim, clamped := clampInt(a.Lim, 20, 200)
	rows, err := s.atlasGet("/api/atlas-senders", url.Values{"q": {q}, "lim": {fmt.Sprint(lim)}})
	if err != nil {
		return nil, err
	}
	return map[string]any{"q": q, "lim": lim, "limit_clamped": clamped, "count": len(rows), "senders": rows,
		"operation": "GET /api/atlas-senders"}, nil
}

func (s *Server) toolAtlasNewsletters(args json.RawMessage) (any, error) {
	var a struct {
		Days int `json:"days"`
		Lim  int `json:"lim"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("mail_atlas_newsletters: %w", err)
	}
	days := a.Days
	if days < 0 || days > 3650 {
		return nil, fmt.Errorf("mail_atlas_newsletters: days must be 0-3650")
	}
	if days == 0 {
		days = 90
	}
	lim, clamped := clampInt(a.Lim, 20, 200)
	rows, err := s.atlasGet("/api/atlas-newsletters", url.Values{"days": {fmt.Sprint(days)}, "lim": {fmt.Sprint(lim)}})
	if err != nil {
		return nil, err
	}
	return map[string]any{"days": days, "lim": lim, "limit_clamped": clamped, "count": len(rows),
		"newsletters": rows, "operation": "GET /api/atlas-newsletters"}, nil
}

// toolAtlasBoxes reads the flat box table (≈16k rows, ~1.5 MB upstream) and
// bounds it here: optional box filter, offset/limit window, truncation meta.
func (s *Server) toolAtlasBoxes(args json.RawMessage) (any, error) {
	var a struct {
		Box string `json:"box"`
		Off int    `json:"off"`
		Lim int    `json:"lim"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("mail_atlas_boxes: %w", err)
	}
	if a.Box != "" && !oneOf(a.Box, atlasBoxesStrict()) && a.Box != "done" && a.Box != "all" {
		return nil, fmt.Errorf("mail_atlas_boxes: box must be inbox|queued|archived|trashed|gone|done|all")
	}
	if a.Off < 0 {
		return nil, fmt.Errorf("mail_atlas_boxes: off must be >= 0")
	}
	lim, clamped := clampInt(a.Lim, 100, 1000)
	rows, err := s.atlasGet("/api/atlas-boxes", nil)
	if err != nil {
		return nil, err
	}
	matched := rows
	if a.Box != "" && a.Box != "all" {
		want := a.Box
		if want == "done" {
			want = "archived"
		}
		f := rows[:0:0]
		for _, r := range rows {
			if b, _ := r["box"].(string); b == want {
				f = append(f, r)
			}
		}
		matched = f
	}
	if a.Off >= len(matched) {
		return map[string]any{"total": len(rows), "matched": len(matched), "off": a.Off, "lim": lim,
			"count": 0, "truncated": false, "letters": []any{}, "operation": "GET /api/atlas-boxes"}, nil
	}
	end := a.Off + lim
	trunc := false
	if end > len(matched) {
		end = len(matched)
	} else if end < len(matched) {
		trunc = true
	}
	return map[string]any{"total": len(rows), "matched": len(matched), "off": a.Off, "lim": lim, "limit_clamped": clamped,
		"count": end - a.Off, "truncated": trunc, "letters": matched[a.Off:end], "operation": "GET /api/atlas-boxes"}, nil
}

func (s *Server) toolAtlasViews(args json.RawMessage) (any, error) {
	var a struct {
		RunID json.RawMessage `json:"run_id"`
		Off   int             `json:"off"`
		Lim   int             `json:"lim"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("mail_atlas_views: %w", err)
	}
	if len(a.RunID) > 0 && string(a.RunID) != "null" {
		id, err := idArg(a.RunID)
		if err != nil {
			return nil, fmt.Errorf("mail_atlas_views: run_id: %w", err)
		}
		if a.Off < 0 {
			return nil, fmt.Errorf("mail_atlas_views: off must be >= 0")
		}
		lim, clamped := clampInt(a.Lim, 20, 100)
		rows, err := s.atlasGet("/api/atlas-view-run", url.Values{"id": {fmt.Sprint(id)}, "off": {fmt.Sprint(a.Off)}, "lim": {fmt.Sprint(lim)}})
		if err != nil {
			return nil, err
		}
		return map[string]any{"mode": "run", "id": id, "off": a.Off, "lim": lim, "limit_clamped": clamped,
			"count": len(rows), "hits": rows, "operation": "GET /api/atlas-view-run"}, nil
	}
	lim, clamped := clampInt(a.Lim, 20, 100)
	rows, err := s.atlasGet("/api/atlas-views", url.Values{"lim": {fmt.Sprint(lim)}})
	if err != nil {
		return nil, err
	}
	return map[string]any{"mode": "list", "lim": lim, "limit_clamped": clamped, "count": len(rows), "views": rows,
		"operation": "GET /api/atlas-views"}, nil
}

func (s *Server) toolAtlasActions(args json.RawMessage) (any, error) {
	var a struct {
		Status string `json:"status"`
		Lim    int    `json:"lim"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("mail_atlas_actions: %w", err)
	}
	status := a.Status
	if status == "" {
		status = "pending"
	}
	if !oneOf(status, []string{"pending", "done", "dismissed", "all"}) {
		return nil, fmt.Errorf("mail_atlas_actions: status must be pending|done|dismissed|all")
	}
	lim, clamped := clampInt(a.Lim, 20, 200)
	rows, err := s.atlasGet("/api/atlas-actions", url.Values{"status": {status}, "lim": {fmt.Sprint(lim)}})
	if err != nil {
		return nil, err
	}
	return map[string]any{"status": status, "lim": lim, "limit_clamped": clamped, "count": len(rows), "actions": rows,
		"operation": "GET /api/atlas-actions"}, nil
}

func (s *Server) toolAtlasCommands(args json.RawMessage) (any, error) {
	var a struct {
		Status string `json:"status"`
		Lim    int    `json:"lim"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("mail_atlas_commands: %w", err)
	}
	status := a.Status
	if status == "" {
		status = "pending"
	}
	if !oneOf(status, []string{"pending", "done", "dismissed", "all"}) {
		return nil, fmt.Errorf("mail_atlas_commands: status must be pending|done|dismissed|all")
	}
	lim, clamped := clampInt(a.Lim, 20, 200)
	rows, err := s.atlasGet("/api/atlas-commands", url.Values{"status": {status}, "lim": {fmt.Sprint(lim)}})
	if err != nil {
		return nil, err
	}
	return map[string]any{"status": status, "lim": lim, "limit_clamped": clamped, "count": len(rows), "commands": rows,
		"operation": "GET /api/atlas-commands"}, nil
}

// ---- writes (dry_run first) ----------------------------------------------

func (s *Server) atlasWrite(op, path string, body any, dry bool) (any, error) {
	if dry {
		return map[string]any{"ok": true, "dry_run": true, "would_run": "POST " + path,
			"body_fields": bodyKeys(body), "note": "nothing was written"}, nil
	}
	ctx, cancel := atlasContext()
	defer cancel()
	var out any
	if err := s.atlasClient().send(ctx, "POST", path, body, &out); err != nil {
		return nil, err
	}
	return map[string]any{"ok": true, "dry_run": false, "operation": "POST " + path, "result": out}, nil
}

func bodyKeys(body any) []string {
	b, _ := json.Marshal(body)
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return strList(keys)
}

func (s *Server) toolAtlasAct(args json.RawMessage) (any, error) {
	var a struct {
		MessageID   string `json:"message_id"`
		Kind        string `json:"kind"`
		Instruction string `json:"instruction"`
		DryRun      bool   `json:"dry_run"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("mail_atlas_act: %w", err)
	}
	if strings.TrimSpace(a.MessageID) == "" {
		return nil, fmt.Errorf("mail_atlas_act: message_id is required (the RFC Message-ID string, not a row id)")
	}
	if err := checkText("message_id", a.MessageID, 500); err != nil {
		return nil, fmt.Errorf("mail_atlas_act: %w", err)
	}
	if !oneOf(a.Kind, []string{"archive", "delete", "hermes"}) {
		return nil, fmt.Errorf("mail_atlas_act: kind must be archive|delete|hermes")
	}
	if a.Kind == "hermes" && strings.TrimSpace(a.Instruction) == "" {
		return nil, fmt.Errorf("mail_atlas_act: instruction is required for kind=hermes")
	}
	if err := checkText("instruction", a.Instruction, 1000); err != nil {
		return nil, fmt.Errorf("mail_atlas_act: %w", err)
	}
	return s.atlasWrite("atlas-act", "/api/atlas-act", map[string]any{
		"messageId": a.MessageID, "kind": a.Kind, "instruction": a.Instruction}, a.DryRun)
}

func (s *Server) toolAtlasBoxSet(args json.RawMessage) (any, error) {
	var a struct {
		MessageID string `json:"message_id"`
		Box       string `json:"box"`
		Reason    string `json:"reason"`
		DryRun    bool   `json:"dry_run"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("mail_atlas_box_set: %w", err)
	}
	if strings.TrimSpace(a.MessageID) == "" {
		return nil, fmt.Errorf("mail_atlas_box_set: message_id is required (the RFC Message-ID string)")
	}
	if err := checkText("message_id", a.MessageID, 500); err != nil {
		return nil, fmt.Errorf("mail_atlas_box_set: %w", err)
	}
	if !oneOf(a.Box, atlasBoxesStrict()) {
		return nil, fmt.Errorf("mail_atlas_box_set: box must be inbox|queued|archived|trashed|gone")
	}
	if err := checkText("reason", a.Reason, 200); err != nil {
		return nil, fmt.Errorf("mail_atlas_box_set: %w", err)
	}
	return s.atlasWrite("atlas-box-set", "/api/atlas-box-set", map[string]any{
		"messageId": a.MessageID, "box": a.Box, "reason": a.Reason}, a.DryRun)
}

func (s *Server) toolAtlasClose(args json.RawMessage) (any, error) {
	var a struct {
		Target string          `json:"target"`
		ID     json.RawMessage `json:"id"`
		Status string          `json:"status"`
		Result string          `json:"result"`
		DryRun bool            `json:"dry_run"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("mail_atlas_close: %w", err)
	}
	target := a.Target
	if target == "" {
		target = "action"
	}
	if target != "action" && target != "command" {
		return nil, fmt.Errorf("mail_atlas_close: target must be action|command")
	}
	id, err := idArg(a.ID)
	if err != nil {
		return nil, fmt.Errorf("mail_atlas_close: id: %w", err)
	}
	if !oneOf(a.Status, []string{"done", "dismissed"}) {
		return nil, fmt.Errorf("mail_atlas_close: status must be done|dismissed")
	}
	if err := checkText("result", a.Result, 500); err != nil {
		return nil, fmt.Errorf("mail_atlas_close: %w", err)
	}
	path := "/api/atlas-close"
	if target == "command" {
		path = "/api/atlas-command-close"
	}
	return s.atlasWrite("atlas-close", path, map[string]any{"id": id, "status": a.Status, "result": a.Result}, a.DryRun)
}

func (s *Server) toolAtlasCommand(args json.RawMessage) (any, error) {
	var a struct {
		Instruction string `json:"instruction"`
		DryRun      bool   `json:"dry_run"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("mail_atlas_command: %w", err)
	}
	if strings.TrimSpace(a.Instruction) == "" {
		return nil, fmt.Errorf("mail_atlas_command: instruction is required and must not be blank")
	}
	if err := checkText("instruction", a.Instruction, 1000); err != nil {
		return nil, fmt.Errorf("mail_atlas_command: %w", err)
	}
	return s.atlasWrite("atlas-command", "/api/atlas-command", map[string]any{"instruction": a.Instruction}, a.DryRun)
}

func (s *Server) toolAtlasViewSave(args json.RawMessage) (any, error) {
	var a struct {
		Name   string `json:"name"`
		Q      string `json:"q"`
		Cat    string `json:"cat"`
		Box    string `json:"box"`
		Sender string `json:"sender"`
		Tier   string `json:"tier"`
		Pinned *bool  `json:"pinned"`
		DryRun bool   `json:"dry_run"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("mail_atlas_view_save: %w", err)
	}
	if strings.TrimSpace(a.Name) == "" {
		return nil, fmt.Errorf("mail_atlas_view_save: name is required")
	}
	if err := checkText("name", a.Name, 80); err != nil {
		return nil, fmt.Errorf("mail_atlas_view_save: %w", err)
	}
	box := a.Box
	if box == "" {
		box = "all"
	}
	if !oneOf(box, atlasBoxes()) {
		return nil, fmt.Errorf("mail_atlas_view_save: box must be inbox|queued|done|all")
	}
	tier := a.Tier
	if !oneOf(tier, []string{"", "person", "action", "digest", "robot", "review", "ignore"}) {
		return nil, fmt.Errorf("mail_atlas_view_save: tier must be one of person|action|digest|robot|review|ignore or empty")
	}
	pinned := false
	if a.Pinned != nil {
		pinned = *a.Pinned
	}
	for f, v := range map[string]string{"q": a.Q, "cat": a.Cat, "sender": a.Sender} {
		if err := checkText(f, v, 200); err != nil {
			return nil, fmt.Errorf("mail_atlas_view_save: %w", err)
		}
	}
	return s.atlasWrite("atlas-view-save", "/api/atlas-view-save", map[string]any{
		"name": a.Name, "q": a.Q, "cat": a.Cat, "box": box, "sender": a.Sender, "tier": tier, "pinned": pinned}, a.DryRun)
}

func (s *Server) toolAtlasViewDelete(args json.RawMessage) (any, error) {
	var a struct {
		ID     json.RawMessage `json:"id"`
		DryRun bool            `json:"dry_run"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("mail_atlas_view_delete: %w", err)
	}
	id, err := idArg(a.ID)
	if err != nil {
		return nil, fmt.Errorf("mail_atlas_view_delete: id: %w", err)
	}
	if a.DryRun {
		return map[string]any{"ok": true, "dry_run": true, "would_run": "DELETE /api/atlas-view-delete", "id": id,
			"note": "nothing was deleted"}, nil
	}
	ctx, cancel := atlasContext()
	defer cancel()
	var out any
	if err := s.atlasClient().send(ctx, "DELETE", "/api/atlas-view-delete", map[string]any{"id": id}, &out); err != nil {
		return nil, err
	}
	return map[string]any{"ok": true, "dry_run": false, "operation": "DELETE /api/atlas-view-delete", "result": out}, nil
}
