package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ---- shared helpers for the v0.5.0 director plane --------------------------

// flexStrings accepts a JSON string (comma-separated) or an array of strings.
type flexStrings []string

func (f *flexStrings) UnmarshalJSON(b []byte) error {
	t := strings.TrimSpace(string(b))
	if t == "" || t == "null" {
		return nil
	}
	if t[0] == '"' {
		var one string
		if err := json.Unmarshal(b, &one); err != nil {
			return err
		}
		for _, part := range strings.Split(one, ",") {
			if p := strings.TrimSpace(part); p != "" {
				*f = append(*f, p)
			}
		}
		return nil
	}
	var arr []string
	if err := json.Unmarshal(b, &arr); err != nil {
		return fmt.Errorf("expected a string or an array of strings")
	}
	*f = append(*f, arr...)
	return nil
}

func toInt(v any) int {
	switch t := v.(type) {
	case float64:
		return int(t)
	case int:
		return t
	case json.Number:
		i, _ := t.Int64()
		return int(i)
	case string:
		i, _ := strconv.Atoi(t)
		return i
	}
	return 0
}

// stripControls removes CR/LF and other control characters from free text so
// a value can never inject a keystroke or a new nudge line.
func hasControl(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

// ---- pane redaction --------------------------------------------------------

var paneRedactPatterns = []struct {
	re   *regexp.Regexp
	repl string
}{
	{regexp.MustCompile(`(sk|pk|rk)-[A-Za-z0-9_-]{12,}`), "<redacted-key>"},
	{regexp.MustCompile(`gh[pousr]_[A-Za-z0-9]{20,}`), "<redacted-gh>"},
	{regexp.MustCompile(`github_pat_[A-Za-z0-9_]{20,}`), "<redacted-gh>"},
	{regexp.MustCompile(`xox[abprs]-[A-Za-z0-9-]{10,}`), "<redacted-slack>"},
	{regexp.MustCompile(`AKIA[0-9A-Z]{16}`), "<redacted-aws>"},
	{regexp.MustCompile(`eyJ[A-Za-z0-9_-]{16,}\.[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}`), "<redacted-jwt>"},
	{regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----`), "<redacted-private-key>"},
	{regexp.MustCompile(`(?i)\b(bearer|basic)[ 	]+[A-Za-z0-9._~+/=-]{6,}`), "${1} <redacted>"},
	{regexp.MustCompile(`(?i)((authorization|bearer|token|secret|passw(or)?d|api[_-]?key|apikey|credential)[ 	]*[=:][ 	]*)[^ 	"']+`), "${1}<redacted>"},
	{regexp.MustCompile(`\b[0-9a-f]{40,}\b`), "<redacted-hex>"},
	{regexp.MustCompile(`\b[A-Za-z0-9+/]{44,}={0,2}\b`), "<redacted-b64>"},
}

// redactPaneText applies credential redaction (registered secrets + shape
// patterns) to any pane text before it leaves fleet-mcp.
func redactPaneText(s string) string {
	s = redactSecrets(s)
	for _, p := range paneRedactPatterns {
		s = p.re.ReplaceAllString(s, p.repl)
	}
	return s
}

// redactAny walks a decoded JSON value and redacts every string in place.
func redactAny(v any) any {
	switch t := v.(type) {
	case string:
		return redactPaneText(t)
	case []any:
		for i := range t {
			t[i] = redactAny(t[i])
		}
		return t
	case []map[string]any:
		for i := range t {
			for k := range t[i] {
				t[i][k] = redactAny(t[i][k])
			}
		}
		return t
	case map[string]any:
		for k := range t {
			t[k] = redactAny(t[k])
		}
		return t
	}
	return v
}

// ---- tmux + inventory panes ------------------------------------------------

func (s *Server) tmuxTmp() string {
	if s.cfg.TmuxTmpDir != "" {
		return s.cfg.TmuxTmpDir
	}
	return "/run/user/1000"
}

func (s *Server) tmux(args ...string) (string, int, error) {
	return s.cmd(12*time.Second, "", []string{"TMUX_TMPDIR=" + s.tmuxTmp()}, "tmux", args...)
}

type paneDecl struct {
	Session string
	Window  int
	Name    string
	Agent   string
	Host    string
	Absent  bool
}

// paneDecls reads the compiled [panes.windows] roster from inventory.toml.
func (s *Server) paneDecls() (string, []paneDecl, error) {
	doc, _, err := s.inventory()
	if err != nil {
		return "", nil, err
	}
	panes := mapOf(doc, "panes")
	if panes == nil {
		return "", nil, fmt.Errorf("inventory has no [panes] block")
	}
	session := str(panes, "session")
	out := []paneDecl{}
	for _, raw := range listOf(panes, "windows") {
		m, _ := raw.(map[string]any)
		if m == nil {
			continue
		}
		d := paneDecl{
			Session: str(m, "session"),
			Window:  toInt(m["window"]),
			Name:    str(m, "name"),
			Agent:   str(m, "agent"),
			Host:    str(m, "host"),
			Absent:  boolOf(m, "absent"),
		}
		if d.Session == "" {
			d.Session = session
		}
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Window < out[j].Window })
	return session, out, nil
}

// liveWindows maps session:window to the live tmux window name.
func (s *Server) liveWindows() (map[string]string, error) {
	out, code, err := s.tmux("list-windows", "-a", "-F", "#{session_name}:#{window_index}\t#{window_name}")
	if err != nil || code != 0 {
		if err == nil {
			err = fmt.Errorf("tmux exited %d", code)
		}
		return nil, fmt.Errorf("tmux list-windows: %w", err)
	}
	live := map[string]string{}
	for _, ln := range strings.Split(out, "\n") {
		ln = strings.TrimSpace(ln)
		if ln == "" {
			continue
		}
		parts := strings.SplitN(ln, "\t", 2)
		name := ""
		if len(parts) == 2 {
			name = parts[1]
		}
		live[strings.TrimSpace(parts[0])] = name
	}
	return live, nil
}

// resolvePane maps a declared pane name (or session:window) to a live target.
// Remote lanes declare their remote tmux session in inventory but are attached
// in the control tmux session on this host (e.g. controlSession:window), so a
// declared lane resolves against its declared target first and then against
// the control session at the same window index.
func (s *Server) resolvePane(pane string) (target string, decl *paneDecl, valid []string, err error) {
	session, decls, derr := s.paneDecls()
	if derr != nil {
		return "", nil, nil, derr
	}
	for i := range decls {
		valid = append(valid, decls[i].Name)
	}
	live, lerr := s.liveWindows()
	if lerr != nil {
		return "", nil, valid, lerr
	}
	for i := range decls {
		if strings.EqualFold(decls[i].Name, pane) {
			candidates := []string{fmt.Sprintf("%s:%d", decls[i].Session, decls[i].Window)}
			controlTarget := fmt.Sprintf("%s:%d", session, decls[i].Window)
			if session != "" && controlTarget != candidates[0] {
				candidates = append(candidates, controlTarget)
			}
			for _, t := range candidates {
				if _, ok := live[t]; ok {
					return t, &decls[i], valid, nil
				}
			}
			return "", nil, valid, fmt.Errorf("pane %q is declared at %s but no live tmux window answers there or at the control session %s (INVALID_REQUEST); live windows: %s",
				pane, candidates[0], controlTarget, strings.Join(sortedKeys(live), ", "))
		}
	}
	if liveTargetRe.MatchString(pane) {
		if _, ok := live[pane]; ok {
			return pane, nil, valid, nil
		}
	}
	return "", nil, valid, fmt.Errorf("unknown pane %q (INVALID_REQUEST); declared panes: %s; live targets: %s",
		pane, strings.Join(valid, ", "), strings.Join(sortedKeys(live), ", "))
}

var liveTargetRe = regexp.MustCompile(`^[A-Za-z0-9_-]+:[0-9]+$`)

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// ---- backoff state ---------------------------------------------------------

type backoffEntry struct {
	Level int   `json:"level"`
	Last  int64 `json:"last"`
}

func fibAt(n int) int {
	if n <= 1 {
		return 1
	}
	a, b := 1, 2
	for i := 1; i < n; i++ {
		a, b = b, a+b
	}
	return a
}

func (s *Server) backoffState() map[string]backoffEntry {
	out := map[string]backoffEntry{}
	path := s.cfg.PaneBackoffState
	if path == "" {
		return out
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return out
	}
	_ = json.Unmarshal(b, &out)
	return out
}

func backoffStatus(entry backoffEntry, has bool, now time.Time) map[string]any {
	level := 0
	var last int64
	if has {
		level = entry.Level
		last = entry.Last
	}
	wait := 30 * fibAt(level)
	remaining := 0
	if has && last > 0 {
		remaining = wait - int(now.Unix()-last)
	}
	if remaining < 0 {
		remaining = 0
	}
	return map[string]any{
		"level": level, "wait_s": wait, "remaining_s": remaining, "due": remaining == 0,
	}
}

// ---- dispatch eligibility (shared with fleet_agent_dispatch) ---------------

// laneEligible is the ONE dispatch-eligibility rule: a declared lane is
// dispatch-eligible when it is not ABSENT/BUSY/MODAL/DEAD, backoff is due and
// no live in_progress turn on xs belongs to the lane. STALL/SHELL at an empty
// prompt is an idle prompt, not a stall, unless a live claim names the lane.
func laneEligible(state string, backoffDue, claimed bool) bool {
	if backoffDue == false || claimed {
		return false
	}
	switch strings.ToUpper(state) {
	case "IDLE", "NEW", "STALL", "SHELL":
		return true
	}
	return false
}

// turnClaim is one live unresolved turn available for lane attribution.
type turnClaim struct {
	Source  string
	Subject string
	Claims  []string
	TS      string
	Outcome string
}

// fleetPaneTurns hydrates the xs view of fleet_panes directly from the
// agent-turns client (the same GET /v1/events agent_turns_queue reads). It
// removes the dependency on the `os xs` CLI and its XS_TURNS_URL/token env.
// It also returns the raw live claims so callers can attribute a shared-agent
// source to the right lane instead of blindly copying it to every row.
func (s *Server) fleetPaneTurns(now time.Time) (state, meta string, live []map[string]any, claimByAgent, newestByAgent map[string]string, claims []turnClaim) {
	claimByAgent = map[string]string{}
	newestByAgent = map[string]string{}
	live = []map[string]any{}
	claims = []turnClaim{}
	events, _, err := s.fetchTurnEvents(200, "", "")
	if err != nil {
		return "unavailable:no-answer", "", live, claimByAgent, newestByAgent, claims
	}
	seenSubj := map[string]bool{}
	seenAgent := map[string]bool{}
	for _, e := range events {
		src := evStr(e, "source")
		if src != "" && !seenAgent[src] {
			seenAgent[src] = true
			ts := evStr(e, "ts")
			hhmm := ""
			if len(ts) >= 16 {
				hhmm = ts[11:16]
			}
			newestByAgent[src] = strings.TrimSpace(hhmm + " " + evKind(e))
		}
		subj := evStr(e, "subject")
		if seenSubj[subj] {
			continue
		}
		seenSubj[subj] = true
		switch evKind(e) {
		case "in_progress", "blocked", "failed":
		default:
			continue
		}
		ts := evStr(e, "ts")
		age := 0
		if t, perr := time.Parse(time.RFC3339, ts); perr == nil {
			age = int(now.Sub(t).Seconds())
			if age < 0 {
				age = 0
			}
		}
		freshness := "live"
		if age > 45*60 {
			freshness = "stale"
		}
		if src != "" {
			if _, ok := claimByAgent[src]; !ok {
				claimByAgent[src] = subj
			}
		}
		claims = append(claims, turnClaim{Source: src, Subject: subj, Claims: evStrs(e, "claims"), TS: ts, Outcome: evKind(e)})
		live = append(live, map[string]any{
			"ts": ts, "age_s": age, "outcome": evKind(e), "source": src,
			"subject": subj, "rationale": clipText(evStr(e, "rationale"), 60),
			"freshness": freshness,
		})
	}
	meta = fmt.Sprintf("%d live / %d events", len(live), len(events))
	return "ok", meta, live, claimByAgent, newestByAgent, claims
}

// claimMatchesLane scores how well one live turn belongs to a specific lane.
// Shared agent types (two lanes with the same agent on different hosts) must
// not both inherit the same claim: only a positive, unique match attaches it.
func claimMatchesLane(c turnClaim, name, agent, host string) int {
	score := 0
	ln, la, lh := strings.ToLower(name), strings.ToLower(agent), strings.ToLower(host)
	src := strings.ToLower(c.Source)
	if ln != "" && src == ln {
		score += 4
	}
	subj := strings.ToLower(c.Subject)
	if ln != "" && strings.Contains(subj, ln) {
		score += 3
	}
	if la != "" && src == la {
		score += 1
	}
	for _, cl := range c.Claims {
		lcl := strings.ToLower(cl)
		if ln != "" && (lcl == ln || strings.Contains(lcl, "/"+ln) || strings.HasSuffix(lcl, ln)) {
			score += 2
		}
		if lh != "" && strings.Contains(lcl, lh) {
			score += 2
		}
	}
	return score
}

// sharedLaneRow is one roster row participating in shared-agent attribution.
type sharedLaneRow struct {
	index int
	name  string
	agent string
	host  string
}

// assignSharedClaims attributes each live turn from a shared agent type to at
// most one lane. A turn names its lane (subject/claims/pane name) and gets the
// unique highest-scoring row; ties or agent-only matches attach to no row.
func assignSharedClaims(claims []turnClaim, rows []sharedLaneRow) map[int]*turnClaim {
	out := map[int]*turnClaim{}
	for i := range claims {
		c := claims[i]
		best := -1
		bestIdx := -1
		tied := false
		for _, r := range rows {
			if !strings.EqualFold(c.Source, r.name) && !strings.EqualFold(c.Source, r.agent) {
				continue
			}
			sc := claimMatchesLane(c, r.name, r.agent, r.host)
			if sc > best {
				best, bestIdx, tied = sc, r.index, false
			} else if sc == best {
				tied = true
			}
		}
		// score 1 is only the agent-type match: not enough to pick a lane.
		if bestIdx < 0 || tied || best < 2 {
			continue
		}
		if _, taken := out[bestIdx]; taken {
			continue
		}
		cc := c
		out[bestIdx] = &cc
	}
	return out
}

// ---- fleet_panes -----------------------------------------------------------

func (s *Server) toolFleetPanes(args json.RawMessage) (any, error) {
	var a struct {
		Hosts          flexStrings `json:"hosts"`
		LocalOnly      bool        `json:"local_only"`
		IncludeOffline bool        `json:"include_offline"`
		TailLines      int         `json:"tail_lines"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("fleet_panes: %w", err)
	}
	for _, h := range a.Hosts {
		if err := checkText("host", h, 100); err != nil {
			return nil, fmt.Errorf("fleet_panes: %w", err)
		}
	}
	tail := a.TailLines
	if tail <= 0 {
		tail = 6
	}
	if tail > 20 {
		tail = 20
	}
	script := filepath.Join(s.cfg.RepoDir, "scripts", "task", "fleetpane.sh")
	argv := []string{script, "--json", "--no-color"}
	if len(a.Hosts) > 0 {
		argv = append(argv, "--hosts", strings.Join(a.Hosts, ","))
	}
	if a.LocalOnly {
		argv = append(argv, "--local-only")
	}
	if a.IncludeOffline {
		argv = append(argv, "--all")
	}
	argv = append(argv, "--tail", strconv.Itoa(tail))
	env := []string{"TMUX_TMPDIR=" + s.tmuxTmp()}
	out, code, err := s.cmd(50*time.Second, s.cfg.RepoDir, env, "bash", argv...)
	if err != nil && code != 1 {
		return nil, fmt.Errorf("fleet_panes: fleetpane.sh failed (exit %d): %s", code, redactPaneText(truncateStr(err.Error(), 240)))
	}
	var doc map[string]any
	if jerr := json.Unmarshal([]byte(out), &doc); jerr != nil {
		return nil, fmt.Errorf("fleet_panes: fleetpane.sh answered non-JSON (exit %d): %s", code, redactPaneText(truncateStr(out, 240)))
	}
	now := s.now()
	backoff := s.backoffState()
	xsState, xsMeta, xsLive, claimByAgent, newestByAgent, turnClaims := s.fleetPaneTurns(now)
	doc["xs"] = map[string]any{"state": xsState, "meta": xsMeta, "live": xsLive}
	enriched := 0
	_, decls, _ := s.paneDecls()
	declHost := map[string]string{}
	for _, d := range decls {
		if d.Name != "" {
			declHost[strings.ToLower(d.Name)] = d.Host
		}
	}
	roster, _ := doc["roster"].(map[string]any)
	if roster != nil {
		rows, _ := roster["rows"].([]any)
		// Count rows per agent type so a shared source (two lanes running the
		// same agent type) is attributed by lane, never copied to both rows.
		agentRows := map[string]int{}
		for _, raw := range rows {
			if r, _ := raw.(map[string]any); r != nil {
				if ag := strings.ToLower(str(r, "agent")); ag != "" {
					agentRows[ag]++
				}
			}
		}
		sharedRows := []sharedLaneRow{}
		rowHost := func(r map[string]any) string {
			h := str(r, "control")
			if dh := declHost[strings.ToLower(str(r, "name"))]; dh != "" {
				h = dh
			}
			return h
		}
		for i, raw := range rows {
			r, _ := raw.(map[string]any)
			if r == nil {
				continue
			}
			if agentRows[strings.ToLower(str(r, "agent"))] > 1 {
				sharedRows = append(sharedRows, sharedLaneRow{index: i, name: str(r, "name"), agent: str(r, "agent"), host: rowHost(r)})
			}
		}
		sharedClaims := assignSharedClaims(turnClaims, sharedRows)
		for i, raw := range rows {
			row, _ := raw.(map[string]any)
			if row == nil {
				continue
			}
			session := str(row, "session")
			if session == "" {
				for _, d := range decls {
					if d.Name == str(row, "name") {
						session = d.Session
					}
				}
			}
			agent := str(row, "agent")
			claimed := false
			if agent != "" {
				if agentRows[strings.ToLower(agent)] <= 1 {
					if c := claimByAgent[agent]; c != "" {
						row["claim"] = c
						claimed = true
					}
					if n := newestByAgent[agent]; n != "" {
						row["newest"] = n
					}
				} else if tc := sharedClaims[i]; tc != nil {
					row["claim"] = tc.Subject
					claimed = true
					hhmm := ""
					if len(tc.TS) >= 16 {
						hhmm = tc.TS[11:16]
					}
					row["newest"] = strings.TrimSpace(hhmm + " " + tc.Outcome)
				}
			}
			key := session + ":" + str(row, "window")
			be, ok := backoff[key]
			bo := backoffStatus(be, ok, now)
			row["backoff"] = bo
			st := str(row, "state")
			due, _ := bo["due"].(bool)
			row["eligible_for_dispatch"] = laneEligible(st, due, claimed)
			row["claimed_on_xs"] = claimed
			switch strings.ToUpper(st) {
			case "STALL", "SHELL":
				if claimed {
					row["stall_kind"] = "claimed-stall"
				} else {
					row["stall_kind"] = "idle-prompt"
				}
			}
			enriched++
		}
	}
	doc = redactAny(doc).(map[string]any)
	doc["read_only"] = true
	doc["backoff_file"] = s.cfg.PaneBackoffState
	doc["roster_enriched"] = enriched
	doc["tail_lines"] = tail
	return doc, nil
}

// ---- fleet_pane_tail -------------------------------------------------------

const paneTailByteCap = 16 << 10

func (s *Server) toolFleetPaneTail(args json.RawMessage) (any, error) {
	var a struct {
		Pane  string `json:"pane"`
		Lines int    `json:"lines"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("fleet_pane_tail: %w", err)
	}
	pane := strings.TrimSpace(a.Pane)
	if pane == "" || hasControl(pane) {
		return nil, fmt.Errorf("fleet_pane_tail: pane is required (a declared pane name or session:window)")
	}
	lines, _ := clampInt(a.Lines, 50, 200)
	target, decl, valid, err := s.resolvePane(pane)
	if err != nil {
		return nil, fmt.Errorf("fleet_pane_tail: %w", err)
	}
	out, code, cerr := s.tmux("capture-pane", "-p", "-S", "-"+strconv.Itoa(lines), "-t", target)
	if cerr != nil || code != 0 {
		if cerr == nil {
			cerr = fmt.Errorf("tmux exited %d", code)
		}
		return nil, fmt.Errorf("fleet_pane_tail: capture %s failed: %s", target, redactPaneText(truncateStr(cerr.Error(), 200)))
	}
	text := redactPaneText(out)
	truncated := false
	if len(text) > paneTailByteCap {
		cut := paneTailByteCap
		for cut > 0 && (text[cut]&0xC0) == 0x80 {
			cut--
		}
		text = text[:cut]
		truncated = true
	}
	res := map[string]any{
		"ok": true, "pane": pane, "target": target, "lines": lines,
		"text": text, "bytes": len(text), "byte_cap": paneTailByteCap, "truncated": truncated,
		"read_only": true,
	}
	if decl != nil {
		res["declared"] = map[string]any{"name": decl.Name, "agent": decl.Agent, "host": decl.Host, "window": decl.Window}
	}
	res["valid_panes"] = valid
	return res, nil
}
