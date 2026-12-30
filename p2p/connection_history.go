package p2p

import (
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/p2p/protocol/holepunch"
)

const (
	keepFirstEvents = 8
	keepLastEvents  = 8
)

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

type HolePunchInfo struct {
	At       time.Time
	Result   string    `enums:"direct_dial_success,direct_dial_failed,protocol_error,success,failed"`
	Duration *Duration `json:",omitempty" swaggertype:"string"`
	Error    string    `json:",omitempty"`
}

// PeerDiagnostics is a snapshot for one peer in debug/p2p_info.
type PeerDiagnostics struct {
	History       []ConnectionEvent
	Omitted       int
	LastHolePunch *HolePunchInfo
}

type connectionHistory struct {
	mu      sync.Mutex
	isKnown func(peer.ID) bool
	peers   map[peer.ID]*peerHistory
}

type peerHistory struct {
	bootstrap     bool
	path          connectionPath
	events        []ConnectionEvent
	omitted       int
	lastHolePunch *HolePunchInfo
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
		func(n network.Network, c network.Conn) { h.onConnectionChange(n, c, true) },
		func(n network.Network, c network.Conn) { h.onConnectionChange(n, c, false) },
	)

	// The DHT can connect to bootstrap peers before InitHost returns.
	// Subscribe first so we miss no new connections. updatePath ignores
	// a path already recorded by the callback.
	n := p.host.Network()
	for _, c := range n.Conns() {
		h.onConnectionChange(n, c, true)
	}
}

// ForgetPeerHistory drops a removed friend's diagnostics. If the peer
// is also a bootstrap node, keep its connection events.
func (p *P2p) ForgetPeerHistory(id peer.ID) {
	p.history.mu.Lock()
	defer p.history.mu.Unlock()
	if ph := p.history.peers[id]; ph != nil && ph.bootstrap {
		ph.lastHolePunch = nil
		return
	}
	delete(p.history.peers, id)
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
	info := PeerDiagnostics{History: events, Omitted: ph.omitted}
	if ph.lastHolePunch != nil {
		last := *ph.lastHolePunch
		last.Duration = cloneDuration(last.Duration)
		info.LastHolePunch = &last
	}
	return info
}

func (p *P2p) HolePunchTracer() holepunch.EventTracer {
	return &p.history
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
	if ph := p.history.trackedPeerLocked(id); ph != nil {
		ph.addEvent(attempt)
	}
	return peerConnected
}

// trackedPeerLocked creates a friend's history on its first event.
// Check membership under the same lock as removal so a late callback
// cannot add the peer back after ForgetPeerHistory.
func (h *connectionHistory) trackedPeerLocked(id peer.ID) *peerHistory {
	ph := h.peers[id]
	if ph == nil && h.isKnown != nil && h.isKnown(id) {
		ph = &peerHistory{}
		h.peers[id] = ph
	}
	return ph
}

func (h *connectionHistory) onConnectionChange(n network.Network, c network.Conn, opened bool) {
	id := c.RemotePeer()
	h.mu.Lock()
	defer h.mu.Unlock()
	if ph := h.trackedPeerLocked(id); ph != nil {
		// The swarm also knows about connections opened before we added this friend.
		ph.updatePath(c, opened, n.ConnsToPeer(id))
	}
}

// Trace keeps only completed steps. A failed preliminary dial may be
// followed by a successful coordinated hole punch or a protocol error.
func (h *connectionHistory) Trace(evt *holepunch.Event) {
	info := HolePunchInfo{At: time.Unix(0, evt.Timestamp)}
	switch e := evt.Evt.(type) {
	case *holepunch.DirectDialEvt:
		info.Result = "direct_dial_success"
		if !e.Success {
			info.Result = "direct_dial_failed"
		}
		info.Duration = new(Duration(e.EllapsedTime))
		info.Error = shortError(e.Error)
	case *holepunch.ProtocolErrorEvt:
		info.Result = "protocol_error"
		info.Error = shortError(e.Error)
	case *holepunch.EndHolePunchEvt:
		info.Result = "success"
		if !e.Success {
			info.Result = "failed"
		}
		info.Duration = new(Duration(e.EllapsedTime))
		info.Error = shortError(e.Error)
	default:
		return
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	ph := h.trackedPeerLocked(evt.Remote)
	if ph == nil || (ph.bootstrap && (h.isKnown == nil || !h.isKnown(evt.Remote))) {
		return
	}
	if ph.lastHolePunch == nil || !info.At.Before(ph.lastHolePunch.At) {
		ph.lastHolePunch = &info
	}
}

func (ph *peerHistory) addEvent(event ConnectionEvent) {
	event.At = time.Now()
	if len(ph.events) == keepFirstEvents+keepLastEvents {
		// Keep startup even if an offline peer is retried for hours.
		ph.events = slices.Delete(ph.events, keepFirstEvents, keepFirstEvents+1)
		ph.omitted++
	}
	ph.events = append(ph.events, event)
}

func (ph *peerHistory) updatePath(changed network.Conn, opened bool, conns []network.Conn) {
	previous := ph.path
	current, via := bestAvailablePath(conns)
	ph.path = current
	if previous == current {
		return
	}
	if current == pathOffline {
		ph.addEvent(ConnectionEvent{Event: "disconnected", Multiaddr: changed.RemoteMultiaddr().String()})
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
	ph.addEvent(ConnectionEvent{
		Event:     event,
		Direction: strings.ToLower(via.Stat().Direction.String()),
		Multiaddr: via.RemoteMultiaddr().String(),
	})
}

// bestAvailablePath reports whether a direct connection is available,
// regardless of which path an existing stream uses.
func bestAvailablePath(conns []network.Conn) (connectionPath, network.Conn) {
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
