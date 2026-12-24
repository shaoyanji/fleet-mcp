package main

import (
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ---- turn event helpers ----------------------------------------------------

func evStr(e map[string]any, k string) string {
	v, _ := e[k].(string)
	return v
}

func evStrs(e map[string]any, k string) []string {
	out := []string{}
	arr, _ := e[k].([]any)
	for _, x := range arr {
		if s, ok := x.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func evKind(e map[string]any) string {
	k := evStr(e, "outcome")
	if i := strings.IndexAny(k, " \t\n"); i >= 0 {
		k = k[:i]
	}
	return strings.TrimSuffix(strings.TrimSpace(k), ":")
}

func clipText(s string, n int) string {
	t, _ := truncateText(s, n)
	return t
}

// fetchTurnEvents reads /v1/events newest-first. repo/subject are sent as
// endpoint filters (which makes the shim scan up to 2000 frames); source is
// never sent, because liveness must read every source.
func (s *Server) fetchTurnEvents(limit int, repo, subject string) ([]map[string]any, map[string]any, error) {
	if limit <= 0 || limit > 200 {
		limit = 200
	}
	qv := url.Values{}
	qv.Set("limit", strconv.Itoa(limit))
	if repo != "" {
		qv.Set("repo", repo)
	}
	if subject != "" {
		qv.Set("subject", subject)
	}
	doc, err := s.turnsGet("/v1/events", qv)
	if err != nil {
		return nil, nil, err
	}
	out := []map[string]any{}
	raw, _ := doc["events"].([]any)
	for _, r := range raw {
		if m, ok := r.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out, doc, nil
}

// ---- weighted search (mirror of xs-turn-query.jq) --------------------------

var turnRouteRe = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)

func evRoute(e map[string]any) string {
	parts := strings.Split(evStr(e, "action"), "|")
	if len(parts) > 1 && turnRouteRe.MatchString(parts[0]) {
		return parts[0]
	}
	return ""
}

func holdPath(p, q string) bool {
	return strings.Contains(p, q) || strings.Contains(q, p)
}

func evArea(e map[string]any) []string {
	out := []string{}
	out = append(out, evStrs(e, "claims")...)
	out = append(out, evStrs(e, "files_changed")...)
	return out
}

func evOverlap(e map[string]any, areas []string) []string {
	set := map[string]bool{}
	area := evArea(e)
	for _, a := range areas {
		for _, c := range area {
			if holdPath(c, a) {
				set[c] = true
			}
		}
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func evDrift(e map[string]any) []string {
	claims := evStrs(e, "claims")
	out := []string{}
	for _, f := range evStrs(e, "files_changed") {
		covered := false
		for _, c := range claims {
			if holdPath(c, f) {
				covered = true
				break
			}
		}
		if !covered {
			out = append(out, f)
		}
	}
	return out
}

type weightedField struct {
	w    int
	name string
	text string
}

func weightedFields(e map[string]any) []weightedField {
	return []weightedField{
		{3, "subject", evStr(e, "subject")},
		{2, "action", evStr(e, "action")},
		{2, "claims", strings.Join(evStrs(e, "claims"), " ")},
		{2, "files", strings.Join(evStrs(e, "files_changed"), " ")},
		{1, "outcome", evStr(e, "outcome")},
		{1, "rationale", evStr(e, "rationale")},
		{1, "source", evStr(e, "source")},
	}
}

func mentions(v string, tokens []string) bool {
	h := strings.ToLower(v)
	for _, t := range tokens {
		if strings.Contains(h, t) {
			return true
		}
	}
	return false
}

func turnHaystack(e map[string]any) string {
	parts := []string{}
	for _, f := range weightedFields(e) {
		parts = append(parts, f.text)
	}
	return strings.ToLower(strings.Join(parts, " "))
}

func turnMatchesTokens(e map[string]any, tokens []string) bool {
	if len(tokens) == 0 {
		return true
	}
	h := turnHaystack(e)
	for _, t := range tokens {
		if !strings.Contains(h, t) {
			return false
		}
	}
	return true
}

func turnScore(e map[string]any, tokens []string) int {
	score := 0
	for _, f := range weightedFields(e) {
		if mentions(f.text, tokens) {
			score += f.w
		}
	}
	return score
}

func turnHitFields(e map[string]any, tokens []string) string {
	if len(tokens) == 0 {
		return ""
	}
	set := map[string]bool{}
	for _, f := range weightedFields(e) {
		if mentions(f.text, tokens) {
			set[f.name] = true
		}
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return strings.Join(out, ",")
}

func textWindow(text, needle string, w int) string {
	low := strings.ToLower(text)
	i := strings.Index(low, needle)
	n := len(text)
	if i < 0 {
		return clipText(text, w*2)
	}
	s0 := i - w
	if s0 < 0 {
		s0 = 0
	}
	s := s0
	if s0 > 0 {
		idx := strings.LastIndex(text[:s0], " ")
		if idx >= 0 {
			s = idx + 1
		} else {
			s = 0
		}
	}
	e0 := i + w
	if e0 > n {
		e0 = n
	}
	e := e0
	if e0 < n {
		if idx := strings.LastIndex(text[:e0], " "); idx >= 0 {
			e = idx
		}
	}
	prefix := ""
	if s > 0 {
		prefix = "…"
	}
	suffix := ""
	if e < n {
		suffix = "…"
	}
	return prefix + text[s:e] + suffix
}

func turnSnippet(e map[string]any, tokens []string) string {
	if len(tokens) == 0 {
		return ""
	}
	for _, f := range weightedFields(e) {
		if !mentions(f.text, tokens) {
			continue
		}
		h := strings.ToLower(f.text)
		for _, t := range tokens {
			if strings.Contains(h, t) {
				return textWindow(f.text, t, 70)
			}
		}
	}
	return ""
}

type turnQueryOpts struct {
	Q           string
	Repo        string
	Source      string
	Subject     string
	CheckClaims []string
	StaleDays   int
	Limit       int
	LiveOnly    bool
}

// buildTurnModel mirrors scripts/task/xs-turn-query.jq in Go.
func (s *Server) buildTurnModel(events []map[string]any, doc map[string]any, o turnQueryOpts) map[string]any {
	now := s.now().UTC()
	cutoff := now.Add(-time.Duration(o.StaleDays) * 24 * time.Hour).Format("2006-01-02T15:04:05Z")
	cutoff19 := cutoff
	if len(cutoff19) > 19 {
		cutoff19 = cutoff19[:19]
	}
	areas := []string{}
	for _, c := range o.CheckClaims {
		if t := strings.TrimSpace(c); t != "" {
			areas = append(areas, t)
		}
	}
	// newest entry per subject (events arrive newest-first)
	seenSubj := map[string]bool{}
	newest := []map[string]any{}
	for _, e := range events {
		subj := evStr(e, "subject")
		if seenSubj[subj] {
			continue
		}
		seenSubj[subj] = true
		newest = append(newest, e)
	}
	live := []map[string]any{}
	stale := []map[string]any{}
	for _, e := range newest {
		switch evKind(e) {
		case "in_progress", "blocked", "failed":
		default:
			continue
		}
		ts := evStr(e, "ts")
		t19 := ts
		if len(t19) > 19 {
			t19 = t19[:19]
		}
		if t19 >= cutoff19 {
			live = append(live, e)
		} else {
			stale = append(stale, e)
		}
	}
	// dups: two live turns with the same non-empty route over a shared claim
	dups := []map[string]any{}
	dupSeen := map[string]bool{}
	for i := 0; i < len(live); i++ {
		for j := 0; j < len(live); j++ {
			x, y := live[i], live[j]
			if !(evStr(x, "subject") < evStr(y, "subject")) {
				continue
			}
			r := evRoute(x)
			if r == "" || r != evRoute(y) {
				continue
			}
			shared := false
			for _, c := range evStrs(x, "claims") {
				for _, d := range evStrs(y, "claims") {
					if holdPath(c, d) {
						shared = true
					}
				}
			}
			if !shared {
				continue
			}
			subs := []string{evStr(x, "subject"), evStr(y, "subject")}
			sort.Strings(subs)
			key := r + "|" + strings.Join(subs, ",")
			if dupSeen[key] {
				continue
			}
			dupSeen[key] = true
			dups = append(dups, map[string]any{"route": r, "subjects": subs})
		}
	}
	sort.Slice(dups, func(i, j int) bool {
		si, _ := dups[i]["subjects"].([]string)
		sj, _ := dups[j]["subjects"].([]string)
		return str(dups[i], "route")+strings.Join(si, ",") < str(dups[j], "route")+strings.Join(sj, ",")
	})
	for _, d := range dups {
		if subs, ok := d["subjects"].([]string); ok {
			d["subjects"] = strings.Join(subs, ",")
		}
	}

	tokens := strings.Fields(strings.ToLower(strings.TrimSpace(o.Q)))
	source := strings.TrimSpace(o.Source)
	candidates := []map[string]any{}
	if o.LiveOnly {
		for _, e := range live {
			candidates = append(candidates, e)
		}
	} else {
		candidates = append(candidates, events...)
	}
	hits := []map[string]any{}
	for _, e := range candidates {
		if !turnMatchesTokens(e, tokens) {
			continue
		}
		if source != "" && evStr(e, "source") != source {
			continue
		}
		hits = append(hits, e)
	}
	type scored struct {
		e     map[string]any
		score int
		ts    string
	}
	sc := make([]scored, 0, len(hits))
	for _, e := range hits {
		sc = append(sc, scored{e, turnScore(e, tokens), evStr(e, "ts")})
	}
	sort.SliceStable(sc, func(i, j int) bool {
		if sc[i].score != sc[j].score {
			return sc[i].score > sc[j].score
		}
		return sc[i].ts > sc[j].ts
	})
	lim := o.Limit
	if lim <= 0 {
		lim = 30
	}
	turns := []map[string]any{}
	for i, h := range sc {
		if i >= lim {
			break
		}
		e := h.e
		id := evStr(e, "_frame")
		if id == "" {
			id = evStr(e, "id")
		}
		ts := evStr(e, "ts")
		if len(ts) > 16 {
			ts = ts[:16]
		}
		turns = append(turns, map[string]any{
			"ts":      ts,
			"src":     evStr(e, "source"),
			"subj":    evStr(e, "subject"),
			"out":     evKind(e),
			"act":     clipText(evStr(e, "action"), 150),
			"claims":  clipText(strings.Join(evStrs(e, "claims"), ","), 80),
			"files":   len(evStrs(e, "files_changed")),
			"commits": clipText(strings.Join(evStrs(e, "commits"), ","), 80),
			"id":      id,
			"hit":     turnHitFields(e, tokens),
			"snip":    turnSnippet(e, tokens),
		})
	}
	liveRows := []map[string]any{}
	for _, e := range live {
		ts := evStr(e, "ts")
		if len(ts) > 16 {
			ts = ts[:16]
		}
		text := evStr(e, "action")
		if text == "" {
			text = evStr(e, "outcome")
		}
		liveRows = append(liveRows, map[string]any{
			"ts": ts, "subj": evStr(e, "subject"), "src": evStr(e, "source"),
			"kind": evKind(e), "text": clipText(text, 110),
			"drift": clipText(strings.Join(evDrift(e), ","), 60),
		})
	}
	staleRows := []map[string]any{}
	for _, e := range stale {
		ts := evStr(e, "ts")
		if len(ts) > 16 {
			ts = ts[:16]
		}
		staleRows = append(staleRows, map[string]any{
			"ts": ts, "subj": evStr(e, "subject"), "src": evStr(e, "source"),
			"kind": evKind(e), "text": clipText(evStr(e, "outcome"), 110),
		})
	}

	// verdict
	same := []map[string]any{}
	if o.Subject != "" {
		for _, e := range live {
			if evStr(e, "subject") == o.Subject {
				same = append(same, e)
			}
		}
	}
	clash := []map[string]any{}
	conflicts := []map[string]any{}
	if len(areas) > 0 {
		for _, e := range live {
			ov := evOverlap(e, areas)
			if len(ov) == 0 {
				continue
			}
			clash = append(clash, e)
			conflicts = append(conflicts, map[string]any{
				"subject": evStr(e, "subject"), "source": evStr(e, "source"),
				"outcome": evKind(e), "overlap": ov,
			})
		}
	}
	verb := func(kind string) string {
		switch kind {
		case "blocked":
			return "is blocked on"
		case "failed":
			return "failed in"
		}
		return "is in_progress on"
	}
	advice := func(kind string) string {
		switch kind {
		case "blocked":
			return "waiting on a decision; read the turn before starting"
		case "failed":
			return "failed and unresolved; read the turn before retrying"
		}
		return "stop and report the collision"
	}
	var verdict map[string]any
	switch {
	case len(same) > 0:
		parts := []string{}
		for _, e := range same {
			k := evKind(e)
			parts = append(parts, fmt.Sprintf("%s %s %s — %s", evStr(e, "source"), verb(k), evStr(e, "subject"), advice(k)))
		}
		verdict = map[string]any{"state": "live", "text": strings.Join(parts, " · ")}
	case len(clash) > 0:
		parts := []string{}
		for _, e := range clash {
			parts = append(parts, fmt.Sprintf("%s holds %s on %s — overlaps your CLAIM",
				evStr(e, "source"), clipText(strings.Join(evOverlap(e, areas), ","), 80), evStr(e, "subject")))
		}
		verdict = map[string]any{"state": "live", "text": strings.Join(parts, " · ")}
	case len(dups) > 0:
		parts := []string{}
		for _, d := range dups {
			parts = append(parts, fmt.Sprintf("%s and %s are one %s job over the same claim — read one before minting a subject",
				str(d, "subjects"), "", str(d, "route")))
		}
		// rebuild the exact "A and B" phrasing from the joined subjects
		parts = parts[:0]
		for _, d := range dups {
			subs := strings.Split(str(d, "subjects"), ",")
			if len(subs) == 2 {
				parts = append(parts, fmt.Sprintf("%s and %s are one %s job over the same claim — read one before minting a subject", subs[0], subs[1], str(d, "route")))
			}
		}
		verdict = map[string]any{"state": "live", "text": strings.Join(parts, " · ")}
	case len(stale) > 0:
		parts := []string{}
		for _, e := range stale {
			parts = append(parts, fmt.Sprintf("%s left %s unresolved; post an update on that subject rather than editing in parallel",
				evStr(e, "source"), evStr(e, "subject")))
		}
		verdict = map[string]any{"state": "stale", "text": strings.Join(parts, " · ")}
	case len(live) > 0:
		verdict = map[string]any{"state": "note", "text": "live claims exist; pass SUBJECT= or CLAIM= to test your own work"}
	default:
		verdict = map[string]any{"state": "clear", "text": "nothing live for what was asked"}
	}

	stored := len(events)
	if c, ok := doc["count"].(float64); ok && int(c) > stored {
		stored = int(c)
	}
	return map[string]any{
		"q": map[string]any{
			"repo": o.Repo, "subject": o.Subject, "source": o.Source,
			"text": o.Q, "id": "", "claim": strings.Join(areas, ","),
		},
		"scanned":         doc["scanned"],
		"truncated":       doc["truncated"],
		"matched":         len(sc),
		"stored":          stored,
		"stale_days":      o.StaleDays,
		"turns":           turns,
		"live":            liveRows,
		"stale":           staleRows,
		"dups":            dups,
		"verdict":         verdict,
		"claim_conflicts": conflicts,
	}
}

// ---- agent_turns_queue -----------------------------------------------------

func (s *Server) toolTurnsQueue(args json.RawMessage) (any, error) {
	var a struct {
		Q           string      `json:"q"`
		Repo        string      `json:"repo"`
		Source      string      `json:"source"`
		Subject     string      `json:"subject"`
		LiveOnly    bool        `json:"live_only"`
		CheckClaims flexStrings `json:"check_claims"`
		StaleDays   int         `json:"stale_days"`
		Limit       int         `json:"limit"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("agent_turns_queue: %w", err)
	}
	for f, v := range map[string]string{"q": a.Q, "repo": a.Repo, "source": a.Source, "subject": a.Subject} {
		if err := checkText(f, v, 300); err != nil {
			return nil, fmt.Errorf("agent_turns_queue: %w", err)
		}
	}
	for _, c := range a.CheckClaims {
		if err := checkText("check_claims item", c, 300); err != nil {
			return nil, fmt.Errorf("agent_turns_queue: %w", err)
		}
	}
	staleDays := a.StaleDays
	if staleDays <= 0 {
		staleDays = 7
	}
	lim, clamped := clampInt(a.Limit, 30, 100)
	events, doc, err := s.fetchTurnEvents(200, strings.TrimSpace(a.Repo), strings.TrimSpace(a.Subject))
	if err != nil {
		return nil, fmt.Errorf("agent_turns_queue: %w", err)
	}
	model := s.buildTurnModel(events, doc, turnQueryOpts{
		Q: a.Q, Repo: a.Repo, Source: a.Source, Subject: a.Subject,
		CheckClaims: a.CheckClaims, StaleDays: staleDays, Limit: lim, LiveOnly: a.LiveOnly,
	})
	model["limit"] = lim
	model["limit_clamped"] = clamped
	model["operation"] = "GET /v1/events (native xs-turn-query mirror)"
	model["read_only"] = true
	return model, nil
}

// ---- agent_turns_reap ------------------------------------------------------

type reapCandidate struct {
	TS           string
	Subj         string
	Src          string
	Kind         string
	Text         string
	AgeMin       int
	EvidenceTS   string
	EvidenceSubj string
}

func (s *Server) toolTurnsReap(args json.RawMessage) (any, error) {
	var a struct {
		CutoffInt int         `json:"cutoff_minutes"`
		Kinds     flexStrings `json:"kinds"`
		Subjects  flexStrings `json:"subjects"`
		DryRun    *bool       `json:"dry_run"`
		Source    string      `json:"source"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("agent_turns_reap: %w", err)
	}
	dryRun := true
	if a.DryRun != nil {
		dryRun = *a.DryRun
	}
	cutoffMin := a.CutoffInt
	if cutoffMin == 0 {
		cutoffMin = 60
	}
	if cutoffMin < 15 {
		return nil, fmt.Errorf("agent_turns_reap: cutoff_minutes must be >= 15 (got %d)", cutoffMin)
	}
	kinds := []string(a.Kinds)
	if len(kinds) == 0 {
		kinds = []string{"in_progress"}
	}
	for _, k := range kinds {
		if !oneOf(k, []string{"in_progress", "blocked", "failed", "done"}) {
			return nil, fmt.Errorf("agent_turns_reap: unknown kind %q (valid: in_progress, blocked, failed, done)", k)
		}
	}
	subjSet := map[string]bool{}
	for _, s := range a.Subjects {
		subjSet[s] = true
	}
	src := strings.TrimSpace(a.Source)
	if src == "" {
		src = "fleet-mcp-director"
	}
	if !turnSourceRe.MatchString(src) {
		return nil, fmt.Errorf("agent_turns_reap: source must be letters, digits, . _ - (max 64)")
	}
	events, _, err := s.fetchTurnEvents(200, "", "")
	if err != nil {
		return nil, fmt.Errorf("agent_turns_reap: %w", err)
	}
	now := s.now().UTC()
	nowMin := now.Format("2006-01-02T15:04")
	cutoffStr := now.Add(-time.Duration(cutoffMin) * time.Minute).Format("2006-01-02T15:04")

	// newest per subject for the live queue
	seen := map[string]bool{}
	live := []map[string]any{}
	for _, e := range events {
		subj := evStr(e, "subject")
		if seen[subj] {
			continue
		}
		seen[subj] = true
		switch evKind(e) {
		case "in_progress", "blocked", "failed":
			live = append(live, e)
		}
	}
	type allRow struct {
		ts, src, subj, out string
	}
	all := []allRow{}
	for _, e := range events {
		ts := evStr(e, "ts")
		if len(ts) > 16 {
			ts = ts[:16]
		}
		all = append(all, allRow{ts, evStr(e, "source"), evStr(e, "subject"), evKind(e)})
	}

	parseMin := func(s string) time.Time {
		t, _ := time.Parse("2006-01-02T15:04", s)
		return t
	}
	cands := []reapCandidate{}
	for _, e := range live {
		kind := evKind(e)
		wanted := false
		for _, k := range kinds {
			if k == kind {
				wanted = true
			}
		}
		if !wanted {
			continue
		}
		ts := evStr(e, "ts")
		if len(ts) > 16 {
			ts = ts[:16]
		}
		if ts > cutoffStr {
			continue
		}
		subj := evStr(e, "subject")
		if len(subjSet) > 0 && !subjSet[subj] {
			continue
		}
		owner := evStr(e, "source")
		later := []allRow{}
		for _, row := range all {
			if row.src == owner && row.ts > ts {
				later = append(later, row)
			}
		}
		if len(later) == 0 {
			continue // silent owner = crashed lane, never reaped
		}
		sort.SliceStable(later, func(i, j int) bool { return later[i].ts < later[j].ts })
		ev := later[len(later)-1]
		for _, row := range later {
			if row.out == "done" {
				ev = row
			}
		}
		age := int(nowMinuteDiff(parseMin, nowMin, ts) / 60)
		if age < 0 {
			age = 0
		}
		text := evStr(e, "action")
		if text == "" {
			text = evStr(e, "outcome")
		}
		cands = append(cands, reapCandidate{
			TS: ts, Subj: subj, Src: owner, Kind: kind, Text: clipText(text, 110),
			AgeMin: age, EvidenceTS: ev.ts, EvidenceSubj: ev.subj,
		})
	}
	sort.SliceStable(cands, func(i, j int) bool {
		if cands[i].AgeMin != cands[j].AgeMin {
			return cands[i].AgeMin > cands[j].AgeMin
		}
		return cands[i].Subj < cands[j].Subj
	})
	rows := []map[string]any{}
	wouldPost := []map[string]any{}
	for _, c := range cands {
		rows = append(rows, map[string]any{
			"ts": c.TS, "subj": c.Subj, "src": c.Src, "kind": c.Kind, "text": c.Text,
			"age_min": c.AgeMin, "evidence_ts": c.EvidenceTS, "evidence_subj": c.EvidenceSubj,
		})
		action := fmt.Sprintf("reaped: abandoned %dm, no entry since %s; %s continued on %s at %s, so this lane had nothing of its own to land",
			c.AgeMin, c.TS, c.Src, c.EvidenceSubj, c.EvidenceTS)
		rationale := fmt.Sprintf("Closed by agents:xs:reap, not by the lane's owner: the subject had no entry for %d minutes while %s posted %s at %s. Reopen by posting on this subject if the order is still live.",
			c.AgeMin, c.Src, c.EvidenceSubj, c.EvidenceTS)
		wouldPost = append(wouldPost, map[string]any{
			"subject": c.Subj, "source": src, "action": action, "outcome": "done", "rationale": rationale,
		})
	}
	res := map[string]any{
		"ok": true, "dry_run": dryRun, "cutoff_minutes": cutoffMin, "kinds": kinds,
		"count": len(rows), "candidates": rows, "would_post": wouldPost,
		"note": "a lane is eligible ONLY when it is older than cutoff_minutes AND its owner posted a newer turn on another subject; silent owners are never reaped",
	}
	if dryRun {
		return res, nil
	}
	if !s.cfg.AgentControlEnabled {
		return nil, fmt.Errorf("agent_turns_reap: refused — FLEET_AGENT_CONTROL_ENABLED is not true on %s; dry_run=true still lists candidates", s.cfg.HostName)
	}
	if s.cfg.AgentTurnsToken == "" {
		return nil, fmt.Errorf("agent_turns_reap: refused — AGENT_TURNS_TOKEN is not configured on this server")
	}
	if len(cands) == 0 {
		res["posted"] = []any{}
		return res, nil
	}
	posted := []map[string]any{}
	failures := []map[string]any{}
	for i, c := range cands {
		wp := wouldPost[i]
		ev := map[string]any{
			"id": newUUID(), "ts": time.Now().UTC().Format(time.RFC3339),
			"source": wp["source"], "kind": "turn", "subject": c.Subj,
			"action": wp["action"], "outcome": "done", "rationale": wp["rationale"],
		}
		ctx, cancel := turnsCtx()
		var out map[string]any
		err := s.turnsClient().send(ctx, "POST", "/v1/events", ev, &out)
		cancel()
		if err != nil {
			failures = append(failures, map[string]any{"subject": c.Subj, "error": clipText(redactSecrets(err.Error()), 240)})
			continue
		}
		id := ""
		if out != nil {
			id = fmt.Sprint(out["id"])
		}
		posted = append(posted, map[string]any{"subject": c.Subj, "frame_id": id, "event_id": ev["id"]})
	}
	res["posted"] = posted
	res["failures"] = failures
	res["ok"] = len(failures) == 0
	return res, nil
}

func nowMinuteDiff(parse func(string) time.Time, nowMin, tsMin string) int {
	return int(parse(nowMin).Sub(parse(tsMin)).Seconds())
}

// ---- agent_turns_note_post -------------------------------------------------

var (
	noteIDRe       = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
	notePriorityRe = regexp.MustCompile(`^P[0-6]$`)
	noteSourceRe   = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
)

var noteKeyPatterns = []*regexp.Regexp{
	regexp.MustCompile(`-----BEGIN[A-Z ]*PRIVATE KEY`),
	regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{20,}`),
	regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{20,}`),
	regexp.MustCompile(`\bsk-[A-Za-z0-9]{16,}`),
	regexp.MustCompile(`\bxox[baprs]-[A-Za-z0-9-]{10,}`),
	regexp.MustCompile(`\bAKIA[0-9A-Z]{16}\b`),
	regexp.MustCompile(`\bage1[0-9a-z]{20,}\b`),
	regexp.MustCompile(`\bssh-(rsa|ed25519) AAAA[A-Za-z0-9+/=]{20,}`),
	regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{20,}\.[A-Za-z0-9_-]{20,}\.`),
}

func deepText(v any) string {
	switch t := v.(type) {
	case map[string]any:
		parts := []string{}
		for _, x := range t {
			parts = append(parts, deepText(x))
		}
		return strings.Join(parts, " ")
	case []any:
		parts := []string{}
		for _, x := range t {
			parts = append(parts, deepText(x))
		}
		return strings.Join(parts, " ")
	case []string:
		return strings.Join(t, " ")
	default:
		return fmt.Sprint(v)
	}
}

func noteStrings(v any) ([]string, bool) {
	arr, ok := v.([]any)
	if !ok {
		if xs, ok2 := v.([]string); ok2 {
			return xs, true
		}
		return nil, false
	}
	out := make([]string, 0, len(arr))
	for _, x := range arr {
		s, ok := x.(string)
		if !ok {
			return nil, false
		}
		out = append(out, s)
	}
	return out, true
}

// validateNoteEntry mirrors validateNote in the xs shim (validate.go).
func validateNoteEntry(entry map[string]any) error {
	noteKinds := map[string]bool{"decision": true, "proposal": true, "open": true, "experiment": true, "handoff": true, "reference": true}
	noteStatuses := map[string]bool{"PROPOSED": true, "ACCEPTED": true, "IN FLIGHT": true, "DELIVERED": true, "CLOSED": true, "SUPERSEDED": true, "REJECTED": true, "BLOCKED": true, "OPEN": true}
	refKeys := map[string]bool{"hosts": true, "modules": true, "tasks": true, "docs": true}
	if !noteSourceRe.MatchString(evStr(entry, "source")) {
		return fmt.Errorf("source must be a short agent name")
	}
	if !noteKinds[evStr(entry, "kind")] {
		return fmt.Errorf("kind must be one of decision, proposal, open, experiment, handoff, reference")
	}
	if !noteIDRe.MatchString(evStr(entry, "note")) || len(evStr(entry, "note")) > 100 {
		return fmt.Errorf("note must match [a-z0-9][a-z0-9-]* (max 100)")
	}
	if !noteStatuses[evStr(entry, "status")] {
		return fmt.Errorf("status must be one of PROPOSED, ACCEPTED, IN FLIGHT, DELIVERED, CLOSED, SUPERSEDED, REJECTED, BLOCKED, OPEN")
	}
	for key, max := range map[string]int{"note": 100, "title": 300, "summary": 400} {
		s, ok := entry[key].(string)
		if !ok {
			return fmt.Errorf("%s must be a string", key)
		}
		if strings.TrimSpace(s) == "" {
			return fmt.Errorf("%s must not be empty", key)
		}
		if len([]rune(s)) > max {
			return fmt.Errorf("%s is longer than %d characters", key, max)
		}
	}
	if _, ok := entry["body"].(string); !ok {
		return fmt.Errorf("body must be a string")
	}
	if v, ok := entry["priority"]; ok && v != "" {
		s, _ := v.(string)
		if !notePriorityRe.MatchString(s) {
			return fmt.Errorf("priority must be P0-P6 or empty")
		}
	}
	if v, ok := entry["refs"]; ok {
		refs, ok := v.(map[string]any)
		if !ok {
			return fmt.Errorf("refs must be an object with hosts, modules, tasks and docs")
		}
		for k, raw := range refs {
			if !refKeys[k] {
				return fmt.Errorf("refs has unknown key '%s'", k)
			}
			items, ok := noteStrings(raw)
			if !ok {
				return fmt.Errorf("refs.%s must be a list of strings", k)
			}
			if len(items) > 100 {
				return fmt.Errorf("refs.%s has more than 100 entries", k)
			}
			for _, it := range items {
				if strings.TrimSpace(it) == "" || len(it) > 300 {
					return fmt.Errorf("refs.%s has an empty or over-long entry", k)
				}
			}
		}
	}
	for _, key := range []string{"links", "from", "supersedes"} {
		v, ok := entry[key]
		if !ok {
			continue
		}
		items, ok := noteStrings(v)
		if !ok {
			return fmt.Errorf("%s must be a list of note ids", key)
		}
		if len(items) > 100 {
			return fmt.Errorf("%s has more than 100 entries", key)
		}
		for _, it := range items {
			if !noteIDRe.MatchString(it) || len(it) > 100 {
				return fmt.Errorf("%s entries must match [a-z0-9][a-z0-9-]*", key)
			}
		}
	}
	for _, p := range noteKeyPatterns {
		for key, value := range entry {
			if p.MatchString(deepText(value)) {
				return fmt.Errorf("field '%s' contains key material; refusal", key)
			}
		}
	}
	return nil
}

func (s *Server) toolTurnsNotePost(args json.RawMessage) (any, error) {
	var a struct {
		Note       string      `json:"note"`
		Kind       string      `json:"kind"`
		Title      string      `json:"title"`
		Status     string      `json:"status"`
		Summary    string      `json:"summary"`
		Body       string      `json:"body"`
		Priority   string      `json:"priority"`
		Refs       *refsArg    `json:"refs"`
		Links      flexStrings `json:"links"`
		From       flexStrings `json:"from"`
		Supersedes flexStrings `json:"supersedes"`
		Source     string      `json:"source"`
		DryRun     *bool       `json:"dry_run"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("agent_turns_note_post: %w", err)
	}
	dryRun := true
	if a.DryRun != nil {
		dryRun = *a.DryRun
	}
	entry := map[string]any{
		"id": newUUID(), "ts": s.now().UTC().Format(time.RFC3339),
		"source": strings.TrimSpace(a.Source), "kind": strings.TrimSpace(a.Kind),
		"note": strings.TrimSpace(a.Note), "title": a.Title, "status": strings.TrimSpace(a.Status),
		"summary": a.Summary, "body": a.Body,
	}
	if a.Priority != "" {
		entry["priority"] = strings.TrimSpace(a.Priority)
	}
	if a.Refs != nil {
		refs := map[string]any{}
		if a.Refs.Hosts != nil {
			refs["hosts"] = toAnyStrings(a.Refs.Hosts)
		}
		if a.Refs.Modules != nil {
			refs["modules"] = toAnyStrings(a.Refs.Modules)
		}
		if a.Refs.Tasks != nil {
			refs["tasks"] = toAnyStrings(a.Refs.Tasks)
		}
		if a.Refs.Docs != nil {
			refs["docs"] = toAnyStrings(a.Refs.Docs)
		}
		entry["refs"] = refs
	}
	if len(a.Links) > 0 {
		entry["links"] = toAnyStrings(a.Links)
	}
	if len(a.From) > 0 {
		entry["from"] = toAnyStrings(a.From)
	}
	if len(a.Supersedes) > 0 {
		entry["supersedes"] = toAnyStrings(a.Supersedes)
	}
	if err := validateNoteEntry(entry); err != nil {
		return nil, fmt.Errorf("agent_turns_note_post: %w", err)
	}
	if dryRun {
		return map[string]any{
			"ok": true, "dry_run": true, "would_run": "POST /v1/notes (xs agent.notes)",
			"note": entry, "note_id": entry["note"],
			"note_text": "nothing was appended",
		}, nil
	}
	if s.cfg.AgentTurnsToken == "" {
		return nil, fmt.Errorf("agent_turns_note_post: refused — AGENT_TURNS_TOKEN is not configured on this server")
	}
	ctx, cancel := turnsCtx()
	defer cancel()
	var out map[string]any
	if err := s.turnsClient().send(ctx, "POST", "/v1/notes", entry, &out); err != nil {
		return nil, err
	}
	return map[string]any{"ok": true, "dry_run": false, "operation": "POST /v1/notes", "id": entry["id"], "note": entry["note"], "result": out}, nil
}

type refsArg struct {
	Docs    flexStrings `json:"docs"`
	Hosts   flexStrings `json:"hosts"`
	Modules flexStrings `json:"modules"`
	Tasks   flexStrings `json:"tasks"`
}

func toAnyStrings(xs flexStrings) []any {
	out := make([]any, len(xs))
	for i, x := range xs {
		out[i] = x
	}
	return out
}
