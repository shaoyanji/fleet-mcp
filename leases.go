package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"time"
)

// fleet_lease — dendritic harness slice 2: time-bounded leases on a host, a
// pane (lane), a repo path or a job id. One active lease per resource, stored
// in ~/.local/state/fleet-mcp/leases.json under flock with atomic
// tmp/fsync/rename. Expired TTLs are pruned (and audited) on every read and
// write. Mutations default to dry_run=true and need FLEET_AGENT_CONTROL_ENABLED.

const (
	defaultLeaseTTLMinutes = 30
	maxLeaseTTLMinutes     = 240
)

var leaseJobRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,99}$`)

type leaseRecord struct {
	Resource   string `json:"resource"`
	Holder     string `json:"holder"`
	TTLMinutes int    `json:"ttl_minutes"`
	Reason     string `json:"reason,omitempty"`
	AcquiredAt string `json:"acquired_at"`
	RenewedAt  string `json:"renewed_at"`
	ExpiresAt  string `json:"expires_at"`
}

type leaseDoc struct {
	Version   int                    `json:"version"`
	UpdatedAt string                 `json:"updated_at,omitempty"`
	Leases    map[string]leaseRecord `json:"leases"`
}

func (s *Server) leasePath() string {
	if p := strings.TrimSpace(s.cfg.LeaseState); p != "" {
		return p
	}
	return expandHome("~/.local/state/fleet-mcp/leases.json")
}

// withLeaseLock runs fn with an exclusive flock on <state>.lock.
func (s *Server) withLeaseLock(fn func(p string) error) error {
	p := s.leasePath()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return fmt.Errorf("lease store: %w", err)
	}
	lock, err := os.OpenFile(p+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("lease lock: %w", err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return fmt.Errorf("lease lock: %w", err)
	}
	defer func() { _ = syscall.Flock(int(lock.Fd()), syscall.LOCK_UN) }()
	return fn(p)
}

func readLeaseDoc(path string) (*leaseDoc, error) {
	doc := &leaseDoc{Version: 1, Leases: map[string]leaseRecord{}}
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return doc, nil
		}
		return nil, fmt.Errorf("lease store: %w", err)
	}
	if len(strings.TrimSpace(string(b))) == 0 {
		return doc, nil
	}
	if err := json.Unmarshal(b, doc); err != nil {
		return nil, fmt.Errorf("lease store: parse: %w", err)
	}
	if doc.Leases == nil {
		doc.Leases = map[string]leaseRecord{}
	}
	return doc, nil
}

// writeLeaseDoc writes atomically: temp file in the same directory, fsync,
// close, rename. The caller holds the flock.
func writeLeaseDoc(path string, doc *leaseDoc, now time.Time) error {
	doc.Version = 1
	doc.UpdatedAt = now.UTC().Format(time.RFC3339)
	b, err := json.MarshalIndent(doc, "", " ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".leases-*.tmp")
	if err != nil {
		return fmt.Errorf("lease store: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpName) }
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("lease store: %w", err)
	}
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("lease store: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("lease store: %w", err)
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return fmt.Errorf("lease store: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		cleanup()
		return fmt.Errorf("lease store: %w", err)
	}
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

func leaseExpired(rec leaseRecord, now time.Time) bool {
	t, err := time.Parse(time.RFC3339, rec.ExpiresAt)
	if err != nil {
		return true
	}
	return !t.After(now)
}

// splitExpired removes leases whose TTL has elapsed and returns them so the
// caller can audit each drop.
func splitExpired(doc *leaseDoc, now time.Time) []leaseRecord {
	pruned := []leaseRecord{}
	for k, rec := range doc.Leases {
		if leaseExpired(rec, now) {
			pruned = append(pruned, rec)
			delete(doc.Leases, k)
		}
	}
	sort.Slice(pruned, func(i, j int) bool { return pruned[i].Resource < pruned[j].Resource })
	return pruned
}

func (s *Server) leaseAudit(entry map[string]any) bool {
	entry["ts"] = s.now().UTC().Format(time.RFC3339)
	if _, ok := entry["actor"]; !ok {
		entry["actor"] = "fleet-mcp@" + s.cfg.HostName
	}
	return s.appendAgentAudit(entry)
}

func (s *Server) auditLeasePruned(pruned []leaseRecord) bool {
	if len(pruned) == 0 {
		return false
	}
	all := true
	for _, rec := range pruned {
		if !s.leaseAudit(map[string]any{
			"action": "fleet_lease_expire", "resource": rec.Resource,
			"holder": rec.Holder, "expires_at": rec.ExpiresAt,
		}) {
			all = false
		}
	}
	return all
}

func leaseView(rec leaseRecord, now time.Time) map[string]any {
	v := map[string]any{
		"resource": rec.Resource, "holder": rec.Holder, "ttl_minutes": rec.TTLMinutes,
		"acquired_at": rec.AcquiredAt, "renewed_at": rec.RenewedAt, "expires_at": rec.ExpiresAt,
	}
	if rec.Reason != "" {
		v["reason"] = rec.Reason
	}
	if t, err := time.Parse(time.RFC3339, rec.ExpiresAt); err == nil {
		left := int(t.Sub(now).Seconds())
		if left < 0 {
			left = 0
		}
		v["expires_in_s"] = left
	}
	return v
}

// validateLeaseResource accepts only the four typed keys: host:<name>,
// pane:<name>, path:<repo-rel>, job:<id>. Host and pane names are checked
// against the compiled inventory.
func (s *Server) validateLeaseResource(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("INVALID_REQUEST: resource is required (host:<name> | pane:<name> | path:<repo-rel> | job:<id>)")
	}
	if len(raw) > 300 || hasControl(raw) {
		return "", fmt.Errorf("INVALID_REQUEST: resource is too long or has control characters")
	}
	kind, val, ok := strings.Cut(raw, ":")
	if !ok {
		return "", fmt.Errorf("INVALID_REQUEST: resource %q must be host:<name>, pane:<name>, path:<repo-rel> or job:<id>", raw)
	}
	kind = strings.ToLower(strings.TrimSpace(kind))
	val = strings.TrimSpace(val)
	switch kind {
	case "host":
		if val == "" {
			return "", fmt.Errorf("INVALID_REQUEST: host resource needs a name: host:<name>")
		}
		_, hosts, err := s.inventory()
		if err != nil {
			return "", err
		}
		for name := range hosts {
			if strings.EqualFold(name, val) {
				return "host:" + name, nil
			}
		}
		names := make([]string, 0, len(hosts))
		for name := range hosts {
			names = append(names, name)
		}
		sort.Strings(names)
		return "", fmt.Errorf("INVALID_REQUEST: unknown host %q (not in inventory.toml); hosts: %s", val, strings.Join(names, ", "))
	case "pane":
		if val == "" {
			return "", fmt.Errorf("INVALID_REQUEST: pane resource needs a lane name: pane:<name>")
		}
		_, decls, err := s.paneDecls()
		if err != nil {
			return "", err
		}
		names := []string{}
		for i := range decls {
			names = append(names, decls[i].Name)
			if strings.EqualFold(decls[i].Name, val) {
				return "pane:" + decls[i].Name, nil
			}
		}
		return "", fmt.Errorf("INVALID_REQUEST: unknown pane %q (not in inventory.toml [panes.windows]); panes: %s", val, strings.Join(names, ", "))
	case "path":
		if val == "" || strings.HasPrefix(val, "/") || strings.Contains(val, "\\") {
			return "", fmt.Errorf("INVALID_REQUEST: path resource must be repo-relative: path:<repo-rel>")
		}
		clean := path.Clean(val)
		if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
			return "", fmt.Errorf("INVALID_REQUEST: path resource must stay inside the repo: path:<repo-rel>")
		}
		if len(clean) > 240 {
			return "", fmt.Errorf("INVALID_REQUEST: path resource is too long (max 240)")
		}
		return "path:" + clean, nil
	case "job":
		if !leaseJobRe.MatchString(val) {
			return "", fmt.Errorf("INVALID_REQUEST: job resource must match [A-Za-z0-9][A-Za-z0-9._:-]{0,99}: job:<id>")
		}
		return "job:" + val, nil
	default:
		return "", fmt.Errorf("INVALID_REQUEST: unknown resource kind %q (use host:<name>, pane:<name>, path:<repo-rel> or job:<id>)", kind)
	}
}

func validLeaseHolder(h string) error {
	if h == "" {
		return fmt.Errorf("holder is required for acquire, renew and release")
	}
	if len(h) > 100 || hasControl(h) {
		return fmt.Errorf("holder is too long (max 100) or has control characters")
	}
	return nil
}

func normalizeLeaseTTL(ttl int) (int, bool) {
	clamped := false
	if ttl == 0 {
		return defaultLeaseTTLMinutes, false
	}
	if ttl < 0 {
		return defaultLeaseTTLMinutes, true
	}
	if ttl > maxLeaseTTLMinutes {
		return maxLeaseTTLMinutes, true
	}
	return ttl, clamped
}

// leaseConflicts returns the active leases on resources that belong to a
// different holder. The read prunes expired entries (and audits each drop).
func (s *Server) leaseConflicts(resources []string, holder string) (conflicts []map[string]any, pruned int, holderLeases []map[string]any, err error) {
	conflicts = []map[string]any{}
	holderLeases = []map[string]any{}
	now := s.now().UTC()
	err = s.withLeaseLock(func(p string) error {
		doc, rerr := readLeaseDoc(p)
		if rerr != nil {
			return rerr
		}
		// Dry view: expired leases are gone even if a later write fails.
		expired := splitExpired(doc, now)
		pruned = len(expired)
		if pruned > 0 {
			if werr := writeLeaseDoc(p, doc, now); werr != nil {
				return werr
			}
			s.auditLeasePruned(expired)
		}
		seen := map[string]bool{}
		for _, res := range resources {
			if res == "" || seen[res] {
				continue
			}
			seen[res] = true
			rec, ok := doc.Leases[res]
			if !ok {
				continue
			}
			if strings.EqualFold(rec.Holder, holder) {
				holderLeases = append(holderLeases, leaseView(rec, now))
				continue
			}
			v := leaseView(rec, now)
			v["conflict"] = true
			v["would_refuse"] = true
			conflicts = append(conflicts, v)
		}
		return nil
	})
	return
}

// listAllLeases returns every active lease, pruning expired entries (with
// audit) under the lock. Used by fleet_tree.
func (s *Server) listAllLeases() ([]leaseRecord, int, error) {
	now := s.now().UTC()
	out := []leaseRecord{}
	pruned := 0
	err := s.withLeaseLock(func(p string) error {
		doc, rerr := readLeaseDoc(p)
		if rerr != nil {
			return rerr
		}
		expired := splitExpired(doc, now)
		pruned = len(expired)
		if pruned > 0 {
			if werr := writeLeaseDoc(p, doc, now); werr != nil {
				return werr
			}
			s.auditLeasePruned(expired)
		}
		for _, rec := range doc.Leases {
			out = append(out, rec)
		}
		return nil
	})
	sort.Slice(out, func(i, j int) bool { return out[i].Resource < out[j].Resource })
	return out, pruned, err
}

func (s *Server) toolFleetLease(args json.RawMessage) (any, error) {
	var a struct {
		Action     string `json:"action"`
		Resource   string `json:"resource"`
		Holder     string `json:"holder"`
		TTLMinutes int    `json:"ttl_minutes"`
		Reason     string `json:"reason"`
		Force      bool   `json:"force"`
		DryRun     *bool  `json:"dry_run"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("fleet_lease: %w", err)
	}
	action := strings.ToLower(strings.TrimSpace(a.Action))
	if action == "" {
		action = "list"
	}
	if action != "list" && action != "acquire" && action != "renew" && action != "release" {
		return nil, fmt.Errorf("fleet_lease: action must be list, acquire, renew or release (got %q)", a.Action)
	}
	holder := strings.TrimSpace(a.Holder)
	reason := strings.TrimSpace(a.Reason)
	if len(reason) > 500 || hasControl(reason) {
		return nil, fmt.Errorf("fleet_lease: reason must be at most 500 characters with no control characters")
	}

	if action == "list" {
		resFilter := ""
		if strings.TrimSpace(a.Resource) != "" {
			r, verr := s.validateLeaseResource(a.Resource)
			if verr != nil {
				return nil, fmt.Errorf("fleet_lease: %w", verr)
			}
			resFilter = r
		}
		now := s.now().UTC()
		out := map[string]any{
			"ok": true, "action": "list", "read_only": true,
			"now": now.Format(time.RFC3339), "store": s.leasePath(),
			"control_enabled": s.cfg.AgentControlEnabled,
			"leases":          []map[string]any{}, "count": 0,
			"pruned_expired": 0, "prune_audit_logged": false,
		}
		err := s.withLeaseLock(func(p string) error {
			doc, rerr := readLeaseDoc(p)
			if rerr != nil {
				return rerr
			}
			expired := splitExpired(doc, now)
			if len(expired) > 0 {
				if werr := writeLeaseDoc(p, doc, now); werr != nil {
					return werr
				}
				out["prune_audit_logged"] = s.auditLeasePruned(expired)
			}
			out["pruned_expired"] = len(expired)
			rows := []map[string]any{}
			for _, rec := range doc.Leases {
				if resFilter != "" && rec.Resource != resFilter {
					continue
				}
				if holder != "" && !strings.EqualFold(rec.Holder, holder) {
					continue
				}
				rows = append(rows, leaseView(rec, now))
			}
			sort.Slice(rows, func(i, j int) bool { return str(rows[i], "resource") < str(rows[j], "resource") })
			out["leases"] = rows
			out["count"] = len(rows)
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("fleet_lease: %w", err)
		}
		return out, nil
	}

	// Mutations: validate arguments, then decide under the lock.
	resource, err := s.validateLeaseResource(a.Resource)
	if err != nil {
		return nil, fmt.Errorf("fleet_lease: %w", err)
	}
	if err := validLeaseHolder(holder); err != nil {
		return nil, fmt.Errorf("fleet_lease: %w", err)
	}
	ttl, ttlClamped := normalizeLeaseTTL(a.TTLMinutes)
	if a.TTLMinutes < 0 {
		return nil, fmt.Errorf("fleet_lease: ttl_minutes must be 0-240 (0 uses the default %d)", defaultLeaseTTLMinutes)
	}
	dryRun := true
	if a.DryRun != nil {
		dryRun = *a.DryRun
	}
	if !dryRun && !s.cfg.AgentControlEnabled {
		return nil, fmt.Errorf("fleet_lease: execution is disabled on %s (FLEET_AGENT_CONTROL_ENABLED is not true); dry_run=true still validates", s.cfg.HostName)
	}
	now := s.now().UTC()
	var res map[string]any
	err = s.withLeaseLock(func(p string) error {
		doc, rerr := readLeaseDoc(p)
		if rerr != nil {
			return rerr
		}
		expired := splitExpired(doc, now)
		if !dryRun && len(expired) > 0 {
			s.auditLeasePruned(expired)
		}
		cur, has := doc.Leases[resource]
		guards := []string{}
		conflict := map[string]any(nil)
		if has && !strings.EqualFold(cur.Holder, holder) {
			cv := leaseView(cur, now)
			cv["conflict"] = true
			conflict = cv
		}
		if conflict != nil && a.Force && reason == "" {
			guards = append(guards, "reason-required")
		} else if conflict != nil && !a.Force {
			guards = append(guards, "lease-conflict")
		}
		wouldRefuse := len(guards) > 0
		if !dryRun && !s.cfg.AgentControlEnabled {
			guards = append(guards, "control-disabled")
			wouldRefuse = true
		}
		out := map[string]any{
			"ok": true, "action": action, "dry_run": dryRun,
			"resource": resource, "holder": holder, "ttl_minutes": ttl,
			"ttl_clamped": ttlClamped, "force": a.Force, "reason": reason,
			"guards": guards, "would_refuse": wouldRefuse,
			"control_enabled": s.cfg.AgentControlEnabled, "store": p,
			"pruned_expired": len(expired), "now": now.Format(time.RFC3339),
		}
		if has && !leaseExpired(cur, now) {
			out["existing"] = leaseView(cur, now)
		}
		if conflict != nil {
			out["conflict"] = conflict
			if !a.Force {
				out["reason_detail"] = fmt.Sprintf("lease-conflict: %s is held by %s until %s; pass force=true with a reason to override", resource, cur.Holder, cur.ExpiresAt)
			} else if reason == "" {
				out["reason_detail"] = "force=true needs a non-empty reason to override another holder"
			}
		}
		expires := func(base time.Time) string {
			return base.Add(time.Duration(ttl) * time.Minute).UTC().Format(time.RFC3339)
		}
		switch action {
		case "acquire":
			if wouldRefuse {
				res = out
				return nil
			}
			if has && strings.EqualFold(cur.Holder, holder) {
				rec := cur
				rec.TTLMinutes = ttl
				rec.RenewedAt = now.Format(time.RFC3339)
				rec.ExpiresAt = expires(now)
				if reason != "" {
					rec.Reason = reason
				}
				out["idempotent"] = true
				out["renewed"] = true
				if !dryRun {
					doc.Leases[resource] = rec
					if werr := writeLeaseDoc(p, doc, now); werr != nil {
						return werr
					}
				}
				out["lease"] = leaseView(rec, now)
				res = out
				return nil
			}
			rec := leaseRecord{
				Resource: resource, Holder: holder, TTLMinutes: ttl, Reason: reason,
				AcquiredAt: now.Format(time.RFC3339), RenewedAt: now.Format(time.RFC3339),
				ExpiresAt: expires(now),
			}
			if conflict != nil {
				out["overridden"] = true
				out["overridden_holder"] = cur.Holder
				out["overridden_expires_at"] = cur.ExpiresAt
			}
			if !dryRun {
				doc.Leases[resource] = rec
				if werr := writeLeaseDoc(p, doc, now); werr != nil {
					return werr
				}
				if conflict != nil {
					out["audit_logged"] = s.leaseAudit(map[string]any{
						"action": "fleet_lease_force_acquire", "resource": resource,
						"holder": holder, "previous_holder": cur.Holder,
						"previous_expires_at": cur.ExpiresAt, "reason": reason, "force": true,
					})
				} else {
					out["audit_logged"] = s.leaseAudit(map[string]any{
						"action": "fleet_lease_acquire", "resource": resource,
						"holder": holder, "reason": reason, "expires_at": rec.ExpiresAt,
					})
				}
			}
			out["lease"] = leaseView(rec, now)
			res = out
			return nil
		case "renew":
			if !has {
				out["would_refuse"] = true
				out["guards"] = append(guards, "lease-not-found")
				out["reason_detail"] = fmt.Sprintf("lease-not-found: no active lease on %s (acquire it first)", resource)
				res = out
				return nil
			}
			if wouldRefuse {
				res = out
				return nil
			}
			if strings.EqualFold(cur.Holder, holder) {
				rec := cur
				rec.TTLMinutes = ttl
				rec.RenewedAt = now.Format(time.RFC3339)
				rec.ExpiresAt = expires(now)
				if reason != "" {
					rec.Reason = reason
				}
				if !dryRun {
					doc.Leases[resource] = rec
					if werr := writeLeaseDoc(p, doc, now); werr != nil {
						return werr
					}
					out["audit_logged"] = s.leaseAudit(map[string]any{
						"action": "fleet_lease_renew", "resource": resource,
						"holder": holder, "expires_at": rec.ExpiresAt,
					})
				}
				out["lease"] = leaseView(rec, now)
				res = out
				return nil
			}
			// force override on renew takes the lease over for this holder.
			rec := leaseRecord{
				Resource: resource, Holder: holder, TTLMinutes: ttl, Reason: reason,
				AcquiredAt: now.Format(time.RFC3339), RenewedAt: now.Format(time.RFC3339),
				ExpiresAt: expires(now),
			}
			out["overridden"] = true
			out["overridden_holder"] = cur.Holder
			out["overridden_expires_at"] = cur.ExpiresAt
			if !dryRun {
				doc.Leases[resource] = rec
				if werr := writeLeaseDoc(p, doc, now); werr != nil {
					return werr
				}
				out["audit_logged"] = s.leaseAudit(map[string]any{
					"action": "fleet_lease_force_renew", "resource": resource,
					"holder": holder, "previous_holder": cur.Holder,
					"previous_expires_at": cur.ExpiresAt, "reason": reason, "force": true,
				})
			}
			out["lease"] = leaseView(rec, now)
			res = out
			return nil
		case "release":
			if !has {
				out["released"] = false
				out["note"] = "no active lease on this resource"
				res = out
				return nil
			}
			if wouldRefuse {
				res = out
				return nil
			}
			if !strings.EqualFold(cur.Holder, holder) {
				// force + reason
				out["overridden"] = true
				out["overridden_holder"] = cur.Holder
				out["released"] = true
				if !dryRun {
					delete(doc.Leases, resource)
					if werr := writeLeaseDoc(p, doc, now); werr != nil {
						return werr
					}
					out["audit_logged"] = s.leaseAudit(map[string]any{
						"action": "fleet_lease_force_release", "resource": resource,
						"holder": holder, "previous_holder": cur.Holder,
						"previous_expires_at": cur.ExpiresAt, "reason": reason, "force": true,
					})
				}
				res = out
				return nil
			}
			out["released"] = true
			if !dryRun {
				delete(doc.Leases, resource)
				if werr := writeLeaseDoc(p, doc, now); werr != nil {
					return werr
				}
				out["audit_logged"] = s.leaseAudit(map[string]any{
					"action": "fleet_lease_release", "resource": resource,
					"holder": holder, "reason": reason,
				})
			}
			res = out
			return nil
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("fleet_lease: %w", err)
	}
	if res == nil {
		return nil, fmt.Errorf("fleet_lease: no result")
	}
	if !dryRun && res["would_refuse"] == true {
		detail := str(res, "reason_detail")
		if detail == "" {
			detail = str(res, "reason")
		}
		return nil, fmt.Errorf("fleet_lease: refused (%s): %s", strings.Join(toStrings(res["guards"]), ", "), detail)
	}
	return res, nil
}

func toStrings(v any) []string {
	out := []string{}
	if arr, ok := v.([]string); ok {
		return arr
	}
	if arr, ok := v.([]any); ok {
		for _, x := range arr {
			if s, ok := x.(string); ok {
				out = append(out, s)
			}
		}
	}
	return out
}

func v7Tools(s *Server) []tool {
	return []tool{
		{
			Name: "fleet_lease",
			Desc: "Time-bounded leases across the dendritic harness: action=list|acquire|renew|release, resource " +
				"(typed keys only: host:<name>, pane:<name>, path:<repo-rel>, job:<id>; host and pane names are checked " +
				"against inventory.toml), holder, ttl_minutes (default 30, max 240), reason, force, dry_run. One active " +
				"lease per resource in ~/.local/state/fleet-mcp/leases.json (flock + atomic tmp/fsync/rename); expired " +
				"TTLs are pruned and audited on read and write. Mutations default dry_run=true and need " +
				"FLEET_AGENT_CONTROL_ENABLED=true. Same holder acquire/renew is idempotent; overriding or releasing " +
				"another holder needs force=true plus a non-empty reason (audit-logged). list is read-only. Active " +
				"leases appear as leaves in fleet_tree and guard fleet_agent_dispatch (pane:<lane> + path:<claim>), " +
				"fleet_wake and fleet_shutdown (host:<host>).",
			Schema: obj(map[string]any{
				"action":      map[string]any{"type": "string", "enum": []string{"list", "acquire", "renew", "release"}, "description": "list (default, read-only) | acquire | renew | release."},
				"resource":    pStr("Typed key: host:<name> | pane:<name> | path:<repo-rel> | job:<id>."),
				"holder":      pStr("Who holds the lease (required for acquire/renew/release)."),
				"ttl_minutes": pInt("TTL in minutes, 1-240 (default 30)."),
				"reason":      pStr("Why the lease is taken; required with force=true to override another holder."),
				"force":       map[string]any{"type": "boolean", "description": "Override another holder's lease (needs reason; audit-logged)."},
				"dry_run":     map[string]any{"type": "boolean", "description": "Mutations default true; false executes when FLEET_AGENT_CONTROL_ENABLED=true."},
			}),
			Run: s.toolFleetLease,
		},
	}
}
