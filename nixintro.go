package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ---- nixconfig_tasks ------------------------------------------------------

type taskEntry struct {
	Name     string           `json:"name"`
	Desc     string           `json:"desc"`
	Summary  string           `json:"summary,omitempty"`
	Shard    string           `json:"shard"`
	Internal bool             `json:"internal,omitempty"`
	Aliases  []string         `json:"aliases,omitempty"`
	Deps     []map[string]any `json:"deps,omitempty"`
	Vars     []string         `json:"vars,omitempty"`
	Kind     string           `json:"kind,omitempty"`
	Cmds     []string         `json:"cmds,omitempty"`
}

// checkKinds parses flake/check-inventory.nix: every checks:* gate with its
// compiled kind (leaf | host | cache). One key per gate, so the file is the
// registry that `checks:check` verifies against the tasks.
func (s *Server) checkKinds() map[string]string {
	out := map[string]string{}
	b, err := os.ReadFile(filepath.Join(s.cfg.RepoDir, "flake", "check-inventory.nix"))
	if err != nil {
		return out
	}
	for _, m := range checkKindRe.FindAllStringSubmatch(string(b), -1) {
		out[m[1]] = m[2]
	}
	return out
}

var checkKindRe = regexp.MustCompile(`"(checks:[^"]+)"\s*=\s*"(leaf|host|cache)"`)

// taskFileList returns Taskfile.yml plus every taskfiles/*.yml, sorted.
func (s *Server) taskFileList() []string {
	files := []string{filepath.Join(s.cfg.RepoDir, "Taskfile.yml")}
	shards, _ := filepath.Glob(filepath.Join(s.cfg.RepoDir, "taskfiles", "*.yml"))
	sort.Strings(shards)
	return append(files, shards...)
}

// allTasks parses every Taskfile through yq (one process, JSON out) and
// returns name → entry. It never executes a task.
func (s *Server) allTasks() (map[string]*taskEntry, error) {
	if _, err := exec.LookPath("yq"); err != nil {
		return nil, errors.New("yq not found on PATH")
	}
	files := s.taskFileList()
	docs := []map[string]any{}
	for _, f := range files {
		out, _, err := run(15*time.Second, s.cfg.RepoDir, nil, "yq", "-o=json", ".", f)
		if err != nil {
			return nil, fmt.Errorf("yq %s: %w", filepath.Base(f), err)
		}
		if strings.TrimSpace(out) == "" || strings.TrimSpace(out) == "null" {
			docs = append(docs, map[string]any{})
			continue
		}
		var doc map[string]any
		if err := json.Unmarshal([]byte(out), &doc); err != nil {
			return nil, fmt.Errorf("taskfile parse %s: %w", filepath.Base(f), err)
		}
		docs = append(docs, doc)
	}
	kinds := s.checkKinds()
	res := map[string]*taskEntry{}
	for i, doc := range docs {
		shardFile := filepath.Base(files[i])
		if i > 0 {
			shardFile = "taskfiles/" + shardFile
		}
		tasks, _ := doc["tasks"].(map[string]any)
		for name, raw := range tasks {
			tm, _ := raw.(map[string]any)
			if tm == nil {
				continue
			}
			e := &taskEntry{Name: name, Shard: shardFile}
			e.Desc = str(tm, "desc")
			e.Summary = strings.TrimSpace(str(tm, "summary"))
			e.Internal = boolOf(tm, "internal")
			for _, a := range listOf(tm, "aliases") {
				if s, ok := a.(string); ok {
					e.Aliases = append(e.Aliases, s)
				}
			}
			if deps, ok := tm["deps"].([]any); ok {
				for _, d := range deps {
					switch dv := d.(type) {
					case string:
						e.Deps = append(e.Deps, map[string]any{"task": dv})
					case map[string]any:
						e.Deps = append(e.Deps, map[string]any{"task": str(dv, "task")})
					}
				}
			}
			if vars, ok := tm["vars"].(map[string]any); ok {
				for k := range vars {
					e.Vars = append(e.Vars, k)
				}
				sort.Strings(e.Vars)
			}
			if kind, ok := kinds[name]; ok {
				e.Kind = kind
			}
			// keep cmds only for full detail (name=), and only the first few
			if cmds, ok := tm["cmds"].([]any); ok {
				for _, c := range cmds {
					if cv, ok := c.(string); ok {
						e.Cmds = append(e.Cmds, cv)
					}
				}
			}
			res[name] = e
		}
	}
	return res, nil
}

func (s *Server) toolNixconfigTasks(args json.RawMessage) (any, error) {
	var a struct {
		Namespace string `json:"namespace"`
		Query     string `json:"query"`
		Name      string `json:"name"`
		Limit     int    `json:"limit"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("nixconfig_tasks: %w", err)
	}
	if err := checkText("query", a.Query, 100); err != nil {
		return nil, fmt.Errorf("nixconfig_tasks: %w", err)
	}
	if err := checkText("namespace", a.Namespace, 60); err != nil {
		return nil, fmt.Errorf("nixconfig_tasks: %w", err)
	}
	if err := checkText("name", a.Name, 120); err != nil {
		return nil, fmt.Errorf("nixconfig_tasks: %w", err)
	}
	lim, clamped := clampInt(a.Limit, 40, 100)
	all, err := s.allTasks()
	if err != nil {
		return nil, fmt.Errorf("nixconfig_tasks: %w", err)
	}
	if a.Name != "" {
		e, ok := all[a.Name]
		if !ok {
			near := nearNames(all, a.Name, 12)
			return nil, fmt.Errorf("nixconfig_tasks: no task %q; near: %s (pass query/namespace to search)", a.Name, strings.Join(near, ", "))
		}
		out := map[string]any{
			"task": e.Name, "desc": e.Desc, "summary": e.Summary, "shard": e.Shard,
			"aliases": strList(e.Aliases), "deps": e.Deps, "vars": strList(e.Vars),
			"kind": e.Kind, "internal": e.Internal,
			"cmds": e.Cmds, "cmd_count": len(e.Cmds),
			"read_only": true, "executed": false,
			"note": "task discovery only: nixconfig_tasks never runs a task",
		}
		if e.Kind == "" {
			out["kind"] = nil
		}
		return out, nil
	}
	ns := strings.ToLower(strings.TrimSpace(a.Namespace))
	q := strings.ToLower(strings.TrimSpace(a.Query))
	names := []string{}
	for n := range all {
		names = append(names, n)
	}
	sort.Strings(names)
	matched := []string{}
	for _, n := range names {
		e := all[n]
		if ns != "" && !(strings.HasPrefix(n, ns+":") || n == ns) {
			continue
		}
		if q != "" && !strings.Contains(strings.ToLower(n+" "+e.Desc), q) {
			continue
		}
		matched = append(matched, n)
	}
	rows := []map[string]any{}
	truncated := false
	for i, n := range matched {
		if i >= lim {
			truncated = true
			break
		}
		e := all[n]
		row := map[string]any{
			"name": e.Name, "desc": e.Desc, "shard": e.Shard,
			"deps": len(e.Deps), "internal": e.Internal,
		}
		if len(e.Aliases) > 0 {
			row["aliases"] = e.Aliases
		}
		if len(e.Vars) > 0 {
			row["vars"] = e.Vars
		}
		if e.Kind != "" {
			row["kind"] = e.Kind
		}
		if e.Summary != "" {
			sm, cut := truncateText(e.Summary, 240)
			row["summary"] = sm
			if cut {
				row["summary_truncated"] = true
			}
		}
		rows = append(rows, row)
	}
	out := map[string]any{
		"count": len(matched), "returned": len(rows), "limit": lim, "limit_clamped": clamped,
		"truncated": truncated, "total_tasks": len(all),
		"filters": map[string]any{"namespace": a.Namespace, "query": a.Query},
		"tasks":   rows,
		"note":    "parsed from Taskfile.yml + taskfiles/*.yml with yq; kind comes from flake/check-inventory.nix; nothing was executed",
	}
	return out, nil
}

// nearNames suggests task names for a typo, self-correcting like fleet_host.
func nearNames(all map[string]*taskEntry, want string, n int) []string {
	w := strings.ToLower(want)
	prefix := w
	if i := strings.Index(w, ":"); i > 0 {
		prefix = w[:i]
	}
	type cand struct {
		name  string
		score int
	}
	cs := []cand{}
	for name := range all {
		l := strings.ToLower(name)
		score := 0
		switch {
		case strings.HasPrefix(l, w):
			score = 4
		case strings.Contains(l, w):
			score = 3
		case strings.HasPrefix(l, prefix+":"):
			score = 2
		case strings.Contains(l, w[:minInt(len(w), 4)]):
			score = 1
		}
		if score > 0 {
			cs = append(cs, cand{name, score})
		}
	}
	sort.Slice(cs, func(i, j int) bool {
		if cs[i].score != cs[j].score {
			return cs[i].score > cs[j].score
		}
		return cs[i].name < cs[j].name
	})
	out := []string{}
	for i, c := range cs {
		if i >= n {
			break
		}
		out = append(out, c.name)
	}
	if len(out) == 0 {
		out = []string{"(none)"}
	}
	return out
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// ---- nixconfig_read -------------------------------------------------------

const readByteCap = 16 << 10

// secretPathDenied is the hard denylist: the sops secrets submodule, the
// encrypted mirrors, plaintext key material, env files. The denylist is
// checked on the resolved path AND on every path component so a symlink
// pointing into the secrets tree cannot launder it.
func secretPathDenied(rel string) bool {
	rel = filepath.ToSlash(filepath.Clean(rel))
	parts := strings.Split(rel, "/")
	for _, p := range parts {
		switch {
		case p == "secrets" && (rel == "modules/secrets" || strings.HasPrefix(rel, "modules/secrets/")):
			return true
		case p == ".git" || p == "node_modules":
			return true
		}
	}
	base := filepath.Base(rel)
	lower := strings.ToLower(base)
	switch {
	case rel == "modules/secrets.yaml" || strings.HasSuffix(rel, "/secrets.yaml") && strings.HasPrefix(rel, "modules/"):
		return true
	case lower == "apikeys.yaml" || lower == "secrets.yaml" || lower == "fullsecrets.yaml" || lower == "de-taskfile.yaml" || lower == "pii.yaml":
		return true
	case strings.HasSuffix(lower, ".age") || strings.HasSuffix(lower, ".key"):
		return true
	case lower == ".env" || strings.HasPrefix(lower, ".env.") || strings.HasSuffix(lower, ".env"):
		return true
	case lower == "id_ed25519" || lower == "id_rsa" || strings.HasPrefix(lower, "id_ed25519") || strings.HasPrefix(lower, "id_rsa"):
		return true
	}
	return false
}

var (
	sopsMetaRe = regexp.MustCompile(`(?m)^sops:\s*$`)
	sopsJSONRe = regexp.MustCompile(`"sops"\s*:`)
	sopsAESRe  = regexp.MustCompile(`ENC\[AES256_GCM,`)
)

// sopsChunkEncrypted reports whether one 4 KiB window carries sops evidence:
// the metadata key (YAML line or JSON key) or a SOPS-AGE ciphertext value.
func sopsChunkEncrypted(b []byte) bool {
	return sopsMetaRe.Match(b) || sopsJSONRe.Match(b) || sopsAESRe.Match(b)
}

// sopsEncrypted is defence in depth: a file that carries a top-level `sops:`
// metadata key is ciphertext whatever its name. SOPS writes that block at the
// BOTTOM of the document, so a head-only peek misses every encrypted file
// larger than the window; check both the first and the last 4 KiB.
func sopsEncrypted(b []byte) bool {
	head := b
	if len(head) > 4096 {
		head = head[:4096]
	}
	if sopsChunkEncrypted(head) {
		return true
	}
	if len(b) > 4096 {
		if sopsChunkEncrypted(b[len(b)-4096:]) {
			return true
		}
	}
	return false
}

// fileSopsEncrypted is the same check against an open file without loading it
// whole: read the first 4 KiB and (when larger) the last 4 KiB via ReadAt, so
// the caller's file offset is untouched.
func fileSopsEncrypted(f *os.File, size int64) bool {
	head := make([]byte, 4096)
	n, _ := f.ReadAt(head, 0)
	if sopsChunkEncrypted(head[:n]) {
		return true
	}
	if size > 4096 {
		tail := make([]byte, 4096)
		n, _ = f.ReadAt(tail, size-4096)
		if sopsChunkEncrypted(tail[:n]) {
			return true
		}
	}
	return false
}

// confine resolves rel against the repo root, refusing traversal and any
// symlink that lands outside the repo.
func (s *Server) confine(rel string) (string, string, error) {
	if strings.ContainsRune(rel, 0) {
		return "", "", errors.New("path contains a NUL byte")
	}
	rel = strings.TrimSpace(rel)
	if rel == "" {
		rel = "."
	}
	for _, seg := range strings.Split(filepath.ToSlash(rel), "/") {
		if seg == ".." {
			return "", "", fmt.Errorf("path traversal refused: %q contains '..'", rel)
		}
	}
	root, err := filepath.EvalSymlinks(s.cfg.RepoDir)
	if err != nil {
		return "", "", fmt.Errorf("repo root: %w", err)
	}
	abs := filepath.Join(root, rel)
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		if os.IsNotExist(err) {
			return "", "", fmt.Errorf("no such path in nixconfig: %q", rel)
		}
		return "", "", fmt.Errorf("resolve %q: %w", rel, err)
	}
	if resolved != root && !strings.HasPrefix(resolved, root+string(os.PathSeparator)) {
		return "", "", fmt.Errorf("path escapes the nixconfig repo: %q", rel)
	}
	cleanRel, err := filepath.Rel(root, resolved)
	if err != nil {
		return "", "", err
	}
	return resolved, filepath.ToSlash(cleanRel), nil
}

func (s *Server) toolNixconfigRead(args json.RawMessage) (any, error) {
	var a struct {
		Mode      string `json:"mode"`
		Path      string `json:"path"`
		Query     string `json:"query"`
		StartLine int    `json:"start_line"`
		MaxLines  int    `json:"max_lines"`
		Limit     int    `json:"limit"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("nixconfig_read: %w", err)
	}
	mode := a.Mode
	if mode == "" {
		mode = "read"
	}
	if !oneOf(mode, []string{"list", "search", "read", "log"}) {
		return nil, fmt.Errorf("nixconfig_read: mode must be list|search|read|log (got %q)", a.Mode)
	}
	if err := checkText("path", a.Path, 300); err != nil {
		return nil, fmt.Errorf("nixconfig_read: %w", err)
	}
	if err := checkText("query", a.Query, 200); err != nil {
		return nil, fmt.Errorf("nixconfig_read: %w", err)
	}
	maxLines, _ := clampInt(a.MaxLines, 120, 200)
	startLine := a.StartLine
	if startLine < 1 {
		startLine = 1
	}
	lim, _ := clampInt(a.Limit, 20, 50)

	rel := a.Path
	if rel == "" {
		rel = "."
	}
	if secretPathDenied(rel) {
		return nil, fmt.Errorf("nixconfig_read: %q is on the secrets denylist (modules/secrets/**, apikeys.yaml, *.age, *.key, .env*): secrets are never readable through this tool", rel)
	}
	root, rerr := filepath.EvalSymlinks(s.cfg.RepoDir)
	if rerr != nil {
		return nil, fmt.Errorf("nixconfig_read: %w", rerr)
	}

	switch mode {
	case "list":
		dir, cleanRel, err := s.confine(rel)
		if err != nil {
			return nil, fmt.Errorf("nixconfig_read: %w", err)
		}
		if secretPathDenied(cleanRel) {
			return nil, fmt.Errorf("nixconfig_read: %q is on the secrets denylist", cleanRel)
		}
		ents, err := os.ReadDir(dir)
		if err != nil {
			return nil, fmt.Errorf("nixconfig_read: %w", err)
		}
		rows := []map[string]any{}
		truncated := false
		for i, e := range ents {
			if i >= lim {
				truncated = true
				break
			}
			info, _ := e.Info()
			row := map[string]any{"name": e.Name(), "dir": e.IsDir()}
			if info != nil {
				row["size"] = info.Size()
			}
			if e.IsDir() {
				row["kind"] = "dir"
			} else {
				row["kind"] = "file"
			}
			rows = append(rows, row)
		}
		return map[string]any{"mode": "list", "path": cleanRel, "count": len(ents), "returned": len(rows), "truncated": truncated, "entries": rows}, nil

	case "read":
		file, cleanRel, err := s.confine(rel)
		if err != nil {
			return nil, fmt.Errorf("nixconfig_read: %w", err)
		}
		if secretPathDenied(cleanRel) {
			return nil, fmt.Errorf("nixconfig_read: %q is on the secrets denylist", cleanRel)
		}
		fi, err := os.Stat(file)
		if err != nil {
			return nil, fmt.Errorf("nixconfig_read: %w", err)
		}
		if fi.IsDir() {
			return nil, fmt.Errorf("nixconfig_read: %q is a directory — use mode=list", cleanRel)
		}
		if fi.Size() > 4<<20 {
			return nil, fmt.Errorf("nixconfig_read: %q is %d bytes, above the 4 MiB read limit", cleanRel, fi.Size())
		}
		b, err := os.ReadFile(file)
		if err != nil {
			return nil, fmt.Errorf("nixconfig_read: %w", err)
		}
		if sopsEncrypted(b) {
			return nil, fmt.Errorf("nixconfig_read: %q carries sops metadata (encrypted) — refused", cleanRel)
		}
		lines := strings.Split(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n")
		total := len(lines)
		if startLine > total {
			return map[string]any{"mode": "read", "path": cleanRel, "total_lines": total, "start_line": startLine, "lines": []any{}, "note": "start_line is past the end of the file"}, nil
		}
		end := startLine - 1 + maxLines
		if end > total {
			end = total
		}
		outLines := []map[string]any{}
		budget := readByteCap
		truncated := false
		for i := startLine - 1; i < end; i++ {
			if budget <= 0 {
				truncated = true
				break
			}
			ln := lines[i]
			lineCut := false
			if len(ln) > budget {
				cut := budget
				for cut > 0 && (ln[cut]&0xC0) == 0x80 {
					cut--
				}
				ln = ln[:cut]
				lineCut = true
			}
			outLines = append(outLines, map[string]any{"n": i + 1, "text": ln})
			budget -= len(ln) + 1
			if lineCut {
				truncated = true
				break
			}
		}
		if end < total {
			truncated = true
		}
		return map[string]any{
			"mode": "read", "path": cleanRel, "total_lines": total, "start_line": startLine,
			"returned": len(outLines), "truncated": truncated, "byte_cap": readByteCap,
			"lines": outLines,
		}, nil

	case "search":
		q := strings.TrimSpace(a.Query)
		if q == "" {
			return nil, errors.New("nixconfig_read: mode=search needs query")
		}
		// search may name a subdirectory to narrow the walk
		walkRoot, cleanRel, err := s.confine(rel)
		if err != nil {
			return nil, fmt.Errorf("nixconfig_read: %w", err)
		}
		if secretPathDenied(cleanRel) {
			return nil, fmt.Errorf("nixconfig_read: %q is on the secrets denylist", cleanRel)
		}
		ql := strings.ToLower(q)
		hits := []map[string]any{}
		scanned, skippedSecrets := 0, 0
		truncated := false
		byteBudget := readByteCap
		stop := errors.New("stop")
		err = filepath.WalkDir(walkRoot, func(p string, d os.DirEntry, err error) error {
			if err != nil || d == nil {
				return nil
			}
			r, rerr := filepath.Rel(root, p)
			if rerr != nil {
				return nil
			}
			r = filepath.ToSlash(r)
			if d.IsDir() {
				if d.Name() == ".git" || d.Name() == "node_modules" {
					return filepath.SkipDir
				}
				if secretPathDenied(r) || secretPathDenied(r+"/x") {
					skippedSecrets++
					return filepath.SkipDir
				}
				return nil
			}
			if secretPathDenied(r) {
				skippedSecrets++
				return nil
			}
			info, ierr := d.Info()
			if ierr != nil || info.Size() > 1<<20 || !info.Mode().IsRegular() {
				return nil
			}
			scanned++
			if scanned > 20000 {
				truncated = true
				return stop
			}
			f, ferr := os.Open(p)
			if ferr != nil {
				return nil
			}
			// One file at a time: close before returning so the walk cannot
			// accumulate open descriptors across 20000 files. A file carrying
			// sops metadata is ciphertext whatever its name, so skip it here
			// as the read path does — head AND tail, because SOPS writes its
			// metadata block at the bottom.
			loopErr := func() error {
				defer f.Close()
				if fileSopsEncrypted(f, info.Size()) {
					skippedSecrets++
					return nil
				}
				rd := bufio.NewReader(f)
				sc := bufio.NewScanner(rd)
				sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
				n := 0
				for sc.Scan() {
					n++
					ln := sc.Text()
					if !strings.Contains(strings.ToLower(ln), ql) {
						continue
					}
					if len(hits) >= lim {
						truncated = true
						return stop
					}
					txt, cut := truncateText(strings.TrimSpace(ln), 240)
					hit := map[string]any{"path": r, "line": n, "text": txt, "truncated": cut}
					hits = append(hits, hit)
					byteBudget -= len(txt)
					if byteBudget <= 0 {
						truncated = true
						return stop
					}
				}
				return nil
			}()
			if loopErr != nil {
				return loopErr
			}
			return nil
		})
		if err != nil && !errors.Is(err, stop) {
			return nil, fmt.Errorf("nixconfig_read: %w", err)
		}
		return map[string]any{
			"mode": "search", "path": cleanRel, "query": q, "count": len(hits),
			"scanned_files": scanned, "skipped_secret_paths": skippedSecrets,
			"truncated": truncated, "byte_cap": readByteCap, "hits": hits,
			"note": "secrets paths are skipped by path and by sops metadata; only a named query returns lines",
		}, nil

	default: // log
		_, cleanRel, err := s.confine(rel)
		if err != nil {
			return nil, fmt.Errorf("nixconfig_read: %w", err)
		}
		if secretPathDenied(cleanRel) {
			return nil, fmt.Errorf("nixconfig_read: %q is on the secrets denylist", cleanRel)
		}
		relForGit := cleanRel
		if relForGit == "." {
			relForGit = ""
		}
		args := []string{"log", "--no-color", fmt.Sprintf("-n%d", lim), "--format=%h|%cI|%s"}
		if relForGit != "" {
			args = append(args, "--", relForGit)
		}
		out, _, gerr := run(30*time.Second, s.cfg.RepoDir, nil, "git", args...)
		if gerr != nil {
			return nil, fmt.Errorf("nixconfig_read: git log: %w", gerr)
		}
		commits := []map[string]any{}
		for _, line := range strings.Split(out, "\n") {
			if line = strings.TrimSpace(line); line == "" {
				continue
			}
			parts := strings.SplitN(line, "|", 3)
			if len(parts) < 3 {
				continue
			}
			commits = append(commits, map[string]any{"sha": parts[0], "date": parts[1], "subject": parts[2]})
		}
		return map[string]any{"mode": "log", "path": cleanRel, "count": len(commits), "commits": commits}, nil
	}
}

// ---- nixconfig_flake ------------------------------------------------------

type flakeNode struct {
	Locked struct {
		LastModified int64  `json:"lastModified"`
		NarHash      string `json:"narHash"`
		Owner        string `json:"owner"`
		Repo         string `json:"repo"`
		Rev          string `json:"rev"`
		Type         string `json:"type"`
		Ref          string `json:"ref"`
	} `json:"locked"`
	Original struct {
		Owner string `json:"owner"`
		Repo  string `json:"repo"`
		Ref   string `json:"ref"`
		Type  string `json:"type"`
	} `json:"original"`
	Inputs map[string]any `json:"inputs"`
}

// heldPins are the inputs the repo deliberately pins: a bump to them is a
// decision, not a refresh. Annotated so an agent reading the lock file sees
// why they are old rather than proposing an update.
var heldPins = map[string]string{
	"nixpkgs-netbook": "Held: netbook is on the pinned 25.11 channel (inventory flake=false); bump by decision, not by update.",
	"nixpkgs-nvidia":  "Held: nvidia driver/kernel pin; bump with the host that needs it, never by a blind flake update.",
}

func (s *Server) toolNixconfigFlake(args json.RawMessage) (any, error) {
	var a struct {
		Input    string `json:"input"`
		HeldOnly bool   `json:"held_only"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("nixconfig_flake: %w", err)
	}
	if err := checkText("input", a.Input, 100); err != nil {
		return nil, fmt.Errorf("nixconfig_flake: %w", err)
	}
	b, err := os.ReadFile(filepath.Join(s.cfg.RepoDir, "flake.lock"))
	if err != nil {
		return nil, fmt.Errorf("nixconfig_flake: %w", err)
	}
	var lock struct {
		Version int                  `json:"version"`
		Root    string               `json:"root"`
		Nodes   map[string]flakeNode `json:"nodes"`
	}
	if err := json.Unmarshal(b, &lock); err != nil {
		return nil, fmt.Errorf("nixconfig_flake: parse: %w", err)
	}
	now := time.Now()
	rows := []map[string]any{}
	names := make([]string, 0, len(lock.Nodes))
	for n := range lock.Nodes {
		names = append(names, n)
	}
	sort.Strings(names)
	want := strings.ToLower(strings.TrimSpace(a.Input))
	for _, n := range names {
		nd := lock.Nodes[n]
		held, isHeld := heldPins[n]
		if a.HeldOnly && !isHeld {
			continue
		}
		if want != "" && !strings.Contains(strings.ToLower(n), want) {
			continue
		}
		row := map[string]any{"input": n, "held": isHeld}
		if isHeld {
			row["held_reason"] = held
		}
		if n == lock.Root {
			row["root"] = true
		}
		t := nd.Locked.Type
		if t == "" {
			t = nd.Original.Type
		}
		if t == "" {
			t = "path"
		}
		row["type"] = t
		owner := nd.Locked.Owner
		if owner == "" {
			owner = nd.Original.Owner
		}
		repo := nd.Locked.Repo
		if repo == "" {
			repo = nd.Original.Repo
		}
		if owner != "" || repo != "" {
			row["owner"] = owner
			row["repo"] = repo
		}
		if nd.Locked.Rev != "" {
			row["rev"] = nd.Locked.Rev
			short := nd.Locked.Rev
			if len(short) > 12 {
				short = short[:12]
			}
			row["rev_short"] = short
		}
		if nd.Locked.Ref != "" {
			row["ref"] = nd.Locked.Ref
		} else if nd.Original.Ref != "" {
			row["ref"] = nd.Original.Ref
		}
		if nd.Locked.NarHash != "" {
			row["nar_hash"] = nd.Locked.NarHash
		}
		if nd.Locked.LastModified > 0 {
			lt := time.Unix(nd.Locked.LastModified, 0).UTC()
			row["last_modified"] = lt.Format(time.RFC3339)
			row["age_days"] = int(now.Sub(lt).Hours() / 24)
		}
		if len(nd.Inputs) > 0 {
			fol := make([]string, 0, len(nd.Inputs))
			for k, v := range nd.Inputs {
				switch tv := v.(type) {
				case string:
					fol = append(fol, k+" → follows "+tv)
				case []any:
					for _, e := range tv {
						if s, ok := e.(string); ok {
							fol = append(fol, k+" → "+s)
						}
					}
				}
			}
			sort.Strings(fol)
			row["follows"] = fol
		}
		rows = append(rows, row)
	}
	heldNames := []string{}
	for n := range heldPins {
		if _, ok := lock.Nodes[n]; ok {
			heldNames = append(heldNames, n)
		}
	}
	sort.Strings(heldNames)
	return map[string]any{
		"lock_version": lock.Version, "root": lock.Root, "node_count": len(lock.Nodes),
		"count": len(rows), "inputs": rows, "held": heldNames,
		"read": "flake.lock parsed in-process: no Nix evaluation, no network",
	}, nil
}

// ---- nixconfig_kg ---------------------------------------------------------

// kgLock serialises knowledge-graph lookups: the first stats call cost 5.7 s
// of Nix/iets on control's a small CPU budget, and two of them at once is how a small host
// stops answering.
var kgLock = make(chan struct{}, 1)

func (s *Server) toolNixconfigKg(args json.RawMessage) (any, error) {
	var a struct {
		Mode   string `json:"mode"`
		Target string `json:"target"`
		Limit  int    `json:"limit"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("nixconfig_kg: %w", err)
	}
	mode := a.Mode
	if mode == "" {
		mode = "stats"
	}
	if !oneOf(mode, []string{"stats", "host", "module", "blast", "node"}) {
		return nil, fmt.Errorf("nixconfig_kg: mode must be stats|host|module|blast|node (got %q)", a.Mode)
	}
	if err := checkText("target", a.Target, 300); err != nil {
		return nil, fmt.Errorf("nixconfig_kg: %w", err)
	}
	target := strings.TrimSpace(a.Target)
	if mode != "stats" && target == "" {
		return nil, fmt.Errorf("nixconfig_kg: mode=%s needs target (INVALID_REQUEST)", mode)
	}
	if target != "" && !segRe.MatchString(strings.ReplaceAll(target, "/", "_")) {
		return nil, fmt.Errorf("nixconfig_kg: target %q has characters a graph id never carries", a.Target)
	}
	lim, clamped := clampInt(a.Limit, 30, 100)

	select {
	case kgLock <- struct{}{}:
		defer func() { <-kgLock }()
	default:
		return nil, errors.New("nixconfig_kg: another graph read is running (single-flight). Retry in a few seconds.")
	}

	script := filepath.Join(s.cfg.RepoDir, "scripts", "task", "kg-query.sh")
	argv := []string{script}
	switch mode {
	case "stats":
		argv = append(argv, "stats", "--top", strconv.Itoa(lim), "--json")
	case "host":
		argv = append(argv, "host", target, "--json")
	case "module":
		argv = append(argv, "module", target, "--json")
	case "blast":
		id := target
		if !strings.Contains(id, ":") {
			id = "host:" + target
		}
		argv = append(argv, "blast", id, "--json")
	case "node":
		id := target
		if !strings.Contains(id, ":") {
			return nil, fmt.Errorf("nixconfig_kg: mode=node needs a prefixed id (host:control, module:modules/x.nix, doc:docs/y.md, skill:name, tag:name); got %q", target)
		}
		argv = append(argv, "blast", id, "--json")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "bash", argv...)
	cmd.Dir = s.cfg.RepoDir
	cmd.Env = append(os.Environ(), "NIX_CONFIG=max-jobs = 0")
	out, err := cmd.Output()
	code := 0
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			code = ee.ExitCode()
			msg := strings.TrimSpace(string(ee.Stderr))
			if code == 2 {
				return nil, fmt.Errorf("nixconfig_kg: no_such_node or usage (exit 2): %s", truncateStr(msg, 400))
			}
			if code == 1 {
				return nil, fmt.Errorf("nixconfig_kg: graph unavailable (exit 1): %s", truncateStr(msg, 400))
			}
			return nil, fmt.Errorf("nixconfig_kg: kg-query exit %d: %s", code, truncateStr(msg, 400))
		}
		if ctx.Err() != nil {
			return nil, errors.New("nixconfig_kg: graph read timed out after 90s")
		}
		return nil, fmt.Errorf("nixconfig_kg: %w", err)
	}
	var doc map[string]any
	if jerr := json.Unmarshal(out, &doc); jerr != nil {
		return nil, fmt.Errorf("nixconfig_kg: kg-query answered non-JSON: %s", truncateStr(string(out), 200))
	}
	// shapes: {pattern,arg,count,results:[...]} or blast's {target,impacted_count,impacted_entities}
	result := map[string]any{"mode": mode, "target": target, "limit": lim, "limit_clamped": clamped}
	if ic, ok := doc["impacted_count"]; ok {
		ents, _ := doc["impacted_entities"].([]any)
		total := intOf(doc, "impacted_count")
		if len(ents) > lim {
			ents = ents[:lim]
		}
		result["impacted_count"] = ic
		result["returned"] = len(ents)
		result["truncated"] = total > lim
		result["impacted_entities"] = ents
		result["target_id"] = doc["target"]
		return result, nil
	}
	res, _ := doc["results"].([]any)
	total := len(res)
	truncated := false
	if mode == "stats" {
		// results is one stats object plus optional top lists
		result["stats"] = res
		result["truncated"] = false
	} else {
		if len(res) > lim {
			res = res[:lim]
			truncated = true
		}
		result["count"] = total
		result["returned"] = len(res)
		result["truncated"] = truncated
		result["results"] = res
		result["arg"] = doc["arg"]
	}
	if e, ok := doc["error"]; ok {
		result["error"] = e
	}
	if sug, ok := doc["suggestions"]; ok {
		result["suggestions"] = sug
	}
	return result, nil
}

func truncateStr(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
