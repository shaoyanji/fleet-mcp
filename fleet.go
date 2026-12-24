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
	if s.invFixture != nil {
		hosts, _ := s.invFixture["hosts"].(map[string]any)
		return s.invFixture, hosts, nil
	}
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

// normHost is the join key: lowercase, the first DNS label, spaces to dashes
// (a peer's HostName can be "moto g35 5G" while its DNSName is "moto-g35-5g").
func normHost(host string) string {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if i := strings.Index(h, "."); i > 0 {
		h = h[:i]
	}
	return strings.ReplaceAll(h, " ", "-")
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

// allPeers is self plus every peer (self's Online is true by construction).
func (st *tsStatus) allPeers() []tsPeer {
	self := st.Self
	self.Online = true
	out := make([]tsPeer, 0, len(st.Peer)+1)
	out = append(out, self)
	for _, p := range st.Peer {
		out = append(out, p)
	}
	return out
}

func peerLastSeen(p tsPeer) time.Time {
	t, _ := time.Parse(time.RFC3339Nano, p.LastSeen)
	return t
}

// find resolves a hostname to one peer. Tailscale keeps duplicates when a
// machine re-registers ("penguin" and "penguin-1", both HostName "penguin"),
// so every candidate is scored and the best wins: DNSName exact (3) beats
// HostName exact (2) beats a "-N" duplicate (1); ties go online first, then
// the most recent LastSeen.
func (st *tsStatus) find(host string) *tsPeer {
	want := normHost(host)
	if want == "" {
		return nil
	}
	var best *tsPeer
	var bestScore int
	var bestOnline bool
	var bestSeen time.Time
	for _, p := range st.allPeers() {
		dn, hn := normHost(p.DNSName), normHost(p.HostName)
		score := 0
		switch {
		case dn == want:
			score = 3
		case hn == want:
			score = 2
		case strings.HasPrefix(dn, want+"-") && isSuffixNum(dn[len(want)+1:]):
			score = 1
		}
		if score == 0 {
			continue
		}
		seen := peerLastSeen(p)
		better := score > bestScore ||
			(score == bestScore && p.Online && !bestOnline) ||
			(score == bestScore && p.Online == bestOnline && seen.After(bestSeen))
		if better {
			pp := p
			best, bestScore, bestOnline, bestSeen = &pp, score, p.Online, seen
		}
	}
	return best
}

func isSuffixNum(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func (st *tsStatus) findByIP(ip string) *tsPeer {
	ip = strings.TrimSpace(ip)
	if ip == "" {
		return nil
	}
	for _, p := range st.allPeers() {
		for _, have := range p.TailscaleIPs {
			if have == ip {
				pp := p
				return &pp
			}
		}
	}
	return nil
}

// joinPeer resolves the inventory record to its tailnet peer: the inventory's
// tailscale_ip is the strongest key (it survives renames), then
// tailscale_hostname (the phone's tailnet name differs from its inventory
// name), then the inventory name itself.
func (s *Server) joinPeer(ts *tsStatus, name string, h map[string]any) *tsPeer {
	if ts == nil {
		return nil
	}
	net := mapOf(h, "network")
	if p := ts.findByIP(str(net, "tailscale_ip")); p != nil {
		return p
	}
	if th := str(net, "tailscale_hostname"); th != "" {
		if p := ts.find(th); p != nil {
			return p
		}
	}
	return ts.find(name)
}

// peerView is the one tailnet shape every tool returns: path, no Go zero time
// for an online peer (its LastSeen is 0001-01-01), tags always a list.
func peerView(p *tsPeer) map[string]any {
	path := "relay"
	if p.CurAddr != "" {
		path = "direct"
	}
	tags := p.Tags
	if tags == nil {
		tags = []string{}
	}
	ips := p.TailscaleIPs
	if ips == nil {
		ips = []string{}
	}
	out := map[string]any{
		"host": p.HostName, "dns_name": p.DNSName, "os": p.OS, "online": p.Online,
		"ips": ips, "tags": tags, "exit_node": p.ExitNode, "path": path,
		"cur_addr": p.CurAddr, "relay": p.Relay,
	}
	if ts := peerLastSeen(*p); !ts.IsZero() && !p.Online {
		out["last_seen"] = ts.UTC().Format(time.RFC3339)
	}
	return out
}

// ---- git (nixconfig checkout) --------------------------------------------

type repoState struct {
	Dir       string          `json:"dir"`
	Branch    string          `json:"branch"`
	Head      string          `json:"head"`
	Subject   string          `json:"subject"`
	Committed string          `json:"committed_at"`
	Dirty     bool            `json:"dirty"`
	DirtyList []string        `json:"dirty_files,omitempty"`
	Ahead     int             `json:"ahead"`
	Behind    int             `json:"behind"`
	Upstream  string          `json:"upstream,omitempty"`
	Submodule *submoduleState `json:"submodule,omitempty"`
}

// submoduleState is the parsed `git submodule status` line, so an agent never
// has to read the leading +/- char out of a raw string: state is ok,
// uninitialized, dirty (checkout differs from the index) or conflict, and
// in_sync is true only for ok.
type submoduleState struct {
	Path   string `json:"path"`
	SHA    string `json:"sha"`
	State  string `json:"state"`
	InSync bool   `json:"in_sync"`
	Ref    string `json:"ref,omitempty"`
	Raw    string `json:"raw"`
}

func parseSubmoduleStatus(line string) *submoduleState {
	line = strings.TrimSpace(line)
	if line == "" {
		return nil
	}
	s := &submoduleState{Raw: line}
	state := "ok"
	switch line[0] {
	case '+':
		state = "dirty"
	case '-':
		state = "uninitialized"
	case 'U':
		state = "conflict"
	}
	if line[0] == '+' || line[0] == '-' || line[0] == 'U' {
		line = line[1:]
	}
	fields := strings.Fields(line)
	if len(fields) >= 2 {
		s.SHA, s.Path = fields[0], fields[1]
		if i := strings.Index(line, "("); i > 0 {
			s.Ref = strings.TrimSuffix(strings.TrimSpace(line[i+1:]), ")")
		}
	}
	s.State = state
	s.InSync = state == "ok"
	return s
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
		st.Submodule = parseSubmoduleStatus(sub)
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
