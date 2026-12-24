package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"
)

func turnsCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 20*time.Second)
}

var (
	turnSourceRe  = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
	turnOutcomeRe = regexp.MustCompile(`^(done|in_progress|blocked|failed)(: .+)?$`)
	turnCommitRe  = regexp.MustCompile(`^[0-9a-f]{7,40}$`)
	turnIDRe      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{3,79}$`)
)

func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// turnsGet reads /v1/events with the fleet token.
func (s *Server) turnsGet(path string, q url.Values) (map[string]any, error) {
	ctx, cancel := turnsCtx()
	defer cancel()
	cl := s.turnsClient()
	if cl == nil || cl.base == "" {
		return nil, errNoUpstream
	}
	var doc map[string]any
	if err := cl.get(ctx, path, q, &doc); err != nil {
		return nil, err
	}
	return doc, nil
}

func (s *Server) toolTurnsList(args json.RawMessage) (any, error) {
	var a struct {
		Repo    string `json:"repo"`
		Subject string `json:"subject"`
		Source  string `json:"source"`
		Limit   int    `json:"limit"`
		Since   string `json:"since"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("agent_turns_list: %w", err)
	}
	qv := url.Values{}
	for f, v := range map[string]string{"repo": a.Repo, "subject": a.Subject, "source": a.Source} {
		if v == "" {
			continue
		}
		if err := checkText(f, v, 200); err != nil {
			return nil, fmt.Errorf("agent_turns_list: %w", err)
		}
		qv.Set(f, v)
	}
	limit, clamped := clampInt(a.Limit, 20, 200)
	qv.Set("limit", fmt.Sprint(limit))
	since := strings.TrimSpace(a.Since)
	var sinceT time.Time
	if since != "" {
		t, err := time.Parse(time.RFC3339, since)
		if err != nil {
			return nil, fmt.Errorf("agent_turns_list: since must be RFC3339 (e.g. 2026-12-23T12:00:00Z)")
		}
		sinceT = t.UTC()
	}
	doc, err := s.turnsGet("/v1/events", qv)
	if err != nil {
		return nil, err
	}
	events, _ := doc["events"].([]any)
	if !sinceT.IsZero() {
		kept := make([]any, 0, len(events))
		for _, e := range events {
			m, _ := e.(map[string]any)
			ts, _ := m["ts"].(string)
			if t, err := time.Parse(time.RFC3339, ts); err == nil && !t.Before(sinceT) {
				kept = append(kept, e)
			}
		}
		events = kept
	}
	return map[string]any{
		"count": len(events), "returned": len(events), "limit": limit, "limit_clamped": clamped,
		"scanned": doc["scanned"], "truncated": doc["truncated"], "events": events,
		"since": since, "operation": "GET /v1/events", "note": "newest first; a filtered read scans up to 2000 frames",
	}, nil
}

func (s *Server) toolTurnsGet(args json.RawMessage) (any, error) {
	var a struct {
		ID string `json:"id"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("agent_turns_get: %w", err)
	}
	id := strings.TrimSpace(a.ID)
	if len(id) < 4 {
		return nil, fmt.Errorf("agent_turns_get: id is required and at least 4 characters (a frame id or client UUID prefix)")
	}
	if !turnIDRe.MatchString(id) {
		return nil, fmt.Errorf("agent_turns_get: id may only contain letters, digits, _ and -")
	}
	// The shim has no by-id route: read the newest 200 and match a prefix of
	// either the xs frame id (_frame) or the client UUID. Bounded by design.
	doc, err := s.turnsGet("/v1/events", url.Values{"limit": {"200"}})
	if err != nil {
		return nil, err
	}
	events, _ := doc["events"].([]any)
	lower := strings.ToLower(id)
	for _, e := range events {
		m, _ := e.(map[string]any)
		// A short prefix (like "03h6jh") can match sehost-dl turns; the frame id
		// prefix is what the xs CLI accepts, so the first newest match wins.
		if f, _ := m["_frame"].(string); strings.HasPrefix(strings.ToLower(f), lower) {
			return map[string]any{"match": "frame", "event": e, "scanned": doc["scanned"], "operation": "GET /v1/events?limit=200 (prefix match)"}, nil
		}
		if u, _ := m["id"].(string); strings.HasPrefix(strings.ToLower(u), lower) {
			return map[string]any{"match": "client_uuid", "event": e, "scanned": doc["scanned"], "operation": "GET /v1/events?limit=200 (prefix match)"}, nil
		}
	}
	return nil, fmt.Errorf("agent_turns_get: no turn whose frame id or client UUID starts with %q in the newest %d events", id, len(events))
}

func (s *Server) toolTurnsNotes(args json.RawMessage) (any, error) {
	var a struct {
		Note   string `json:"note"`
		Kind   string `json:"kind"`
		Status string `json:"status"`
		Limit  int    `json:"limit"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("agent_turns_notes: %w", err)
	}
	qv := url.Values{}
	for f, v := range map[string]string{"note": a.Note, "kind": a.Kind, "status": a.Status} {
		if v == "" {
			continue
		}
		if err := checkText(f, v, 100); err != nil {
			return nil, fmt.Errorf("agent_turns_notes: %w", err)
		}
		qv.Set(f, v)
	}
	limit, clamped := clampInt(a.Limit, 20, 200)
	qv.Set("limit", fmt.Sprint(limit))
	doc, err := s.turnsGet("/v1/notes", qv)
	if err != nil {
		return nil, err
	}
	events, _ := doc["events"].([]any)
	return map[string]any{"count": len(events), "limit": limit, "limit_clamped": clamped, "total": doc["count"],
		"notes": events, "operation": "GET /v1/notes"}, nil
}

func (s *Server) toolTurnsHealth(args json.RawMessage) (any, error) {
	if err := decodeArgs(args, &struct{}{}); err != nil {
		return nil, fmt.Errorf("agent_turns_health: %w", err)
	}
	ctx, cancel := turnsCtx()
	defer cancel()
	cl := s.turnsClient()
	var doc map[string]any
	if err := cl.get(ctx, "/healthz", nil, &doc); err != nil {
		return nil, err
	}
	out := map[string]any{"health": doc, "operation": "GET /healthz"}
	st, _ := s.tailnet()
	if st != nil {
		if p := st.find(s.cfg.HostName); p != nil {
			out["host"] = map[string]any{"name": s.cfg.HostName, "online": p.Online, "os": p.OS}
		}
	}
	return out, nil
}

// toolTurnsPost appends one turn through the shim (POST /v1/events), with the
// same field rules the shim enforces checked here first so a dry run is a real
// validation. The token is the fleet identity (AGENT_TURNS_TOKEN), never the
// dashboard/muse/netbook/vesper holder tokens.
func (s *Server) toolTurnsPost(args json.RawMessage) (any, error) {
	var a struct {
		Source       string   `json:"source"`
		Subject      string   `json:"subject"`
		Action       string   `json:"action"`
		Outcome      string   `json:"outcome"`
		Rationale    string   `json:"rationale"`
		Claims       []string `json:"claims"`
		FilesChanged []string `json:"files_changed"`
		Commits      []string `json:"commits"`
		Branch       string   `json:"branch"`
		BaseCommit   string   `json:"base_commit"`
		DryRun       bool     `json:"dry_run"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("agent_turns_post: %w", err)
	}
	src := strings.TrimSpace(a.Source)
	if !turnSourceRe.MatchString(src) {
		return nil, fmt.Errorf("agent_turns_post: source is required (letters, digits, . _ -; max 64)")
	}
	vals := map[string]string{"subject": a.Subject, "action": a.Action, "outcome": a.Outcome, "rationale": a.Rationale}
	maxs := map[string]int{"subject": 200, "action": 500, "rationale": 1000, "outcome": 300}
	for f, v := range vals {
		if len(v) > maxs[f] {
			return nil, fmt.Errorf("agent_turns_post: %s is longer than %d characters", f, maxs[f])
		}
		if err := checkText(f, v, maxs[f]); err != nil {
			return nil, fmt.Errorf("agent_turns_post: %w", err)
		}
	}
	if strings.TrimSpace(a.Subject) == "" || strings.TrimSpace(a.Action) == "" {
		return nil, fmt.Errorf("agent_turns_post: subject and action are required")
	}
	if !turnOutcomeRe.MatchString(strings.TrimSpace(a.Outcome)) {
		return nil, fmt.Errorf("agent_turns_post: outcome must be done|in_progress|blocked|failed, optionally ': one-line note'")
	}
	if (strings.HasPrefix(a.Outcome, "blocked") || strings.HasPrefix(a.Outcome, "failed")) && !strings.Contains(a.Outcome, ": ") {
		return nil, fmt.Errorf("agent_turns_post: a blocked/failed outcome needs its one-line note (outcome: \"%s: ...\")", strings.SplitN(a.Outcome, " ", 2)[0])
	}
	if len(a.Claims) > 50 || len(a.FilesChanged) > 200 || len(a.Commits) > 100 {
		return nil, fmt.Errorf("agent_turns_post: too many list items (claims<=50, files_changed<=200, commits<=100)")
	}
	for _, c := range a.Commits {
		if !turnCommitRe.MatchString(c) {
			return nil, fmt.Errorf("agent_turns_post: commits must be 7-40 lowercase hex hashes (got %q)", c)
		}
	}
	for _, x := range append(append([]string{}, a.Claims...), a.FilesChanged...) {
		if err := checkText("list item", x, 300); err != nil {
			return nil, fmt.Errorf("agent_turns_post: %w", err)
		}
	}
	event := map[string]any{
		"id": newUUID(), "ts": time.Now().UTC().Format(time.RFC3339), "source": src, "kind": "turn",
		"subject": a.Subject, "action": a.Action, "outcome": a.Outcome,
	}
	if a.Rationale != "" {
		event["rationale"] = a.Rationale
	}
	if len(a.Claims) > 0 {
		event["claims"] = strList(a.Claims)
	}
	if len(a.FilesChanged) > 0 {
		event["files_changed"] = strList(a.FilesChanged)
	}
	if len(a.Commits) > 0 {
		event["commits"] = strList(a.Commits)
	}
	if a.Branch != "" {
		event["branch"] = a.Branch
	}
	if a.BaseCommit != "" {
		event["base_commit"] = a.BaseCommit
	}
	if a.DryRun {
		return map[string]any{"ok": true, "dry_run": true, "would_run": "POST /v1/events (xs agent-turns shim, topic agent.turns)",
			"event": event, "note": "nothing was appended"}, nil
	}
	if s.cfg.AgentTurnsToken == "" {
		return nil, fmt.Errorf("agent_turns_post: refused — AGENT_TURNS_TOKEN is not configured on this server")
	}
	ctx, cancel := turnsCtx()
	defer cancel()
	var out map[string]any
	if err := s.turnsClient().send(ctx, "POST", "/v1/events", event, &out); err != nil {
		return nil, err
	}
	return map[string]any{"ok": true, "dry_run": false, "operation": "POST /v1/events", "id": event["id"], "result": out}, nil
}
