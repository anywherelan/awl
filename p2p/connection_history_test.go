package p2p

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/multiformats/go-multiaddr"
	"github.com/stretchr/testify/require"
)

func TestConnectionHistoryRetention(t *testing.T) {
	a := newTestP2p(t, nil, "/ip4/127.0.0.1/tcp/0")
	const first, second = peer.ID("first"), peer.ID("second")
	a.TrackConnectionHistory(func(id peer.ID) bool { return id == first || id == second })
	a.recordAttempt(second, triggerStart, ConnectionEvent{Result: "success", ConnectDuration: new(Duration(time.Second))})
	var snapshot PeerDiagnostics
	for i := 1; i <= 33; i++ {
		a.recordAttempt(first, triggerPeriodic, ConnectionEvent{Result: "connect_failed", Error: strconv.Itoa(i)})
		history := a.PeerDiagnostics(first)
		require.Len(t, history.History, min(i, 16))
		require.Equal(t, max(0, i-16), history.Omitted)
		for j, e := range history.History {
			want := j + 1
			if j >= 8 {
				want += history.Omitted
			}
			require.Equal(t, strconv.Itoa(want), e.Error)
		}
		if i == 16 {
			snapshot = history
		}
	}
	require.Equal(t, "9", snapshot.History[8].Error)
	copyOfSecond := a.PeerDiagnostics(second)
	require.Len(t, copyOfSecond.History, 1)
	*copyOfSecond.History[0].ConnectDuration = 0
	require.Equal(t, Duration(time.Second), *a.PeerDiagnostics(second).History[0].ConnectDuration)
}

func TestConnectionHistoryPath(t *testing.T) {
	var h peerHistory
	relay := fakeConn{addr: multiaddr.StringCast("/ip4/127.0.0.1/tcp/1/p2p-circuit"), dir: network.DirInbound}
	tcp := fakeConn{addr: multiaddr.StringCast("/ip4/127.0.0.1/tcp/2"), dir: network.DirOutbound}
	quic := fakeConn{addr: multiaddr.StringCast("/ip4/127.0.0.1/udp/3/quic-v1"), dir: network.DirInbound}
	h.updatePath(relay, true, []network.Conn{relay})
	h.updatePath(tcp, true, []network.Conn{relay, tcp})
	h.updatePath(quic, true, []network.Conn{relay, tcp, quic})
	h.updatePath(tcp, false, []network.Conn{relay, quic})
	h.updatePath(quic, false, []network.Conn{relay})
	h.updatePath(relay, false, nil)
	require.Len(t, h.events, 4)
	for i, want := range []struct{ event, addr, dir string }{
		{"connected", relay.addr.String(), "inbound"},
		{"path_changed", tcp.addr.String(), "outbound"},
		{"path_changed", relay.addr.String(), "inbound"},
		{"disconnected", relay.addr.String(), ""},
	} {
		got := h.events[i]
		require.Equal(t, want.event, got.Event)
		require.Equal(t, want.addr, got.Multiaddr)
		require.Equal(t, want.dir, got.Direction)
	}

	// The relay was open before this peer became a friend. We never
	// received its opening notification, but the swarm still knows it.
	var added peerHistory
	added.updatePath(quic, true, []network.Conn{relay, quic})
	added.updatePath(quic, false, []network.Conn{relay})
	require.Len(t, added.events, 2)
	require.Equal(t, "path_changed", added.events[1].Event)
	require.Equal(t, relay.addr.String(), added.events[1].Multiaddr)

	// Both paths predate the friendship. Only losing the direct path
	// changes which connection we use.
	var lostDirect, lostRelay peerHistory
	lostDirect.updatePath(tcp, false, []network.Conn{relay})
	require.Len(t, lostDirect.events, 1)
	require.Equal(t, "path_changed", lostDirect.events[0].Event)
	require.Equal(t, relay.addr.String(), lostDirect.events[0].Multiaddr)
	lostRelay.updatePath(relay, false, []network.Conn{tcp})
	require.Empty(t, lostRelay.events)
}

func TestConnectionHistoryAlreadyConnectedBootstrap(t *testing.T) {
	const listen = "/ip4/127.0.0.1/tcp/0"
	bootstrap := newTestP2p(t, nil, listen)
	a := newTestP2pWithBootstrap(t, nil, listen, []peer.AddrInfo{addrInfo(bootstrap)})
	conn := connectTCP(t, a, bootstrap, "/ip4/127.0.0.1")

	a.TrackConnectionHistory(func(peer.ID) bool { return false })
	events := a.BootstrapPeersStatsDetailed()[bootstrap.PeerID().String()].ConnectionHistory
	require.Len(t, events, 1)
	require.Equal(t, "connected", events[0].Event)
	require.Equal(t, "outbound", events[0].Direction)
	require.Equal(t, conn.RemoteMultiaddr().String(), events[0].Multiaddr)
}

func TestConnectionHistoryEarlyBootstrap(t *testing.T) {
	dead := unreachablePeer(t)
	a := newTestP2pWithBootstrap(t, nil, "/ip4/127.0.0.1/tcp/0", []peer.AddrInfo{dead})
	a.TrackConnectionHistory(func(peer.ID) bool { return false })
	require.Nil(t, a.BootstrapPeersStatsDetailed())
	a.Bootstrap()
	require.Eventually(t, func() bool {
		return len(a.BootstrapPeersStatsDetailed()[dead.ID.String()].ConnectionHistory) == 1
	}, 5*time.Second, time.Millisecond)
	a.ForgetPeerHistory(dead.ID) // still a bootstrap peer
	e := a.BootstrapPeersStatsDetailed()[dead.ID.String()].ConnectionHistory[0]
	require.Equal(t, "start", e.Trigger)
	require.Equal(t, "connect_failed", e.Result)
	require.Nil(t, e.FindPeerDuration)
	require.NotNil(t, e.ConnectDuration)
	require.NotNil(t, e.ConnectBudget)
	require.Positive(t, *e.ConnectBudget)
	require.True(t, e.BackoffUntil.IsZero())
}

func TestConnectionHistoryAttempt(t *testing.T) {
	a := newTestP2p(t, nil, "/ip4/127.0.0.1/tcp/0")
	b := newTestP2p(t, nil, "/ip4/127.0.0.1/tcp/0")
	id := b.PeerID()
	a.TrackConnectionHistory(func(pid peer.ID) bool { return pid == id })
	peers := []KnownPeer{{ID: id}}
	for range 2 {
		a.connectToKnownPeers(t.Context(), time.Second, time.Hour, peers, triggerPeriodic, false)
	}
	history := a.PeerDiagnostics(id).History
	require.Len(t, history, 1, "a skipped round must not count")
	require.Equal(t, "periodic", history[0].Trigger)
	require.Equal(t, "find_peer_failed", history[0].Result)
	require.NotNil(t, history[0].FindPeerDuration)
	require.Nil(t, history[0].ConnectDuration)
	state, ok := a.retries.state(id)
	require.True(t, ok)
	require.Equal(t, state.next, history[0].BackoffUntil)

	// The peer connects to us before our own dial reports its error.
	connectTCP(t, b, a, "/ip4/127.0.0.1")
	require.True(t, a.recordAttempt(id, "redial", ConnectionEvent{Result: "connect_failed", Error: "refused"}))
	require.NoError(t, a.ConnectPeer(t.Context(), id))
	history = a.PeerDiagnostics(id).History
	require.Len(t, history, 3)
	require.Equal(t, "connected", history[1].Event)
	require.Equal(t, "inbound", history[1].Direction)
	require.Equal(t, "peer_connected", history[2].Result)
	require.Nil(t, a.ReconnectInfo(id))
}

func TestConnectionEventError(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	event := failedAttempt(ctx, "find_peer_failed", errors.New(strings.Repeat("x", 10000)))
	require.Less(t, len(event.Error), 520)
	require.Equal(t, context.Canceled.Error(), event.ContextError)
	// A transport timeout in a long dial error can be truncated. Record
	// the enclosing deadline independently of any individual address.
	expired, stop := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer stop()
	timedOut := failedAttempt(expired, "connect_failed", errors.Join(errUnreachable, errors.New(strings.Repeat("x", 600)), expired.Err()))
	require.NotContains(t, timedOut.Error, expired.Err().Error())
	require.Equal(t, expired.Err().Error(), timedOut.ContextError)
}
