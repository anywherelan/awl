package main

import (
	"cmp"
	"slices"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/anywherelan/awl/config"
)

type traySnapshot struct {
	online, offline []string
	proxy, gateway  routingState
}

type peerStatus interface {
	IsConnected(peer.ID) bool
	PeerPublicIP(peer.ID) string
	GetPeerLatency(peer.ID) time.Duration
	HasDirectConnection(peer.ID) bool
}

type menuPeer struct {
	id, name             string
	canProxy, canGateway bool
}

// Copy only what the menus need. Network calls must not hold the config lock.
func buildTraySnapshot(conf *config.Config, p2p peerStatus) traySnapshot {
	conf.RLock()
	proxyID, gw := conf.SOCKS5.UsingPeerID, conf.VPNGateway
	_, gatewayKnown := conf.KnownPeers[gw.GatewayPeerID]
	peers := make([]menuPeer, 0, len(conf.KnownPeers))
	for _, p := range conf.KnownPeers {
		peers = append(peers, menuPeer{
			id: p.PeerID, name: cmp.Or(p.DisplayName(), p.PeerID),
			canProxy: p.AllowedUsingAsExitNode, canGateway: p.CanUseAsVPNGateway(),
		})
	}
	conf.RUnlock()

	// Both Peers groups and the first batch of each routing menu use this
	// order. Existing routing items keep their positions on later refreshes.
	slices.SortFunc(peers, func(a, b menuPeer) int {
		return cmp.Or(cmp.Compare(a.name, b.name), cmp.Compare(a.id, b.id))
	})

	var state traySnapshot
	state.proxy.selectedID = proxyID
	state.gateway.serving = gw.ServerEnabled
	if gw.ClientEnabled {
		state.gateway.selectedID = gw.GatewayPeerID
	}
	for _, p := range peers {
		state.addPeer(p, p2p)
	}
	if id := state.gateway.selectedID; id != "" && !gatewayKnown {
		state.gateway.peers = append(state.gateway.peers, routingPeer{PeerID: id, Name: id, Status: "unavailable"})
	}
	return state
}

func (s *traySnapshot) addPeer(p menuPeer, p2p peerStatus) {
	id, err := peer.Decode(p.id)
	online := err == nil && p2p.IsConnected(id)
	if online {
		s.online = append(s.online, p.name)
	} else {
		s.offline = append(s.offline, p.name)
	}

	row := newRoutingPeer(p.id, p.name, online)
	if p.canProxy {
		s.proxy.peers = append(s.proxy.peers, row)
	}
	isProxy := p.id == s.proxy.selectedID
	isGateway := p.id == s.gateway.selectedID
	if p.canGateway || isGateway {
		// Losing permission does not disable the VPN client. Keep its
		// gateway checked until the user clears it via None.
		if !p.canGateway {
			row.Enabled = false
			row.Status = "gateway disabled"
			if !p.canProxy {
				row.Status = "access revoked"
			}
		}
		s.gateway.peers = append(s.gateway.peers, row)
	}

	if err != nil || (!isProxy && !isGateway) {
		return
	}
	info := readRoutingInfo(p2p, id, online)
	if isProxy {
		s.proxy.info = info
	}
	if isGateway {
		s.gateway.info = info
	}
}

func readRoutingInfo(p2p peerStatus, id peer.ID, online bool) routingInfo {
	info := routingInfo{publicIP: p2p.PeerPublicIP(id), connected: online}
	if online {
		info.ping = p2p.GetPeerLatency(id)
		info.viaRelay = !p2p.HasDirectConnection(id)
	}
	return info
}
