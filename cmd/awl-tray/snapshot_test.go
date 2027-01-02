package main

import (
	"slices"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/anywherelan/awl/config"
	"github.com/anywherelan/awl/service"
)

const (
	peerA = "12D3KooWBG3PFoGRgbr8ckoRPCpWQjdFj5tME2XBUot5s4uGZkiL"
	peerB = "12D3KooWGRjpNYgFssihdgTDnr5rdhdh9ruMTbeT41h1fXfGmatZ"
)

type snapshotNetwork struct {
	service.P2p  // Only IsConnected is used by the two service lists.
	online       peer.ID
	checks       map[peer.ID]int
	latencyReads int
}

func (n *snapshotNetwork) IsConnected(id peer.ID) bool {
	n.checks[id]++
	return id == n.online
}

func (n *snapshotNetwork) GetPeerLatency(peer.ID) time.Duration {
	n.latencyReads++
	return 45 * time.Millisecond
}

func (*snapshotNetwork) HasDirectConnection(peer.ID) bool { return true }
func (*snapshotNetwork) PeerPublicIP(peer.ID) string      { return "192.0.2.7" }

func TestTraySnapshot(t *testing.T) {
	a := config.KnownPeer{PeerID: peerA, Name: "Alpha", AllowedUsingAsExitNode: true}
	b := config.KnownPeer{PeerID: peerB, Alias: "B", AllowedUsingAsExitNode: true, RemoteVPNGatewayServerEnabled: true}
	conf := &config.Config{KnownPeers: map[string]config.KnownPeer{peerA: a, peerB: b}}
	conf.SOCKS5.UsingPeerID = peerB
	conf.VPNGateway = config.VPNGatewayConfig{ClientEnabled: true, GatewayPeerID: peerB, ServerEnabled: true}
	net := &snapshotNetwork{online: b.PeerId(), checks: make(map[peer.ID]int)}

	got := buildTraySnapshot(conf, net)
	if net.checks[a.PeerId()] != 1 || net.checks[b.PeerId()] != 1 || net.latencyReads != 1 {
		t.Fatalf("connection checks %v, latency reads %d", net.checks, net.latencyReads)
	}
	if !slices.Equal(got.online, []string{"B"}) || !slices.Equal(got.offline, []string{"Alpha"}) {
		t.Fatalf("online %v, offline %v", got.online, got.offline)
	}
	wantInfo := routingInfo{publicIP: "192.0.2.7", connected: true, ping: 45 * time.Millisecond}
	if got.proxy.selectedID != peerB || got.gateway.selectedID != peerB || !got.gateway.serving ||
		got.proxy.info != wantInfo || got.gateway.info != wantInfo {
		t.Fatalf("unexpected routing state: %+v", got)
	}

	// The tray sorts by name, while the services put online peers first.
	conf.VPNConfig.IPNet = config.DefaultVPNNetworkSubnet
	socks := service.NewSOCKS5(net, conf, nil)
	t.Cleanup(socks.Close)
	proxies := socks.ListAvailableProxies()
	gateways := service.NewVPNGateway(conf, nil, nil, net, nil, nil).ListAvailableVPNGateways()
	if len(proxies) != 2 || len(gateways) != 1 {
		t.Fatalf("unexpected service lists: %v, %v", proxies, gateways)
	}
	wantProxy := []routingPeer{
		newRoutingPeer(proxies[1].PeerID, proxies[1].PeerName, proxies[1].Connected),
		newRoutingPeer(proxies[0].PeerID, proxies[0].PeerName, proxies[0].Connected),
	}
	g := gateways[0]
	if !slices.Equal(got.proxy.peers, wantProxy) ||
		!slices.Equal(got.gateway.peers, []routingPeer{newRoutingPeer(g.PeerID, g.PeerName, g.Connected)}) {
		t.Fatalf("tray disagrees with service lists: %+v", got)
	}
}

func TestRoutingAvailability(t *testing.T) {
	net := &snapshotNetwork{checks: make(map[peer.ID]int)}
	conf := &config.Config{KnownPeers: make(map[string]config.KnownPeer)}
	conf.VPNGateway = config.VPNGatewayConfig{ClientEnabled: true, GatewayPeerID: peerB}
	for _, tc := range []struct {
		allow, serve bool
		status       string
	}{
		{true, true, "offline"},
		{true, false, "gateway disabled"},
		{false, true, "access revoked"},
		{false, false, "access revoked"},
	} {
		conf.KnownPeers[peerB] = config.KnownPeer{
			PeerID: peerB, AllowedUsingAsExitNode: tc.allow, RemoteVPNGatewayServerEnabled: tc.serve,
		}
		got := buildTraySnapshot(conf, net)
		if hasProxy := len(got.proxy.peers) > 0; hasProxy != tc.allow {
			t.Fatalf("%s: proxy list %v", tc.status, got.proxy.peers)
		}
		want := routingPeer{PeerID: peerB, Name: peerB, Status: tc.status, Enabled: tc.allow && tc.serve}
		if got.gateway.selectedID != peerB || !slices.Equal(got.gateway.peers, []routingPeer{want}) {
			t.Fatalf("%s: gateway %+v", tc.status, got.gateway)
		}
	}
}

func TestTrayStateChanges(t *testing.T) {
	conf := &config.Config{KnownPeers: make(map[string]config.KnownPeer)}
	net := &snapshotNetwork{checks: make(map[peer.ID]int)}
	empty := buildTraySnapshot(conf, net)
	conf.KnownPeers[peerA] = config.KnownPeer{PeerID: peerA, AllowedUsingAsExitNode: true}
	net.online = conf.KnownPeers[peerA].PeerId()
	first := buildTraySnapshot(conf, net)
	same := buildTraySnapshot(conf, net)
	if !same.proxy.sameChoices(first.proxy) || !same.gateway.sameChoices(first.gateway) {
		t.Fatal("unchanged peers should not update either list")
	}
	conf.SOCKS5.UsingPeerID = peerA
	next := buildTraySnapshot(conf, net)
	if next.proxy.sameChoices(first.proxy) || !next.gateway.sameChoices(first.gateway) {
		t.Fatal("selecting a proxy should only update the proxy list")
	}
	viaRelay := next.proxy
	viaRelay.info.viaRelay = true
	if !viaRelay.sameChoices(next.proxy) {
		t.Fatal("switching to a relay should leave the peer list alone")
	}
	delete(conf.KnownPeers, peerA)
	conf.SOCKS5.UsingPeerID = ""
	last := buildTraySnapshot(conf, net)
	if !slices.Equal(last.online, empty.online) || !slices.Equal(last.offline, empty.offline) ||
		!last.proxy.sameChoices(empty.proxy) || !last.gateway.sameChoices(empty.gateway) {
		t.Fatalf("expected empty menus after removal: %+v", last)
	}
}

func TestPingChanges(t *testing.T) {
	const ms = time.Millisecond
	shown := routingState{selectedID: peerA, info: routingInfo{connected: true, ping: 50*ms + 900*time.Microsecond}}
	for _, tc := range []struct{ ping, want time.Duration }{
		{60 * ms, shown.info.ping}, {69 * ms, shown.info.ping},
		{70 * ms, 70 * ms}, {51 * ms, 70 * ms}, {50 * ms, 50 * ms},
		{0, 0}, {5 * ms, 5 * ms},
	} {
		next := shown
		next.info.ping = tc.ping
		shown = next.withPingThreshold(shown)
		if shown.info.ping != tc.want {
			t.Fatalf("reading %v, displayed %v, want %v", tc.ping, shown.info.ping, tc.want)
		}
	}

	for _, next := range []routingState{
		{selectedID: peerB, info: routingInfo{connected: true, ping: 8 * ms}},
		{selectedID: peerA, info: routingInfo{connected: true, ping: 8 * ms, viaRelay: true}},
		{selectedID: peerA, info: routingInfo{connected: true, ping: 8 * ms, publicIP: "192.0.2.9"}},
	} {
		if next.withPingThreshold(shown).info != next.info {
			t.Fatalf("kept the old ping across a peer or path change: %+v", next)
		}
	}
	offline := routingState{selectedID: peerA}.withPingThreshold(shown)
	if offline.info.pingLabel() != "" || shown.withPingThreshold(offline).info != shown.info {
		t.Fatal("reconnecting should show the new reading immediately")
	}
}

func TestRoutingTitles(t *testing.T) {
	proxy := routingMenu{}
	gateway := routingMenu{isGateway: true}
	s := routingState{listenAddress: "127.0.0.1:1066"}
	if proxy.title(s) != "SOCKS5 proxy • None" || gateway.title(s) != "VPN Gateway • Off" {
		t.Fatal("expected distinct labels for the listener without a peer and the disabled gateway")
	}

	s.selectedID = peerB
	s.peers = []routingPeer{newRoutingPeer(peerA, "A", true), newRoutingPeer(peerB, "Домашний сервер 2", false)}
	if got := gateway.title(s); got != "VPN Gateway • Домашний серве… (offline)" {
		t.Fatalf("long offline name: %q", got)
	}
	if s.peers[1].label() != "Домашний сервер 2 (offline)" {
		t.Fatal("shortening the title changed the peer row")
	}
	s.peers[1] = routingPeer{PeerID: peerB, Name: "NAS & Studio", Status: "access revoked"}
	if got := gateway.title(s); got != "VPN Gateway • NAS & Studio (access revoked)" {
		t.Fatalf("unavailable gateway: %q", got)
	}
	s.listenAddress = ""
	if got := proxy.title(s); got != "SOCKS5 proxy • Stopped" {
		t.Fatalf("stopped listener with a saved selection: %q", got)
	}
}

func TestPingLabel(t *testing.T) {
	info := routingInfo{connected: true}
	if got := info.pingLabel(); got != "Ping: — • direct" {
		t.Fatalf("no reading yet: %q", got)
	}
	info.ping = 31 * time.Millisecond
	info.viaRelay = true
	if got := info.pingLabel(); got != "Ping: 31 ms • via relay" {
		t.Fatalf("relayed connection: %q", got)
	}
}
