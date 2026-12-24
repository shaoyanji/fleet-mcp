package main

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

// fleet_services — the compiled service/link inventory, optionally joined to
// live Gatus probe state. Inventory is the truth for "what should be there";
// Gatus is the truth for "is it answering right now"; the join is by host
// group + a normalised name match, and an unmatched row says health:"no_probe"
// rather than implying a probe exists.

func normSvc(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	r := strings.NewReplacer(" ", "-", "_", "-", "(", "", ")", "", "/", "-", ".", "-")
	s = r.Replace(s)
	for strings.Contains(s, "--") {
		s = strings.ReplaceAll(s, "--", "-")
	}
	return s
}

func (s *Server) toolFleetServices(args json.RawMessage) (any, error) {
	var a struct {
		Host       string `json:"host"`
		Port       int    `json:"port"`
		Query      string `json:"query"`
		WithHealth bool   `json:"with_health"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, fmt.Errorf("fleet_services: %w", err)
	}
	if err := checkText("query", a.Query, 100); err != nil {
		return nil, fmt.Errorf("fleet_services: %w", err)
	}
	if a.Port < 0 || a.Port > 65535 {
		return nil, fmt.Errorf("fleet_services: port must be 1-65535 (got %d)", a.Port)
	}
	_, hosts, err := s.inventory()
	if err != nil {
		return nil, fmt.Errorf("fleet_services: %w", err)
	}
	host := strings.ToLower(strings.TrimSpace(a.Host))
	if host != "" {
		if _, ok := hosts[host]; !ok {
			return nil, fmt.Errorf("fleet_services: unknown host %q (INVALID_REQUEST); see fleet_hosts for the name list", a.Host)
		}
	}
	q := strings.ToLower(strings.TrimSpace(a.Query))
	rows := []map[string]any{}
	names := make([]string, 0, len(hosts))
	for n := range hosts {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, hn := range names {
		if host != "" && hn != host {
			continue
		}
		h, _ := hosts[hn].(map[string]any)
		net := mapOf(h, "network")
		sw := mapOf(h, "software")
		tsHost := str(net, "tailscale_hostname")
		if tsHost == "" {
			tsHost = str(h, "hostname")
		}
		if tsHost == "" {
			tsHost = hn
		}
		domain := str(net, "tailnet_domain")
		if domain == "" && s.cfg != nil {
			domain = s.cfg.TailnetDomain
		}
		if domain == "" {
			domain = "tailnet.example"
		}
		for _, sf := range listOf(sw, "services") {
			sv, _ := sf.(map[string]any)
			if sv == nil {
				continue
			}
			name := str(sv, "name")
			note := str(sv, "note")
			if q != "" && !strings.Contains(strings.ToLower(name+" "+note+" "+hn+" service"), q) {
				continue
			}
			port := intOf(sv, "port")
			if a.Port > 0 && port != a.Port {
				continue
			}
			scheme := str(sv, "scheme")
			if scheme == "" {
				scheme = "https"
			}
			row := map[string]any{
				"host": hn, "source": "service", "name": name, "port": port,
				"scheme": scheme, "path": str(sv, "path"), "note": note,
				"endpoint": fmt.Sprintf("%s:%d", hn, port),
				"url":      fmt.Sprintf("%s://%s:%d%s", scheme, tsHost+"."+domain, port, str(sv, "path")),
			}
			rows = append(rows, row)
		}
		for _, lf := range listOf(net, "links") {
			lv, _ := lf.(map[string]any)
			if lv == nil {
				continue
			}
			label := str(lv, "label")
			note := str(lv, "note")
			if q != "" && !strings.Contains(strings.ToLower(label+" "+note+" "+hn+" link"), q) {
				continue
			}
			port := intOf(lv, "port")
			if a.Port > 0 && port != a.Port {
				continue
			}
			scheme := str(lv, "scheme")
			if scheme == "" {
				scheme = "https"
			}
			path := str(lv, "path")
			rows = append(rows, map[string]any{
				"host": hn, "source": "link", "name": label, "port": port,
				"scheme": scheme, "path": path, "note": note,
				"url": fmt.Sprintf("%s://%s.%s:%d%s", scheme, tsHost, domain, port, path),
			})
		}
	}
	out := map[string]any{"count": len(rows), "services": rows, "filters": map[string]any{"host": a.Host, "port": a.Port, "query": a.Query}}
	if a.WithHealth {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		g, geps := s.gatusStatus(ctx)
		cancel()
		health := map[string]any{"reachable": g["reachable"]}
		if reach, _ := g["reachable"].(bool); reach {
			for _, r := range rows {
				h := str(r, "host")
				want := normSvc(str(r, "name"))
				verdict := "no_probe"
				for _, e := range geps {
					if str(e, "group") != h {
						continue
					}
					got := normSvc(str(e, "name"))
					if got == want || strings.Contains(got, want) || strings.Contains(want, got) {
						if ok, _ := e["success"].(bool); ok {
							verdict = "ok"
						} else {
							verdict = "failing"
						}
						break
					}
				}
				r["health"] = verdict
			}
			health["note"] = "health joins Gatus endpoints by group + normalised name; no_probe = gatus does not watch this entry"
		} else {
			for _, r := range rows {
				r["health"] = "unknown"
			}
		}
		out["health"] = health
	}
	return out, nil
}

func intOf(m map[string]any, k string) int {
	switch v := m[k].(type) {
	case float64:
		return int(v)
	case int:
		return v
	case string:
		var n int
		fmt.Sscanf(v, "%d", &n)
		return n
	}
	return 0
}
