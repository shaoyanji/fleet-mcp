package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func testServer(t *testing.T) *Server {
	t.Helper()
	return &Server{cfg: &Config{Token: "s3cret-token", AllowTailnet: true, RepoDir: t.TempDir(), HostName: "control"}}
}

func doReq(s *Server, method, path string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	req.RemoteAddr = "203.0.113.9:5000"
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	newMux(s).ServeHTTP(w, req)
	return w
}

func TestAuthRequiresTokenOrTailnet(t *testing.T) {
	s := testServer(t)
	cases := []struct {
		name    string
		remote  string
		headers map[string]string
		path    string
		want    int
	}{
		{"public without token", "203.0.113.9:5000", nil, "/", http.StatusUnauthorized},
		{"bearer token", "203.0.113.9:5000", map[string]string{"Authorization": "Bearer s3cret-token"}, "/", http.StatusOK},
		{"x-fleet-token", "203.0.113.9:5000", map[string]string{"X-Fleet-Token": "s3cret-token"}, "/", http.StatusOK},
		{"query token", "203.0.113.9:5000", nil, "/?token=s3cret-token", http.StatusOK},
		{"wrong token", "203.0.113.9:5000", map[string]string{"Authorization": "Bearer nope"}, "/", http.StatusUnauthorized},
		{"tailnet peer", "100.110.93.14:5000", nil, "/", http.StatusOK},
		{"tailnet via serve xff", "127.0.0.1:5000", map[string]string{"X-Forwarded-For": "100.110.93.14"}, "/", http.StatusOK},
		{"cloudflare is public even from loopback", "127.0.0.1:5000", map[string]string{"CF-Connecting-IP": "203.0.113.9"}, "/", http.StatusUnauthorized},
		{"spoofed xff through cloudflare is not tailnet", "127.0.0.1:5000", map[string]string{"CF-Connecting-IP": "203.0.113.9", "X-Forwarded-For": "100.64.0.1"}, "/", http.StatusUnauthorized},
	}
	for _, c := range cases {
		req := httptest.NewRequest("GET", c.path, nil)
		req.RemoteAddr = c.remote
		for k, v := range c.headers {
			req.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		newMux(s).ServeHTTP(w, req)
		if w.Code != c.want {
			t.Errorf("%s: status %d, want %d", c.name, w.Code, c.want)
		}
	}
}

func TestAuthReportedOnInfo(t *testing.T) {
	s := testServer(t)
	req := httptest.NewRequest("GET", "/", nil)
	req.RemoteAddr = "100.110.93.14:5000"
	w := httptest.NewRecorder()
	newMux(s).ServeHTTP(w, req)
	var info map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &info); err != nil {
		t.Fatal(err)
	}
	auth := info["auth"].(map[string]any)
	if auth["allowed_via"] != "tailnet" || auth["token_required"] != true {
		t.Errorf("auth info = %v", auth)
	}
}

func TestToolsListNames(t *testing.T) {
	s := testServer(t)
	res, rerr := s.handle("tools/list", nil)
	if rerr != nil {
		t.Fatal(rerr)
	}
	tools := res.(map[string]any)["tools"].([]map[string]any)
	got := map[string]bool{}
	for _, tl := range tools {
		got[tl["name"].(string)] = true
		if tl["inputSchema"].(map[string]any)["type"] != "object" {
			t.Errorf("tool %s has no object schema", tl["name"])
		}
	}
	for _, want := range []string{"fleet_hosts", "fleet_host", "tailnet_status", "tailnet_ping", "nixconfig_status", "nixconfig_sync", "secrets_list", "secrets_insert"} {
		if !got[want] {
			t.Errorf("tools/list missing %s", want)
		}
	}
}

func TestSecretsInsertValidation(t *testing.T) {
	s := testServer(t)
	call := func(body string) (map[string]any, bool) {
		params, _ := json.Marshal(map[string]any{"name": "secrets_insert", "arguments": json.RawMessage(body)})
		res, rerr := s.handle("tools/call", params)
		if rerr != nil {
			return nil, false
		}
		m := res.(map[string]any)
		if m["isError"] == true {
			return nil, true
		}
		var out map[string]any
		if err := json.Unmarshal([]byte(m["content"].([]map[string]string)[0]["text"]), &out); err != nil {
			t.Fatal(err)
		}
		return out, false
	}
	if _, isErr := call(`{"shape":"apikeys","value":"x"}`); !isErr {
		t.Errorf("missing path must be refused")
	}
	if _, isErr := call(`{"shape":"apikeys","path":"NO.BRACKETS","value":"x"}`); !isErr {
		t.Errorf("non-bracket path must be refused")
	}
	if _, isErr := call(`{"shape":"apikeys","path":"[\"A\",\"B\"]","value":"line1\nline2"}`); !isErr {
		t.Errorf("multi-line value must be refused")
	}
	if _, isErr := call(`{"shape":"blob","line":"not a kv line"}`); !isErr {
		t.Errorf("blob line without KEY= must be refused")
	}
	if _, isErr := call(`{"shape":"apikeys","path":"[\"FLEET\",\"MCP\",\"TOKEN\"]","value":"v","dry_run":true}`); !isErr {
		t.Errorf("comma-form path (sops reads it as one key) must be refused")
	}
	out, isErr := call(`{"shape":"apikeys","path":"[\"FLEET\"][\"MCP\"][\"TOKEN\"]","value":"v","dry_run":true}`)
	if isErr || out["dry_run"] != true {
		t.Errorf("dry_run should succeed without writing: %v", out)
	}
}

func TestNixconfigStatusOnTempRepo(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	s := testServer(t)
	runGit := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = s.cfg.RepoDir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	runGit("init", "-q")
	if err := os.WriteFile(filepath.Join(s.cfg.RepoDir, "README.md"), []byte("x\n"), 0644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-q", "-m", "init")
	if err := os.WriteFile(filepath.Join(s.cfg.RepoDir, "dirty.txt"), []byte("d\n"), 0644); err != nil {
		t.Fatal(err)
	}
	params, _ := json.Marshal(map[string]any{"name": "nixconfig_status", "arguments": json.RawMessage(`{}`)})
	res, rerr := s.handle("tools/call", params)
	if rerr != nil {
		t.Fatal(rerr)
	}
	var out struct {
		Repo repoState `json:"repo"`
	}
	if err := json.Unmarshal([]byte(res.(map[string]any)["content"].([]map[string]string)[0]["text"]), &out); err != nil {
		t.Fatal(err)
	}
	if out.Repo.Branch == "" || out.Repo.Head == "" || out.Repo.Subject != "init" {
		t.Errorf("repo state = %+v", out.Repo)
	}
	if !out.Repo.Dirty || len(out.Repo.DirtyList) == 0 || !strings.Contains(out.Repo.DirtyList[0], "dirty.txt") {
		t.Errorf("expected the untracked file in dirty_files: %+v", out.Repo)
	}
}
