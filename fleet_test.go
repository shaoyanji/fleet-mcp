package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func fixtureStatus() *tsStatus {
	return &tsStatus{
		BackendState: "Running", MagicDNSSuffix: "tailnet.example",
		Self: tsPeer{HostName: "control", DNSName: "control.tailnet.example.", TailscaleIPs: []string{"100.123.145.53"}},
		Peer: map[string]tsPeer{
			"k1": {HostName: "host-j", DNSName: "penguinHost-1.tailnet.example.", Online: false, LastSeen: "2026-11-30T07:23:27.1Z", TailscaleIPs: []string{"100.112.14.14"}, Relay: "fra"},
			"k2": {HostName: "host-j", DNSName: "penguinHost.tailnet.example.", Online: true, LastSeen: "0001-01-01T00:00:00Z", TailscaleIPs: []string{"100.72.134.101"}, Relay: "nue"},
			"k3": {HostName: "Device A", DNSName: "device-a.tailnet.example.", Online: false, LastSeen: "2026-12-19T16:10:47.1Z", TailscaleIPs: []string{"100.75.49.73"}, OS: "android"},
		},
	}
}

func TestNormHostAndFind(t *testing.T) {
	if normHost("Device A") != "device-a" {
		t.Errorf("normHost: %q", normHost("Device A"))
	}
	st := fixtureStatus()
	// exact MagicDNS label wins over the stale -1 duplicate sharing HostName
	p := st.find("host-j")
	if p == nil || p.Online != true || p.TailscaleIPs[0] != "100.72.134.101" {
		t.Errorf("penguinHost resolved to %+v", p)
	}
	// the -1 node is still reachable by its own label
	if p := st.find("penguinHost-1"); p == nil || p.Online {
		t.Errorf("penguinHost-1 resolved to %+v", p)
	}
	// a HostName with spaces resolves through the DNS label
	if p := st.find("device-a"); p == nil || p.TailscaleIPs[0] != "100.75.49.73" {
		t.Errorf("motoHost resolved to %+v", p)
	}
	if p := st.find("nope"); p != nil {
		t.Errorf("unknown host matched %+v", p)
	}
}

func TestJoinPeerUsesInventoryKeys(t *testing.T) {
	st := fixtureStatus()
	s := &Server{cfg: &Config{}}
	// by tailscale_ip even when the name would not match
	motoHost := map[string]any{"network": map[string]any{"tailscale": true, "tailscale_hostname": "device-a", "tailscale_ip": "100.75.49.73"}}
	if p := s.joinPeer(st, "host-i", motoHost); p == nil || p.OS != "android" {
		t.Errorf("joinPeer motoHost = %+v", p)
	}
	// by tailscale_hostname alone
	m := map[string]any{"network": map[string]any{"tailscale": true, "tailscale_hostname": "device-a"}}
	if p := s.joinPeer(st, "host-i", m); p == nil {
		t.Errorf("joinPeer motoHost by hostname = nil")
	}
	// by name
	penguinHost := map[string]any{"network": map[string]any{"tailscale": true}}
	p := s.joinPeer(st, "host-j", penguinHost)
	if p == nil || !p.Online {
		t.Errorf("joinPeer penguinHost = %+v", p)
	}
	if matchBy(st, "host-j", penguinHost, p) != "name" {
		t.Errorf("matchBy = %s", matchBy(st, "host-j", penguinHost, p))
	}
	if matchBy(st, "host-i", motoHost, s.joinPeer(st, "host-i", motoHost)) != "tailscale_ip" {
		t.Errorf("matchBy motoHost should be tailscale_ip")
	}
}

func TestPeerViewNoZeroTimeNoNullTags(t *testing.T) {
	st := fixtureStatus()
	on := st.find("host-j")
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
	off := st.find("device-a")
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
