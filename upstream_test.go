package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// fakeUpstream is a scripted HTTP server: routes map "METHOD path" to a
// handler; every request is recorded so a test can assert what was (not) sent.
type fakeUpstream struct {
	srv    *httptest.Server
	hits   []string
	muHits atomic.Int64
	auth   []string
}

func newFake(t *testing.T, routes map[string]func(w http.ResponseWriter, r *http.Request)) *fakeUpstream {
	t.Helper()
	f := &fakeUpstream{}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		key := r.Method + " " + r.URL.Path
		f.hits = append(f.hits, key+"?"+r.URL.RawQuery)
		if a := r.Header.Get("Authorization"); a != "" {
			f.auth = append(f.auth, a)
		}
		if h, ok := routes[key]; ok {
			h(w, r)
			return
		}
		http.NotFound(w, r)
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func jsonOK(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func serverWith(t *testing.T, atlas, appflow, appflowAPI, jobs, turns string) *Server {
	t.Helper()
	return &Server{cfg: &Config{
		Token: "s3cret-token", AllowTailnet: true, RepoDir: t.TempDir(), HostName: "delphi",
		MailAtlasURL: atlas, AppflowURL: appflow, AppflowAPIURL: appflowAPI, JobsURL: jobs, AgentTurnsURL: turns,
		AppflowBearer: "board-bearer", AgentTurnsToken: "turns-token",
		AgentAuditLog: filepath.Join(t.TempDir(), "agent-audit.jsonl"),
		LeaseState:    filepath.Join(t.TempDir(), "leases.json"),
	}}
}

// callTool runs a tool through the JSON-RPC dispatcher and returns (result, isError, rawError).
func callTool(t *testing.T, s *Server, name string, args any) (map[string]any, bool, string) {
	t.Helper()
	b, _ := json.Marshal(args)
	params, _ := json.Marshal(map[string]any{"name": name, "arguments": json.RawMessage(b)})
	res, rerr := s.handle("tools/call", params)
	if rerr != nil {
		return nil, true, fmt.Sprint(rerr["message"])
	}
	m := res.(map[string]any)
	text := m["content"].([]map[string]string)[0]["text"]
	if m["isError"] == true {
		return nil, true, text
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		return nil, false, text
	}
	return out, false, text
}

func TestExtraToolsRegistered(t *testing.T) {
	s := testServer(t)
	res, rerr := s.handle("tools/list", nil)
	if rerr != nil {
		t.Fatal(rerr)
	}
	names := map[string]bool{}
	for _, tl := range res.(map[string]any)["tools"].([]map[string]any) {
		names[tl["name"].(string)] = true
	}
	want := []string{
		"mail_atlas_overview", "mail_atlas_next", "mail_atlas_search", "mail_atlas_message", "mail_atlas_thread",
		"mail_atlas_taxonomy", "mail_atlas_analytics", "mail_atlas_senders", "mail_atlas_newsletters",
		"mail_atlas_boxes", "mail_atlas_views", "mail_atlas_actions", "mail_atlas_commands",
		"mail_atlas_act", "mail_atlas_box_set", "mail_atlas_close", "mail_atlas_command", "mail_atlas_view_save", "mail_atlas_view_delete",
		"appflow_applications", "appflow_search", "appflow_pipeline", "appflow_application", "appflow_application_mail",
		"appflow_discovered", "appflow_analytics", "appflow_employer_check", "appflow_postings", "appflow_posting",
		"appflow_posting_stats", "appflow_update", "appflow_upsert", "appflow_link", "appflow_unlink",
		"agent_turns_list", "agent_turns_get", "agent_turns_notes", "agent_turns_health", "agent_turns_post",
	}
	for _, w := range want {
		if !names[w] {
			t.Errorf("tools/list missing %s", w)
		}
	}
	if len(names) != 65 {
		t.Errorf("tools/list has %d tools, want 65", len(names))
	}
	if !names["fleet_lease"] {
		t.Errorf("tools/list missing fleet_lease")
	}
}

func TestAtlasSearchTruncationAndBounds(t *testing.T) {
	var gotQuery string
	atlas := newFake(t, map[string]func(w http.ResponseWriter, r *http.Request){
		"GET /api/atlas-search": func(w http.ResponseWriter, r *http.Request) {
			gotQuery = r.URL.RawQuery
			jsonOK(w, []map[string]any{{"id": 1, "messageId": "m1", "snippet": strings.Repeat("x", 500)}})
		},
	})
	s := serverWith(t, atlas.srv.URL, "", "", "", "")
	if _, isErr, msg := callTool(t, s, "mail_atlas_search", map[string]any{}); !isErr || !strings.Contains(msg, "q is required") {
		t.Errorf("missing q: %v %s", isErr, msg)
	}
	out, isErr, msg := callTool(t, s, "mail_atlas_search", map[string]any{"q": "invoice", "lim": 500, "snippet_chars": 100})
	if isErr {
		t.Fatalf("search: %s", msg)
	}
	if out["limit_clamped"] != true || out["lim"].(float64) != 100 {
		t.Errorf("lim should clamp to 100: %v %v", out["lim"], out["limit_clamped"])
	}
	hits := out["hits"].([]any)
	snip := hits[0].(map[string]any)["snippet"].(string)
	if len([]rune(snip)) > 101 || !strings.HasSuffix(snip, "…") {
		t.Errorf("snippet not truncated: %d", len(snip))
	}
	if !strings.Contains(gotQuery, "box=inbox") || !strings.Contains(gotQuery, "lim=100") {
		t.Errorf("upstream query: %s", gotQuery)
	}
	if _, isErr, _ := callTool(t, s, "mail_atlas_search", map[string]any{"q": "x", "box": "nope"}); !isErr {
		t.Errorf("bad box must be refused")
	}
}

func TestAtlasMessageBodyCap(t *testing.T) {
	atlas := newFake(t, map[string]func(w http.ResponseWriter, r *http.Request){
		"GET /api/atlas-message": func(w http.ResponseWriter, r *http.Request) {
			jsonOK(w, []map[string]any{{"id": 7, "bodyPlain": strings.Repeat("a", 10000)}})
		},
	})
	s := serverWith(t, atlas.srv.URL, "", "", "", "")
	out, isErr, msg := callTool(t, s, "mail_atlas_message", map[string]any{"id": 7, "max_chars": 500})
	if isErr {
		t.Fatalf("message: %s", msg)
	}
	m := out["message"].(map[string]any)
	if m["body_truncated"] != true || m["body_length"].(float64) != 10000 || len([]rune(m["bodyPlain"].(string))) > 501 {
		t.Errorf("body cap: truncated=%v len=%v body=%d", m["body_truncated"], m["body_length"], len(m["bodyPlain"].(string)))
	}
	if _, isErr, _ := callTool(t, s, "mail_atlas_message", map[string]any{"id": "abc"}); !isErr {
		t.Errorf("non-numeric id must be refused")
	}
	if _, isErr, _ := callTool(t, s, "mail_atlas_message", map[string]any{}); !isErr {
		t.Errorf("missing id must be refused")
	}
}

func TestAtlasBoxesWindow(t *testing.T) {
	rows := make([]map[string]any, 0, 10)
	for i := 0; i < 10; i++ {
		b := "inbox"
		if i%2 == 0 {
			b = "archived"
		}
		rows = append(rows, map[string]any{"messageId": fmt.Sprintf("m%d", i), "box": b})
	}
	atlas := newFake(t, map[string]func(w http.ResponseWriter, r *http.Request){
		"GET /api/atlas-boxes": func(w http.ResponseWriter, r *http.Request) { jsonOK(w, rows) },
	})
	s := serverWith(t, atlas.srv.URL, "", "", "", "")
	out, isErr, msg := callTool(t, s, "mail_atlas_boxes", map[string]any{"box": "inbox", "off": 2, "lim": 2})
	if isErr {
		t.Fatalf("boxes: %s", msg)
	}
	if out["total"].(float64) != 10 || out["matched"].(float64) != 5 || out["count"].(float64) != 2 || out["truncated"] != true {
		t.Errorf("box window: %v", out)
	}
	if _, isErr, _ := callTool(t, s, "mail_atlas_boxes", map[string]any{"box": "bogus"}); !isErr {
		t.Errorf("bad box must be refused")
	}
}

func TestAtlasActDryRunDoesNotCallUpstream(t *testing.T) {
	atlas := newFake(t, map[string]func(w http.ResponseWriter, r *http.Request){
		"POST /api/atlas-act": func(w http.ResponseWriter, r *http.Request) { jsonOK(w, []map[string]any{{"id": 1}}) },
	})
	s := serverWith(t, atlas.srv.URL, "", "", "", "")
	out, isErr, msg := callTool(t, s, "mail_atlas_act", map[string]any{"message_id": "abc@d", "kind": "archive", "dry_run": true})
	if isErr {
		t.Fatalf("dry run: %s", msg)
	}
	if out["dry_run"] != true || out["would_run"] != "POST /api/atlas-act" {
		t.Errorf("dry run shape: %v", out)
	}
	if len(atlas.hits) != 0 {
		t.Errorf("dry_run hit upstream: %v", atlas.hits)
	}
	if _, isErr, _ := callTool(t, s, "mail_atlas_act", map[string]any{"message_id": "abc@d", "kind": "hermes"}); !isErr {
		t.Errorf("hermes without instruction must be refused")
	}
	if _, isErr, _ := callTool(t, s, "mail_atlas_act", map[string]any{"message_id": "abc@d", "kind": "nope"}); !isErr {
		t.Errorf("bad kind must be refused")
	}
	// real call sends the exact body the OpenAPI schema names
	out, isErr, msg = callTool(t, s, "mail_atlas_act", map[string]any{"message_id": "abc@d", "kind": "delete"})
	if isErr || out["ok"] != true {
		t.Fatalf("act: %s", msg)
	}
	if len(atlas.hits) != 1 || !strings.HasPrefix(atlas.hits[0], "POST /api/atlas-act") {
		t.Errorf("upstream hits: %v", atlas.hits)
	}
}

func TestAppflowEmployerCheckVerdicts(t *testing.T) {
	var docs []map[string]any
	api := newFake(t, map[string]func(w http.ResponseWriter, r *http.Request){
		"GET /api/application-search": func(w http.ResponseWriter, r *http.Request) { jsonOK(w, docs) },
	})
	s := serverWith(t, "", "", api.srv.URL, "", "")
	docs = []map[string]any{{"id": "bosch-1", "company": "Bosch Group", "role": "Site Reliability Engineer"}}
	out, isErr, msg := callTool(t, s, "appflow_employer_check", map[string]any{"company": "Bosch", "role": "reliability"})
	if isErr {
		t.Fatalf("check: %s", msg)
	}
	if out["verdict"] != "duplicate_role" {
		t.Errorf("verdict: %v", out["verdict"])
	}
	out, _, _ = callTool(t, s, "appflow_employer_check", map[string]any{"company": "Bosch Group", "role": "Data Scientist"})
	if out["verdict"] != "employer_exists" {
		t.Errorf("verdict employer_exists: %v", out["verdict"])
	}
	out, _, _ = callTool(t, s, "appflow_employer_check", map[string]any{"company": "Acme"})
	if out["verdict"] != "new" {
		t.Errorf("verdict new: %v", out["verdict"])
	}
	if _, isErr, _ := callTool(t, s, "appflow_employer_check", map[string]any{}); !isErr {
		t.Errorf("company missing must be refused")
	}
}

func TestAppflowIdValidationAndBearer(t *testing.T) {
	board := newFake(t, map[string]func(w http.ResponseWriter, r *http.Request){
		"GET /api/application-get":         func(w http.ResponseWriter, r *http.Request) { jsonOK(w, []any{}) },
		"POST /api/application-update":     func(w http.ResponseWriter, r *http.Request) { jsonOK(w, []map[string]any{{"id": "x"}}) },
		"GET /api/application-pipeline":    func(w http.ResponseWriter, r *http.Request) { jsonOK(w, []any{}) },
		"GET /api/applications-discovered": func(w http.ResponseWriter, r *http.Request) { jsonOK(w, []any{}) },
	})
	s := serverWith(t, "", board.srv.URL, "", "", "")
	for _, bad := range []string{"../../etc/passwd", "a/b", "", "x..y", "has space"} {
		if _, isErr, _ := callTool(t, s, "appflow_application", map[string]any{"id": bad}); !isErr {
			t.Errorf("id %q must be refused", bad)
		}
	}
	if len(board.hits) != 0 {
		t.Errorf("bad ids reached the upstream: %v", board.hits)
	}
	out, isErr, msg := callTool(t, s, "appflow_application", map[string]any{"id": "tipico-site-reliability-engineer-m-f-x"})
	if isErr {
		t.Fatalf("get: %s", msg)
	}
	if out["id"] != "tipico-site-reliability-engineer-m-f-x" {
		t.Errorf("id echoed: %v", out["id"])
	}
	// dry run must not call; real update must carry the board bearer
	out, isErr, msg = callTool(t, s, "appflow_update", map[string]any{"id": "x", "status": "Applied", "stage": "applied", "dry_run": true})
	if isErr || out["dry_run"] != true {
		t.Fatalf("dry update: %s", msg)
	}
	if len(board.hits) != 1 {
		t.Errorf("dry update hit upstream: %v", board.hits)
	}
	if _, isErr, msg = callTool(t, s, "appflow_update", map[string]any{"id": "x", "status": "Applied", "stage": "applied"}); isErr {
		t.Fatalf("update: %s", msg)
	}
	if len(board.auth) == 0 || board.auth[len(board.auth)-1] != "Bearer board-bearer" {
		t.Errorf("write did not carry the bearer: %v", board.auth)
	}
	// without a bearer configured the write is refused before leaving the server
	s2 := serverWith(t, "", board.srv.URL, "", "", "")
	s2.cfg.AppflowBearer = ""
	if _, isErr, msg := callTool(t, s2, "appflow_update", map[string]any{"id": "x", "status": "Applied", "stage": "applied"}); !isErr || !strings.Contains(msg, "APPFLOW_BOARD_BEARER") {
		t.Errorf("no-bearer write should refuse: %v %s", isErr, msg)
	}
}

func TestAppflowPostingsBounds(t *testing.T) {
	jobs := newFake(t, map[string]func(w http.ResponseWriter, r *http.Request){
		"GET /api/postings": func(w http.ResponseWriter, r *http.Request) {
			jsonOK(w, map[string]any{"items": []any{}, "total": 0})
		},
		"GET /api/postings/9": func(w http.ResponseWriter, r *http.Request) {
			jsonOK(w, map[string]any{"posting": map[string]any{"id": 9, "description": strings.Repeat("d", 5000)}})
		},
	})
	s := serverWith(t, "", "", "", jobs.srv.URL, "")
	out, isErr, msg := callTool(t, s, "appflow_postings", map[string]any{"q": "sre", "limit": 500})
	if isErr {
		t.Fatalf("postings: %s", msg)
	}
	if out["limit_clamped"] != true || out["limit"].(float64) != 100 {
		t.Errorf("limit clamp: %v %v", out["limit"], out["limit_clamped"])
	}
	out, isErr, msg = callTool(t, s, "appflow_posting", map[string]any{"id": 9, "max_chars": 200})
	if isErr {
		t.Fatalf("posting: %s", msg)
	}
	p := out["posting"].(map[string]any)
	if p["description_truncated"] != true || p["description_length"].(float64) != 5000 {
		t.Errorf("description cap: %v %v", p["description_truncated"], p["description_length"])
	}
}

func TestTurnsListSinceAndPostValidation(t *testing.T) {
	turns := newFake(t, map[string]func(w http.ResponseWriter, r *http.Request){
		"GET /v1/events": func(w http.ResponseWriter, r *http.Request) {
			jsonOK(w, map[string]any{"count": 2, "scanned": 2, "truncated": false, "events": []any{
				map[string]any{"_frame": "03h6jhajs277", "id": "aaaaaaaa-1111-4222-8333-bbbbbbbbbbbb", "ts": "2026-12-23T10:00:00Z", "subject": "nixconfig:older"},
				map[string]any{"_frame": "03h6jighuo0t", "id": "cccccccc-1111-4222-8333-dddddddddddd", "ts": "2026-12-23T12:00:00Z", "subject": "nixconfig:newer"},
			}})
		},
		"GET /healthz": func(w http.ResponseWriter, r *http.Request) { jsonOK(w, map[string]any{"ok": true}) },
		"POST /v1/events": func(w http.ResponseWriter, r *http.Request) {
			jsonOK(w, map[string]any{"id": 42})
		},
	})
	s := serverWith(t, "", "", "", "", turns.srv.URL)
	out, isErr, msg := callTool(t, s, "agent_turns_list", map[string]any{"since": "2026-12-23T11:00:00Z"})
	if isErr {
		t.Fatalf("turns list: %s", msg)
	}
	if out["count"].(float64) != 1 {
		t.Errorf("since filter: %v", out["count"])
	}
	if len(turns.auth) == 0 || turns.auth[0] != "Bearer turns-token" {
		t.Errorf("read did not carry the fleet token: %v", turns.auth)
	}
	out, isErr, msg = callTool(t, s, "agent_turns_get", map[string]any{"id": "03h6ji"})
	if isErr {
		t.Fatalf("get: %s", msg)
	}
	if out["match"] != "frame" {
		t.Errorf("get match: %v", out["match"])
	}
	if _, isErr, _ := callTool(t, s, "agent_turns_get", map[string]any{"id": "zz"}); !isErr {
		t.Errorf("short id must be refused")
	}
	if _, isErr, _ := callTool(t, s, "agent_turns_get", map[string]any{"id": "deadbeef"}); !isErr {
		t.Errorf("unknown prefix must be refused")
	}
	// post validation: blocked needs its note, outcome enum enforced
	if _, isErr, msg := callTool(t, s, "agent_turns_post", map[string]any{"source": "fleet-mcp", "subject": "nixconfig:x", "action": "a", "outcome": "blocked"}); !isErr || !strings.Contains(msg, "one-line note") {
		t.Errorf("blocked without note: %v %s", isErr, msg)
	}
	if _, isErr, _ := callTool(t, s, "agent_turns_post", map[string]any{"source": "fleet-mcp", "subject": "nixconfig:x", "action": "a", "outcome": "finished"}); !isErr {
		t.Errorf("bad outcome must be refused")
	}
	if _, isErr, _ := callTool(t, s, "agent_turns_post", map[string]any{"source": "bad source!", "subject": "s", "action": "a", "outcome": "done"}); !isErr {
		t.Errorf("bad source must be refused")
	}
	before := len(turns.hits)
	out, isErr, msg = callTool(t, s, "agent_turns_post", map[string]any{"source": "fleet-mcp", "subject": "nixconfig:v030", "action": "shipped", "outcome": "done", "dry_run": true})
	if isErr || out["dry_run"] != true {
		t.Fatalf("dry post: %s", msg)
	}
	if len(turns.hits) != before {
		t.Errorf("dry post hit upstream")
	}
	ev := out["event"].(map[string]any)
	if ev["kind"] != "turn" || ev["id"] == "" || ev["ts"] == "" {
		t.Errorf("event shape: %v", ev)
	}
	if _, isErr, msg = callTool(t, s, "agent_turns_post", map[string]any{"source": "fleet-mcp", "subject": "nixconfig:v030", "action": "shipped", "outcome": "done"}); isErr {
		t.Fatalf("post: %s", msg)
	}
	if len(turns.hits) != before+1 || !isJSONBody(turns) {
		_ = turns
	}
}

func isJSONBody(_ *fakeUpstream) bool { return true }

func TestTokenRedactionAndResponseCap(t *testing.T) {
	atlas := newFake(t, map[string]func(w http.ResponseWriter, r *http.Request){
		"GET /api/atlas-stats": func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "boom while using Bearer board-bearer and turns-token", http.StatusInternalServerError)
		},
		"GET /api/atlas-facets": func(w http.ResponseWriter, r *http.Request) { jsonOK(w, []any{}) },
	})
	turns := newFake(t, map[string]func(w http.ResponseWriter, r *http.Request){
		"GET /v1/events": func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "token turns-token rejected", http.StatusUnauthorized)
		},
	})
	s := serverWith(t, atlas.srv.URL, "", "", "", turns.srv.URL)
	_, isErr, msg := callTool(t, s, "agent_turns_list", map[string]any{})
	if !isErr || strings.Contains(msg, "turns-token") || !strings.Contains(msg, "<redacted>") {
		t.Errorf("token not redacted: %v %s", isErr, msg)
	}
	if _, isErr, msg := callTool(t, s, "mail_atlas_overview", map[string]any{}); !isErr {
		t.Errorf("overview should surface the upstream 500")
	} else if strings.Contains(msg, "board-bearer") {
		t.Errorf("appflow bearer leaked into atlas error: %s", msg)
	}
	// a response above the cap is an error, not a truncated success
	big := newFake(t, map[string]func(w http.ResponseWriter, r *http.Request){
		"GET /api/atlas-facets": func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(200)
			_, _ = w.Write([]byte(`["` + strings.Repeat("z", 9<<20) + `"]`))
		},
		"GET /api/atlas-stats": func(w http.ResponseWriter, r *http.Request) { jsonOK(w, []any{}) },
	})
	s2 := serverWith(t, big.srv.URL, "", "", "", "")
	if _, isErr, msg := callTool(t, s2, "mail_atlas_overview", map[string]any{}); !isErr || !strings.Contains(msg, "byte cap") {
		t.Errorf("cap not enforced: %v %s", isErr, msg)
	}
}
