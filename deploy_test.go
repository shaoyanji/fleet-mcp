package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	tRev   = "1111111111111111111111111111111111111111"
	tRev2  = "2222222222222222222222222222222222222222"
	tNar   = "sha256-nUPvRM4kIUCKHY9zZS+8Ocv6F0h90j3ylVK5wRM5koE="
	tSha   = "sha256-S/G4/R+XVe6saMadkh7uctu8pM7HviX0QVAop+4EphU="
	tSha2  = "sha256-T/G4/R+XVe6saMadkh7uctu8pM7HviX0QVAop+4EphU="
	tHex   = "4bf1b8fd1f9755eeac68c69d921eee72dbbca4cec7be25f4415028a7ee04a615"
	tAsset = "demo-1.0.0.tar.gz"
)

const testManifest = `{
  "version": 1,
  "defaultHost": "node-a",
  "services": {
    "demo": {
      "kind": "flake+github-release",
      "host": "node-a",
      "source": "github:acme/demo",
      "ref": "master",
      "rev": "` + tRev + `",
      "narHash": "` + tNar + `",
      "flakeInput": "demo",
      "release": {"tag": "v1.0.0", "asset": "` + tAsset + `", "sha256": "` + tSha + `"},
      "packages": {"aarch64-linux": ["demo"], "x86_64-linux": ["demo"]},
      "units": ["demo.service"],
      "health": "https://demo.example.com/healthz",
      "deployTask": "services:deploy:demo"
    }
  }
}
`

func testLock(rev string) string {
	return `{"nodes":{"demo":{"locked":{"owner":"acme","repo":"demo","rev":"` + rev + `","narHash":"` + tNar + `"}},"nixpkgs":{"locked":{"owner":"NixOS","repo":"nixpkgs","rev":"` + tRev + `","narHash":"` + tNar + `"}}},"root":"root","version":7}`
}

func newDeployTestServer(t *testing.T, manifest, lock string, opts func(*Config)) (*Server, string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "taskfiles"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "taskfiles", "service-manifest.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	if lock != "" {
		if err := os.WriteFile(filepath.Join(dir, "flake.lock"), []byte(lock), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cfg := &Config{
		RepoDir:        dir,
		HostName:       "node-a",
		RelayHost:      "relay-a",
		Toolsets:       []string{"all"},
		DeployEnabled:  true,
		DeployHosts:    []string{"node-a"},
		DeployAuditLog: filepath.Join(t.TempDir(), "deploy-audit.jsonl"),
		DeployActor:    "tester",
		LeaseState:     filepath.Join(t.TempDir(), "leases.json"),
	}
	if opts != nil {
		opts(cfg)
	}
	return &Server{cfg: cfg, nowFn: time.Now}, dir
}

type execCall struct {
	name string
	args []string
}

func stubExec(t *testing.T, fn func(name string, args []string) (string, int, error)) (*[]execCall, func(time.Duration, string, []string, string, ...string) (string, int, error)) {
	t.Helper()
	calls := &[]execCall{}
	stub := func(_ time.Duration, _ string, _ []string, name string, args ...string) (string, int, error) {
		*calls = append(*calls, execCall{name: name, args: append([]string(nil), args...)})
		return fn(name, args)
	}
	return calls, stub
}

func callJSON(t *testing.T, run func(json.RawMessage) (any, error), v any) (map[string]any, error) {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	out, err := run(raw)
	if err != nil {
		return nil, err
	}
	b, _ := json.Marshal(out)
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	return m, nil
}

func TestDeployToolsRegistered(t *testing.T) {
	all := &Server{cfg: &Config{Toolsets: []string{"all"}}}
	names := all.toolNames()
	for _, want := range []string{"service_manifest", "service_hash", "service_release_check", "service_manifest_update", "service_deploy"} {
		found := false
		for _, n := range names {
			if n == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("tool %s missing from catalog", want)
		}
		if toolsetOf(want) != "deploy" {
			t.Fatalf("toolsetOf(%s) = %q, want deploy", want, toolsetOf(want))
		}
	}
	if !mutatingTools["service_manifest_update"] || !mutatingTools["service_deploy"] {
		t.Fatal("deploy mutating tools must be in mutatingTools")
	}
	if mutatingTools["service_manifest"] || mutatingTools["service_hash"] || mutatingTools["service_release_check"] {
		t.Fatal("read-only deploy tools must not be mutating")
	}
	ro := &Server{cfg: &Config{Toolsets: []string{"all"}, ReadOnly: true}}
	roNames := strings.Join(ro.toolNames(), ",")
	if !strings.Contains(roNames, "service_manifest") || !strings.Contains(roNames, "service_hash") || !strings.Contains(roNames, "service_release_check") {
		t.Fatal("read-only mode must keep service_manifest and service_hash")
	}
	if strings.Contains(roNames, "service_deploy") || strings.Contains(roNames, "service_manifest_update") {
		t.Fatal("read-only mode must hide mutating deploy tools")
	}
	only := &Server{cfg: &Config{Toolsets: []string{"deploy"}}}
	if got := len(only.toolNames()); got != 5 {
		t.Fatalf("deploy toolset alone has %d tools, want 5", got)
	}
	d := &Server{cfg: &Config{Toolsets: []string{"all"}}}
	if !containsString(d.activeToolsetsList(), "deploy") {
		t.Fatal("active toolsets must include deploy")
	}
}

func containsString(xs []string, want string) bool {
	for _, x := range xs {
		if x == want {
			return true
		}
	}
	return false
}

func TestServiceManifestListGetDiff(t *testing.T) {
	s, _ := newDeployTestServer(t, testManifest, testLock(tRev), nil)
	_, s.execFn = stubExec(t, func(name string, args []string) (string, int, error) {
		if name == "systemctl" {
			return "ActiveState=active\nExecStart={ path=/nix/store/0123456789abcdef0123456789abcdef-demo-1.2.3/bin/demo ; argv[]=/nix/store/x ; }\n", 0, nil
		}
		return "", 0, fmt.Errorf("unexpected command %s %v", name, args)
	})
	list, err := callJSON(t, s.toolServiceManifest, map[string]any{"mode": "list"})
	if err != nil {
		t.Fatal(err)
	}
	if got := list["count"].(float64); got != 1 {
		t.Fatalf("list count = %v, want 1", got)
	}
	if got := list["defaultHost"]; got != "node-a" {
		t.Fatalf("defaultHost = %v", got)
	}
	get, err := callJSON(t, s.toolServiceManifest, map[string]any{"mode": "get", "service": "demo"})
	if err != nil {
		t.Fatal(err)
	}
	entry := get["entry"].(map[string]any)
	if entry["rev"] != tRev {
		t.Fatalf("get rev = %v", entry["rev"])
	}
	diff, err := callJSON(t, s.toolServiceManifest, map[string]any{"mode": "diff"})
	if err != nil {
		t.Fatal(err)
	}
	if diff["drifted"] != false {
		t.Fatalf("expected no drift, got %v", diff)
	}
	row := diff["services"].([]any)[0].(map[string]any)
	unit := row["units"].([]any)[0].(map[string]any)
	if unit["version"] != "1.2.3" {
		t.Fatalf("unit version = %v (exe %v)", unit["version"], unit["exe"])
	}
	if unit["active_state"] != "active" {
		t.Fatalf("active_state = %v", unit["active_state"])
	}

	// Drift when flake.lock rev no longer matches the manifest.
	s2, _ := newDeployTestServer(t, testManifest, testLock(tRev2), nil)
	_, s2.execFn = stubExec(t, func(name string, args []string) (string, int, error) {
		return "ActiveState=inactive\nExecStart=\n", 0, nil
	})
	diff2, err := callJSON(t, s2.toolServiceManifest, map[string]any{"mode": "diff"})
	if err != nil {
		t.Fatal(err)
	}
	if diff2["drifted"] != true {
		t.Fatalf("expected drift, got %v", diff2)
	}
	r2 := diff2["services"].([]any)[0].(map[string]any)
	drifts := r2["drift"].([]any)
	if len(drifts) != 1 || drifts[0].(map[string]any)["field"] != "rev" {
		t.Fatalf("unexpected drift rows %v", drifts)
	}
	if _, err := callJSON(t, s.toolServiceManifest, map[string]any{"mode": "get", "service": "nope"}); err == nil {
		t.Fatal("unknown service get must fail")
	}
	if _, err := callJSON(t, s.toolServiceManifest, map[string]any{"mode": "bogus"}); err == nil {
		t.Fatal("bogus mode must fail")
	}
}

func TestServiceHashFlakeAndRelease(t *testing.T) {
	s, _ := newDeployTestServer(t, testManifest, testLock(tRev), nil)
	calls, stub := stubExec(t, func(name string, args []string) (string, int, error) {
		switch name {
		case "nix":
			if len(args) >= 2 && args[0] == "flake" && args[1] == "lock" {
				return "lock updated", 0, nil
			}
			if len(args) >= 3 && args[1] == "metadata" {
				return `{"revision":"` + tRev + `","lastModified":123}`, 0, nil
			}
			if len(args) >= 3 && args[1] == "prefetch" {
				return `{"hash":"` + tNar + `","locked":{"rev":"` + tRev + `","narHash":"` + tNar + `"}}`, 0, nil
			}
			if len(args) >= 2 && args[0] == "hash" {
				return tSha2, 0, nil
			}
		case "nix-prefetch-url":
			return "path is '/nix/store/demo-asset'\n0z792h4fi568p37db5730pqhr6mhc5mxcv285k0k09axz3p89acj", 0, nil
		}
		return "", 0, fmt.Errorf("unexpected command %s %v", name, args)
	})
	s.execFn = stub
	flake, err := callJSON(t, s.toolServiceHash, map[string]any{"service": "demo", "source": "flake", "ref": "v1.0.0"})
	if err != nil {
		t.Fatal(err)
	}
	if flake["rev"] != tRev || flake["narHash"] != tNar {
		t.Fatalf("flake hash result = %v", flake)
	}
	if flake["matches_manifest"] != true {
		t.Fatalf("flake hash should match manifest: %v", flake)
	}
	foundMetadata := false
	for _, c := range *calls {
		if c.name == "nix" && len(c.args) >= 4 && c.args[0] == "flake" && c.args[1] == "metadata" && c.args[len(c.args)-1] == "github:acme/demo/v1.0.0" {
			foundMetadata = true
		}
	}
	if !foundMetadata {
		t.Fatalf("expected nix flake metadata call, got %v", *calls)
	}
	release, err := callJSON(t, s.toolServiceHash, map[string]any{"service": "demo", "source": "release"})
	if err != nil {
		t.Fatal(err)
	}
	if release["sha256"] != tSha2 {
		t.Fatalf("release sha = %v", release["sha256"])
	}
	if release["url"] != "https://github.com/acme/demo/releases/download/v1.0.0/"+tAsset {
		t.Fatalf("release url = %v", release["url"])
	}
	if release["note"] != "read-only: nothing was written" {
		t.Fatalf("release note = %v", release["note"])
	}
	// manifest file must be untouched
	b, _ := os.ReadFile(filepath.Join(s.cfg.RepoDir, "taskfiles", "service-manifest.json"))
	if string(b) != testManifest {
		t.Fatal("service_hash must not mutate the manifest")
	}
}

func TestServiceHashRejections(t *testing.T) {
	s, _ := newDeployTestServer(t, testManifest, testLock(tRev), nil)
	called := false
	s.execFn = func(time.Duration, string, []string, string, ...string) (string, int, error) {
		called = true
		return "", 0, nil
	}
	bad := []map[string]any{
		{"service": "unknown"},
		{"service": "../demo"},
		{"service": "demo/../../etc"},
		{"service": "demo", "ref": "../evil"},
		{"service": "demo", "ref": "a/b"},
		{"service": "demo", "ref": "v1\n"},
		{"service": "demo", "source": "url"},
		{"service": "demo", "source": "http://169.254.169.254/"},
		{"service": "demo", "source": "release", "ref": "../tag"},
	}
	for _, args := range bad {
		if _, err := callJSON(t, s.toolServiceHash, args); err == nil {
			t.Fatalf("expected rejection for %v", args)
		}
	}
	if called {
		t.Fatal("rejected arguments must not run any command")
	}

	// Repo allowlist enforced by FLEET_DEPLOY_REPOS.
	s2, _ := newDeployTestServer(t, testManifest, testLock(tRev), func(c *Config) {
		c.DeployRepos = []string{"acme/other"}
	})
	if _, err := callJSON(t, s2.toolServiceHash, map[string]any{"service": "demo", "source": "flake"}); err == nil || !strings.Contains(err.Error(), "allowlist") {
		t.Fatalf("expected allowlist refusal, got %v", err)
	}

	// Tampered release asset (path traversal / URL) is refused.
	tampered := strings.Replace(testManifest, tAsset, "../evil.tar.gz", 1)
	s3, _ := newDeployTestServer(t, tampered, testLock(tRev), nil)
	if _, err := callJSON(t, s3.toolServiceHash, map[string]any{"service": "demo", "source": "release"}); err == nil || !strings.Contains(err.Error(), "asset") {
		t.Fatalf("expected asset refusal, got %v", err)
	}
	tamperedURL := strings.Replace(testManifest, tAsset, "http://169.254.169.254/latest/meta-data", 1)
	s4, _ := newDeployTestServer(t, tamperedURL, testLock(tRev), nil)
	if _, err := callJSON(t, s4.toolServiceHash, map[string]any{"service": "demo", "source": "release"}); err == nil {
		t.Fatal("expected SSRF-shaped release asset refusal")
	}
}

func TestServiceManifestUpdateDryRunAndReal(t *testing.T) {
	s, dir := newDeployTestServer(t, testManifest, testLock(tRev), nil)
	calls, stub := stubExec(t, func(name string, args []string) (string, int, error) {
		switch name {
		case "nix":
			if len(args) >= 2 && args[0] == "flake" && args[1] == "lock" {
				return "lock updated", 0, nil
			}
			if len(args) >= 3 && args[1] == "metadata" {
				return `{"revision":"` + tRev2 + `","narHash":"` + tNar + `"}`, 0, nil
			}
			if len(args) >= 2 && args[0] == "hash" {
				return tSha2, 0, nil
			}
		case "nix-prefetch-url":
			return "path is '/nix/store/demo-asset'\n0z792h4fi568p37db5730pqhr6mhc5mxcv285k0k09axz3p89acj", 0, nil
		}
		return "", 0, fmt.Errorf("unexpected command %s %v", name, args)
	})
	s.execFn = stub
	manifestPath := filepath.Join(dir, "taskfiles", "service-manifest.json")

	// Default dry_run=true: no manifest write, audit line present.
	res, err := callJSON(t, s.toolServiceManifestUpdate, map[string]any{"service": "demo", "ref": "v2.0.0"})
	if err != nil {
		t.Fatal(err)
	}
	if res["dry_run"] != true {
		t.Fatalf("dry_run default must be true: %v", res["dry_run"])
	}
	if res["would_refuse"] != false {
		t.Fatalf("unexpected guards: %v", res["guards"])
	}
	changed := res["changed"].([]any)
	if len(changed) < 2 {
		t.Fatalf("expected ref/rev fields, got %v", changed)
	}
	for _, ch := range changed {
		if strings.HasPrefix(ch.(map[string]any)["field"].(string), "release.") {
			t.Fatalf("ref must not touch release fields: %v", changed)
		}
	}
	if b, _ := os.ReadFile(manifestPath); string(b) != testManifest {
		t.Fatal("dry_run must not write the manifest")
	}
	audit := readAuditLines(t, s.cfg.DeployAuditLog)
	if len(audit) == 0 || audit[0]["service"] != "demo" || audit[0]["dry_run"] != true || audit[0]["actor"] != "tester" {
		t.Fatalf("unexpected audit: %v", audit)
	}
	for _, k := range []string{"ts", "service", "field", "old", "new", "dry_run", "actor"} {
		if _, ok := audit[0][k]; !ok {
			t.Fatalf("audit line missing %s: %v", k, audit[0])
		}
	}

	// Real write.
	res2, err := callJSON(t, s.toolServiceManifestUpdate, map[string]any{
		"service": "demo", "ref": "v2.0.0", "dry_run": false, "update_flake_lock": true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res2["dry_run"] != false {
		t.Fatal("expected dry_run false")
	}
	var doc deployManifestDoc
	b, _ := os.ReadFile(manifestPath)
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	e := doc.Services["demo"]
	if e["rev"] != tRev2 || e["ref"] != "v2.0.0" || e["narHash"] != tNar {
		t.Fatalf("manifest not updated: %v", e)
	}
	rel := e["release"].(map[string]any)
	if rel["sha256"] != tSha || rel["tag"] != "v1.0.0" {
		t.Fatalf("ref must not change release: %v", rel)
	}
	lockRes, ok := res2["flake_lock"].(map[string]any)
	if !ok || lockRes["ok"] != true {
		t.Fatalf("expected flake lock run: %v", res2["flake_lock"])
	}
	foundLock := false
	for _, c := range *calls {
		if c.name == "nix" && len(c.args) >= 4 && c.args[0] == "flake" && c.args[1] == "lock" {
			foundLock = true
		}
	}
	if !foundLock {
		t.Fatal("expected nix flake lock --update-input call")
	}

	// Lease conflict refuses a dry-run update (would_refuse contract).
	s3, dir3 := newDeployTestServer(t, testManifest, testLock(tRev), nil)
	writeForeignLease(t, s3, "path:taskfiles/service-manifest.json", "other-agent")
	s3.execFn = func(time.Duration, string, []string, string, ...string) (string, int, error) {
		return `{"revision":"` + tRev2 + `","narHash":"` + tNar + `"}`, 0, nil
	}
	res3, err := callJSON(t, s3.toolServiceManifestUpdate, map[string]any{"service": "demo", "ref": "v2.0.0", "rev": tRev2, "narHash": tNar, "release_sha256": tSha2})
	if err != nil {
		t.Fatal(err)
	}
	if res3["would_refuse"] != true || !containsAny(res3["guards"], "lease-conflict") {
		t.Fatalf("expected lease-conflict guard: %v", res3)
	}
	if b, _ := os.ReadFile(filepath.Join(dir3, "taskfiles", "service-manifest.json")); string(b) != testManifest {
		t.Fatal("refused update must not write")
	}

	// Disabled gate: dry_run reports guard; real errors.
	s4, _ := newDeployTestServer(t, testManifest, testLock(tRev), func(c *Config) { c.DeployEnabled = false })
	res4, err := callJSON(t, s4.toolServiceManifestUpdate, map[string]any{"service": "demo", "rev": tRev2, "narHash": tNar})
	if err != nil {
		t.Fatal(err)
	}
	if res4["would_refuse"] != true || !containsAny(res4["guards"], "deploy-disabled") {
		t.Fatalf("expected deploy-disabled guard: %v", res4)
	}
	if _, err := callJSON(t, s4.toolServiceManifestUpdate, map[string]any{"service": "demo", "rev": tRev2, "narHash": tNar, "dry_run": false}); err == nil {
		t.Fatal("disabled real update must error")
	}
}

func TestServiceManifestUpdateRefAndReleaseTag(t *testing.T) {
	tNar2 := "sha256-2NPvRM4kIUCKHY9zZS+8Ocv6F0h90j3ylVK5wRM5koE="
	newStub := func(t *testing.T) (*[]execCall, func(time.Duration, string, []string, string, ...string) (string, int, error)) {
		return stubExec(t, func(name string, args []string) (string, int, error) {
			switch name {
			case "nix":
				if len(args) >= 3 && args[0] == "flake" && args[1] == "metadata" {
					return `{"revision":"` + tRev2 + `","narHash":"` + tNar2 + `"}`, 0, nil
				}
				if len(args) >= 2 && args[0] == "flake" && args[1] == "prefetch" {
					return `{"hash":"` + tNar2 + `"}`, 0, nil
				}
				if len(args) >= 2 && args[0] == "hash" && args[1] == "convert" {
					return tSha2, 0, nil
				}
			case "nix-prefetch-url":
				return "path is '/nix/store/demo-asset'\n0z792h4fi568p37db5730pqhr6mhc5mxcv285k0k09axz3p89acj", 0, nil
			}
			return "", 0, fmt.Errorf("unexpected command %s %v", name, args)
		})
	}
	hasField := func(m map[string]any, field string) bool {
		for _, ch := range m["changed"].([]any) {
			if ch.(map[string]any)["field"] == field {
				return true
			}
		}
		return false
	}
	hasCall := func(calls []execCall, name, substr string) bool {
		for _, c := range calls {
			if c.name != name {
				continue
			}
			for _, a := range c.args {
				if strings.Contains(a, substr) {
					return true
				}
			}
		}
		return false
	}

	// Regression: a flake+github-release entry updated by ref/rev changes only flake fields.
	s, dir := newDeployTestServer(t, testManifest, testLock(tRev), nil)
	calls, stub := newStub(t)
	s.execFn = stub
	res, err := callJSON(t, s.toolServiceManifestUpdate, map[string]any{"service": "demo", "ref": "v2.0.0", "rev": tRev2})
	if err != nil {
		t.Fatal(err)
	}
	if !hasField(res, "ref") || !hasField(res, "rev") || !hasField(res, "narHash") {
		t.Fatalf("expected flake fields: %v", res["changed"])
	}
	if hasField(res, "release.tag") || hasField(res, "release.sha256") {
		t.Fatalf("ref/rev must not touch release fields: %v", res["changed"])
	}
	if !hasCall(*calls, "nix", "github:acme/demo/"+tRev2) {
		t.Fatalf("expected flake hash of explicit rev, calls=%v", *calls)
	}
	if hasCall(*calls, "nix-prefetch-url", "releases/download") {
		t.Fatalf("ref/rev must not prefetch a release asset, calls=%v", *calls)
	}
	// Real write with rev/ref keeps release.tag and release.sha256 unchanged.
	resReal, err := callJSON(t, s.toolServiceManifestUpdate, map[string]any{
		"service": "demo", "ref": "v2.0.0", "rev": tRev2, "dry_run": false,
	})
	if err != nil {
		t.Fatal(err)
	}
	if resReal["dry_run"] != false {
		t.Fatal("expected dry_run false")
	}
	var doc deployManifestDoc
	b, _ := os.ReadFile(filepath.Join(dir, "taskfiles", "service-manifest.json"))
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	e := doc.Services["demo"]
	rel := e["release"].(map[string]any)
	if e["ref"] != "v2.0.0" || e["rev"] != tRev2 || rel["tag"] != "v1.0.0" || rel["sha256"] != tSha {
		t.Fatalf("unexpected manifest after rev/ref update: %v", e)
	}

	// release_tag only: updates release.tag and recomputes release.sha256; flake untouched.
	s2, _ := newDeployTestServer(t, testManifest, testLock(tRev), nil)
	calls2, stub2 := newStub(t)
	s2.execFn = stub2
	res2, err := callJSON(t, s2.toolServiceManifestUpdate, map[string]any{"service": "demo", "release_tag": "v3.0.0"})
	if err != nil {
		t.Fatal(err)
	}
	if !hasField(res2, "release.tag") || !hasField(res2, "release.sha256") {
		t.Fatalf("expected release fields: %v", res2["changed"])
	}
	for _, f := range []string{"ref", "rev", "narHash"} {
		if hasField(res2, f) {
			t.Fatalf("release_tag must not touch %s: %v", f, res2["changed"])
		}
	}
	if !hasCall(*calls2, "nix-prefetch-url", "releases/download/v3.0.0/") {
		t.Fatalf("expected release asset prefetch for release_tag, calls=%v", *calls2)
	}
	if hasCall(*calls2, "nix", "flake") {
		t.Fatalf("release_tag must not compute flake hashes, calls=%v", *calls2)
	}

	// release_sha256 alone: updates only release.sha256, no prefetch.
	s3, _ := newDeployTestServer(t, testManifest, testLock(tRev), nil)
	calls3, stub3 := newStub(t)
	s3.execFn = stub3
	res3, err := callJSON(t, s3.toolServiceManifestUpdate, map[string]any{"service": "demo", "release_sha256": tSha2})
	if err != nil {
		t.Fatal(err)
	}
	if !hasField(res3, "release.sha256") || hasField(res3, "release.tag") || len(res3["changed"].([]any)) != 1 {
		t.Fatalf("expected only release.sha256 change: %v", res3["changed"])
	}
	if len(*calls3) != 0 {
		t.Fatalf("explicit release_sha256 must not run commands: %v", *calls3)
	}
}

func readAuditLines(t *testing.T, path string) []map[string]any {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read audit: %v", err)
	}
	out := []map[string]any{}
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("audit json: %v", err)
		}
		out = append(out, m)
	}
	return out
}

func containsAny(v any, want string) bool {
	switch t := v.(type) {
	case []string:
		return containsString(t, want)
	case []any:
		for _, x := range t {
			if s, ok := x.(string); ok && s == want {
				return true
			}
		}
	}
	return false
}

func writeForeignLease(t *testing.T, s *Server, resource, holder string) {
	t.Helper()
	now := s.now().UTC()
	err := s.withLeaseLock(func(p string) error {
		doc, err := readLeaseDoc(p)
		if err != nil {
			return err
		}
		doc.Leases[resource] = leaseRecord{
			Resource: resource, Holder: holder, TTLMinutes: 30,
			AcquiredAt: now.Format(time.RFC3339), RenewedAt: now.Format(time.RFC3339),
			ExpiresAt: now.Add(30 * time.Minute).UTC().Format(time.RFC3339),
		}
		return writeLeaseDoc(p, doc, now)
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestServiceDeployDryRunAndGuards(t *testing.T) {
	baseStub := func(t *testing.T, systemctlOut string, gitOut string) (*[]execCall, func(time.Duration, string, []string, string, ...string) (string, int, error)) {
		return stubExec(t, func(name string, args []string) (string, int, error) {
			switch name {
			case "systemctl":
				return systemctlOut, 0, nil
			case "git":
				return gitOut, 0, nil
			}
			return "", 0, fmt.Errorf("unexpected command %s %v", name, args)
		})
	}
	sysOut := "ActiveState=active\nExecStart={ path=/nix/store/0123456789abcdef0123456789abcdef-demo-1.0.0/bin/demo ; }\n"

	// Clean dry-run: plan only, lease not acquired, audit written.
	s, _ := newDeployTestServer(t, testManifest, testLock(tRev), nil)
	_, s.execFn = baseStub(t, sysOut, "")
	res, err := callJSON(t, s.toolServiceDeploy, map[string]any{"service": "demo"})
	if err != nil {
		t.Fatal(err)
	}
	if res["dry_run"] != true || res["would_refuse"] != false {
		t.Fatalf("expected clean dry-run: guards=%v would_refuse=%v", res["guards"], res["would_refuse"])
	}
	if res["deployed"] == true {
		t.Fatal("dry-run must never deploy")
	}
	cmds := res["commands"].([]any)
	joined := ""
	for _, c := range cmds {
		joined += fmt.Sprint(c) + "\n"
	}
	if !strings.Contains(joined, "nix build") || !strings.Contains(joined, "health probe") {
		t.Fatalf("plan missing build/probe: %s", joined)
	}
	leaseDoc, _ := readLeaseDoc(s.leasePath())
	if len(leaseDoc.Leases) != 0 {
		t.Fatalf("dry-run must not acquire leases: %v", leaseDoc.Leases)
	}
	audit := readAuditLines(t, s.cfg.DeployAuditLog)
	if len(audit) != 1 || audit[0]["outcome"] != "dry_run" {
		t.Fatalf("unexpected dry-run audit: %v", audit)
	}

	// Hash mismatch refuses.
	sm, _ := newDeployTestServer(t, testManifest, testLock(tRev2), nil)
	_, sm.execFn = baseStub(t, sysOut, "")
	rm, err := callJSON(t, sm.toolServiceDeploy, map[string]any{"service": "demo"})
	if err != nil {
		t.Fatal(err)
	}
	if rm["would_refuse"] != true || !containsAny(rm["guards"], "hash-mismatch") {
		t.Fatalf("expected hash-mismatch guard: %v", rm)
	}

	// Dirty checkout refuses.
	sd, _ := newDeployTestServer(t, testManifest, testLock(tRev), nil)
	_, sd.execFn = baseStub(t, sysOut, " M modules/services/other.nix\n")
	rd, err := callJSON(t, sd.toolServiceDeploy, map[string]any{"service": "demo"})
	if err != nil {
		t.Fatal(err)
	}
	if rd["would_refuse"] != true || !containsAny(rd["guards"], "dirty-checkout") {
		t.Fatalf("expected dirty-checkout guard: %v", rd)
	}

	// Disabled reports guard on dry-run.
	soff, _ := newDeployTestServer(t, testManifest, testLock(tRev), func(c *Config) { c.DeployEnabled = false })
	_, soff.execFn = baseStub(t, sysOut, "")
	roff, err := callJSON(t, soff.toolServiceDeploy, map[string]any{"service": "demo"})
	if err != nil {
		t.Fatal(err)
	}
	if roff["would_refuse"] != true || !containsAny(roff["guards"], "deploy-disabled") {
		t.Fatalf("expected deploy-disabled guard: %v", roff)
	}

	// Host allowlist and hard denies.
	sh, _ := newDeployTestServer(t, testManifest, testLock(tRev), nil)
	_, sh.execFn = baseStub(t, sysOut, "")
	for _, host := range []string{"other-node", "relay-a", "lumi", "system-one"} {
		if _, err := callJSON(t, sh.toolServiceDeploy, map[string]any{"service": "demo", "host": host}); err == nil {
			t.Fatalf("host %s must be refused", host)
		}
	}

	// Live xs claim overlap refuses.
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"events": []map[string]any{{
			"subject": "nixconfig:other", "outcome": "in_progress", "claims": []string{"taskfiles/"}, "ts": "2026-12-27T00:00:00Z",
		}}})
	}))
	defer ts.Close()
	sc, _ := newDeployTestServer(t, testManifest, testLock(tRev), func(c *Config) {
		c.AgentTurnsURL = ts.URL
		c.AgentTurnsToken = "probe-token"
	})
	_, sc.execFn = baseStub(t, sysOut, "")
	rc, err := callJSON(t, sc.toolServiceDeploy, map[string]any{"service": "demo"})
	if err != nil {
		t.Fatal(err)
	}
	if rc["would_refuse"] != true || !containsAny(rc["guards"], "claim-conflict") {
		t.Fatalf("expected claim-conflict guard: %v", rc)
	}

	// Lease conflict refuses.
	sl, _ := newDeployTestServer(t, testManifest, testLock(tRev), nil)
	_, sl.execFn = baseStub(t, sysOut, "")
	writeForeignLease(t, sl, "path:taskfiles/service-manifest.json", "other-agent")
	rl, err := callJSON(t, sl.toolServiceDeploy, map[string]any{"service": "demo"})
	if err != nil {
		t.Fatal(err)
	}
	if rl["would_refuse"] != true || !containsAny(rl["guards"], "lease-conflict") {
		t.Fatalf("expected lease-conflict guard: %v", rl)
	}

	// Real activation requires confirm=true.
	sinfo, _ := newDeployTestServer(t, testManifest, testLock(tRev), nil)
	_, sinfo.execFn = baseStub(t, sysOut, "")
	if _, err := callJSON(t, sinfo.toolServiceDeploy, map[string]any{"service": "demo", "dry_run": false}); err == nil || !strings.Contains(err.Error(), "confirm") {
		t.Fatalf("expected confirm refusal, got %v", err)
	}
}

func TestLiveClaimOverlapNewestEventWins(t *testing.T) {
	events := []map[string]any{
		// Newest event is done: claim is cleared even though an older in_progress exists.
		{"subject": "nixconfig:resolved", "outcome": "in_progress", "claims": []string{"taskfiles/service-manifest.json"}, "ts": "2026-12-27T10:43:36Z"},
		{"subject": "nixconfig:resolved", "outcome": "done", "claims": []string{"taskfiles/service-manifest.json"}, "ts": "2026-12-27T11:06:08Z"},
		// Newest event listed first: still resolves by ts, not order.
		{"subject": "nixconfig:resolved-order", "outcome": "done", "claims": []string{"taskfiles/service-manifest.json"}, "ts": "2026-12-27T11:06:08Z"},
		{"subject": "nixconfig:resolved-order", "outcome": "in_progress", "claims": []string{"taskfiles/service-manifest.json"}, "ts": "2026-12-27T10:43:36Z"},
		// blocked/failed also clear a claim.
		{"subject": "nixconfig:blocked", "outcome": "in_progress", "claims": []string{"taskfiles/service-manifest.json"}, "ts": "2026-12-27T10:01:00Z"},
		{"subject": "nixconfig:blocked", "outcome": "blocked: waiting", "claims": []string{}, "ts": "2026-12-27T10:02:00Z"},
		{"subject": "nixconfig:failed", "outcome": "in_progress", "claims": []string{"taskfiles/service-manifest.json"}, "ts": "2026-12-27T10:03:00Z"},
		{"subject": "nixconfig:failed", "outcome": "failed: gate", "claims": []string{}, "ts": "2026-12-27T10:04:00Z"},
		// Stale in_progress with no later turn stays live.
		{"subject": "nixconfig:stale", "outcome": "in_progress", "claims": []string{"taskfiles/service-manifest.json"}, "ts": "2026-12-27T10:00:00Z"},
		// Newest in_progress after an older done is live again.
		{"subject": "nixconfig:reclaimed", "outcome": "done", "claims": []string{}, "ts": "2026-12-27T09:00:00Z"},
		{"subject": "nixconfig:reclaimed", "outcome": "in_progress", "claims": []string{"taskfiles/service-manifest.json"}, "ts": "2026-12-27T10:05:00Z"},
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"events": events})
	}))
	defer ts.Close()
	s, _ := newDeployTestServer(t, testManifest, testLock(tRev), func(c *Config) {
		c.AgentTurnsURL = ts.URL
		c.AgentTurnsToken = "probe-token"
	})
	conflicts, note := s.liveClaimOverlap([]string{"taskfiles/service-manifest.json"})
	if note != "" {
		t.Fatalf("unexpected note: %s", note)
	}
	got := map[string]bool{}
	for _, c := range conflicts {
		got[fmt.Sprint(c["subject"])] = true
	}
	for _, want := range []string{"nixconfig:stale", "nixconfig:reclaimed"} {
		if !got[want] {
			t.Fatalf("expected conflict for %s, got %v", want, conflicts)
		}
	}
	for _, subj := range []string{"nixconfig:resolved", "nixconfig:resolved-order", "nixconfig:blocked", "nixconfig:failed"} {
		if got[subj] {
			t.Fatalf("resolved claim %s must not conflict: %v", subj, conflicts)
		}
	}
}

func TestServiceDeployRealPathAndRollback(t *testing.T) {
	buildStub := func(t *testing.T, probeStatus int, buildFail bool, restartFail bool) (*[]execCall, func(time.Duration, string, []string, string, ...string) (string, int, error)) {
		return stubExec(t, func(name string, args []string) (string, int, error) {
			joined := strings.Join(args, " ")
			switch name {
			case "git":
				return "", 0, nil
			case "nix":
				if buildFail {
					return "Authorization: Bearer ghp_abcdefghijklmnopqrstuvwxyz0123456789", 1, fmt.Errorf("nix build failed")
				}
				return "/nix/store/0123456789abcdef0123456789abcdef-demo\n", 0, nil
			case "sudo":
				if strings.Contains(joined, "cat ") {
					return "", 1, fmt.Errorf("no such file")
				}
				if strings.Contains(joined, "restart demo.service") && restartFail {
					return "restart failed", 1, fmt.Errorf("restart failed")
				}
				return "", 0, nil
			case "systemctl":
				return "ActiveState=active\nExecStart={ path=/nix/store/0123456789abcdef0123456789abcdef-demo-1.0.0/bin/demo ; }\n", 0, nil
			}
			return "", 0, fmt.Errorf("unexpected command %s %v", name, args)
		})
	}
	mk := func(t *testing.T, buildFail, restartFail bool) (*Server, int, *[]execCall) {
		s, _ := newDeployTestServer(t, testManifest, testLock(tRev), nil)
		probeStatus := 200
		calls, stub := buildStub(t, probeStatus, buildFail, restartFail)
		s.execFn = stub
		s.deployGate = func(target, host string) (bool, map[string]any) {
			return true, map[string]any{"target": target, "passed": true}
		}
		s.deployProbe = func(url string) (int, error) {
			if restartFail {
				return 503, nil
			}
			return probeStatus, nil
		}
		return s, probeStatus, calls
	}

	// Success path.
	s, _, calls := mk(t, false, false)
	res, err := callJSON(t, s.toolServiceDeploy, map[string]any{"service": "demo", "dry_run": false, "confirm": true})
	if err != nil {
		t.Fatal(err)
	}
	if res["deployed"] != true || res["health_status"].(float64) != 200 {
		t.Fatalf("deploy result = %v", res)
	}
	leaseDoc, _ := readLeaseDoc(s.leasePath())
	if len(leaseDoc.Leases) != 0 {
		t.Fatalf("lease must be released after deploy: %v", leaseDoc.Leases)
	}
	audit := readAuditLines(t, s.cfg.DeployAuditLog)
	if audit[len(audit)-1]["outcome"] != "deployed" {
		t.Fatalf("expected deployed audit: %v", audit)
	}
	if res["rev"] != tRev {
		t.Fatal("rev must not be redacted in the result")
	}
	installed := false
	for _, c := range *calls {
		if c.name == "sudo" && strings.Contains(strings.Join(c.args, " "), "install") {
			installed = true
		}
	}
	if !installed {
		t.Fatal("expected drop-in install command")
	}

	// Health failure rolls back.
	srb, _, rbCalls := mk(t, false, true)
	if _, err := callJSON(t, srb.toolServiceDeploy, map[string]any{"service": "demo", "dry_run": false, "confirm": true}); err == nil {
		t.Fatal("expected rollback error")
	}
	removed := false
	for _, c := range *rbCalls {
		if c.name == "sudo" && strings.Contains(strings.Join(c.args, " "), "rm -f") {
			removed = true
		}
	}
	if !removed {
		t.Fatal("expected rollback to remove the new drop-in")
	}
	audit2 := readAuditLines(t, srb.cfg.DeployAuditLog)
	if audit2[len(audit2)-1]["outcome"] != "rolled_back" {
		t.Fatalf("expected rolled_back audit: %v", audit2)
	}
	leaseDoc2, _ := readLeaseDoc(srb.leasePath())
	if len(leaseDoc2.Leases) != 0 {
		t.Fatalf("lease must be released after rollback: %v", leaseDoc2.Leases)
	}

	// Build failure is redacted and never touches units.
	sbf, _, _ := mk(t, true, false)
	_, err = callJSON(t, sbf.toolServiceDeploy, map[string]any{"service": "demo", "dry_run": false, "confirm": true})
	if err == nil {
		t.Fatal("expected build failure")
	}
	if strings.Contains(err.Error(), "ghp_") || !strings.Contains(err.Error(), "<redacted-gh>") {
		t.Fatalf("build error was not redacted: %v", err)
	}
	audit3 := readAuditLines(t, sbf.cfg.DeployAuditLog)
	if audit3[len(audit3)-1]["outcome"] != "build_failed" {
		t.Fatalf("expected build_failed audit: %v", audit3)
	}
}

func TestServiceDeployHostAllowlistFromEnv(t *testing.T) {
	s, _ := newDeployTestServer(t, testManifest, testLock(tRev), func(c *Config) {
		c.HostName = "node-a"
		c.DeployHosts = []string{"node-b"}
	})
	_, s.execFn = stubExec(t, func(name string, args []string) (string, int, error) {
		if name == "git" {
			return "", 0, nil
		}
		if name == "systemctl" {
			return "ActiveState=active\nExecStart=\n", 0, nil
		}
		return "", 0, nil
	})
	// Manifest entry says node-a; host node-b is not allowed.
	if _, err := callJSON(t, s.toolServiceDeploy, map[string]any{"service": "demo"}); err == nil {
		t.Fatal("expected non-allowlisted host refusal")
	}
	// Override to allowlisted node-b but it is not the control host.
	if _, err := callJSON(t, s.toolServiceDeploy, map[string]any{"service": "demo", "host": "node-b"}); err == nil || !strings.Contains(err.Error(), "control host") {
		t.Fatalf("expected control-host refusal, got %v", err)
	}
}

func TestDeployHealthURLGuards(t *testing.T) {
	bad := []string{
		"http://demo.example.com/healthz",
		"https://127.0.0.1/healthz",
		"https://10.0.0.5/healthz",
		"https://localhost/healthz",
		"https://user:pass@example.com/healthz",
		"https://[::1]/healthz",
	}
	for _, u := range bad {
		if err := validateHealthURL(u); err == nil {
			t.Fatalf("health URL %q must be refused", u)
		}
	}
	if err := validateHealthURL("https://demo.example.com/healthz"); err != nil {
		t.Fatalf("valid health URL refused: %v", err)
	}
	if err := validateHealthURL(""); err != nil {
		t.Fatalf("empty health URL should be allowed (skipped): %v", err)
	}
}

func TestServiceReleaseCheckFlakeAndRelease(t *testing.T) {
	// Stubbed GitHub API: commits on the ref are at tRev2; latest release is v2.0.0.
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/repos/acme/demo/commits"):
			if r.URL.Query().Get("sha") != "master" {
				t.Errorf("commit query sha = %q, want master", r.URL.Query().Get("sha"))
			}
			fmt.Fprintf(w, `[{"sha":"%s"}]`, tRev2)
		case r.URL.Path == "/repos/acme/demo/releases/latest":
			w.Write([]byte(`{"tag_name":"v2.0.0","assets":[{"name":"demo-1.0.0.tar.gz","digest":"sha256:` + tHex + `"}]}`))
		case r.URL.Path == "/repos/acme/demo/releases/tags/v1.0.0":
			w.Write([]byte(`{"tag_name":"v1.0.0"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer gh.Close()

	s, _ := newDeployTestServer(t, testManifest, testLock(tRev), func(c *Config) {
		c.DeployRepos = []string{"acme/demo"}
	})
	s.deployGHBase = gh.URL
	_, s.execFn = stubExec(t, func(name string, args []string) (string, int, error) {
		switch name {
		case "nix":
			if len(args) >= 3 && args[1] == "metadata" {
				return `{"revision":"` + tRev2 + `","narHash":"` + tNar + `"}`, 0, nil
			}
			if len(args) >= 2 && args[0] == "hash" {
				return tSha2, 0, nil
			}
		case "nix-prefetch-url":
			return "path is '/nix/store/demo-asset'\n0z792h4fi568p37db5730pqhr6mhc5mxcv285k0k09axz3p89acj", 0, nil
		}
		return "", 0, fmt.Errorf("unexpected command %s %v", name, args)
	})

	flake, err := callJSON(t, s.toolServiceReleaseCheck, map[string]any{"service": "demo", "source": "flake"})
	if err != nil {
		t.Fatal(err)
	}
	if flake["current_rev"] != tRev || flake["latest_rev"] != tRev2 {
		t.Fatalf("flake revs = %v", flake)
	}
	if flake["update_available"] != true || flake["matches_manifest"] != false {
		t.Fatalf("flake update flags = %v", flake)
	}
	if flake["computed_hash"] != tNar {
		t.Fatalf("flake computed_hash = %v, want %v", flake["computed_hash"], tNar)
	}

	rel, err := callJSON(t, s.toolServiceReleaseCheck, map[string]any{"service": "demo", "source": "release"})
	if err != nil {
		t.Fatal(err)
	}
	if rel["current_tag"] != "v1.0.0" || rel["latest_tag"] != "v2.0.0" {
		t.Fatalf("release tags = %v", rel)
	}
	if rel["update_available"] != true || rel["matches_manifest"] != false {
		t.Fatalf("release flags = %v", rel)
	}
	if rel["computed_hash"] != tSha2 {
		t.Fatalf("release computed_hash = %v, want %v", rel["computed_hash"], tSha2)
	}

	// Up-to-date release tag still computes the hash from the tag and matches.
	rel2, err := callJSON(t, s.toolServiceReleaseCheck, map[string]any{"service": "demo", "source": "release", "ref": "v1.0.0"})
	if err != nil {
		t.Fatal(err)
	}
	if rel2["latest_tag"] != "v1.0.0" || rel2["update_available"] != false {
		t.Fatalf("pinned release flags = %v", rel2)
	}

	// Manifest must be untouched.
	b, _ := os.ReadFile(filepath.Join(s.cfg.RepoDir, "taskfiles", "service-manifest.json"))
	if string(b) != testManifest {
		t.Fatal("service_release_check must not mutate the manifest")
	}
}

func TestServiceReleaseCheckRejections(t *testing.T) {
	s, _ := newDeployTestServer(t, testManifest, testLock(tRev), nil)
	called := false
	s.execFn = func(time.Duration, string, []string, string, ...string) (string, int, error) {
		called = true
		return "", 0, nil
	}
	bad := []map[string]any{
		{"service": "unknown"},
		{"service": "../demo"},
		{"service": "demo/../../etc"},
		{"service": "demo", "ref": "../evil"},
		{"service": "demo", "ref": "a/b"},
		{"service": "demo", "ref": "v1\n"},
		{"service": "demo", "source": "url"},
		{"service": "demo", "source": "http://169.254.169.254/"},
	}
	for _, args := range bad {
		if _, err := callJSON(t, s.toolServiceReleaseCheck, args); err == nil {
			t.Fatalf("expected rejection for %v", args)
		}
	}
	if called {
		t.Fatal("rejected arguments must not run any command")
	}
	s2, _ := newDeployTestServer(t, testManifest, testLock(tRev), func(c *Config) {
		c.DeployRepos = []string{"acme/other"}
	})
	if _, err := callJSON(t, s2.toolServiceReleaseCheck, map[string]any{"service": "demo", "source": "flake"}); err == nil || !strings.Contains(err.Error(), "allowlist") {
		t.Fatalf("expected allowlist refusal, got %v", err)
	}
}

func TestServiceReleaseCheckQuotaFallbackAndRedaction(t *testing.T) {
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "API rate limit exceeded", http.StatusForbidden)
	}))
	defer gh.Close()
	s, _ := newDeployTestServer(t, testManifest, testLock(tRev), nil)
	s.deployGHBase = gh.URL
	_, s.execFn = stubExec(t, func(name string, args []string) (string, int, error) {
		switch name {
		case "git":
			if len(args) >= 3 && args[0] == "ls-remote" {
				return tRev2 + "\trefs/heads/master\n", 0, nil
			}
		case "nix":
			if len(args) >= 3 && args[1] == "metadata" {
				return `{"revision":"` + tRev2 + `","narHash":"` + tNar + `"}`, 0, nil
			}
		}
		return "", 0, fmt.Errorf("unexpected command %s %v", name, args)
	})
	out, err := callJSON(t, s.toolServiceReleaseCheck, map[string]any{"service": "demo", "source": "flake"})
	if err != nil {
		t.Fatal(err)
	}
	if out["latest_rev"] != tRev2 || out["update_available"] != true {
		t.Fatalf("fallback result = %v", out)
	}
	cmds := out["commands"].([]any)
	found := false
	for _, c := range cmds {
		if strings.Contains(c.(string), "git ls-remote") {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected git ls-remote fallback in commands: %v", cmds)
	}

	// Fallback error must be redacted: a bearer token in command stderr never surfaces.
	s2, _ := newDeployTestServer(t, testManifest, testLock(tRev), nil)
	s2.deployGHBase = gh.URL
	s2.execFn = func(time.Duration, string, []string, string, ...string) (string, int, error) {
		return "Authorization: Bearer " + "dummy" + "tokenxyz", 128, fmt.Errorf("exit 128")
	}
	_, err = callJSON(t, s2.toolServiceReleaseCheck, map[string]any{"service": "demo", "source": "flake"})
	if err == nil {
		t.Fatal("expected an error when both API and fallback fail")
	}
	if strings.Contains(err.Error(), "dummy"+"tokenxyz") {
		t.Fatalf("error leaked a bearer token: %v", err)
	}
}

func TestServiceDeployNotDeployableGuard(t *testing.T) {
	manifest := strings.Replace(testManifest, `"deployTask": "services:deploy:demo"`, `"deployable": false, "deployTask": "services:deploy:demo"`, 1)
	s, _ := newDeployTestServer(t, manifest, testLock(tRev), func(c *Config) { c.DeployEnabled = true })
	s.execFn = func(_ time.Duration, _ string, _ []string, name string, args ...string) (string, int, error) {
		if name == "git" && len(args) > 0 && args[0] == "status" {
			return "", 0, nil
		}
		return "", 1, fmt.Errorf("unexpected command %s %v", name, args)
	}
	_, err := callJSON(t, s.toolServiceDeploy, map[string]any{"service": "demo", "dry_run": false, "confirm": true})
	if err == nil || !strings.Contains(err.Error(), "not-deployable") {
		t.Fatalf("expected not-deployable refusal, got err=%v", err)
	}
}

func TestDeployDropinPathNixOSWritable(t *testing.T) {
	t.Setenv("HOME", "/home/testuser")
	if got := deployDropinPath("demo.service", "system"); got != "/run/systemd/system/demo.service.d/deploy-manifest.conf" {
		t.Fatalf("system drop-in path = %q", got)
	}
	if got := deployDropinPath("demo.service", "user"); got != "/home/testuser/.config/systemd/user/demo.service.d/deploy-manifest.conf" {
		t.Fatalf("user drop-in path = %q", got)
	}
	t.Setenv("HOME", "")
	if got := deployDropinPath("demo.service", "user"); !strings.HasPrefix(got, "/") {
		t.Fatalf("user drop-in path must stay absolute when HOME is unset: %q", got)
	}
}

func TestDeploySudoEnvOverride(t *testing.T) {
	t.Setenv("FLEET_DEPLOY_SUDO", "")
	s := &Server{}
	if got := s.deploySudo(); got != "sudo" {
		t.Fatalf("default sudo = %q", got)
	}
	t.Setenv("FLEET_DEPLOY_SUDO", "/run/wrappers/bin/sudo")
	if got := s.deploySudo(); got != "/run/wrappers/bin/sudo" {
		t.Fatalf("override sudo = %q", got)
	}
}
