package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// deploy toolset: a versioned manifest of deployable services, MCP tools that
// compute flake/release hashes, update the manifest and deploy one service at a
// time. Every mutating tool defaults to dry_run=true. The public binary carries
// no service, host or repo names: the manifest under NIXCONFIG_DIR and the
// allowlist env vars are the only sources of truth.

var (
	deployMu sync.Mutex

	deployServiceRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	deployRefRe     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,99}$`)
	deployAssetRe   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,127}$`)
	deployRepoRe    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,38}/[A-Za-z0-9][A-Za-z0-9_.-]{0,99}$`)
	deployHex40Re   = regexp.MustCompile(`^[0-9a-f]{40}$`)
	deploySRIRe     = regexp.MustCompile(`^sha256-[A-Za-z0-9+/]{43}=$`)
	deployHostRe    = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{0,63}$`)
	deployInputRe   = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,63}$`)
	deployExeRe     = regexp.MustCompile(`/nix/store/[A-Za-z0-9]{32}-[^ ;]+`)
	deployVerRe     = regexp.MustCompile(`^/nix/store/[a-z0-9]{32}-.*?-([0-9][^/]*)/`)
	deployUnitRe    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9@_.-]{0,99}$`)
)

const deployManifestRel = "taskfiles/service-manifest.json"

type deployManifestDoc struct {
	Version     int                       `json:"version"`
	DefaultHost string                    `json:"defaultHost,omitempty"`
	Services    map[string]map[string]any `json:"services"`
}

func deployTools(s *Server) []tool {
	return []tool{
		{
			Name: "service_manifest",
			Desc: "Read the service deploy manifest at taskfiles/service-manifest.json (under NIXCONFIG_DIR). " +
				"mode=list (default) returns version, defaultHost and one row per service; mode=get needs service and " +
				"returns its full entry; mode=diff compares the declared rev/narHash with the live flake.lock node " +
				"(flakeInput) and reports each unit's ActiveState, running exe (/nix/store path) and version from " +
				"systemctl show. Returns drift rows (field, declared, live) and drifted boolean. Never writes, no secrets. Read-only.",
			Schema: obj(map[string]any{
				"mode":    pStr("list|get|diff (default list)."),
				"service": pStr("Service name from the manifest (required for get; optional filter for diff)."),
			}),
			Run: s.toolServiceManifest,
		},
		{
			Name: "service_hash",
			Desc: "Compute the pinned hash for one manifest service without writing anything. service is required; " +
				"source=flake (default) runs `nix flake metadata --json github:<owner>/<repo>[/<ref>]` (plus " +
				"`nix flake prefetch --json` when metadata omits narHash) and returns rev+narHash; source=release runs " +
				"`nix-prefetch-url --type sha256 <url>` (asset file hash, matching GitHub SHA256SUMS) + `nix hash convert --to sri` " +
				"for the manifest release asset and returns sha256 plus URL. ref overrides the manifest ref/release tag. The repo must " +
				"match the manifest entry and the allowlist (FLEET_DEPLOY_REPOS env overrides; otherwise every manifest " +
				"source is the allowlist). Arbitrary URLs, path traversal and control characters are refused. " +
				"Bounded to 120 s per command. Read-only.",
			Schema: obj(map[string]any{
				"service": pStr("Manifest service name (required)."),
				"source":  pStr("flake|release (default flake)."),
				"ref":     pStr("Optional flake ref (branch, tag or 40-hex rev) or release tag."),
			}, "service"),
			Run: s.toolServiceHash,
		},
		{
			Name: "service_release_check",
			Desc: "Check whether a manifest service has a newer upstream release/commit without writing anything. " +
				"service is required. source=flake|release|auto (default auto). For flake it queries GitHub commits for the " +
				"manifest repo/ref (git ls-remote fallback when the API is unavailable or rate-limited), compares with the " +
				"manifest rev and computes narHash at a newer rev via the existing nix flake metadata path. For release it " +
				"queries GitHub releases/latest (or by ref tag), compares tag and asset sha256 with the manifest release entry " +
				"and computes the SRI sha256 via the existing nix-prefetch-url path. The repo always comes from the allowlisted " +
				"manifest source; arbitrary URLs, path traversal and control characters are refused. Bounded to 120 s per " +
				"command. Read-only, no mutations, no audit.",
			Schema: obj(map[string]any{
				"service": pStr("Manifest service name (required)."),
				"source":  pStr("flake|release|auto (default auto)."),
				"ref":     pStr("Optional branch/tag/ref or release tag override."),
			}, "service"),
			Run: s.toolServiceReleaseCheck,
		},
		{
			Name: "service_manifest_update",
			Desc: "Update flake rev/ref/narHash and release tag/sha256 for ONE allowlisted service in taskfiles/service-manifest.json. " +
				"ref updates only the flake ref/rev/narHash (never release.tag); release_tag updates release.tag and " +
				"recomputes release.sha256 from the release asset unless an explicit release_sha256 is passed. " +
				"dry_run defaults to TRUE: computes the would-be values (nix flake metadata/prefetch when ref/rev is " +
				"given or release_tag is given and no explicit hash is supplied), returns changed fields, guards and " +
				"would_refuse, and writes the manifest only when dry_run=false. update_flake_lock=true runs " +
				"`nix flake lock --update-input <flakeInput>` in the repo after the manifest write. Single-flight, " +
				"fleet_lease conflict check on path:taskfiles/service-manifest.json, exact path confinement, audit JSONL " +
				"at FLEET_DEPLOY_AUDIT_LOG (default ~/.local/state/fleet-mcp/deploy-audit.jsonl) with ts, service, field, " +
				"old, new, dry_run, actor. Execution needs FLEET_DEPLOY_ENABLED=true. Mutating: pass dry_run=false to write.",
			Schema: obj(map[string]any{
				"service":           pStr("Manifest service name (required)."),
				"ref":               pStr("New flake ref (optional; updates flake ref/rev/narHash, never release.tag)."),
				"rev":               pStr("Explicit 40-hex rev (optional)."),
				"narHash":           pStr("Explicit SRI narHash sha256-... (optional)."),
				"release_tag":       pStr("New release tag (optional; updates release.tag and recomputes release.sha256)."),
				"release_sha256":    pStr("Explicit SRI release sha256-... (optional)."),
				"update_flake_lock": pBool("After a real manifest write, run nix flake lock --update-input <flakeInput> (default false)."),
				"dry_run":           pBool("Validate and audit the would-be change without writing the manifest (default true)."),
			}, "service"),
			Run: s.toolServiceManifestUpdate,
		},
		{
			Name: "service_deploy",
			Desc: "Deploy ONE manifest service on an allowlisted host (default the manifest entry/defaultHost). " +
				"dry_run defaults to TRUE: verifies the manifest rev/narHash against live flake.lock, the clean shared " +
				"checkout, live xs claims on the service paths and fleet_lease conflicts, then returns the bounded " +
				"command plan (gates checks:host HOST=<host> MODE=eval and checks:tasks, one nix build per manifest " +
				"package pinned to the manifest rev, per-unit systemd drop-in + restart, health probe). dry_run=false " +
				"also needs FLEET_DEPLOY_ENABLED=true and confirm=true; it acquires the lease, runs the gates, builds, " +
				"restarts only the manifest units, probes health and rolls back on failure. Refuses hosts outside " +
				"FLEET_DEPLOY_HOSTS (default manifest defaultHost), the relay host, the system-one host and lumi. " +
				"FLEET_DEPLOY_SUDO overrides the sudo binary for system drop-ins (NixOS wrappers path). " +
				"Writes audit JSONL. Mutating: pass dry_run=false and confirm=true to activate.",
			Schema: obj(map[string]any{
				"service": pStr("Manifest service name (required)."),
				"host":    pStr("Target host (optional; must be allowlisted)."),
				"dry_run": pBool("Validate and show the plan without changing anything (default true)."),
				"confirm": pBool("Must be true when dry_run=false."),
			}, "service"),
			Run: s.toolServiceDeploy,
		},
	}
}

// ---- manifest helpers ------------------------------------------------------

func (s *Server) manifestPath() (string, error) {
	dir := strings.TrimSpace(s.cfg.RepoDir)
	if dir == "" {
		return "", errors.New("deploy: NIXCONFIG_DIR is not set")
	}
	base := filepath.Join(dir, "taskfiles")
	p := filepath.Clean(filepath.Join(base, "service-manifest.json"))
	if filepath.Dir(p) != filepath.Clean(base) {
		return "", errors.New("deploy: manifest path escapes taskfiles/")
	}
	if fi, err := os.Lstat(p); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return "", errors.New("deploy: manifest path is a symlink (refused)")
	}
	if realBase, err := filepath.EvalSymlinks(base); err == nil {
		if realDir, err2 := filepath.EvalSymlinks(filepath.Dir(p)); err2 == nil && realDir != realBase {
			return "", errors.New("deploy: manifest directory resolves outside taskfiles/ (refused)")
		}
	}
	return p, nil
}

func (s *Server) loadManifest() (*deployManifestDoc, string, error) {
	p, err := s.manifestPath()
	if err != nil {
		return nil, "", err
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return nil, p, fmt.Errorf("deploy: read manifest: %w", err)
	}
	var doc deployManifestDoc
	if err := json.Unmarshal(b, &doc); err != nil {
		return nil, p, fmt.Errorf("deploy: parse manifest: %w", err)
	}
	if doc.Services == nil {
		doc.Services = map[string]map[string]any{}
	}
	if doc.Version == 0 {
		doc.Version = 1
	}
	return &doc, p, nil
}

func writeDeployManifest(path string, doc *deployManifestDoc) error {
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".service-manifest-*.tmp")
	if err != nil {
		return fmt.Errorf("deploy: manifest temp: %w", err)
	}
	name := tmp.Name()
	cleanup := func() { _ = os.Remove(name) }
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("deploy: manifest write: %w", err)
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return err
	}
	if err := os.Rename(name, path); err != nil {
		cleanup()
		return fmt.Errorf("deploy: manifest rename: %w", err)
	}
	return nil
}

func validateServiceName(raw string) (string, error) {
	for _, r := range raw {
		if r < 0x20 || r == 0x7f {
			return "", fmt.Errorf("invalid service name %q (control character refused)", raw)
		}
	}
	name := strings.TrimSpace(raw)
	if name == "" {
		return "", errors.New("service is required")
	}
	if strings.Contains(name, "..") || strings.ContainsAny(name, "/\\") {
		return "", fmt.Errorf("invalid service name %q (path traversal refused)", raw)
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return "", fmt.Errorf("invalid service name %q (control character refused)", raw)
		}
	}
	if !deployServiceRe.MatchString(name) {
		return "", fmt.Errorf("invalid service name %q (want [a-z0-9][a-z0-9._-]*)", raw)
	}
	return name, nil
}

func validateDeployRef(raw string) (string, error) {
	for _, r := range raw {
		if r < 0x20 || r == 0x7f {
			return "", fmt.Errorf("invalid ref %q (control character refused)", raw)
		}
	}
	v := strings.TrimSpace(raw)
	if v == "" {
		return "", nil
	}
	if strings.Contains(v, "..") || strings.ContainsAny(v, "/\\") {
		return "", fmt.Errorf("invalid ref %q (path traversal refused)", raw)
	}
	if !deployRefRe.MatchString(v) {
		return "", fmt.Errorf("invalid ref %q", raw)
	}
	return v, nil
}

func validateDeployAsset(raw string) (string, error) {
	for _, r := range raw {
		if r < 0x20 || r == 0x7f {
			return "", fmt.Errorf("invalid release asset %q (control character refused)", raw)
		}
	}
	v := strings.TrimSpace(raw)
	if v == "" {
		return "", errors.New("release asset is empty")
	}
	if strings.Contains(v, "..") || strings.ContainsAny(v, "/\\") {
		return "", fmt.Errorf("invalid release asset %q (path traversal refused)", raw)
	}
	if !deployAssetRe.MatchString(v) {
		return "", fmt.Errorf("invalid release asset %q", raw)
	}
	return v, nil
}

func validateDeployHost(raw string) (string, error) {
	v := strings.ToLower(strings.TrimSpace(raw))
	if v == "" {
		return "", errors.New("host is required")
	}
	if strings.Contains(v, "..") || strings.ContainsAny(v, "/\\ ") {
		return "", fmt.Errorf("invalid host %q", raw)
	}
	if !deployHostRe.MatchString(v) {
		return "", fmt.Errorf("invalid host %q", raw)
	}
	return v, nil
}

func parseManifestSource(src string) (string, error) {
	src = strings.TrimSpace(src)
	if !strings.HasPrefix(src, "github:") {
		return "", fmt.Errorf("source %q must be github:<owner>/<repo>", src)
	}
	repo := strings.TrimSuffix(strings.TrimPrefix(src, "github:"), ".git")
	if repo == "" || strings.Contains(repo, "..") || !deployRepoRe.MatchString(repo) {
		return "", fmt.Errorf("invalid source repo %q", src)
	}
	return repo, nil
}

func normalizeRepoList(vals []string) []string {
	out := []string{}
	for _, v := range vals {
		v = strings.TrimSpace(v)
		v = strings.TrimPrefix(v, "github:")
		v = strings.TrimSuffix(v, ".git")
		if v == "" || strings.Contains(v, "..") || !deployRepoRe.MatchString(v) {
			continue
		}
		out = append(out, strings.ToLower(v))
	}
	return out
}

// allowedDeployRepos returns the repo allowlist: FLEET_DEPLOY_REPOS when set,
// otherwise every source named by the manifest.
func (s *Server) allowedDeployRepos(doc *deployManifestDoc) map[string]bool {
	out := map[string]bool{}
	if env := normalizeRepoList(s.cfg.DeployRepos); len(env) > 0 {
		for _, r := range env {
			out[r] = true
		}
		return out
	}
	for _, entry := range doc.Services {
		if repo, err := parseManifestSource(str(entry, "source")); err == nil {
			out[strings.ToLower(repo)] = true
		}
	}
	return out
}

func (s *Server) serviceRepo(doc *deployManifestDoc, entry map[string]any) (string, error) {
	repo, err := parseManifestSource(str(entry, "source"))
	if err != nil {
		return "", err
	}
	allowed := s.allowedDeployRepos(doc)
	if !allowed[strings.ToLower(repo)] {
		return "", fmt.Errorf("repo %q is not allowlisted (FLEET_DEPLOY_REPOS/manifest sources)", repo)
	}
	return repo, nil
}

// servicePaths are the repo paths a deploy of this service touches; a live xs
// claim that overlaps any of them refuses the deploy.
func servicePaths(service string) []string {
	return []string{
		deployManifestRel,
		"modules/services/" + service + ".nix",
		"taskfiles/" + service + ".yml",
	}
}

func deployHostAllowlist(cfg *Config, doc *deployManifestDoc) []string {
	out := []string{}
	for _, h := range cfg.DeployHosts {
		h = strings.ToLower(strings.TrimSpace(h))
		if h != "" {
			out = append(out, h)
		}
	}
	if len(out) == 0 && strings.TrimSpace(doc.DefaultHost) != "" {
		out = append(out, strings.ToLower(strings.TrimSpace(doc.DefaultHost)))
	}
	sort.Strings(out)
	return out
}

func deniedDeployHost(host, relayHost string) error {
	h := strings.ToLower(strings.TrimSpace(host))
	if relayHost != "" && h == strings.ToLower(strings.TrimSpace(relayHost)) {
		return fmt.Errorf("host %q is the power-relay host (refused)", host)
	}
	if h == "lumi" || h == "system-one" || h == "systemone" || strings.HasPrefix(h, "system-one-") {
		return fmt.Errorf("host %q is a hard-denied host (refused)", host)
	}
	return nil
}

func validateHealthURL(raw string) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid health URL: %w", err)
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return errors.New("health URL must use https")
	}
	if u.User != nil {
		return errors.New("health URL must not carry credentials")
	}
	h := strings.ToLower(u.Hostname())
	if h == "" || h == "localhost" || strings.HasSuffix(h, ".local") || strings.HasSuffix(h, ".internal") {
		return fmt.Errorf("health URL host %q is refused (SSRF guard)", u.Hostname())
	}
	if ip := net.ParseIP(h); ip != nil {
		if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsUnspecified() || ip.IsLinkLocalMulticast() {
			return fmt.Errorf("health URL IP %q is refused (SSRF guard)", u.Hostname())
		}
	}
	return nil
}

func (s *Server) deployHolder() string {
	actor := strings.TrimSpace(s.cfg.DeployActor)
	if actor == "" {
		actor = "fleet-mcp"
	}
	return "fleet-mcp:" + actor
}

func (s *Server) deployActor() string {
	actor := strings.TrimSpace(s.cfg.DeployActor)
	if actor == "" {
		return "fleet-mcp"
	}
	return actor
}

func (s *Server) deployAuditPath() string {
	p := strings.TrimSpace(s.cfg.DeployAuditLog)
	if p == "" {
		p = expandHome("~/.local/state/fleet-mcp/deploy-audit.jsonl")
	}
	return expandHome(p)
}

func (s *Server) deployAudit(entry map[string]any) bool {
	if entry["ts"] == nil {
		entry["ts"] = s.now().UTC().Format(time.RFC3339)
	}
	if entry["actor"] == nil {
		entry["actor"] = s.deployActor()
	}
	p := s.deployAuditPath()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return false
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return false
	}
	defer f.Close()
	b, err := json.Marshal(entry)
	if err != nil {
		return false
	}
	if _, err := f.Write(append(b, '\n')); err != nil {
		return false
	}
	return true
}

// liveFlakeLock reads repo/flake.lock and returns the locked rev/narHash for a
// flake input (by node name, or by locked owner/repo when the name differs).
func (s *Server) liveFlakeLock(input, repo string) (rev, narHash string, found bool) {
	path := filepath.Join(s.cfg.RepoDir, "flake.lock")
	b, err := os.ReadFile(path)
	if err != nil {
		return "", "", false
	}
	var doc struct {
		Nodes map[string]struct {
			Locked map[string]any `json:"locked"`
		} `json:"nodes"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		return "", "", false
	}
	pick := func(n struct {
		Locked map[string]any `json:"locked"`
	}) (string, string, bool) {
		r := str(n.Locked, "rev")
		h := str(n.Locked, "narHash")
		if r == "" && h == "" {
			return "", "", false
		}
		return r, h, true
	}
	if n, ok := doc.Nodes[input]; ok {
		if r, h, ok2 := pick(n); ok2 {
			return r, h, true
		}
	}
	wantRepo := strings.ToLower(repo)
	if wantRepo == "" {
		return "", "", false
	}
	names := make([]string, 0, len(doc.Nodes))
	for name := range doc.Nodes {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		n := doc.Nodes[name]
		owner := strings.ToLower(str(n.Locked, "owner"))
		rn := strings.ToLower(str(n.Locked, "repo"))
		if owner != "" && rn != "" && owner+"/"+rn == wantRepo {
			if r, h, ok := pick(n); ok {
				return r, h, true
			}
		}
	}
	return "", "", false
}

func (s *Server) unitState(unit, scope string) map[string]any {
	unit = strings.TrimSpace(unit)
	res := map[string]any{"unit": unit, "scope": scope}
	if unit == "" || !deployUnitRe.MatchString(unit) {
		res["available"] = false
		res["error"] = "invalid unit name"
		return res
	}
	if scope == "" {
		scope = "system"
	}
	args := []string{"show", unit, "-p", "ActiveState", "-p", "ExecStart"}
	if scope == "user" {
		args = append([]string{"--user"}, args...)
	}
	out, code, err := s.cmd(10*time.Second, "", nil, "systemctl", args...)
	if err != nil || code != 0 {
		res["available"] = false
		msg := ""
		if err != nil {
			msg = redactPaneText(err.Error())
		}
		res["error"] = msg
		return res
	}
	res["available"] = true
	active, execStart := "", ""
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "ActiveState=") {
			active = strings.TrimPrefix(line, "ActiveState=")
		}
		if strings.HasPrefix(line, "ExecStart=") {
			execStart = strings.TrimPrefix(line, "ExecStart=")
		}
	}
	res["active_state"] = active
	if m := deployExeRe.FindString(execStart); m != "" {
		res["exe"] = m
		if vm := deployVerRe.FindStringSubmatch(m); vm != nil {
			res["version"] = vm[1]
		}
	} else {
		res["exe"] = ""
	}
	return res
}

// ---- service_manifest ------------------------------------------------------

func (s *Server) toolServiceManifest(args json.RawMessage) (any, error) {
	var a struct {
		Mode    string `json:"mode"`
		Service string `json:"service"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("service_manifest: %w", err)
	}
	mode := strings.ToLower(strings.TrimSpace(a.Mode))
	if mode == "" {
		mode = "list"
	}
	if mode != "list" && mode != "get" && mode != "diff" {
		return nil, fmt.Errorf("service_manifest: mode must be list, get or diff (got %q)", a.Mode)
	}
	doc, path, err := s.loadManifest()
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(doc.Services))
	for n := range doc.Services {
		names = append(names, n)
	}
	sort.Strings(names)

	if mode == "list" {
		rows := []map[string]any{}
		for _, n := range names {
			e := doc.Services[n]
			rev := str(e, "rev")
			short := rev
			if len(short) > 12 {
				short = short[:12]
			}
			row := map[string]any{
				"name": n, "kind": str(e, "kind"), "host": str(e, "host"),
				"source": str(e, "source"), "ref": str(e, "ref"), "rev": short,
				"flakeInput": str(e, "flakeInput"), "units": e["units"],
				"deployTask": str(e, "deployTask"),
			}
			if rel, ok := e["release"].(map[string]any); ok {
				row["releaseTag"] = str(rel, "tag")
			}
			rows = append(rows, row)
		}
		relPath := deployManifestRel
		if filepath.Base(path) == "service-manifest.json" {
			relPath = deployManifestRel
		}
		return map[string]any{
			"version": doc.Version, "defaultHost": doc.DefaultHost,
			"count": len(rows), "services": rows, "manifest": relPath,
		}, nil
	}

	if mode == "get" {
		name, err := validateServiceName(a.Service)
		if err != nil {
			return nil, fmt.Errorf("service_manifest: %w", err)
		}
		e, ok := doc.Services[name]
		if !ok {
			return nil, fmt.Errorf("service_manifest: unknown service %q (known: %s)", a.Service, strings.Join(names, ", "))
		}
		return map[string]any{"service": name, "entry": e}, nil
	}

	// mode == diff
	selected := names
	if strings.TrimSpace(a.Service) != "" {
		name, err := validateServiceName(a.Service)
		if err != nil {
			return nil, fmt.Errorf("service_manifest: %w", err)
		}
		if _, ok := doc.Services[name]; !ok {
			return nil, fmt.Errorf("service_manifest: unknown service %q (known: %s)", a.Service, strings.Join(names, ", "))
		}
		selected = []string{name}
	}
	rows := []map[string]any{}
	anyDrift := false
	for _, n := range selected {
		e := doc.Services[n]
		repo, _ := parseManifestSource(str(e, "source"))
		rows = append(rows, s.manifestDiffEntry(n, e, repo))
		if drifted, _ := rows[len(rows)-1]["drifted"].(bool); drifted {
			anyDrift = true
		}
	}
	return map[string]any{
		"version": doc.Version, "defaultHost": doc.DefaultHost,
		"count": len(rows), "services": rows, "drifted": anyDrift,
	}, nil
}

func (s *Server) manifestDiffEntry(name string, e map[string]any, repo string) map[string]any {
	drift := []map[string]any{}
	checks := []map[string]any{}
	flakeInput := str(e, "flakeInput")
	if flakeInput != "" {
		liveRev, liveNar, found := s.liveFlakeLock(flakeInput, repo)
		if !found {
			checks = append(checks, map[string]any{"source": "flake.lock", "input": flakeInput, "status": "input_not_found"})
		} else {
			if dec := str(e, "rev"); dec != liveRev {
				drift = append(drift, map[string]any{"field": "rev", "declared": dec, "live": liveRev})
			}
			if dec := str(e, "narHash"); dec != liveNar {
				drift = append(drift, map[string]any{"field": "narHash", "declared": dec, "live": liveNar})
			}
			checks = append(checks, map[string]any{
				"source": "flake.lock", "input": flakeInput,
				"rev": liveRev, "narHash": liveNar,
				"match": str(e, "rev") == liveRev && str(e, "narHash") == liveNar,
			})
		}
	}
	scope := str(e, "scope")
	if scope == "" {
		scope = "system"
	}
	units := []map[string]any{}
	unitList := stringList(e["units"])
	for _, u := range unitList {
		units = append(units, s.unitState(u, scope))
	}
	out := map[string]any{
		"name": name, "kind": str(e, "kind"), "host": str(e, "host"),
		"rev": str(e, "rev"), "narHash": str(e, "narHash"),
		"flakeInput": flakeInput, "release": e["release"],
		"checks": checks, "units": units, "drift": drift,
		"drifted": len(drift) > 0,
	}
	return out
}

func stringList(v any) []string {
	out := []string{}
	switch t := v.(type) {
	case []any:
		for _, x := range t {
			if s, ok := x.(string); ok && strings.TrimSpace(s) != "" {
				out = append(out, s)
			}
		}
	case []string:
		out = append(out, t...)
	}
	return out
}

// ---- service_hash ----------------------------------------------------------

func (s *Server) computeFlakeHash(repo, ref string) (rev, narHash string, lastModified int64, cmds []string, err error) {
	src := "github:" + repo
	if ref != "" {
		src += "/" + ref
	}
	cmds = append(cmds, "nix flake metadata --json "+src)
	out, code, cerr := s.cmd(120*time.Second, s.cfg.RepoDir, nil, "nix", "flake", "metadata", "--json", src)
	if cerr != nil || code != 0 {
		return "", "", 0, cmds, fmt.Errorf("nix flake metadata failed: %v: %s", cerr, redactPaneText(tailTextOnly(out)))
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		return "", "", 0, cmds, fmt.Errorf("nix flake metadata: parse: %w", err)
	}
	rev = str(m, "revision")
	if rev == "" {
		rev = str(mapOf(m, "locked"), "rev")
	}
	narHash = str(m, "narHash")
	if narHash == "" {
		narHash = str(mapOf(m, "locked"), "narHash")
	}
	if lm, ok := m["lastModified"].(float64); ok {
		lastModified = int64(lm)
	} else if lm, ok := mapOf(m, "locked")["lastModified"].(float64); ok {
		lastModified = int64(lm)
	}
	if narHash == "" || rev == "" {
		// Some Nix versions omit narHash from metadata; prefetch reports it.
		cmds = append(cmds, "nix flake prefetch --json "+src)
		pout, pcode, perr := s.cmd(120*time.Second, s.cfg.RepoDir, nil, "nix", "flake", "prefetch", "--json", src)
		if perr != nil || pcode != 0 {
			return "", "", 0, cmds, fmt.Errorf("nix flake prefetch failed: %v: %s", perr, redactPaneText(tailTextOnly(pout)))
		}
		var pm map[string]any
		if err := json.Unmarshal([]byte(pout), &pm); err != nil {
			return "", "", 0, cmds, fmt.Errorf("nix flake prefetch: parse: %w", err)
		}
		if narHash == "" {
			narHash = str(pm, "hash")
		}
		if narHash == "" {
			narHash = str(mapOf(pm, "locked"), "narHash")
		}
		if rev == "" {
			rev = str(mapOf(pm, "locked"), "rev")
		}
		if lastModified == 0 {
			if lm, ok := mapOf(pm, "locked")["lastModified"].(float64); ok {
				lastModified = int64(lm)
			}
		}
	}
	if !deployHex40Re.MatchString(rev) || !deploySRIRe.MatchString(narHash) {
		return "", "", 0, cmds, fmt.Errorf("hash computation returned malformed values (rev=%q narHash=%q)", rev, narHash)
	}
	return rev, narHash, lastModified, cmds, nil
}

func (s *Server) computeReleaseHash(tag, asset, repo string) (sha, releaseURL string, cmds []string, err error) {
	tag, err = validateDeployRef(tag)
	if err != nil || tag == "" {
		return "", "", cmds, fmt.Errorf("release tag is required and must be valid: %v", err)
	}
	asset, err = validateDeployAsset(asset)
	if err != nil {
		return "", "", cmds, err
	}
	releaseURL = fmt.Sprintf("https://github.com/%s/releases/download/%s/%s", repo, tag, asset)
	cmds = append(cmds, "nix-prefetch-url --type sha256 "+releaseURL)
	out, code, cerr := s.cmd(120*time.Second, "", nil, "nix-prefetch-url", "--type", "sha256", releaseURL)
	if cerr != nil || code != 0 {
		return "", releaseURL, cmds, fmt.Errorf("nix-prefetch-url failed: %v: %s", cerr, redactPaneText(tailTextOnly(out)))
	}
	prefetchHash := ""
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		cand := strings.ToLower(strings.TrimSpace(line))
		if (len(cand) == 64 && strings.Trim(cand, "0123456789abcdef") == "") || (len(cand) == 52 && strings.Trim(cand, "0123456789abcdefghijklmnopqrstuvwxyz") == "") {
			prefetchHash = cand
		}
	}
	if prefetchHash == "" {
		return "", releaseURL, cmds, fmt.Errorf("nix-prefetch-url returned an unexpected hash %q", out)
	}
	cmds = append(cmds, "nix hash convert --hash-algo sha256 --to sri "+prefetchHash)
	sriOut, scode, serr := s.cmd(30*time.Second, "", nil, "nix", "hash", "convert", "--hash-algo", "sha256", "--to", "sri", prefetchHash)
	if serr != nil || scode != 0 {
		return "", releaseURL, cmds, fmt.Errorf("nix hash convert failed: %v: %s", serr, redactPaneText(tailTextOnly(sriOut)))
	}
	sha = strings.TrimSpace(sriOut)
	if !deploySRIRe.MatchString(sha) {
		return "", releaseURL, cmds, fmt.Errorf("nix hash convert returned malformed SRI %q", sha)
	}
	return sha, releaseURL, cmds, nil
}

func tailTextOnly(s string) string {
	t, _ := tailText(s, 1<<10)
	return t
}

func (s *Server) toolServiceHash(args json.RawMessage) (any, error) {
	var a struct {
		Service string `json:"service"`
		Source  string `json:"source"`
		Ref     string `json:"ref"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("service_hash: %w", err)
	}
	service, err := validateServiceName(a.Service)
	if err != nil {
		return nil, fmt.Errorf("service_hash: %w", err)
	}
	source := strings.ToLower(strings.TrimSpace(a.Source))
	if source == "" {
		source = "flake"
	}
	if source != "flake" && source != "release" {
		return nil, fmt.Errorf("service_hash: source must be flake or release (got %q)", a.Source)
	}
	ref, err := validateDeployRef(a.Ref)
	if err != nil {
		return nil, fmt.Errorf("service_hash: %w", err)
	}
	doc, _, err := s.loadManifest()
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(doc.Services))
	for n := range doc.Services {
		names = append(names, n)
	}
	sort.Strings(names)
	entry, ok := doc.Services[service]
	if !ok {
		return nil, fmt.Errorf("service_hash: unknown service %q (known: %s)", a.Service, strings.Join(names, ", "))
	}
	repo, err := s.serviceRepo(doc, entry)
	if err != nil {
		return nil, fmt.Errorf("service_hash: %w", err)
	}
	kind := strings.ToLower(strings.TrimSpace(str(entry, "kind")))
	if source == "flake" {
		if flakeInput := str(entry, "flakeInput"); flakeInput == "" && kind != "flake" && !strings.Contains(kind, "flake") {
			return nil, fmt.Errorf("service_hash: service %q has no flake input (kind %q)", service, str(entry, "kind"))
		}
		if ref == "" {
			ref = str(entry, "ref")
		}
		if ref, err = validateDeployRef(ref); err != nil {
			return nil, fmt.Errorf("service_hash: %w", err)
		}
		rev, narHash, lastMod, cmds, err := s.computeFlakeHash(repo, ref)
		if err != nil {
			return nil, fmt.Errorf("service_hash: %w", err)
		}
		drift := []map[string]any{}
		if aRev := str(entry, "rev"); aRev != rev {
			drift = append(drift, map[string]any{"field": "rev", "manifest": aRev, "computed": rev})
		}
		if aNar := str(entry, "narHash"); aNar != narHash {
			drift = append(drift, map[string]any{"field": "narHash", "manifest": aNar, "computed": narHash})
		}
		out := map[string]any{
			"ok": true, "service": service, "source": "flake", "repo": repo,
			"ref": ref, "rev": rev, "narHash": narHash,
			"last_modified": lastMod, "matches_manifest": len(drift) == 0,
			"drift": drift, "commands": cmds, "note": "read-only: nothing was written",
		}
		return out, nil
	}
	rel, ok := entry["release"].(map[string]any)
	if !ok || rel == nil {
		return nil, fmt.Errorf("service_hash: service %q has no release entry", service)
	}
	tag := ref
	if tag == "" {
		tag = str(rel, "tag")
	}
	asset := str(rel, "asset")
	sha, releaseURL, cmds, err := s.computeReleaseHash(tag, asset, repo)
	if err != nil {
		return nil, fmt.Errorf("service_hash: %w", err)
	}
	drift := []map[string]any{}
	if aSha := str(rel, "sha256"); aSha != sha {
		drift = append(drift, map[string]any{"field": "release.sha256", "manifest": aSha, "computed": sha})
	}
	if aTag := str(rel, "tag"); aTag != tag {
		drift = append(drift, map[string]any{"field": "release.tag", "manifest": aTag, "computed": tag})
	}
	return map[string]any{
		"ok": true, "service": service, "source": "release", "repo": repo,
		"tag": tag, "asset": asset, "url": releaseURL, "sha256": sha,
		"matches_manifest": len(drift) == 0, "drift": drift, "commands": cmds,
		"note": "read-only: nothing was written",
	}, nil
}

// ---- service_release_check -------------------------------------------------

func (s *Server) deployGHGet(ctx context.Context, apiPath string) ([]byte, int, error) {
	base := strings.TrimRight(strings.TrimSpace(s.deployGHBase), "/")
	if base == "" {
		base = "https://api.github.com"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+apiPath, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("User-Agent", "fleet-mcp-deploy/1")
	req.Header.Set("Accept", "application/vnd.github+json")
	tok := strings.TrimSpace(os.Getenv("GITHUB_TOKEN"))
	if tok == "" {
		tok = strings.TrimSpace(os.Getenv("GH_TOKEN"))
	}
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	body, rerr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if rerr != nil {
		return nil, resp.StatusCode, rerr
	}
	return body, resp.StatusCode, nil
}

func (s *Server) githubLatestCommit(repo, ref string) (string, []string, error) {
	cmds := []string{}
	if deployHex40Re.MatchString(ref) {
		return ref, cmds, nil
	}
	q := url.Values{}
	q.Set("per_page", "1")
	if ref != "" {
		q.Set("sha", ref)
	}
	apiPath := "/repos/" + repo + "/commits?" + q.Encode()
	cmds = append(cmds, "GET https://api.github.com"+apiPath)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	body, status, herr := s.deployGHGet(ctx, apiPath)
	if herr == nil && status == 200 {
		var rows []struct {
			SHA string `json:"sha"`
		}
		if json.Unmarshal(body, &rows) == nil && len(rows) > 0 && deployHex40Re.MatchString(rows[0].SHA) {
			return rows[0].SHA, cmds, nil
		}
	}
	refArg := ref
	if refArg == "" {
		refArg = "HEAD"
	}
	urlArg := "https://github.com/" + repo
	cmds = append(cmds, "git ls-remote "+urlArg+" "+refArg)
	out, code, cerr := s.cmd(30*time.Second, "", nil, "git", "ls-remote", urlArg, refArg)
	if cerr != nil || code != 0 {
		return "", cmds, fmt.Errorf("github commits query failed (%v) and git ls-remote failed: %v: %s", herr, cerr, redactPaneText(tailTextOnly(out)))
	}
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 1 && deployHex40Re.MatchString(fields[0]) {
			return strings.ToLower(fields[0]), cmds, nil
		}
	}
	return "", cmds, fmt.Errorf("git ls-remote returned no commit for ref %q", refArg)
}

func deployLatestTag(tags []string) string {
	best := ""
	for _, t := range tags {
		if !deployRefRe.MatchString(t) {
			continue
		}
		if best == "" || compareReleaseTag(t, best) > 0 {
			best = t
		}
	}
	return best
}

func compareReleaseTag(a, b string) int {
	pa := strings.Split(strings.TrimPrefix(a, "v"), ".")
	pb := strings.Split(strings.TrimPrefix(b, "v"), ".")
	for i := 0; i < len(pa) || i < len(pb); i++ {
		if i >= len(pa) {
			return -1
		}
		if i >= len(pb) {
			return 1
		}
		na, nerr := strconv.Atoi(pa[i])
		nb, berr := strconv.Atoi(pb[i])
		if nerr == nil && berr == nil {
			if na != nb {
				if na < nb {
					return -1
				}
				return 1
			}
			continue
		}
		if pa[i] < pb[i] {
			return -1
		}
		if pa[i] > pb[i] {
			return 1
		}
	}
	return 0
}

func (s *Server) githubLatestReleaseTag(repo, tag string) (string, []string, error) {
	cmds := []string{}
	apiPath := "/repos/" + repo + "/releases/latest"
	if tag != "" {
		apiPath = "/repos/" + repo + "/releases/tags/" + url.PathEscape(tag)
	}
	cmds = append(cmds, "GET https://api.github.com"+apiPath)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	body, status, herr := s.deployGHGet(ctx, apiPath)
	if herr == nil && status == 200 {
		var rel struct {
			TagName string `json:"tag_name"`
		}
		if json.Unmarshal(body, &rel) == nil && rel.TagName != "" {
			if v, verr := validateDeployRef(rel.TagName); verr == nil && v != "" {
				return v, cmds, nil
			}
		}
	}
	if tag != "" {
		return tag, cmds, nil
	}
	urlArg := "https://github.com/" + repo
	cmds = append(cmds, "git ls-remote --tags --refs "+urlArg)
	out, code, cerr := s.cmd(30*time.Second, "", nil, "git", "ls-remote", "--tags", "--refs", urlArg)
	if cerr != nil || code != 0 {
		return "", cmds, fmt.Errorf("github release query failed (%v) and git ls-remote failed: %v: %s", herr, cerr, redactPaneText(tailTextOnly(out)))
	}
	tags := []string{}
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		if strings.HasPrefix(fields[1], "refs/tags/") {
			tags = append(tags, strings.TrimPrefix(fields[1], "refs/tags/"))
		}
	}
	if latest := deployLatestTag(tags); latest != "" {
		return latest, cmds, nil
	}
	return "", cmds, fmt.Errorf("git ls-remote returned no valid release tag")
}

func (s *Server) toolServiceReleaseCheck(args json.RawMessage) (any, error) {
	var a struct {
		Service string `json:"service"`
		Source  string `json:"source"`
		Ref     string `json:"ref"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("service_release_check: %w", err)
	}
	service, err := validateServiceName(a.Service)
	if err != nil {
		return nil, fmt.Errorf("service_release_check: %w", err)
	}
	source := strings.ToLower(strings.TrimSpace(a.Source))
	if source == "" {
		source = "auto"
	}
	if source != "flake" && source != "release" && source != "auto" {
		return nil, fmt.Errorf("service_release_check: source must be flake, release or auto (got %q)", a.Source)
	}
	ref, err := validateDeployRef(a.Ref)
	if err != nil {
		return nil, fmt.Errorf("service_release_check: %w", err)
	}
	doc, _, err := s.loadManifest()
	if err != nil {
		return nil, err
	}
	entry, ok := doc.Services[service]
	if !ok {
		names := make([]string, 0, len(doc.Services))
		for n := range doc.Services {
			names = append(names, n)
		}
		sort.Strings(names)
		return nil, fmt.Errorf("service_release_check: unknown service %q (known: %s)", a.Service, strings.Join(names, ", "))
	}
	repo, err := s.serviceRepo(doc, entry)
	if err != nil {
		return nil, fmt.Errorf("service_release_check: %w", err)
	}
	kind := strings.ToLower(strings.TrimSpace(str(entry, "kind")))
	if source == "auto" {
		_, hasRelease := entry["release"]
		switch {
		case strings.Contains(kind, "release") && hasRelease:
			source = "release"
		case strings.Contains(kind, "flake") || str(entry, "flakeInput") != "":
			source = "flake"
		case hasRelease:
			source = "release"
		default:
			source = "flake"
		}
	}
	if source == "flake" {
		currentRev := str(entry, "rev")
		refArg := ref
		if refArg == "" {
			refArg = str(entry, "ref")
		}
		latestRev, cmds, err := s.githubLatestCommit(repo, refArg)
		if err != nil {
			return nil, fmt.Errorf("service_release_check: %w", err)
		}
		updateAvailable := latestRev != "" && latestRev != currentRev
		computed := str(entry, "narHash")
		if updateAvailable {
			rev, narHash, _, c2, cerr := s.computeFlakeHash(repo, latestRev)
			cmds = append(cmds, c2...)
			if cerr != nil {
				return nil, fmt.Errorf("service_release_check: %w", cerr)
			}
			computed = narHash
			if rev != "" {
				latestRev = rev
			}
		}
		matches := !updateAvailable && computed == str(entry, "narHash")
		return map[string]any{
			"ok": true, "service": service, "source": "flake", "repo": repo,
			"current_rev": currentRev, "latest_rev": latestRev,
			"current_tag": "", "latest_tag": "",
			"update_available": updateAvailable, "computed_hash": computed,
			"matches_manifest": matches, "commands": cmds,
			"note": "read-only: nothing was written",
		}, nil
	}
	rel, ok := entry["release"].(map[string]any)
	if !ok || rel == nil {
		return nil, fmt.Errorf("service_release_check: service %q has no release entry", service)
	}
	currentTag := str(rel, "tag")
	asset := str(rel, "asset")
	latestTag, cmds, err := s.githubLatestReleaseTag(repo, ref)
	if err != nil {
		return nil, fmt.Errorf("service_release_check: %w", err)
	}
	if latestTag == "" {
		return nil, fmt.Errorf("service_release_check: no release tag found for %q", service)
	}
	tagForHash := latestTag
	sha, releaseURL, c2, err := s.computeReleaseHash(tagForHash, asset, repo)
	cmds = append(cmds, c2...)
	if err != nil {
		return nil, fmt.Errorf("service_release_check: %w", err)
	}
	updateAvailable := latestTag != currentTag
	matches := latestTag == currentTag && sha == str(rel, "sha256")
	return map[string]any{
		"ok": true, "service": service, "source": "release", "repo": repo,
		"current_rev": "", "latest_rev": "",
		"current_tag": currentTag, "latest_tag": latestTag,
		"asset": asset, "url": releaseURL,
		"update_available": updateAvailable, "computed_hash": sha,
		"matches_manifest": matches, "commands": cmds,
		"note": "read-only: nothing was written",
	}, nil
}

// ---- service_manifest_update ----------------------------------------------

func (s *Server) toolServiceManifestUpdate(args json.RawMessage) (any, error) {
	var a struct {
		Service         string `json:"service"`
		Ref             string `json:"ref"`
		Rev             string `json:"rev"`
		NarHash         string `json:"narHash"`
		ReleaseTag      string `json:"release_tag"`
		ReleaseSHA256   string `json:"release_sha256"`
		UpdateFlakeLock bool   `json:"update_flake_lock"`
		DryRun          *bool  `json:"dry_run"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("service_manifest_update: %w", err)
	}
	dryRun := true
	if a.DryRun != nil {
		dryRun = *a.DryRun
	}
	service, err := validateServiceName(a.Service)
	if err != nil {
		return nil, fmt.Errorf("service_manifest_update: %w", err)
	}
	ref, err := validateDeployRef(a.Ref)
	if err != nil {
		return nil, fmt.Errorf("service_manifest_update: %w", err)
	}
	releaseTag, err := validateDeployRef(a.ReleaseTag)
	if err != nil {
		return nil, fmt.Errorf("service_manifest_update: %w", err)
	}
	revIn := strings.TrimSpace(a.Rev)
	if revIn != "" && !deployHex40Re.MatchString(revIn) {
		return nil, fmt.Errorf("service_manifest_update: rev must be 40 lowercase hex chars")
	}
	narIn := strings.TrimSpace(a.NarHash)
	if narIn != "" && !deploySRIRe.MatchString(narIn) {
		return nil, fmt.Errorf("service_manifest_update: narHash must be SRI sha256-...")
	}
	shaIn := strings.TrimSpace(a.ReleaseSHA256)
	if shaIn != "" && !deploySRIRe.MatchString(shaIn) {
		return nil, fmt.Errorf("service_manifest_update: release_sha256 must be SRI sha256-...")
	}
	if dryRun && false {
		return nil, nil
	}
	if !dryRun && !s.cfg.DeployEnabled {
		return nil, fmt.Errorf("service_manifest_update: execution is disabled (FLEET_DEPLOY_ENABLED is not true); dry_run=true still validates")
	}
	if !deployMu.TryLock() {
		return nil, errors.New("service_manifest_update: another deploy/update is running (single-flight)")
	}
	defer deployMu.Unlock()

	doc, path, err := s.loadManifest()
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(doc.Services))
	for n := range doc.Services {
		names = append(names, n)
	}
	sort.Strings(names)
	entry, ok := doc.Services[service]
	if !ok {
		return nil, fmt.Errorf("service_manifest_update: unknown service %q (known: %s)", a.Service, strings.Join(names, ", "))
	}
	repo, err := s.serviceRepo(doc, entry)
	if err != nil {
		return nil, fmt.Errorf("service_manifest_update: %w", err)
	}

	guards := []string{}
	wouldRefuse := false
	addGuard := func(g string) {
		guards = append(guards, g)
		wouldRefuse = true
	}
	if !s.cfg.DeployEnabled {
		addGuard("deploy-disabled")
	}
	holder := s.deployHolder()
	leaseResources := []string{"path:" + deployManifestRel}
	leaseConflicts, _, _, lerr := s.leaseConflicts(leaseResources, holder)
	if lerr != nil {
		addGuard("lease-error")
	} else if len(leaseConflicts) > 0 {
		addGuard("lease-conflict")
	}

	// Compute the desired changes on a copy of the entry.
	rawEntry, _ := json.Marshal(entry)
	var next map[string]any
	_ = json.Unmarshal(rawEntry, &next)
	changes := []map[string]any{}
	record := func(field, oldV, newV string) {
		if oldV == newV {
			return
		}
		changes = append(changes, map[string]any{"field": field, "old": oldV, "new": newV})
	}
	cmds := []string{}
	flakeInput := str(entry, "flakeInput")
	wantFlake := flakeInput != "" && (ref != "" || revIn != "" || narIn != "")
	if wantFlake {
		newRef := ref
		if newRef == "" {
			newRef = str(entry, "ref")
		}
		if ref != "" {
			record("ref", str(entry, "ref"), ref)
			next["ref"] = ref
		}
		newRev, newNar := revIn, narIn
		if newRev == "" || newNar == "" {
			computeRef := newRef
			if newRev != "" {
				computeRef = newRev
			}
			rev, nar, _, c, err := s.computeFlakeHash(repo, computeRef)
			if err != nil {
				return nil, fmt.Errorf("service_manifest_update: %w", err)
			}
			cmds = append(cmds, c...)
			if newRev == "" {
				newRev = rev
			}
			if newNar == "" {
				newNar = nar
			}
		}
		record("rev", str(entry, "rev"), newRev)
		next["rev"] = newRev
		record("narHash", str(entry, "narHash"), newNar)
		next["narHash"] = newNar
	}
	if rel, ok := entry["release"].(map[string]any); ok && rel != nil {
		relCopy := map[string]any{}
		for k, v := range rel {
			relCopy[k] = v
		}
		if releaseTag != "" {
			record("release.tag", str(rel, "tag"), releaseTag)
			relCopy["tag"] = releaseTag
		}
		desiredSHA := shaIn
		if desiredSHA == "" && releaseTag != "" {
			sha, _, c, err := s.computeReleaseHash(releaseTag, str(rel, "asset"), repo)
			if err != nil {
				return nil, fmt.Errorf("service_manifest_update: %w", err)
			}
			cmds = append(cmds, c...)
			desiredSHA = sha
		}
		if desiredSHA != "" {
			record("release.sha256", str(rel, "sha256"), desiredSHA)
			relCopy["sha256"] = desiredSHA
		}
		next["release"] = relCopy
	} else if releaseTag != "" || shaIn != "" {
		return nil, fmt.Errorf("service_manifest_update: service %q has no release entry", service)
	}

	res := map[string]any{
		"ok": true, "dry_run": dryRun, "service": service, "repo": repo,
		"manifest": deployManifestRel, "changed": changes,
		"guards": guards, "would_refuse": wouldRefuse,
		"deploy_enabled": s.cfg.DeployEnabled,
		"lease":          map[string]any{"holder": holder, "resources": leaseResources, "conflicts": leaseConflicts},
		"commands":       cmds,
	}
	if a.UpdateFlakeLock {
		if flakeInput == "" {
			addGuard("no-flake-input")
			res["guards"] = guards
			res["would_refuse"] = wouldRefuse
		} else if !deployInputRe.MatchString(flakeInput) {
			return nil, fmt.Errorf("service_manifest_update: invalid flakeInput %q", flakeInput)
		} else {
			res["flake_lock_plan"] = "nix flake lock --update-input " + flakeInput
		}
	}
	if dryRun {
		for _, ch := range changes {
			s.deployAudit(map[string]any{
				"service": service, "field": str(ch, "field"),
				"old": str(ch, "old"), "new": str(ch, "new"),
				"dry_run": true, "action": "service_manifest_update",
			})
		}
		res["audit_path"] = s.deployAuditPath()
		return res, nil
	}
	if wouldRefuse {
		s.deployAudit(map[string]any{
			"service": service, "field": "update", "old": "", "new": "",
			"dry_run": false, "action": "service_manifest_update", "outcome": "refused",
			"guards": guards,
		})
		return nil, fmt.Errorf("service_manifest_update: refused (%s)", strings.Join(guards, ", "))
	}
	if len(changes) > 0 {
		doc.Services[service] = next
		if err := writeDeployManifest(path, doc); err != nil {
			return nil, err
		}
		for _, ch := range changes {
			s.deployAudit(map[string]any{
				"service": service, "field": str(ch, "field"),
				"old": str(ch, "old"), "new": str(ch, "new"),
				"dry_run": false, "action": "service_manifest_update",
			})
		}
	} else {
		res["note"] = "no fields to update"
	}
	if a.UpdateFlakeLock && flakeInput != "" && deployInputRe.MatchString(flakeInput) && len(changes) > 0 {
		cmds = append(cmds, "nix flake lock --update-input "+flakeInput)
		out, code, cerr := s.cmd(120*time.Second, s.cfg.RepoDir, nil, "nix", "flake", "lock", "--update-input", flakeInput)
		lock := map[string]any{"ran": true, "ok": cerr == nil && code == 0, "exit_code": code}
		if cerr != nil {
			lock["error"] = redactPaneText(truncateStr(cerr.Error(), 400))
		}
		lock["output_tail"] = redactPaneText(tailTextOnly(out))
		res["flake_lock"] = lock
	}
	res["commands"] = cmds
	res["audit_path"] = s.deployAuditPath()
	return res, nil
}

// ---- service_deploy --------------------------------------------------------

func (s *Server) liveClaimOverlap(paths []string) (conflicts []map[string]any, note string) {
	doc, err := s.turnsGet("/v1/events", url.Values{"limit": {"200"}})
	if err != nil {
		return nil, redactPaneText(truncateStr(err.Error(), 200))
	}
	events, _ := doc["events"].([]any)
	type live struct {
		event map[string]any
		ts    string
	}
	bySubject := map[string]live{}
	for _, raw := range events {
		e, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		subj := str(e, "subject")
		ts := str(e, "ts")
		if cur, ok := bySubject[subj]; !ok || ts > cur.ts {
			bySubject[subj] = live{event: e, ts: ts}
		}
	}
	subjects := make([]string, 0, len(bySubject))
	for subj := range bySubject {
		subjects = append(subjects, subj)
	}
	sort.Strings(subjects)
	for _, subj := range subjects {
		e := bySubject[subj].event
		if !strings.HasPrefix(str(e, "outcome"), "in_progress") {
			continue
		}
		claims := []string{}
		switch c := e["claims"].(type) {
		case string:
			for _, p := range strings.Split(c, ",") {
				if p = strings.TrimSpace(p); p != "" {
					claims = append(claims, p)
				}
			}
		case []any:
			for _, x := range c {
				if pv, ok := x.(string); ok && strings.TrimSpace(pv) != "" {
					claims = append(claims, strings.TrimSpace(pv))
				}
			}
		}
		for _, cl := range claims {
			for _, p := range paths {
				if claimOverlaps(cl, p) {
					conflicts = append(conflicts, map[string]any{
						"subject": subj, "claim": cl, "path": p, "ts": str(e, "ts"),
					})
					break
				}
			}
		}
	}
	return conflicts, ""
}

func claimOverlaps(claim, path string) bool {
	c := strings.TrimSuffix(strings.TrimSpace(claim), "/")
	p := strings.TrimSuffix(strings.TrimSpace(path), "/")
	if c == "" || p == "" {
		return false
	}
	if c == p {
		return true
	}
	if strings.HasPrefix(p, c+"/") || strings.HasPrefix(c, p+"/") {
		return true
	}
	return false
}

func (s *Server) defaultDeployProbe(rawURL string) (int, error) {
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("User-Agent", "fleet-mcp-deploy/1")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req.WithContext(ctx))
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	return resp.StatusCode, nil
}

func deployPackageSystem() string {
	switch runtime.GOARCH {
	case "amd64":
		return "x86_64-linux"
	case "arm64":
		return "aarch64-linux"
	}
	return runtime.GOOS + "-" + runtime.GOARCH
}

func entryPackages(entry map[string]any) []string {
	pk, ok := entry["packages"].(map[string]any)
	if !ok {
		return nil
	}
	sys := deployPackageSystem()
	if v, ok := pk[sys]; ok {
		return stringList(v)
	}
	keys := make([]string, 0, len(pk))
	for k := range pk {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if strings.HasSuffix(k, "-linux") {
			if list := stringList(pk[k]); len(list) > 0 {
				return list
			}
		}
	}
	if len(keys) > 0 {
		return stringList(pk[keys[0]])
	}
	return nil
}

func unitCore(service, unit string) string {
	name := strings.TrimSuffix(unit, ".service")
	name = strings.TrimSuffix(name, ".timer")
	name = strings.TrimPrefix(name, service+"-")
	if name == service {
		return service
	}
	return name
}

func (s *Server) acquireDeployLease(resources []string, holder string) error {
	now := s.now().UTC()
	return s.withLeaseLock(func(p string) error {
		doc, err := readLeaseDoc(p)
		if err != nil {
			return err
		}
		expired := splitExpired(doc, now)
		for _, rec := range expired {
			delete(doc.Leases, rec.Resource)
			s.auditLeasePruned([]leaseRecord{rec})
		}
		for _, res := range resources {
			if cur, ok := doc.Leases[res]; ok && !strings.EqualFold(cur.Holder, holder) {
				return fmt.Errorf("lease-conflict: %s is held by %s", res, cur.Holder)
			}
			doc.Leases[res] = leaseRecord{
				Resource: res, Holder: holder, TTLMinutes: defaultLeaseTTLMinutes,
				Reason: "service_deploy", AcquiredAt: now.Format(time.RFC3339),
				RenewedAt: now.Format(time.RFC3339),
				ExpiresAt: now.Add(time.Duration(defaultLeaseTTLMinutes) * time.Minute).UTC().Format(time.RFC3339),
			}
		}
		return writeLeaseDoc(p, doc, now)
	})
}

func (s *Server) releaseDeployLease(resources []string, holder string) {
	now := s.now().UTC()
	_ = s.withLeaseLock(func(p string) error {
		doc, err := readLeaseDoc(p)
		if err != nil {
			return err
		}
		changed := false
		for _, res := range resources {
			if cur, ok := doc.Leases[res]; ok && strings.EqualFold(cur.Holder, holder) {
				delete(doc.Leases, res)
				changed = true
			}
		}
		if !changed {
			return nil
		}
		return writeLeaseDoc(p, doc, now)
	})
}

func (s *Server) toolServiceDeploy(args json.RawMessage) (any, error) {
	var a struct {
		Service string `json:"service"`
		Host    string `json:"host"`
		DryRun  *bool  `json:"dry_run"`
		Confirm bool   `json:"confirm"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("service_deploy: %w", err)
	}
	dryRun := true
	if a.DryRun != nil {
		dryRun = *a.DryRun
	}
	service, err := validateServiceName(a.Service)
	if err != nil {
		return nil, fmt.Errorf("service_deploy: %w", err)
	}
	if !dryRun && !s.cfg.DeployEnabled {
		return nil, fmt.Errorf("service_deploy: execution is disabled (FLEET_DEPLOY_ENABLED is not true); dry_run=true still validates")
	}
	if !dryRun && !a.Confirm {
		return nil, errors.New("service_deploy: activation requires confirm=true when dry_run=false")
	}
	if !deployMu.TryLock() {
		return nil, errors.New("service_deploy: another deploy/update is running (single-flight)")
	}
	defer deployMu.Unlock()

	doc, _, err := s.loadManifest()
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(doc.Services))
	for n := range doc.Services {
		names = append(names, n)
	}
	sort.Strings(names)
	entry, ok := doc.Services[service]
	if !ok {
		return nil, fmt.Errorf("service_deploy: unknown service %q (known: %s)", a.Service, strings.Join(names, ", "))
	}
	hostRaw := strings.TrimSpace(a.Host)
	if hostRaw == "" {
		hostRaw = str(entry, "host")
	}
	if hostRaw == "" {
		hostRaw = doc.DefaultHost
	}
	if hostRaw == "" {
		hostRaw = s.cfg.HostName
	}
	host, err := validateDeployHost(hostRaw)
	if err != nil {
		return nil, fmt.Errorf("service_deploy: %w", err)
	}
	if err := deniedDeployHost(host, s.cfg.RelayHost); err != nil {
		return nil, fmt.Errorf("service_deploy: %w", err)
	}
	allowedHosts := deployHostAllowlist(s.cfg, doc)
	hostAllowed := false
	for _, h := range allowedHosts {
		if h == host {
			hostAllowed = true
		}
	}
	if !hostAllowed {
		return nil, fmt.Errorf("service_deploy: host %q is not allowlisted (allowed: %s; set FLEET_DEPLOY_HOSTS)", host, strings.Join(allowedHosts, ", "))
	}
	if self := strings.ToLower(strings.TrimSpace(s.cfg.HostName)); self != "" && host != self {
		return nil, fmt.Errorf("service_deploy: host %q is not the control host %q; only control-host deploys are supported", host, self)
	}
	repo, err := s.serviceRepo(doc, entry)
	if err != nil {
		return nil, fmt.Errorf("service_deploy: %w", err)
	}

	guards := []string{}
	wouldRefuse := false
	addGuard := func(g string) {
		guards = append(guards, g)
		wouldRefuse = true
	}
	if !s.cfg.DeployEnabled {
		addGuard("deploy-disabled")
	}
	if v, ok := entry["deployable"].(bool); ok && !v {
		addGuard("not-deployable")
	}

	// Manifest hash vs live flake.lock.
	hashCheck := map[string]any{"ok": true}
	flakeInput := str(entry, "flakeInput")
	if flakeInput != "" {
		liveRev, liveNar, found := s.liveFlakeLock(flakeInput, repo)
		switch {
		case !found:
			addGuard("hash-mismatch")
			hashCheck = map[string]any{"ok": false, "status": "flake_input_not_found", "flakeInput": flakeInput}
		case str(entry, "rev") != liveRev || str(entry, "narHash") != liveNar:
			addGuard("hash-mismatch")
			hashCheck = map[string]any{
				"ok": false, "status": "mismatch",
				"declared_rev": str(entry, "rev"), "live_rev": liveRev,
				"declared_narHash": str(entry, "narHash"), "live_narHash": liveNar,
			}
		default:
			hashCheck = map[string]any{
				"ok": true, "status": "match", "flakeInput": flakeInput,
				"rev": liveRev, "narHash": liveNar,
			}
		}
	}
	if health := str(entry, "health"); health != "" {
		if err := validateHealthURL(health); err != nil {
			return nil, fmt.Errorf("service_deploy: %w", err)
		}
	}

	// Shared checkout cleanliness.
	statusOut, _, serr := s.cmd(30*time.Second, s.cfg.RepoDir, nil, "git", "status", "--porcelain")
	dirty := serr != nil || strings.TrimSpace(statusOut) != ""
	if dirty {
		addGuard("dirty-checkout")
	}

	// Live xs claims overlapping the service paths.
	paths := servicePaths(service)
	claimConflicts, claimNote := s.liveClaimOverlap(paths)
	if len(claimConflicts) > 0 {
		addGuard("claim-conflict")
	}

	// fleet_lease conflict check.
	holder := s.deployHolder()
	resources := []string{"host:" + host, "path:" + deployManifestRel}
	leaseConflicts, _, _, lerr := s.leaseConflicts(resources, holder)
	if lerr != nil {
		addGuard("lease-error")
	} else if len(leaseConflicts) > 0 {
		addGuard("lease-conflict")
	}

	// Bounded command plan.
	packages := entryPackages(entry)
	rev := str(entry, "rev")
	units := stringList(entry["units"])
	scope := str(entry, "scope")
	if scope == "" {
		scope = "system"
	}
	health := str(entry, "health")
	plan := []string{}
	buildCmds := []string{}
	for _, pkg := range packages {
		c := fmt.Sprintf("nix build --builders \"\" --no-link --print-out-paths github:%s/%s#%s", repo, rev, pkg)
		plan = append(plan, c)
		buildCmds = append(buildCmds, c)
	}
	unitPlan := []map[string]any{}
	for _, u := range units {
		core := unitCore(service, u)
		pkgMatch := ""
		for _, pkg := range packages {
			if pkg == core {
				pkgMatch = pkg
				break
			}
		}
		row := map[string]any{"unit": u, "scope": scope, "package": pkgMatch}
		if pkgMatch != "" {
			if scope == "user" {
				row["restart"] = "systemctl --user restart " + u
			} else {
				row["restart"] = "systemctl restart " + u
			}
			row["dropin"] = deployDropinPath(u, scope)
			plan = append(plan, str(row, "restart"))
		}
		unitPlan = append(unitPlan, row)
	}
	if health != "" {
		plan = append(plan, "health probe GET "+health)
	}
	gates := []string{"checks:host HOST=" + host + " MODE=eval", "checks:tasks"}

	res := map[string]any{
		"ok": true, "dry_run": dryRun, "service": service, "host": host,
		"repo": repo, "rev": rev, "narHash": str(entry, "narHash"),
		"flake_input": flakeInput, "manifest": deployManifestRel,
		"hash_check": hashCheck, "guards": guards, "would_refuse": wouldRefuse,
		"deploy_enabled": s.cfg.DeployEnabled,
		"lease":          map[string]any{"holder": holder, "resources": resources, "conflicts": leaseConflicts},
		"claims":         map[string]any{"paths": paths, "conflicts": claimConflicts, "note": claimNote},
		"gates":          gates, "packages": packages, "units": unitPlan,
		"commands": plan, "health": health,
	}
	if dryRun {
		outcome := "dry_run"
		if wouldRefuse {
			outcome = "would_refuse"
		}
		s.deployAudit(map[string]any{
			"service": service, "field": "deploy", "old": rev, "new": rev,
			"dry_run": true, "action": "service_deploy", "outcome": outcome,
			"host": host, "guards": guards,
		})
		res["audit_path"] = s.deployAuditPath()
		return res, nil
	}
	if wouldRefuse {
		s.deployAudit(map[string]any{
			"service": service, "field": "deploy", "old": rev, "new": rev,
			"dry_run": false, "action": "service_deploy", "outcome": "refused",
			"host": host, "guards": guards,
		})
		return nil, fmt.Errorf("service_deploy: refused (%s)", strings.Join(guards, ", "))
	}

	// Real execution path (never reached without FLEET_DEPLOY_ENABLED + confirm).
	if err := s.acquireDeployLease(resources, holder); err != nil {
		return nil, fmt.Errorf("service_deploy: %w", err)
	}
	released := false
	release := func() {
		if !released {
			s.releaseDeployLease(resources, holder)
			released = true
		}
	}
	defer release()

	gateFn := s.deployGate
	if gateFn == nil {
		gateFn = func(target, gHost string) (bool, map[string]any) {
			var raw []byte
			if target == "host" {
				raw, _ = json.Marshal(map[string]any{"target": "host", "host": gHost})
			} else {
				raw, _ = json.Marshal(map[string]any{"target": target})
			}
			out, gerr := s.toolNixconfigCheck(raw)
			if gerr != nil {
				return false, map[string]any{"error": gerr.Error()}
			}
			m, _ := out.(map[string]any)
			passed, _ := m["passed"].(bool)
			return passed, m
		}
	}
	gateResults := []map[string]any{}
	for _, gt := range []struct{ target, host string }{{"host", host}, {"tasks", ""}} {
		passed, detail := gateFn(gt.target, gt.host)
		gateResults = append(gateResults, map[string]any{"target": gt.target, "passed": passed, "detail": detail})
		if !passed {
			s.deployAudit(map[string]any{
				"service": service, "field": "deploy", "old": rev, "new": rev,
				"dry_run": false, "action": "service_deploy", "outcome": "gate_failed",
				"host": host, "gate": gt.target,
			})
			return nil, fmt.Errorf("service_deploy: gate %s failed", gt.target)
		}
	}
	res["gate_results"] = gateResults

	outs := map[string]string{}
	for _, pkg := range packages {
		src := fmt.Sprintf("github:%s/%s#%s", repo, rev, pkg)
		out, code, berr := s.cmd(300*time.Second, s.cfg.RepoDir, []string{"NIX_CONFIG=max-jobs = 1"}, "nix", "build", "--builders", "", "--no-link", "--print-out-paths", src)
		if berr != nil || code != 0 || strings.TrimSpace(out) == "" {
			s.deployAudit(map[string]any{
				"service": service, "field": "deploy", "old": rev, "new": rev,
				"dry_run": false, "action": "service_deploy", "outcome": "build_failed",
				"host": host, "package": pkg,
			})
			msg := redactPaneText(tailTextOnly(out))
			return nil, fmt.Errorf("service_deploy: build %s failed: %v: %s", pkg, berr, msg)
		}
		lines := strings.Split(strings.TrimSpace(out), "\n")
		outs[pkg] = strings.TrimSpace(lines[len(lines)-1])
	}
	res["outputs"] = outs

	// Apply per-unit drop-ins and restart only the manifest units.
	type savedDropin struct {
		unit    string
		path    string
		scope   string
		existed bool
		old     string
	}
	activated := []savedDropin{}
	rollback := func() {
		for i := len(activated) - 1; i >= 0; i-- {
			sv := activated[i]
			if sv.scope == "user" {
				if sv.existed {
					_ = os.WriteFile(sv.path, []byte(sv.old), 0o644)
				} else {
					_ = os.Remove(sv.path)
				}
				continue
			}
			if sv.existed {
				tmp, _ := os.CreateTemp("", "deploy-rollback-*")
				if tmp != nil {
					_, _ = tmp.WriteString(sv.old)
					_ = tmp.Close()
					_, _, _ = s.cmd(20*time.Second, "", nil, s.deploySudo(), "-n", "install", "-D", "-m", "0644", tmp.Name(), sv.path)
					_ = os.Remove(tmp.Name())
				}
			} else {
				_, _, _ = s.cmd(20*time.Second, "", nil, s.deploySudo(), "-n", "rm", "-f", sv.path)
			}
		}
		if scope == "user" {
			_, _, _ = s.cmd(30*time.Second, "", nil, "systemctl", "--user", "daemon-reload")
			for _, u := range units {
				_, _, _ = s.cmd(30*time.Second, "", nil, "systemctl", "--user", "restart", u)
			}
		} else {
			_, _, _ = s.cmd(30*time.Second, "", nil, s.deploySudo(), "-n", "systemctl", "daemon-reload")
			for _, u := range units {
				_, _, _ = s.cmd(30*time.Second, "", nil, s.deploySudo(), "-n", "systemctl", "restart", u)
			}
		}
	}
	for _, u := range units {
		core := unitCore(service, u)
		pkg := ""
		for _, p := range packages {
			if p == core {
				pkg = p
			}
		}
		if pkg == "" {
			continue
		}
		exe := filepath.Join(outs[pkg], "bin", pkg)
		dropin := deployDropinPath(u, scope)
		content := "[Service]\nExecStart=\nExecStart=" + exe + "\n"
		sv := savedDropin{unit: u, path: dropin, scope: scope}
		if scope == "user" {
			if old, rerr := os.ReadFile(dropin); rerr == nil {
				sv.existed = true
				sv.old = string(old)
			}
			if err := os.MkdirAll(filepath.Dir(dropin), 0o755); err != nil {
				rollback()
				release()
				return nil, fmt.Errorf("service_deploy: drop-in dir: %w", err)
			}
			if err := os.WriteFile(dropin, []byte(content), 0o644); err != nil {
				rollback()
				release()
				return nil, fmt.Errorf("service_deploy: drop-in write: %w", err)
			}
		} else {
			oldOut, _, oldErr := s.cmd(15*time.Second, "", nil, s.deploySudo(), "-n", "cat", dropin)
			if oldErr == nil {
				sv.existed = true
				sv.old = oldOut
			}
			tmp, terr := os.CreateTemp("", "deploy-dropin-*")
			if terr != nil {
				rollback()
				release()
				return nil, fmt.Errorf("service_deploy: temp drop-in: %w", terr)
			}
			_, _ = tmp.WriteString(content)
			_ = tmp.Close()
			installOut, code, ierr := s.cmd(20*time.Second, "", nil, s.deploySudo(), "-n", "install", "-D", "-m", "0644", tmp.Name(), dropin)
			_ = os.Remove(tmp.Name())
			if ierr != nil || code != 0 {
				rollback()
				release()
				return nil, fmt.Errorf("service_deploy: drop-in install failed for %s: %s", u, redactPaneText(tailTextOnly(installOut)))
			}
		}
		activated = append(activated, sv)
	}
	daemonArgs := []string{"systemctl", "daemon-reload"}
	if scope == "user" {
		daemonArgs = []string{"systemctl", "--user", "daemon-reload"}
	} else {
		daemonArgs = []string{s.deploySudo(), "-n", "systemctl", "daemon-reload"}
	}
	if _, code, derr := s.cmd(30*time.Second, "", nil, daemonArgs[0], daemonArgs[1:]...); derr != nil || code != 0 {
		rollback()
		s.deployAudit(map[string]any{
			"service": service, "field": "deploy", "old": rev, "new": rev,
			"dry_run": false, "action": "service_deploy", "outcome": "rolled_back",
			"host": host, "reason": "daemon-reload",
		})
		release()
		return nil, errors.New("service_deploy: daemon-reload failed; rolled back")
	}
	for _, u := range units {
		var out string
		var code int
		var rerr error
		if scope == "user" {
			out, code, rerr = s.cmd(60*time.Second, "", nil, "systemctl", "--user", "restart", u)
		} else {
			out, code, rerr = s.cmd(60*time.Second, "", nil, s.deploySudo(), "-n", "systemctl", "restart", u)
		}
		if rerr != nil || code != 0 {
			rollback()
			s.deployAudit(map[string]any{
				"service": service, "field": "deploy", "old": rev, "new": rev,
				"dry_run": false, "action": "service_deploy", "outcome": "rolled_back",
				"host": host, "reason": "restart " + u + ": " + redactPaneText(tailTextOnly(out)),
			})
			release()
			return nil, fmt.Errorf("service_deploy: restart %s failed; rolled back", u)
		}
	}
	healthStatus := 0
	if health != "" {
		probe := s.deployProbe
		if probe == nil {
			probe = s.defaultDeployProbe
		}
		st, perr := probe(health)
		healthStatus = st
		if perr != nil || st < 200 || st >= 400 {
			rollback()
			s.deployAudit(map[string]any{
				"service": service, "field": "deploy", "old": rev, "new": rev,
				"dry_run": false, "action": "service_deploy", "outcome": "rolled_back",
				"host": host, "reason": "health probe",
			})
			release()
			return nil, fmt.Errorf("service_deploy: health probe failed (status %d); rolled back", st)
		}
	}
	release()
	s.deployAudit(map[string]any{
		"service": service, "field": "deploy", "old": rev, "new": rev,
		"dry_run": false, "action": "service_deploy", "outcome": "deployed",
		"host": host, "health_status": healthStatus,
	})
	res["deployed"] = true
	res["health_status"] = healthStatus
	res["audit_path"] = s.deployAuditPath()
	return res, nil
}

func deployDropinPath(unit, scope string) string {
	if scope == "user" {
		home, _ := os.UserHomeDir()
		if home == "" {
			home = "/var/empty"
		}
		return filepath.Join(home, ".config", "systemd", "user", unit+".d", "deploy-manifest.conf")
	}
	// NixOS generates /etc/systemd/system from /nix/store (read-only); /run/systemd/system
	// is root-writable and in systemd's drop-in search path. A deploy pin there is
	// ephemeral by design: a reboot returns to the declared NixOS generation.
	return filepath.Join("/run/systemd/system", unit+".d", "deploy-manifest.conf")
}

func (s *Server) deploySudo() string {
	if v := strings.TrimSpace(os.Getenv("FLEET_DEPLOY_SUDO")); v != "" {
		return v
	}
	return "sudo"
}
