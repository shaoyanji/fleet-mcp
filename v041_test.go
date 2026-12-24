package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

// ---- v0.4.1 regression tests ---------------------------------------------

func TestWakeAuditTurnLogsWakeAction(t *testing.T) {
	var got map[string]any
	fake := newFake(t, map[string]func(w http.ResponseWriter, r *http.Request){
		"POST /v1/events": func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewDecoder(r.Body).Decode(&got)
			jsonOK(w, map[string]any{"ok": true, "id": "x"})
		},
	})
	s := powerServer(t)
	s.cfg.AgentTurnsURL = fake.srv.URL
	s.cfg.PowerAuditTurns = true
	s.probe = func(host string) (bool, string) { return false, "" }
	s.relay = func(ctx context.Context, cmd, host string) (string, error) {
		return `{"ok":true,"sent":4}`, nil
	}
	s.cfg.PowerEnabled = true
	out, isErr, msg := callTool(t, s, "fleet_wake", map[string]any{"host": "eisen", "dry_run": false})
	if isErr {
		t.Fatalf("fleet_wake: %s", msg)
	}
	if got == nil {
		t.Fatalf("no audit turn was posted; out=%v", out)
	}
	action := fmt.Sprint(got["action"])
	if !strings.Contains(action, "fleet_wake") || strings.Contains(action, "fleet_shutdown") {
		t.Errorf("audit turn action = %q, want fleet_wake (never fleet_shutdown)", action)
	}
}

func TestAuditLoggedFalseOnWriteFailure(t *testing.T) {
	s := powerServer(t)
	// a regular file where a directory is expected makes appending impossible
	blocker := filepath.Join(t.TempDir(), "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	s.cfg.PowerAuditLog = filepath.Join(blocker, "audit.jsonl")
	s.probe = func(host string) (bool, string) { return false, "" }
	s.relay = func(ctx context.Context, cmd, host string) (string, error) {
		return `{"ok":true,"sent":4}`, nil
	}
	s.cfg.PowerEnabled = true
	out, isErr, msg := callTool(t, s, "fleet_wake", map[string]any{"host": "eisen", "dry_run": false})
	if isErr {
		t.Fatalf("fleet_wake: %s", msg)
	}
	audit, _ := out["audit"].(map[string]any)
	if audit == nil || audit["logged"] != false {
		t.Errorf("audit.logged = %v, want false", audit)
	}
}

func TestShutdownGuardsNonJSONRedactsAndBounds(t *testing.T) {
	registerSecret("super-secret-value-1234")
	s := powerServer(t)
	s.probe = func(host string) (bool, string) { return true, "100.0.0.1" }
	s.relay = func(ctx context.Context, cmd, host string) (string, error) {
		return "<html>proxy error token=super-secret-value-1234 " + strings.Repeat("A", 600) + "</html>", nil
	}
	out, isErr, msg := callTool(t, s, "fleet_shutdown", map[string]any{"host": "eisen"})
	if isErr {
		t.Fatalf("dry run: %s", msg)
	}
	ge := str(out, "guards_error")
	if ge == "" || strings.Contains(ge, "<nil>") {
		t.Errorf("guards_error must be a real error: %q", ge)
	}
	if strings.Contains(ge, "super-secret-value-1234") || !strings.Contains(ge, "<redacted>") {
		t.Errorf("guards_error leaked the credential: %q", ge)
	}
	if len(ge) > 240 {
		t.Errorf("guards_error is %d chars, want <= 240", len(ge))
	}
	if out["guards_checked"] != false || out["would_refuse"] != true {
		t.Errorf("non-JSON guards must fail closed: %v", out)
	}
	if _, isErr, msg := callTool(t, s, "fleet_shutdown", map[string]any{"host": "eisen", "dry_run": false, "confirm": "eisen"}); !isErr {
		t.Errorf("execute with non-JSON guards must refuse")
	} else if strings.Contains(msg, "super-secret-value-1234") || strings.Contains(msg, "<nil>") {
		t.Errorf("refusal leaked or nil-formatted: %q", msg)
	}
}

func TestNixconfigSearchSkipsTailSopsAndOtherFiles(t *testing.T) {
	s := testServer(t)
	dir := writeRepo(t)
	s.cfg.RepoDir = dir
	// > 8 KiB SOPS file whose metadata block sits at the BOTTOM
	big := strings.Repeat("needle filler line\n", 500) + "secret: ENC[AES256_GCM,data:abc]\nsops:\n  version: 3.9.4\n"
	if len(big) <= 8192 {
		t.Fatalf("fixture too small: %d", len(big))
	}
	if err := os.WriteFile(filepath.Join(dir, "big-sops.yaml"), []byte(big), 0o644); err != nil {
		t.Fatal(err)
	}
	// file with an AES ciphertext value near the top
	if err := os.WriteFile(filepath.Join(dir, "age-value.yaml"),
		[]byte("needle: ENC[AES256_GCM,data:zzz]\n"+strings.Repeat("pad\n", 2000)), 0o644); err != nil {
		t.Fatal(err)
	}
	// >100 plain files so the walk covers many descriptors
	for i := 0; i < 120; i++ {
		p := filepath.Join(dir, "docs", fmt.Sprintf("f%03d.md", i))
		if err := os.WriteFile(p, []byte("needle plain\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	fdsBefore := countFDs()
	out, isErr, msg := callTool(t, s, "nixconfig_read", map[string]any{"mode": "search", "query": "needle", "limit": 50})
	if isErr {
		t.Fatalf("search: %s", msg)
	}
	for _, h := range out["hits"].([]any) {
		hm := h.(map[string]any)
		path := str(hm, "path")
		if path == "big-sops.yaml" || path == "age-value.yaml" {
			t.Errorf("search returned an encrypted file: %s", path)
		}
	}
	if out["count"].(float64) < 50 {
		t.Errorf("search count = %v, want the plain hits capped at limit", out["count"])
	}
	if fdsAfter := countFDs(); fdsAfter > fdsBefore+8 {
		t.Errorf("search leaked file descriptors: before %d, after %d", fdsBefore, fdsAfter)
	}
}

func countFDs() int {
	ents, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return 0
	}
	return len(ents)
}

func TestNixconfigReadTruncatesOnRuneBoundary(t *testing.T) {
	s := testServer(t)
	dir := writeRepo(t)
	s.cfg.RepoDir = dir
	// one long line of 2-byte runes, larger than the 16 KiB cap
	line := strings.Repeat("é", 12000)
	if err := os.WriteFile(filepath.Join(dir, "docs", "long.txt"), []byte(line+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, isErr, msg := callTool(t, s, "nixconfig_read", map[string]any{"path": "docs/long.txt", "max_lines": 1})
	if isErr {
		t.Fatalf("read: %s", msg)
	}
	if out["truncated"] != true {
		t.Errorf("expected truncated=true: %v", out["truncated"])
	}
	lines := out["lines"].([]any)
	if len(lines) != 1 {
		t.Fatalf("lines = %d", len(lines))
	}
	txt := str(lines[0].(map[string]any), "text")
	if !utf8.ValidString(txt) {
		t.Errorf("truncated line is not valid UTF-8")
	}
	if len(txt) > readByteCap {
		t.Errorf("line is %d bytes, above the cap", len(txt))
	}
}

func TestSentinelBadSettingUnitsNullAndEmpty(t *testing.T) {
	frieren := newFake(t, map[string]func(w http.ResponseWriter, r *http.Request){
		"GET /sentinel/status.json": func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(`{"schema":1,"ts":"2026-12-24T00:33:49Z","host":"frieren","state":"ok","reasons":[],"unit_observer":"none","failed_units":null,"jobs":{},"peers":{}}`))
		},
	})
	delphi := newFake(t, map[string]func(w http.ResponseWriter, r *http.Request){
		"GET /status.json": func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(`{"schema":1,"ts":"2026-12-24T00:30:12Z","host":"delphi","state":"ok","reasons":[],"unit_observer":"systemd","failed_units":[],"bad_setting_units":[],"jobs":{},"peers":{}}`))
		},
	})
	s := serverWith(t, "", "", "", "", "")
	s.cfg.SentinelURL = frieren.srv.URL + "/sentinel/status.json"
	s.cfg.SentinelLocalURL = delphi.srv.URL + "/status.json"
	out, isErr, msg := callTool(t, s, "fleet_sentinel", map[string]any{"include_gatus": false})
	if isErr {
		t.Fatalf("fleet_sentinel: %s", msg)
	}
	raw, _ := json.Marshal(out)
	js := string(raw)
	hosts := out["hosts"].(map[string]any)
	fh, _ := json.Marshal(hosts["frieren"])
	dh, _ := json.Marshal(hosts["delphi"])
	if !strings.Contains(string(fh), `"bad_setting_units":null`) {
		t.Errorf("frieren missing bad_setting_units must stay null: %s", string(fh))
	}
	if !strings.Contains(string(dh), `"bad_setting_units":[]`) {
		t.Errorf("delphi explicit [] bad_setting_units lost: %s", string(dh))
	}
	if !strings.Contains(string(fh), `"failed_units":null`) || !strings.Contains(js, `"failed_units":[]`) {
		t.Errorf("failed_units null/[] conflated")
	}
}

func TestFleetHostMalformedInventoryEntryNoPanic(t *testing.T) {
	s := powerServer(t)
	hosts := s.invFixture["hosts"].(map[string]any)
	hosts["broken"] = "not a table"
	// fleet_host must return a clean error, not panic
	if _, isErr, msg := callTool(t, s, "fleet_host", map[string]any{"name": "broken"}); !isErr || !strings.Contains(msg, "not a table") {
		t.Errorf("fleet_host malformed entry: isErr=%v msg=%q", isErr, msg)
	}
	// fleet_hosts must skip it without panicking
	if _, isErr, msg := callTool(t, s, "fleet_hosts", map[string]any{}); isErr {
		t.Errorf("fleet_hosts panicked or failed: %s", msg)
	}
}

func TestBodyOver1MiBRejectedCleanly(t *testing.T) {
	s := testServer(t)
	big := `{"jsonrpc":"2.0","id":1,"method":"ping","params":"` + strings.Repeat("x", 1<<20) + `"}`
	req := httptest.NewRequest("POST", "/", strings.NewReader(big))
	req.RemoteAddr = "203.0.113.9:5000"
	req.Header.Set("Authorization", "Bearer s3cret-token")
	w := httptest.NewRecorder()
	newMux(s).ServeHTTP(w, req)
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("status = %d, want 413", w.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("body is not JSON: %v", err)
	}
	e, _ := body["error"].(map[string]any)
	if e == nil || !strings.Contains(fmt.Sprint(e["message"]), "1 MiB") {
		t.Errorf("error = %v", body["error"])
	}
}

func TestInitializeInstructionsDescribeFamiliesAndVersion(t *testing.T) {
	s := testServer(t)
	res, rerr := s.handle("initialize", json.RawMessage(`{"protocolVersion":"2025-06-18"}`))
	if rerr != nil {
		t.Fatal(rerr)
	}
	ins := res.(map[string]any)["instructions"].(string)
	for _, want := range []string{"version", "mail_atlas_", "appflow_", "agent_turns_", "fleet_sentinel", "fleet_wake", "tools/list"} {
		if !strings.Contains(ins, want) {
			t.Errorf("instructions missing %q", want)
		}
	}
}
