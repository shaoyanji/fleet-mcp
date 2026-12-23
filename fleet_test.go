package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func fixtureStatus() *tsStatus {
	return &tsStatus{
		BackendState: "Running", MagicDNSSuffix: "cloudforest-kardashev.ts.net",
		Self: tsPeer{HostName: "delphi", DNSName: "delphi.cloudforest-kardashev.ts.net.", TailscaleIPs: []string{"100.123.145.53"}},
		Peer: map[string]tsPeer{
			"k1": {HostName: "penguin", DNSName: "penguin-1.cloudforest-kardashev.ts.net.", Online: false, LastSeen: "2026-11-30T07:23:27.1Z", TailscaleIPs: []string{"100.112.14.14"}, Relay: "fra"},
			"k2": {HostName: "penguin", DNSName: "penguin.cloudforest-kardashev.ts.net.", Online: true, LastSeen: "0001-01-01T00:00:00Z", TailscaleIPs: []string{"100.72.134.101"}, Relay: "nue"},
			"k3": {HostName: "moto g35 5G", DNSName: "moto-g35-5g.cloudforest-kardashev.ts.net.", Online: false, LastSeen: "2026-12-19T16:10:47.1Z", TailscaleIPs: []string{"100.75.49.73"}, OS: "android"},
		},
	}
}

func TestNormHostAndFind(t *testing.T) {
	if normHost("Moto G35 5G") != "moto-g35-5g" {
		t.Errorf("normHost: %q", normHost("Moto G35 5G"))
	}
	st := fixtureStatus()
	// exact MagicDNS label wins over the stale -1 duplicate sharing HostName
	p := st.find("penguin")
	if p == nil || p.Online != true || p.TailscaleIPs[0] != "100.72.134.101" {
		t.Errorf("penguin resolved to %+v", p)
	}
	// the -1 node is still reachable by its own label
	if p := st.find("penguin-1"); p == nil || p.Online {
		t.Errorf("penguin-1 resolved to %+v", p)
	}
	// a HostName with spaces resolves through the DNS label
	if p := st.find("moto-g35-5g"); p == nil || p.TailscaleIPs[0] != "100.75.49.73" {
		t.Errorf("moto resolved to %+v", p)
	}
	if p := st.find("nope"); p != nil {
		t.Errorf("unknown host matched %+v", p)
	}
}

func TestJoinPeerUsesInventoryKeys(t *testing.T) {
	st := fixtureStatus()
	s := &Server{cfg: &Config{}}
	// by tailscale_ip even when the name would not match
	moto := map[string]any{"network": map[string]any{"tailscale": true, "tailscale_hostname": "moto-g35-5g", "tailscale_ip": "100.75.49.73"}}
	if p := s.joinPeer(st, "moto", moto); p == nil || p.OS != "android" {
		t.Errorf("joinPeer moto = %+v", p)
	}
	// by tailscale_hostname alone
	m := map[string]any{"network": map[string]any{"tailscale": true, "tailscale_hostname": "moto-g35-5g"}}
	if p := s.joinPeer(st, "moto", m); p == nil {
		t.Errorf("joinPeer moto by hostname = nil")
	}
	// by name
	penguin := map[string]any{"network": map[string]any{"tailscale": true}}
	p := s.joinPeer(st, "penguin", penguin)
	if p == nil || !p.Online {
		t.Errorf("joinPeer penguin = %+v", p)
	}
	if matchBy(st, "penguin", penguin, p) != "name" {
		t.Errorf("matchBy = %s", matchBy(st, "penguin", penguin, p))
	}
	if matchBy(st, "moto", moto, s.joinPeer(st, "moto", moto)) != "tailscale_ip" {
		t.Errorf("matchBy moto should be tailscale_ip")
	}
}

func TestPeerViewNoZeroTimeNoNullTags(t *testing.T) {
	st := fixtureStatus()
	on := st.find("penguin")
	b, _ := json.Marshal(peerView(on))
	var v map[string]any
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	if _, has := v["last_seen"]; has {
		t.Errorf("online peer must not carry last_seen: %s", b)
	}
	if tags, ok := v["tags"].([]any); !ok || len(tags) != 0 {
		t.Errorf("tags must be [] not %v (%s)", v["tags"], b)
	}
	if v["path"] != "relay" {
		t.Errorf("path = %v", v["path"])
	}
	off := st.find("moto-g35-5g")
	bo, _ := json.Marshal(peerView(off))
	if !strings.Contains(string(bo), `"last_seen":"2026-12-19T16:10:47Z"`) {
		t.Errorf("offline peer last_seen: %s", bo)
	}
}

func TestParseSubmoduleStatus(t *testing.T) {
	ok := parseSubmoduleStatus(" fcea0734a0b1c2d3e4f5a6b7c8d9e0f1a2b3c4d5 modules/secrets (remotes/origin/main)")
	if ok == nil || !ok.InSync || ok.State != "ok" || ok.SHA != "fcea0734a0b1c2d3e4f5a6b7c8d9e0f1a2b3c4d5" || ok.Path != "modules/secrets" || ok.Ref != "remotes/origin/main" {
		t.Errorf("ok parse: %+v", ok)
	}
	plus := parseSubmoduleStatus("+fcea0734 modules/secrets (heads/main)")
	if plus == nil || plus.InSync || plus.State != "dirty" {
		t.Errorf("plus parse: %+v", plus)
	}
	minus := parseSubmoduleStatus("-fcea0734 modules/secrets")
	if minus == nil || minus.State != "uninitialized" || minus.InSync {
		t.Errorf("minus parse: %+v", minus)
	}
	if parseSubmoduleStatus("") != nil {
		t.Errorf("empty should be nil")
	}
}

func TestParseLatency(t *testing.T) {
	cases := map[string]float64{"112ms": 112, "1.2s": 1200, "0.5ms": 0.5}
	for in, want := range cases {
		got, ok := parseLatency(in)
		if !ok || got != want {
			t.Errorf("parseLatency(%q) = %v, %v; want %v", in, got, ok, want)
		}
	}
	if _, ok := parseLatency("soon"); ok {
		t.Errorf("parseLatency should fail on garbage")
	}
}

func TestInsertChainPerShape(t *testing.T) {
	if c := insertChain("apikeys"); !strings.Contains(c, "no mirror") {
		t.Errorf("apikeys chain: %s", c)
	}
	if c := insertChain("outside"); !strings.Contains(c, "mirror sync") {
		t.Errorf("outside chain: %s", c)
	}
	if c := insertChain("blob"); !strings.Contains(c, "drift gate") {
		t.Errorf("blob chain: %s", c)
	}
}
