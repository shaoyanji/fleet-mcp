package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ---- sentinel + gatus: live fleet observability ---------------------------

// sentinelView is the parsed /sentinel/status.json of one host. failed_units
// and bad_setting_units stay json.RawMessage: the collector emits null when
// unit state is unobservable and [] when it looked and found none, and those
// mean different things ("blind" vs "clean") — coercing one into the other is
// the failure this tool exists to avoid.
type sentinelView struct {
	Schema          int             `json:"schema"`
	TS              string          `json:"ts"`
	Host            string          `json:"host"`
	State           string          `json:"state"`
	Reasons         []string        `json:"reasons"`
	UnitObserver    string          `json:"unit_observer"`
	FailedUnits     json.RawMessage `json:"failed_units"`
	BadSettingUnits json.RawMessage `json:"bad_setting_units"`
	Jobs            map[string]any  `json:"jobs"`
	DiskPct         map[string]any  `json:"disk_pct"`
	PSI             map[string]any  `json:"psi"`
	Queue           json.RawMessage `json:"queue"`
	GenerationAgeH  *float64        `json:"generation_age_h"`
	Peers           map[string]struct {
		State string  `json:"state"`
		AgeH  float64 `json:"age_h"`
	} `json:"peers"`
}

// sentinelStaleReason is the collector's own staleness verdict for a peer.
var sentinelStaleRe = regexp.MustCompile(`^peer-stale:([A-Za-z0-9_-]+):`)

// peerBudgetH is the staleness budget for a peer: the fleet default (1.0 h,
// the collector's own default) overridden per host by the sentinel peer's
// services.fleetSentinel.ingest.peerMaxAgeHoursByHost. The budget is read
// from the repo, never from the caller, so a raised expectation (host-g = 48 h,
// a kiosk that sleeps) is visible next to the age it is measured against.
func (s *Server) peerBudgets() (map[string]float64, float64) {
	def := 1.0
	if v := strings.TrimSpace(os.Getenv("FLEET_SENTINEL_PEER_MAX_AGE_H")); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil && f > 0 {
			def = f
		}
	}
	out := map[string]float64{}
	// The sentinel peer's configuration is where per-host expectations live.
	peer := s.relayName()
	for _, rel := range []string{"hosts/" + peer + "/configuration.nix", "hosts/" + peer + "/infra-stack.nix"} {
		b, err := os.ReadFile(s.cfg.RepoDir + "/" + rel)
		if err != nil {
			continue
		}
		for _, m := range peerBudgetRe.FindAllStringSubmatch(string(b), -1) {
			body := m[1]
			for _, kv := range strings.Split(body, ";") {
				kv = strings.TrimSpace(kv)
				if kv == "" {
					continue
				}
				parts := strings.SplitN(kv, "=", 2)
				if len(parts) != 2 {
					continue
				}
				name := strings.TrimSpace(parts[0])
				if f, err := strconv.ParseFloat(strings.TrimSpace(parts[1]), 64); err == nil && f > 0 {
					out[name] = f
				}
			}
		}
	}
	return out, def
}

var peerBudgetRe = regexp.MustCompile(`peerMaxAgeHoursByHost\s*=\s*\{([^}]*)\}`)

func (s *Server) sentinelClient(rawURL string) *upstream {
	return newUpstream("fleet-sentinel", rawURL, "", 1<<20)
}

// fetchSentinel reads one sentinel document. A source that cannot be reached
// is an error string in the result, never a fabricated "ok".
func (s *Server) fetchSentinel(name, rawURL string) map[string]any {
	out := map[string]any{"name": name, "url": rawURL}
	u := s.sentinelClient(rawURL)
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	b, status, err := u.do(ctx, "GET", "", nil, nil)
	if err != nil {
		out["reachable"] = false
		out["error"] = u.redact(err.Error())
		if status > 0 {
			out["http_status"] = status
		}
		return out
	}
	var v sentinelView
	if err := json.Unmarshal(b, &v); err != nil {
		out["reachable"] = false
		out["error"] = "sentinel: decode: " + err.Error()
		return out
	}
	ageS := -1.0
	if t, perr := time.Parse(time.RFC3339, v.TS); perr == nil {
		ageS = time.Since(t).Seconds()
		if ageS < 0 {
			ageS = 0
		}
	}
	// Never normalise failed_units / bad_setting_units: keep the raw JSON.
	failed := v.FailedUnits
	if len(failed) == 0 {
		failed = json.RawMessage("null")
	}
	bad := v.BadSettingUnits
	if len(bad) == 0 {
		bad = json.RawMessage("null")
	}
	queue := v.Queue
	if len(queue) == 0 {
		queue = json.RawMessage("null")
	}
	reasons := v.Reasons
	if reasons == nil {
		reasons = []string{}
	}
	degradedPeers := []string{}
	for _, r := range reasons {
		if m := sentinelStaleRe.FindStringSubmatch(r); m != nil {
			degradedPeers = append(degradedPeers, m[1])
		}
	}
	stale := map[string]bool{}
	for _, h := range degradedPeers {
		stale[h] = true
	}
	budgets, def := s.peerBudgets()
	peers := map[string]any{}
	names := []string{}
	for h := range v.Peers {
		names = append(names, h)
	}
	sort.Strings(names)
	for _, h := range names {
		p := v.Peers[h]
		b, ok := budgets[h]
		if !ok {
			b = def
		}
		peers[h] = map[string]any{
			"state": p.State, "age_h": p.AgeH, "budget_h": b,
			"stale": stale[h], "over_budget": p.AgeH > b,
			"degraded": p.State != "ok" && p.State != "",
		}
	}
	var genAge any = nil
	if v.GenerationAgeH != nil {
		genAge = *v.GenerationAgeH
	}
	res := map[string]any{
		"name": name, "url": rawURL, "reachable": true,
		"host": v.Host, "ts": v.TS, "age_s": ageS, "state": v.State,
		"reasons": reasons, "unit_observer": v.UnitObserver,
		"observable":   v.UnitObserver != "none",
		"failed_units": failed, "bad_setting_units": bad,
		"jobs": v.Jobs, "disk_pct": v.DiskPct, "psi": v.PSI, "queue": queue,
		"generation_age_h": genAge, "peers": peers,
		"peer_default_budget_h": def,
	}
	if v.State != "ok" {
		res["degraded"] = true
	}
	return res
}

// ---- gatus ----------------------------------------------------------------

type gatusEndpoint struct {
	Name   string `json:"name"`
	Group  string `json:"group"`
	Key    string `json:"key"`
	Result []struct {
		Status    int    `json:"status"`
		Hostname  string `json:"hostname"`
		Duration  int64  `json:"duration"`
		Success   bool   `json:"success"`
		Timestamp string `json:"timestamp"`
	} `json:"results"`
}

// gatusStatus reads control's Gatus endpoint list and keeps only the newest
// result per endpoint (50 samples × 15 endpoints is 150 KB of history the
// caller never asked for).
func (s *Server) gatusStatus(ctx context.Context) (map[string]any, []map[string]any) {
	out := map[string]any{"url": s.cfg.GatusURL}
	u := newUpstream("gatus", s.cfg.GatusURL, "", 4<<20)
	b, status, err := u.do(ctx, "GET", "/api/v1/endpoints/statuses", nil, nil)
	if err != nil {
		out["reachable"] = false
		out["error"] = u.redact(err.Error())
		if status > 0 {
			out["http_status"] = status
		}
		return out, nil
	}
	var eps []gatusEndpoint
	if err := json.Unmarshal(b, &eps); err != nil {
		out["reachable"] = false
		out["error"] = "gatus: decode: " + err.Error()
		return out, nil
	}
	failing := []map[string]any{}
	all := []map[string]any{}
	for _, e := range eps {
		row := map[string]any{"name": e.Name, "group": e.Group, "key": e.Key}
		if len(e.Result) > 0 {
			r := e.Result[0]
			row["success"] = r.Success
			row["status"] = r.Status
			row["duration_ms"] = r.Duration / 1e6
			if r.Timestamp != "" {
				row["ts"] = r.Timestamp
			}
		}
		all = append(all, row)
		if ok, _ := row["success"].(bool); !ok {
			failing = append(failing, row)
		}
	}
	sort.Slice(all, func(i, j int) bool {
		return str(all[i], "group")+" "+str(all[i], "name") < str(all[j], "group")+" "+str(all[j], "name")
	})
	out["reachable"] = true
	out["endpoints"] = len(eps)
	out["failing"] = failing
	out["failing_count"] = len(failing)
	out["checked_at"] = time.Now().UTC().Format(time.RFC3339)
	if len(eps) == 0 {
		out["note"] = "gatus returned no endpoints"
	}
	return out, all
}

// ---- fleet_sentinel -------------------------------------------------------

func (s *Server) toolFleetSentinel(args json.RawMessage) (any, error) {
	var a struct {
		Host         string `json:"host"`
		DegradedOnly bool   `json:"degraded_only"`
		IncludeGatus *bool  `json:"include_gatus"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("fleet_sentinel: %w", err)
	}
	includeGatus := true
	if a.IncludeGatus != nil {
		includeGatus = *a.IncludeGatus
	}
	host := strings.TrimSpace(strings.ToLower(a.Host))
	peer := s.sentinelPeerName()
	control := s.sentinelControlName()
	valid := []string{peer, control}
	if host != "" && !oneOf(host, valid) {
		return nil, fmt.Errorf("fleet_sentinel: unknown host %q — the sentinel publishes %s and %s (valid: %s|%s)", a.Host, peer, control, peer, control)
	}
	hosts := map[string]any{}
	if host == "" || host == peer {
		hosts[peer] = s.fetchSentinel(peer, s.cfg.SentinelURL)
	}
	if host == "" || host == control {
		hosts[control] = s.fetchSentinel(control, s.cfg.SentinelLocalURL)
	}
	if a.DegradedOnly {
		for k, v := range hosts {
			m, _ := v.(map[string]any)
			if reach, _ := m["reachable"].(bool); reach && str(m, "state") == "ok" && len(listOf(m, "reasons")) == 0 {
				delete(hosts, k)
			}
		}
	}
	degraded := []string{}
	degradedKnown := false
	for k, v := range hosts {
		m, _ := v.(map[string]any)
		if reach, _ := m["reachable"].(bool); !reach {
			degraded = append(degraded, k)
			degradedKnown = true
			continue
		}
		if st := str(m, "state"); st != "" && st != "ok" {
			degraded = append(degraded, k)
			degradedKnown = true
		}
	}
	sort.Strings(degraded)

	out := map[string]any{
		"ok":            len(degraded) == 0,
		"degraded":      degraded,
		"hosts":         hosts,
		"degraded_only": a.DegradedOnly,
	}
	if degradedKnown && len(hosts) == 0 {
		out["note"] = "degraded_only=true and nothing degraded matched the filter"
	}
	if includeGatus {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		g, _ := s.gatusStatus(ctx)
		cancel()
		if host != "" && g["reachable"] == true {
			// failing list filter only: the unfiltered call lists every endpoint
			allFail, _ := g["failing"].([]map[string]any)
			kept := []map[string]any{}
			for _, f := range allFail {
				if str(f, "group") == host {
					kept = append(kept, f)
				}
			}
			g["failing"] = kept
			g["failing_count"] = len(kept)
			g["filtered_to"] = host
		}
		out["gatus"] = g
		if reach, _ := g["reachable"].(bool); !reach {
			out["ok"] = false
		}
		if fc, ok := g["failing_count"].(int); ok && fc > 0 {
			out["ok"] = false
		}
	}
	out["how"] = peer + " sentinel over tailnet (FLEET_SENTINEL_URL) + " + control + " sentinel on loopback (FLEET_SENTINEL_LOCAL_URL); gatus via FLEET_GATUS_URL"
	return out, nil
}
