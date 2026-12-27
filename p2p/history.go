package p2p

import (
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
)

const historyHalf = 8

type connectionPath uint8

const (
	pathUnknown connectionPath = iota
	pathOffline
	pathRelay
	pathDirect
)

type ConnectionEvent struct {
	At        time.Time
	Event     string `enums:"attempt,connected,disconnected,path_changed"`
	Direction string `json:",omitempty" enums:"inbound,outbound"`
	Multiaddr string `json:",omitempty"`
	Trigger   string `json:",omitempty" enums:"start,periodic,bootstrap_returned,notified,redial,on_demand"`
	// A missing duration means the stage was skipped.
	FindPeerDuration *Duration `json:",omitempty" swaggertype:"string"`
	// ConnectBudget is the time left until the deadline when Connect started.
	ConnectBudget   *Duration `json:",omitempty" swaggertype:"string"`
	ConnectDuration *Duration `json:",omitempty" swaggertype:"string"`
	Result          string    `json:",omitempty" enums:"success,find_peer_failed,connect_failed,peer_connected"`
	Error           string    `json:",omitempty"`
	ContextError    string    `json:",omitempty"`
	// BackoffUntil applies to ordinary rounds. An eager or forced retry can run earlier.
	BackoffUntil time.Time `json:",omitzero"`
}

// PeerDiagnostics is a snapshot for one peer in debug/p2p_info.
type PeerDiagnostics struct {
	History []ConnectionEvent
	Omitted int
}

type peerHistories struct {
	mu      sync.Mutex
	isKnown func(peer.ID) bool
	peers   map[peer.ID]*peerHistory
}

type peerHistory struct {
	bootstrap bool
	path      connectionPath
	events    []ConnectionEvent
	omitted   int
}

// TrackConnectionHistory starts recording before Bootstrap. Only the AWL
// client opts in. The bootstrap server uses the same host without a history.
func (p *P2p) TrackConnectionHistory(isKnown func(peer.ID) bool) {
	h := &p.history
	h.mu.Lock()
	h.isKnown = isKnown
	h.peers = make(map[peer.ID]*peerHistory)
	for _, info := range p.bootstrapPeers {
		h.peers[info.ID] = &peerHistory{bootstrap: true}
	}
	h.mu.Unlock()
	p.SubscribeConnectionEvents(
		func(n network.Network, c network.Conn) { h.connectionChanged(n, c, true) },
		func(n network.Network, c network.Conn) { h.connectionChanged(n, c, false) },
	)
}

func (p *P2p) ForgetPeerHistory(id peer.ID) {
	p.history.mu.Lock()
	defer p.history.mu.Unlock()
	if ph := p.history.peers[id]; ph != nil && !ph.bootstrap {
		delete(p.history.peers, id)
	}
}

func (p *P2p) PeerDiagnostics(id peer.ID) PeerDiagnostics {
	p.history.mu.Lock()
	defer p.history.mu.Unlock()
	ph := p.history.peers[id]
	if ph == nil {
		return PeerDiagnostics{}
	}

	events := slices.Clone(ph.events)
	for i := range events {
		e := &events[i]
		e.FindPeerDuration = cloneDuration(e.FindPeerDuration)
		e.ConnectBudget = cloneDuration(e.ConnectBudget)
		e.ConnectDuration = cloneDuration(e.ConnectDuration)
	}
	return PeerDiagnostics{History: events, Omitted: ph.omitted}
}

// recordAttempt reports whether the peer was already connected when the
// attempt failed. Use the same observation for the redial metrics.
func (p *P2p) recordAttempt(id peer.ID, trigger string, attempt ConnectionEvent) bool {
	if attempt.Result == "" {
		return false // already connected
	}
	peerConnected := attempt.Error != "" && p.IsConnected(id)
	if peerConnected {
		attempt.Result = "peer_connected"
	}
	attempt.Event = "attempt"
	attempt.Trigger = trigger

	p.history.mu.Lock()
	defer p.history.mu.Unlock()
	if ph := p.history.peerLocked(id); ph != nil {
		ph.add(attempt)
	}
	return peerConnected
}

// Check membership under the same lock as removal so that a late callback
// cannot add the peer back after ForgetPeerHistory.
func (h *peerHistories) peerLocked(id peer.ID) *peerHistory {
	ph := h.peers[id]
	if ph == nil && h.isKnown != nil && h.isKnown(id) {
		ph = &peerHistory{}
		h.peers[id] = ph
	}
	return ph
}

func (h *peerHistories) connectionChanged(n network.Network, c network.Conn, opened bool) {
	id := c.RemotePeer()
	h.mu.Lock()
	defer h.mu.Unlock()
	if ph := h.peerLocked(id); ph != nil {
		// The swarm also knows about connections opened before we added this friend.
		ph.updatePath(c, opened, n.ConnsToPeer(id))
	}
}

func (ph *peerHistory) add(event ConnectionEvent) {
	event.At = time.Now()
	if len(ph.events) == 2*historyHalf {
		// Keep startup even if an offline peer is retried for hours.
		ph.events = slices.Delete(ph.events, historyHalf, historyHalf+1)
		ph.omitted++
	}
	ph.events = append(ph.events, event)
}

func (ph *peerHistory) updatePath(changed network.Conn, opened bool, conns []network.Conn) {
	previous := ph.path
	current, via := bestPath(conns)
	ph.path = current
	if previous == current {
		return
	}
	if current == pathOffline {
		ph.add(ConnectionEvent{Event: "disconnected", Multiaddr: changed.RemoteMultiaddr().String()})
		return
	}

	// If the first notification closes a connection, the only possible
	// change while still online is losing the last direct path.
	if previous == pathUnknown && !opened {
		if current == pathDirect || isRelayAddr(changed.RemoteMultiaddr()) {
			return
		}
		previous = pathDirect
	}

	event := "path_changed"
	if previous == pathUnknown || previous == pathOffline {
		event = "connected"
	}
	ph.add(ConnectionEvent{
		Event:     event,
		Direction: strings.ToLower(via.Stat().Direction.String()),
		Multiaddr: via.RemoteMultiaddr().String(),
	})
}

func bestPath(conns []network.Conn) (connectionPath, network.Conn) {
	var relay network.Conn
	for _, c := range conns {
		if c.IsClosed() {
			continue
		}
		if !isRelayAddr(c.RemoteMultiaddr()) {
			return pathDirect, c
		}
		relay = c
	}
	if relay != nil {
		return pathRelay, relay
	}
	return pathOffline, nil
}

func cloneDuration(d *Duration) *Duration {
	if d == nil {
		return nil
	}
	return new(*d)
}

// A swarm error can list dozens of addresses. Don't keep its whole backing
// string in memory for every attempt.
func shortError(message string) string {
	const limit = 512
	if len(message) > limit {
		return message[:limit] + "..."
	}
	return message
}
