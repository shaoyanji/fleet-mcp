package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// ---- command helper -------------------------------------------------------

// run executes a command in dir with an optional extra environment, bounded by
// a timeout, and returns combined stdout, exit code and error.
func run(timeout time.Duration, dir string, env []string, name string, args ...string) (string, int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	if len(env) > 0 {
		cmd.Env = append(cmd.Environ(), env...)
	}
	out, err := cmd.Output()
	code := 0
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			code = ee.ExitCode()
			stderr := strings.TrimSpace(string(ee.Stderr))
			if stderr != "" {
				return strings.TrimSpace(string(out)) + stderr, code, fmt.Errorf("%s: %s", name, stderr)
			}
		}
		return strings.TrimSpace(string(out)), code, err
	}
	return strings.TrimSpace(string(out)), code, nil
}

// ---- inventory ------------------------------------------------------------

type invCache struct {
	mu     sync.Mutex
	path   string
	mtime  time.Time
	size   int64
	doc    map[string]any
	hosts  map[string]any
	loaded bool
}

var inv = &invCache{}

// inventory parses inventory.toml through yq into JSON, cached by mtime+size.
// The inventory is the fleet's compiled truth: roles, status, kind, arch,
// network — fleet_hosts and fleet_host read it, never a host evaluation.
func (s *Server) inventory() (map[string]any, map[string]any, error) {
	path := filepath.Join(s.cfg.RepoDir, "inventory.toml")
	info, err := exec.LookPath("yq")
	if err != nil {
		return nil, nil, errors.New("yq not found on PATH")
	}
	_ = info
	fi, err := statFile(path)
	if err != nil {
		return nil, nil, fmt.Errorf("inventory: %w", err)
	}
	inv.mu.Lock()
	defer inv.mu.Unlock()
	if inv.loaded && inv.path == path && inv.mtime.Equal(fi.modTime) && inv.size == fi.size {
		return inv.doc, inv.hosts, nil
	}
	out, _, err := run(20*time.Second, s.cfg.RepoDir, nil, "yq", "-o=json", ".", path)
	if err != nil {
		return nil, nil, fmt.Errorf("inventory: %w", err)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		return nil, nil, fmt.Errorf("inventory: parse: %w", err)
	}
	hosts, _ := doc["hosts"].(map[string]any)
	if hosts == nil {
		return nil, nil, errors.New("inventory: no [hosts] table")
	}
	inv.path, inv.mtime, inv.size = path, fi.modTime, fi.size
	inv.doc, inv.hosts, inv.loaded = doc, hosts, true
	return doc, hosts, nil
}

// ---- tailscale ------------------------------------------------------------

type tsPeer struct {
	HostName     string   `json:"HostName"`
	DNSName      string   `json:"DNSName"`
	OS           string   `json:"OS"`
	Online       bool     `json:"Online"`
	LastSeen     string   `json:"LastSeen"`
	TailscaleIPs []string `json:"TailscaleIPs"`
	Tags         []string `json:"Tags"`
	ExitNode     bool     `json:"ExitNode"`
	CurAddr      string   `json:"CurAddr"`
	Relay        string   `json:"Relay"`
}

type tsStatus struct {
	BackendState   string            `json:"BackendState"`
	MagicDNSSuffix string            `json:"MagicDNSSuffix"`
	Self           tsPeer            `json:"Self"`
	Peer           map[string]tsPeer `json:"Peer"`
}

func shortName(host string) string {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if i := strings.Index(h, "."); i > 0 {
		h = h[:i]
	}
	return h
}

func (s *Server) tailnet() (*tsStatus, error) {
	if _, err := exec.LookPath("tailscale"); err != nil {
		return nil, errors.New("tailscale not found on PATH")
	}
	out, _, err := run(15*time.Second, "", nil, "tailscale", "status", "--json")
	if err != nil {
		return nil, fmt.Errorf("tailscale status: %w", err)
	}
	var st tsStatus
	if err := json.Unmarshal([]byte(out), &st); err != nil {
		return nil, fmt.Errorf("tailscale status: parse: %w", err)
	}
	if st.BackendState != "Running" {
		return &st, fmt.Errorf("tailscaled backend state is %q", st.BackendState)
	}
	return &st, nil
}

func (st *tsStatus) peers() []tsPeer {
	out := make([]tsPeer, 0, len(st.Peer))
	for _, p := range st.Peer {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].HostName) < strings.ToLower(out[j].HostName) })
	return out
}

func (st *tsStatus) find(host string) *tsPeer {
	want := shortName(host)
	if shortName(st.Self.HostName) == want || shortName(st.Self.DNSName) == want {
		self := st.Self
		self.Online = true
		return &self
	}
	for _, p := range st.Peer {
		if shortName(p.HostName) == want || shortName(p.DNSName) == want {
			pp := p
			return &pp
		}
	}
	return nil
}

// ---- git (nixconfig checkout) --------------------------------------------

type repoState struct {
	Dir       string   `json:"dir"`
	Branch    string   `json:"branch"`
	Head      string   `json:"head"`
	Subject   string   `json:"subject"`
	Committed string   `json:"committed_at"`
	Dirty     bool     `json:"dirty"`
	DirtyList []string `json:"dirty_files,omitempty"`
	Ahead     int      `json:"ahead"`
	Behind    int      `json:"behind"`
	Upstream  string   `json:"upstream,omitempty"`
	Submodule string   `json:"submodule,omitempty"`
}

func (s *Server) git(args ...string) (string, error) {
	out, _, err := run(30*time.Second, s.cfg.RepoDir, nil, "git", args...)
	return out, err
}

func (s *Server) repoState() (*repoState, error) {
	if _, err := exec.LookPath("git"); err != nil {
		return nil, errors.New("git not found on PATH")
	}
	branch, err := s.git("rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return nil, fmt.Errorf("nixconfig repo: %w", err)
	}
	st := &repoState{Dir: s.cfg.RepoDir, Branch: branch}
	st.Head, _ = s.git("rev-parse", "HEAD")
	if fmt1, err := s.git("log", "-1", "--format=%cI"); err == nil {
		st.Committed = fmt1
	}
	if subj, err := s.git("log", "-1", "--format=%s"); err == nil {
		st.Subject = subj
	}
	if por, err := s.git("status", "--porcelain"); err == nil && por != "" {
		st.Dirty = true
		for _, line := range strings.Split(por, "\n") {
			if line = strings.TrimSpace(line); line != "" {
				st.DirtyList = append(st.DirtyList, line)
				if len(st.DirtyList) == 12 {
					st.DirtyList = append(st.DirtyList, "…")
					break
				}
			}
		}
	}
	if up, err := s.git("rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{upstream}"); err == nil {
		st.Upstream = up
		if cnt, err := s.git("rev-list", "--left-right", "--count", "HEAD...@{upstream}"); err == nil {
			fields := strings.Fields(cnt)
			if len(fields) == 2 {
				fmt.Sscanf(fields[0], "%d", &st.Ahead)
				fmt.Sscanf(fields[1], "%d", &st.Behind)
			}
		}
	}
	if sub, err := s.git("submodule", "status", "modules/secrets"); err == nil && sub != "" {
		st.Submodule = strings.TrimSpace(sub)
	}
	return st, nil
}

// ---- sops secrets ---------------------------------------------------------

// secretFiles maps a tool argument to the canonical encrypted file in the
// secrets submodule ({{.SECRETS}}/{{.ENC_*}} in the taskfiles).
func (s *Server) secretFiles() map[string]string {
	return map[string]string{
		"apikeys":     "apikeys.yaml",
		"secrets":     "secrets.yaml",
		"taskfile":    "DE-Taskfile.yaml",
		"fullsecrets": "fullsecrets.yaml",
		"pii":         "pii.yaml",
	}
}

type fileStat struct {
	modTime time.Time
	size    int64
}

func statFile(path string) (fileStat, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return fileStat{}, err
	}
	return fileStat{modTime: fi.ModTime(), size: fi.Size()}, nil
}
