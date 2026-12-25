package awl

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	tsdns "github.com/anywherelan/ts-dns/net/dns"
	tseventbus "github.com/anywherelan/ts-dns/util/eventbus"
	"github.com/ipfs/go-log/v2"
	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	libp2pProtocol "github.com/libp2p/go-libp2p/core/protocol"
	"github.com/libp2p/go-libp2p/p2p/host/eventbus"
	rcmgr "github.com/libp2p/go-libp2p/p2p/host/resource-manager"
	"github.com/miekg/dns"
	"github.com/multiformats/go-multiaddr"
	"github.com/quic-go/quic-go/integrationtests/tools/israce"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"golang.org/x/net/proxy"

	"github.com/anywherelan/awl/api"
	"github.com/anywherelan/awl/awldns"
	"github.com/anywherelan/awl/config"
	"github.com/anywherelan/awl/entity"
	"github.com/anywherelan/awl/p2p"
	"github.com/anywherelan/awl/protocol"
	"github.com/anywherelan/awl/service"
	"github.com/anywherelan/awl/vpn"
	"github.com/anywherelan/awl/vpn/netstack"
)

func TestMakeFriends(t *testing.T) {
	ts := NewTestSuite(t)

	peer1 := ts.NewTestPeer(false)
	peer2 := ts.NewTestPeer(false)

	ts.makeFriends(peer2, peer1)
}

func TestMakeFriendsWithSlowBootstrapDNS(t *testing.T) {
	ts := NewTestSuite(t)
	peer1 := ts.NewTestPeer(true)

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	ts.NoError(err)
	t.Cleanup(func() { listener.Close() })
	started := make(chan struct{})
	closed := make(chan struct{})
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		defer close(closed)
		d := dns.Conn{Conn: conn}
		if _, err := d.ReadMsg(); err == nil {
			close(started)
			// Withhold the reply until the client closes the socket.
			_, _ = d.ReadMsg()
		}
	}()
	seed := ts.bootstrapAddrs[0]
	peer2 := ts.NewTestPeerWithAppConfig(func(c *config.Config) {
		// Both addresses must belong to the same node, with no other way into the DHT.
		suffix := "/p2p/" + seed.ID.String()
		c.P2pNode.BootstrapPeers = []string{
			"/dnsaddr/seed.invalid" + suffix,
			seed.Addrs[0].String() + suffix,
		}
	}, func(app *Application) {
		app.p2pDNSServers = []p2p.DNSServer{{Address: listener.Addr().String()}}
	})

	select {
	case <-started:
		ts.Eventually(func() bool { return peer2.app.P2p.IsConnected(seed.ID) }, 5*time.Second, 10*time.Millisecond)
		select {
		case <-closed:
			t.Fatal("the bootstrap connection must be established while TXT is still pending")
		default:
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the client did not start the bootstrap TXT lookup")
	}
	ts.makeFriends(peer2, peer1)
}

func TestMakeFriendsWithDNSOnlyBootstrap(t *testing.T) {
	ts := NewTestSuite(t)
	peer1 := ts.NewTestPeer(true)
	seed := ts.bootstrapAddrs[0]
	// Both names exist only on this server. The peer needs TXT and A
	// before it can make its first connection to the DHT.
	records := make([]dns.RR, len(seed.Addrs))
	for i, addr := range seed.Addrs {
		name := strings.Replace(addr.String(), "/ip4/127.0.0.1", "/dns4/host.invalid", 1)
		ts.Contains(name, "/dns4/host.invalid")
		records[i] = &dns.TXT{
			Hdr: dns.RR_Header{Name: "_dnsaddr.seed.invalid.", Rrtype: dns.TypeTXT, Class: dns.ClassINET},
			Txt: []string{"dnsaddr=" + name + "/p2p/" + seed.ID.String()},
		}
	}
	ts.Len(records, 2)
	var lookups atomic.Int32
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	ts.NoError(err)
	srv := &dns.Server{Listener: listener, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, req *dns.Msg) {
		q := req.Question[0]
		header := dns.RR_Header{Name: q.Name, Rrtype: q.Qtype, Class: dns.ClassINET}
		reply := new(dns.Msg).SetReply(req)
		switch {
		case q.Name == "_dnsaddr.seed.invalid." && q.Qtype == dns.TypeTXT:
			reply.Answer = records
		case q.Name == "host.invalid." && q.Qtype == dns.TypeA:
			lookups.Add(1)
			reply.Answer = []dns.RR{&dns.A{Hdr: header, A: net.IPv4(127, 0, 0, 1)}}
		default:
			t.Errorf("unexpected peer DNS question %v", q)
		}
		_ = w.WriteMsg(reply)
	})}
	go func() { _ = srv.ActivateAndServe() }()
	t.Cleanup(func() { _ = srv.Shutdown() })
	peer2 := ts.NewTestPeerWithAppConfig(func(c *config.Config) {
		c.P2pNode.BootstrapPeers = []string{"/dnsaddr/seed.invalid/p2p/" + seed.ID.String()}
	}, func(app *Application) {
		app.p2pDNSServers = []p2p.DNSServer{{Address: listener.Addr().String()}}
	})
	ts.Eventually(func() bool { return peer2.app.P2p.IsConnected(seed.ID) }, 5*time.Second, 10*time.Millisecond)
	ts.makeFriends(peer2, peer1)
	ts.EqualValues(1, lookups.Load(), "TCP and QUIC should share one A lookup")
}

func TestRemovePeer(t *testing.T) {
	ts := NewTestSuite(t)

	peer1 := ts.NewTestPeer(false)
	peer2 := ts.NewTestPeer(false)

	ts.makeFriends(peer2, peer1)
	grantExitNodePermission(ts, peer2, peer1)
	peer1.app.SOCKS5.SetProxyPeerID(peer2.PeerID())

	// Remove peer2 from peer1
	err := peer1.api.RemovePeer(peer2.PeerID())
	ts.NoError(err)

	peer2From1, err := peer1.api.KnownPeerConfig(peer2.PeerID())
	ts.EqualError(err, "status code: 404, error: peer not found")
	ts.Nil(peer2From1)
	_, blockedPeerExists := peer1.app.Conf.GetBlockedPeer(peer2.PeerID())
	ts.True(blockedPeerExists)
	ts.Empty(peer1.app.SOCKS5.GetProxyPeerID(), "a removed peer is no longer the exit node")

	time.Sleep(500 * time.Millisecond)
	peer1From2, err := peer2.api.KnownPeerConfig(peer1.PeerID())
	ts.NoError(err)
	ts.NotNil(peer1From2)
	ts.False(peer1From2.Confirmed, "a peer that removed us does not keep us in its peers")
	ts.True(peer1From2.Declined)

	ts.Len(peer1.app.AuthStatus.GetIngoingAuthRequests(), 0)
	ts.Len(peer2.app.AuthStatus.GetIngoingAuthRequests(), 0)

	err = peer1.api.SendFriendRequest(entity.FriendRequest{
		PeerID: peer2.PeerID(), Alias: "peer_2", IPAddr: "192.0.2.1",
	})
	ts.ErrorContains(err, "does not belong to subnet")
	_, blockedPeerExists = peer1.app.Conf.GetBlockedPeer(peer2.PeerID())
	ts.True(blockedPeerExists, "a failed re-add keeps the peer blocked")

	// Add peer2 from peer1 - should succeed
	err = peer1.api.SendFriendRequest(entity.FriendRequest{PeerID: peer2.PeerID(), Alias: "peer_2"})
	ts.NoError(err)
	time.Sleep(500 * time.Millisecond)

	peer2From1, err = peer1.api.KnownPeerConfig(peer2.PeerID())
	ts.NoError(err)
	ts.True(peer2From1.Confirmed)
	ts.False(peer2From1.Declined)

	_, blockedPeerExists = peer1.app.Conf.GetBlockedPeer(peer2.PeerID())
	ts.False(blockedPeerExists)

	peer1From2, err = peer2.api.KnownPeerConfig(peer1.PeerID())
	ts.NoError(err)
	ts.NotNil(peer1From2)
	ts.True(peer1From2.Confirmed)
	ts.False(peer1From2.Declined)

	ts.Len(peer1.app.AuthStatus.GetIngoingAuthRequests(), 0)
	ts.Len(peer2.app.AuthStatus.GetIngoingAuthRequests(), 0)

	// test ping. Latency is recorded asynchronously by the status/auth exchange
	// the re-add above kicks off in a goroutine (RecordPeerLatency); on slow CI
	// the fixed sleeps aren't always enough for it to land, so poll for it rather
	// than asserting once.
	ts.Eventually(func() bool {
		return peer1.app.P2p.GetPeerLatency(peer2.app.P2p.PeerID()) != 0
	}, 15*time.Second, 100*time.Millisecond, "peer latency should be recorded after the status exchange")
}

func TestDeclinePeerFriendRequest(t *testing.T) {
	ts := NewTestSuite(t)

	peer1 := ts.NewTestPeer(false)
	peer2 := ts.NewTestPeer(false)
	ts.ensurePeersAvailableInDHT(peer1, peer2)

	err := peer1.api.SendFriendRequest(entity.FriendRequest{PeerID: peer2.PeerID(), Alias: "peer_2"})
	ts.NoError(err)

	var authRequests []entity.AuthRequest
	ts.Eventually(func() bool {
		authRequests, err = peer2.api.AuthRequests()
		ts.NoError(err)
		return len(authRequests) == 1
	}, 15*time.Second, 50*time.Millisecond)
	err = peer2.api.ReplyFriendRequest(entity.FriendRequestReply{PeerID: authRequests[0].PeerID, Decline: true})
	ts.NoError(err)

	time.Sleep(500 * time.Millisecond)
	knownPeer, exists := peer1.app.Conf.GetPeer(peer2.PeerID())
	ts.True(exists)
	ts.False(knownPeer.Confirmed)
	ts.True(knownPeer.Declined)

	ts.Len(peer2.app.AuthStatus.GetIngoingAuthRequests(), 0)
	_, blockedPeerExists := peer2.app.Conf.GetBlockedPeer(peer1.PeerID())
	ts.True(blockedPeerExists)

	blocked, err := peer2.api.BlockedPeers()
	ts.NoError(err)
	ts.Len(blocked, 1)
	ts.Equal(peer1.PeerID(), blocked[0].PeerID)

	// peer2 changes its mind. peer1 still has it in its peers, so adding peer1
	// is all it takes: the block is lifted and both sides are confirmed.
	err = peer2.api.SendFriendRequest(entity.FriendRequest{PeerID: peer1.PeerID(), Alias: "peer_1"})
	ts.NoError(err)
	ts.requireMutuallyConfirmed(peer1, peer2)

	blocked, err = peer2.api.BlockedPeers()
	ts.NoError(err)
	ts.Empty(blocked)
	ts.requireNoAuthRequestsLeft(peer1, peer2)
}

// TestUnblockPeer: unblocking only drops the block. The peer is not added, and
// it is not told: it keeps seeing itself as declined until it asks again.
func TestUnblockPeer(t *testing.T) {
	ts := NewTestSuite(t)

	peer1 := ts.NewTestPeer(false)
	peer2 := ts.NewTestPeer(false)
	ts.ensurePeersAvailableInDHT(peer1, peer2)

	err := peer1.api.SendFriendRequest(entity.FriendRequest{PeerID: peer2.PeerID(), Alias: "peer_2"})
	ts.NoError(err)

	var authRequests []entity.AuthRequest
	ts.Eventually(func() bool {
		authRequests, err = peer2.api.AuthRequests()
		ts.NoError(err)
		return len(authRequests) == 1
	}, 15*time.Second, 50*time.Millisecond)
	err = peer2.api.ReplyFriendRequest(entity.FriendRequestReply{PeerID: authRequests[0].PeerID, Decline: true})
	ts.NoError(err)

	// The declined status is what tells us peer2 is done with blocking.
	ts.Eventually(func() bool {
		knownPeer, _ := peer1.app.Conf.GetPeer(peer2.PeerID())
		return knownPeer.Declined
	}, 15*time.Second, 50*time.Millisecond)

	err = peer2.api.UnblockPeer(peer1.PeerID())
	ts.NoError(err)

	blocked, err := peer2.api.BlockedPeers()
	ts.NoError(err)
	ts.Empty(blocked)
	_, known := peer2.app.Conf.GetPeer(peer1.PeerID())
	ts.False(known)
	authRequests, err = peer2.api.AuthRequests()
	ts.NoError(err)
	ts.Empty(authRequests)

	// peer1 is a stranger to peer2 now and gets no answer, so nothing changes on its side.
	knownPeer, _ := peer1.app.Conf.GetPeer(peer2.PeerID())
	err = peer1.app.AuthStatus.ExchangeNewStatusInfo(context.Background(), peer2.app.P2p.PeerID(), knownPeer)
	ts.Error(err)
	knownPeer, _ = peer1.app.Conf.GetPeer(peer2.PeerID())
	ts.False(knownPeer.Confirmed)
	ts.True(knownPeer.Declined)

	// Nor has peer2 anything to tell peer1: a status info without Declined would
	// read as a confirmation there. This is the call BlockPeer was still about to
	// make if the block is lifted right after it was set.
	err = peer2.app.AuthStatus.ExchangeNewStatusInfo(context.Background(), peer1.app.P2p.PeerID(), config.KnownPeer{})
	ts.ErrorIs(err, service.ErrUnknownPeer)
	knownPeer, _ = peer1.app.Conf.GetPeer(peer2.PeerID())
	ts.False(knownPeer.Confirmed)
	ts.True(knownPeer.Declined)

	// A new request from peer1 is an ordinary incoming one again.
	err = peer1.api.RemovePeer(peer2.PeerID())
	ts.NoError(err)
	err = peer1.api.SendFriendRequest(entity.FriendRequest{PeerID: peer2.PeerID(), Alias: "peer_2"})
	ts.NoError(err)
	ts.Eventually(func() bool {
		authRequests, err = peer2.api.AuthRequests()
		ts.NoError(err)
		return len(authRequests) == 1 && authRequests[0].PeerID == peer1.PeerID()
	}, 15*time.Second, 50*time.Millisecond)
}

// TestUnblockRemovedPeer: a friend we removed and then unblocked is a stranger
// to us, while we are still in its peers. Whatever we send it would read as "you
// are in my peers" there, so nothing leaves the node, and the peer keeps seeing
// itself as declined until we add it again.
func TestUnblockRemovedPeer(t *testing.T) {
	ts := NewTestSuite(t)

	peer1 := ts.NewTestPeer(false)
	peer2 := ts.NewTestPeer(false)
	ts.makeFriends(peer2, peer1)

	err := peer1.api.RemovePeer(peer2.PeerID())
	ts.NoError(err)
	ts.Eventually(func() bool {
		peer1OnPeer2, _ := peer2.app.Conf.GetPeer(peer1.PeerID())
		return peer1OnPeer2.Declined && !peer1OnPeer2.Confirmed
	}, 15*time.Second, 50*time.Millisecond)

	err = peer1.api.UnblockPeer(peer2.PeerID())
	ts.NoError(err)

	requireStillDeclined := func() {
		peer1OnPeer2, exists := peer2.app.Conf.GetPeer(peer1.PeerID())
		ts.True(exists)
		ts.True(peer1OnPeer2.Declined)
		ts.False(peer1OnPeer2.Confirmed)
	}

	// peer2 asks and gets no answer.
	peer1OnPeer2, _ := peer2.app.Conf.GetPeer(peer1.PeerID())
	err = peer2.app.AuthStatus.ExchangeNewStatusInfo(context.Background(), peer1.app.P2p.PeerID(), peer1OnPeer2)
	ts.Error(err)
	requireStillDeclined()

	// The calls below are the ones that may still be on their way when a peer is
	// removed and unblocked. On peer2 that is a retry of an auth request: peer1
	// files it as a request from a stranger, and peer2, being declined, does not
	// go back to retrying.
	err = peer2.app.AuthStatus.SendAuthRequest(context.Background(), peer1.app.P2p.PeerID(), protocol.AuthPeer{Name: "peer_2"})
	ts.NoError(err)
	_, outgoing := peer2.app.AuthStatus.GetAuthRequestCounts()
	ts.Equal(0, outgoing, "sending a request must not queue it for retries")
	requireStillDeclined()

	// On peer1 it is the status info BlockPeer sends and, again, a retry of an
	// auth request.
	err = peer1.app.AuthStatus.ExchangeNewStatusInfo(context.Background(), peer2.app.P2p.PeerID(), config.KnownPeer{})
	ts.ErrorIs(err, service.ErrUnknownPeer)
	requireStillDeclined()

	err = peer1.app.AuthStatus.SendAuthRequest(context.Background(), peer2.app.P2p.PeerID(), protocol.AuthPeer{Name: "peer_1"})
	ts.ErrorIs(err, service.ErrUnknownPeer)
	requireStillDeclined()
	_, outgoing = peer1.app.AuthStatus.GetAuthRequestCounts()
	ts.Equal(0, outgoing)

	// The way back is to add the peer again.
	err = peer1.api.SendFriendRequest(entity.FriendRequest{PeerID: peer2.PeerID(), Alias: "peer_2"})
	ts.NoError(err)
	ts.requireMutuallyConfirmed(peer1, peer2)
	ts.requireNoAuthRequestsLeft(peer1, peer2)
}

// The tests below cover a mutual add: both sides add each other and nobody
// calls accept_peer. They come from the report "added the peer by hand on one
// side, then by hand on the other; the connection came up but both sides say
// 'not confirmed'".

// mutualAdd performs the flow from the report: peer1 invites peer2, and once
// the request has landed there the user presses "add peer" instead of "accept".
func (ts *TestSuite) mutualAdd(peer1, peer2 TestPeer) {
	err := peer1.api.SendFriendRequest(entity.FriendRequest{PeerID: peer2.PeerID(), Alias: "peer_2"})
	ts.NoError(err)
	ts.waitForAuthRequest(peer2, peer1)

	err = peer2.api.SendFriendRequest(entity.FriendRequest{PeerID: peer1.PeerID(), Alias: "peer_1"})
	ts.NoError(err)
}

// waitForAuthRequest waits until the friend request of from is waiting for an
// answer on to.
func (ts *TestSuite) waitForAuthRequest(to, from TestPeer) {
	ts.Eventually(func() bool {
		authRequests, err := to.api.AuthRequests()
		ts.NoError(err)
		for _, req := range authRequests {
			if req.PeerID == from.PeerID() {
				return true
			}
		}
		return false
	}, 15*time.Second, 50*time.Millisecond, "the auth request must arrive")
}

// requireMutuallyConfirmed waits until the peers see each other as confirmed.
func (ts *TestSuite) requireMutuallyConfirmed(peer1, peer2 TestPeer) {
	ts.Eventually(func() bool {
		peer2OnPeer1, _ := peer1.app.Conf.GetPeer(peer2.PeerID())
		peer1OnPeer2, _ := peer2.app.Conf.GetPeer(peer1.PeerID())
		return peer2OnPeer1.Confirmed && !peer2OnPeer1.Declined &&
			peer1OnPeer2.Confirmed && !peer1OnPeer2.Declined
	}, 15*time.Second, 50*time.Millisecond, "both sides must end up confirmed")
}

// requireAddresses waits until each peer sees the other at the address the
// other has itself, the one it announces. A peer gets its address with the
// status exchange, so this fails for an add flow that does not run one.
func (ts *TestSuite) requireAddresses(peer1, peer2 TestPeer) {
	ts.EventuallyWithT(func(c *assert.CollectT) {
		peer2OnPeer1, _ := peer1.app.Conf.GetPeer(peer2.PeerID())
		peer1OnPeer2, _ := peer2.app.Conf.GetPeer(peer1.PeerID())
		assert.Equal(c, ownIP(peer2), peer2OnPeer1.IPAddr)
		assert.Equal(c, ownIP(peer1), peer1OnPeer2.IPAddr)
	}, 15*time.Second, 50*time.Millisecond, "both sides must get the announced addresses")
}

// requireNoAuthRequestsLeft waits until none of the peers has a request to
// answer or to retry.
func (ts *TestSuite) requireNoAuthRequestsLeft(peers ...TestPeer) {
	ts.Eventually(func() bool {
		for _, peer := range peers {
			ingoing, outgoing := peer.app.AuthStatus.GetAuthRequestCounts()
			if ingoing != 0 || outgoing != 0 {
				return false
			}
		}
		return true
	}, 15*time.Second, 50*time.Millisecond, "no auth request may be left pending")
}

// dropStatusExchange takes the status protocol off the peers, so that no status
// exchange between them lands. In the field that is a slow round trip or a
// lookup that ate the whole budget: AddPeer gives the exchange one attempt.
// With it out of the way, whatever gets confirmed is confirmed by the auth
// exchange.
func dropStatusExchange(peers ...TestPeer) {
	for _, peer := range peers {
		peer.app.P2p.Host().RemoveStreamHandler(protocol.GetStatusMethod)
	}
}

// TestMutualAddConfirmsBothSides is the flow from the report with nothing in
// its way.
func TestMutualAddConfirmsBothSides(t *testing.T) {
	ts := NewTestSuite(t)

	peer1 := ts.NewTestPeer(false)
	peer2 := ts.NewTestPeer(false)
	ts.ensurePeersAvailableInDHT(peer1, peer2)
	ts.NoError(peer1.api.UpdateMySettings("alice"))
	ts.NoError(peer2.api.UpdateMySettings("bob"))

	ts.mutualAdd(peer1, peer2)

	// peer2 was holding peer1's request, so it has nothing to wait for.
	peer1OnPeer2, err := peer2.api.KnownPeerConfig(peer1.PeerID())
	ts.NoError(err)
	ts.True(peer1OnPeer2.Confirmed)
	ts.Equal("alice", peer1OnPeer2.Name)

	ts.requireMutuallyConfirmed(peer1, peer2)
	ts.requireNoAuthRequestsLeft(peer1, peer2)
	ts.requireAddresses(peer1, peer2)

	ts.Eventually(func() bool {
		peer2OnPeer1, err := peer1.api.KnownPeerConfig(peer2.PeerID())
		ts.NoError(err)
		return peer2OnPeer1.Name == "bob"
	}, 15*time.Second, 50*time.Millisecond)

	knownPeers, err := peer1.api.KnownPeers()
	ts.NoError(err)
	ts.Len(knownPeers, 1)
	ts.True(knownPeers[0].Confirmed)
	ts.False(knownPeers[0].Declined)
}

// TestMutualAddConfirmedWithoutStatusExchange is the report itself. The auth
// exchange that the second add starts used to succeed and confirm nobody, which
// left both sides waiting for a status exchange that had already failed.
func TestMutualAddConfirmedWithoutStatusExchange(t *testing.T) {
	ts := NewTestSuite(t)

	peer1 := ts.NewTestPeer(false)
	peer2 := ts.NewTestPeer(false)
	ts.ensurePeersAvailableInDHT(peer1, peer2)
	dropStatusExchange(peer1, peer2)

	ts.mutualAdd(peer1, peer2)

	ts.requireMutuallyConfirmed(peer1, peer2)
	ts.requireNoAuthRequestsLeft(peer1, peer2)
}

// TestMutualAddAfterLostRequest: peer1's request never reaches peer2 — it was
// offline, or it has restarted since and pending requests are kept in memory
// only. So peer2 adds peer1 without knowing it was asked for. Its request then
// finds peer2 already in peer1's peers, which confirms peer2 there, and the
// answer says as much, which confirms peer1 here.
func TestMutualAddAfterLostRequest(t *testing.T) {
	ts := NewTestSuite(t)

	peer1 := ts.NewTestPeer(false)
	peer2 := ts.NewTestPeer(false)
	ts.ensurePeersAvailableInDHT(peer1, peer2)
	dropStatusExchange(peer1, peer2)
	peer2.app.P2p.Host().RemoveStreamHandler(protocol.AuthMethod)

	err := peer1.api.SendFriendRequest(entity.FriendRequest{PeerID: peer2.PeerID(), Alias: "peer_2"})
	ts.NoError(err)
	err = peer2.api.SendFriendRequest(entity.FriendRequest{PeerID: peer1.PeerID(), Alias: "peer_1"})
	ts.NoError(err)

	ts.requireMutuallyConfirmed(peer1, peer2)
	ts.requireNoAuthRequestsLeft(peer1, peer2)
}

// TestMutualAddSimultaneous: both users press "add peer" at the same moment.
// The two requests can cross in any order — a request may even arrive before
// its recipient has finished adding the sender — and every order has to end up
// confirmed with nothing left to answer.
func TestMutualAddSimultaneous(t *testing.T) {
	ts := NewTestSuite(t)

	peer1 := ts.NewTestPeer(false)
	peer2 := ts.NewTestPeer(false)
	ts.ensurePeersAvailableInDHT(peer1, peer2)

	var wg sync.WaitGroup
	var err1, err2 error
	wg.Add(2)
	go func() {
		defer wg.Done()
		err1 = peer1.api.SendFriendRequest(entity.FriendRequest{PeerID: peer2.PeerID(), Alias: "peer_2"})
	}()
	go func() {
		defer wg.Done()
		err2 = peer2.api.SendFriendRequest(entity.FriendRequest{PeerID: peer1.PeerID(), Alias: "peer_1"})
	}()
	wg.Wait()
	ts.NoError(err1)
	ts.NoError(err2)

	ts.requireMutuallyConfirmed(peer1, peer2)
	ts.requireNoAuthRequestsLeft(peer1, peer2)
}

// TestAddPeerAcceptsPendingRequest: adding a peer whose request we hold is
// accepting it, the same as accept_peer. The request is the confirmation, so
// it works with the peer gone offline.
func TestAddPeerAcceptsPendingRequest(t *testing.T) {
	ts := NewTestSuite(t)

	peer1 := ts.NewTestPeer(false)
	peer2 := ts.NewTestPeer(false)
	ts.ensurePeersAvailableInDHT(peer1, peer2)
	ts.NoError(peer1.api.UpdateMySettings("alice"))

	err := peer1.api.SendFriendRequest(entity.FriendRequest{PeerID: peer2.PeerID(), Alias: "peer_2"})
	ts.NoError(err)
	ts.waitForAuthRequest(peer2, peer1)
	peer1.Close()

	err = peer2.api.SendFriendRequest(entity.FriendRequest{PeerID: peer1.PeerID(), Alias: "peer_1"})
	ts.NoError(err)

	peer1OnPeer2, err := peer2.api.KnownPeerConfig(peer1.PeerID())
	ts.NoError(err)
	ts.True(peer1OnPeer2.Confirmed)
	ts.Equal("alice", peer1OnPeer2.Name, "the name comes from the request")

	authRequests, err := peer2.api.AuthRequests()
	ts.NoError(err)
	ts.Empty(authRequests)
	// Unlike accept_peer, an add still sends our own request: it is what
	// confirms us on the other side without a status exchange.
	_, outgoing := peer2.app.AuthStatus.GetAuthRequestCounts()
	ts.Equal(1, outgoing, "our request waits for peer1 to come back")
}

// TestAcceptConfirmedByAuthRetry: an accepted request is announced by a status
// exchange, and that one is lost here. The inviter keeps retrying its request,
// and the answer to a retry — "you are in my peers" — confirms it just as well.
func TestAcceptConfirmedByAuthRetry(t *testing.T) {
	ts := NewTestSuite(t)

	peer1 := ts.NewTestPeer(false)
	peer2 := ts.NewTestPeer(false)
	ts.ensurePeersAvailableInDHT(peer1, peer2)
	dropStatusExchange(peer1, peer2)

	err := peer1.api.SendFriendRequest(entity.FriendRequest{PeerID: peer2.PeerID(), Alias: "peer_2"})
	ts.NoError(err)
	ts.waitForAuthRequest(peer2, peer1)
	err = peer2.api.ReplyFriendRequest(entity.FriendRequestReply{PeerID: peer1.PeerID(), Alias: "peer_1"})
	ts.NoError(err)

	peer2OnPeer1, _ := peer1.app.Conf.GetPeer(peer2.PeerID())
	ts.False(peer2OnPeer1.Confirmed, "peer1 has not been told yet")

	// Requests are retried every 5 minutes and whenever the peer connects;
	// reconnecting by hand is the one that fits in a test.
	err = peer1.app.P2p.Host().Network().ClosePeer(peer2.app.P2p.PeerID())
	ts.NoError(err)
	err = peer1.app.P2p.ConnectPeer(context.Background(), peer2.app.P2p.PeerID())
	ts.NoError(err)

	ts.requireMutuallyConfirmed(peer1, peer2)
	ts.requireNoAuthRequestsLeft(peer1, peer2)
}

// TestBlockedKnownPeerIsNotConfirmed: a peer can sit in KnownPeers and
// BlockedPeers at once. The API does not lead there (adding a peer unblocks it,
// removing it forgets it), a config can. Blocking wins on both ends of the auth
// exchange: the blocked peer is told it is declined, and its request confirms
// nothing.
func TestBlockedKnownPeerIsNotConfirmed(t *testing.T) {
	ts := NewTestSuite(t)

	peer1 := ts.NewTestPeer(false)
	peer2 := ts.NewTestPeer(false)
	ts.ensurePeersAvailableInDHT(peer1, peer2)
	// A status exchange would say "declined" as well and hide what the auth
	// exchange has done.
	dropStatusExchange(peer1, peer2)

	err := peer2.api.SendFriendRequest(entity.FriendRequest{PeerID: peer1.PeerID(), Alias: "peer_1"})
	ts.NoError(err)
	ts.waitForAuthRequest(peer1, peer2)
	peer2.app.Conf.UpsertBlockedPeer(peer1.PeerID(), "peer_1")

	// peer1 holds peer2's request, so it adds peer2 as confirmed and sends its
	// own. The answer is {Confirmed, Declined}.
	err = peer1.api.SendFriendRequest(entity.FriendRequest{PeerID: peer2.PeerID(), Alias: "peer_2"})
	ts.NoError(err)

	ts.Eventually(func() bool {
		peer2OnPeer1, _ := peer1.app.Conf.GetPeer(peer2.PeerID())
		return peer2OnPeer1.Declined && !peer2OnPeer1.Confirmed
	}, 15*time.Second, 50*time.Millisecond, "declined outranks confirmed, and takes it back")
	_, outgoing := peer1.app.AuthStatus.GetAuthRequestCounts()
	ts.Equal(0, outgoing, "a declined request is not retried")

	ts.Never(func() bool {
		peer1OnPeer2, _ := peer2.app.Conf.GetPeer(peer1.PeerID())
		return peer1OnPeer2.Confirmed
	}, 2*time.Second, 50*time.Millisecond, "a request from a blocked peer confirms nothing")
}

func TestAutoAcceptFriendRequest(t *testing.T) {
	ts := NewTestSuite(t)

	peer1 := ts.NewTestPeer(false)
	peer2 := ts.NewTestPeer(false)
	ts.ensurePeersAvailableInDHT(peer1, peer2)

	peer2.app.Conf.Lock()
	peer2.app.Conf.P2pNode.AutoAcceptAuthRequests = true
	peer2.app.Conf.Unlock()

	err := peer1.api.SendFriendRequest(entity.FriendRequest{PeerID: peer2.PeerID(), Alias: "peer_2"})
	ts.NoError(err)

	ts.Eventually(func() bool {
		knownPeers, err := peer2.api.KnownPeers()
		ts.NoError(err)
		return len(knownPeers) == 1
	}, 15*time.Second, 50*time.Millisecond)
	time.Sleep(200 * time.Millisecond)

	knownPeer, exists := peer1.app.Conf.GetPeer(peer2.PeerID())
	ts.True(exists)
	ts.True(knownPeer.Confirmed)
	ts.False(knownPeer.Declined)

	knownPeer, exists = peer2.app.Conf.GetPeer(peer1.PeerID())
	ts.True(exists)
	ts.True(knownPeer.Confirmed)
	ts.False(knownPeer.Declined)

	ts.requireAddresses(peer1, peer2)
}

func TestFriendRequestWithCustomIP(t *testing.T) {
	ts := NewTestSuite(t)

	peer1 := ts.NewTestPeer(false)
	peer2 := ts.NewTestPeer(false)
	peer3 := ts.NewTestPeer(false)
	ts.ensurePeersAvailableInDHT(peer1, peer2)
	ts.ensurePeersAvailableInDHT(peer1, peer3)

	t.Run("InviteWithCustomIP", func(t *testing.T) {
		customIP := "10.66.0.222"
		err := peer1.api.SendFriendRequest(entity.FriendRequest{PeerID: peer2.PeerID(), Alias: "peer_2", IPAddr: customIP})
		ts.NoError(err)

		// Check immediate state on peer1
		p2, exists := peer1.app.Conf.GetPeer(peer2.PeerID())
		ts.True(exists)
		ts.Equal(customIP, p2.IPAddr)
	})

	t.Run("RespondWithCustomIP", func(t *testing.T) {
		err := peer3.api.SendFriendRequest(entity.FriendRequest{PeerID: peer1.PeerID(), Alias: "peer_1"})
		ts.NoError(err)

		var authRequests []entity.AuthRequest
		ts.Eventually(func() bool {
			authRequests, err = peer1.api.AuthRequests()
			ts.NoError(err)
			return len(authRequests) == 1
		}, 15*time.Second, 50*time.Millisecond)

		customIP := "10.66.0.223"
		err = peer1.api.ReplyFriendRequest(entity.FriendRequestReply{PeerID: authRequests[0].PeerID, Alias: "peer_3", IPAddr: customIP})
		ts.NoError(err)

		p3, exists := peer1.app.Conf.GetPeer(peer3.PeerID())
		ts.True(exists)
		ts.Equal(customIP, p3.IPAddr)
	})

	t.Run("InviteWithInvalidIP", func(t *testing.T) {
		peer4 := ts.NewTestPeer(false)
		ts.ensurePeersAvailableInDHT(peer1, peer4)

		err := peer1.api.SendFriendRequest(entity.FriendRequest{PeerID: peer4.PeerID(), Alias: "peer_4", IPAddr: "invalid-ip"})
		ts.Error(err)
		ts.ErrorContains(err, "Field validation for 'IPAddr' failed")
	})

	t.Run("InviteWithDuplicateIP", func(t *testing.T) {
		peer5 := ts.NewTestPeer(false)
		ts.ensurePeersAvailableInDHT(peer1, peer5)

		// Try to use peer2's IP which is 10.66.0.222
		err := peer1.api.SendFriendRequest(entity.FriendRequest{PeerID: peer5.PeerID(), Alias: "peer_5", IPAddr: "10.66.0.222"})
		ts.Error(err)
		ts.ErrorContains(err, "IP 10.66.0.222 is already used by peer")
	})
}

func TestGetAuthRequestsSuggestedIP(t *testing.T) {
	ts := NewTestSuite(t)

	// peer2 and peer3 announce the same address, so it can be suggested only
	// for one of them.
	const sameAddr = "10.70.0.5"
	sameIPNet := func(c *config.Config) { c.VPNConfig.IPNet = sameAddr + "/11" }

	peer1 := ts.NewTestPeer(false)
	peer2 := ts.NewTestPeerWithConfig(sameIPNet)
	peer3 := ts.NewTestPeerWithConfig(sameIPNet)
	ts.ensurePeersAvailableInDHT(peer1, peer2)
	ts.ensurePeersAvailableInDHT(peer1, peer3)

	err := peer2.api.SendFriendRequest(entity.FriendRequest{PeerID: peer1.PeerID(), Alias: "peer_1"})
	ts.NoError(err)
	time.Sleep(200 * time.Millisecond)

	err = peer3.api.SendFriendRequest(entity.FriendRequest{PeerID: peer1.PeerID(), Alias: "peer_1"})
	ts.NoError(err)

	ts.Eventually(func() bool {
		reqs, err := peer1.api.AuthRequests()
		ts.NoError(err)
		return len(reqs) == 2
	}, 15*time.Second, 50*time.Millisecond)

	reqs, err := peer1.api.AuthRequests()
	ts.NoError(err)
	ts.Len(reqs, 2)

	// The requests come sorted by peer ID. The first one gets the announced
	// address, the second one the address derived from its peer ID.
	peers := map[string]TestPeer{peer2.PeerID(): peer2, peer3.PeerID(): peer3}
	ts.Equal(sameAddr, reqs[0].IPv4Addr)
	ts.Equal(sameAddr, reqs[1].IPv4Addr)
	ts.Equal(sameAddr, reqs[0].SuggestedIP)
	derived, ok := peers[reqs[1].PeerID].app.Conf.DerivedVPNAddr()
	ts.True(ok)
	ts.Equal(derived.String(), reqs[1].SuggestedIP)

	for _, req := range reqs {
		peer1.app.Conf.RLock()
		err = peer1.app.Conf.CheckPeerIPUnlocked(req.SuggestedIP, "")
		peer1.app.Conf.RUnlock()
		ts.NoError(err)
	}
}

// TestPeerAddressFromStatus covers how a peer gets its address: none until it
// accepts the friend request, then the one it announces, so both sides see the
// same addresses. An address set by the user stays.
func TestPeerAddressFromStatus(t *testing.T) {
	ts := NewTestSuite(t)

	peer1 := ts.NewTestPeer(false)
	peer2 := ts.NewTestPeer(false)
	ts.ensurePeersAvailableInDHT(peer1, peer2)

	err := peer1.api.SendFriendRequest(entity.FriendRequest{PeerID: peer2.PeerID(), Alias: "peer_2"})
	ts.NoError(err)
	ts.Eventually(func() bool {
		reqs, err := peer2.api.AuthRequests()
		ts.NoError(err)
		return len(reqs) == 1
	}, 15*time.Second, 50*time.Millisecond)

	knownPeer, exists := peer1.app.Conf.GetPeer(peer2.PeerID())
	ts.True(exists)
	ts.Empty(knownPeer.IPAddr, "no address until the peer accepts")

	// Accepted without an address in the form: it comes with the status.
	err = peer2.api.ReplyFriendRequest(entity.FriendRequestReply{PeerID: peer1.PeerID(), Alias: "peer_1"})
	ts.NoError(err)
	ts.requireAddresses(peer1, peer2)

	// Later status exchanges keep an address set by the user.
	const customIP = "10.66.0.100"
	peer2Config, err := peer1.api.KnownPeerConfig(peer2.PeerID())
	ts.NoError(err)
	err = peer1.api.UpdatePeerSettings(entity.UpdatePeerSettingsRequest{
		PeerID:     peer2.PeerID(),
		Alias:      peer2Config.Alias,
		DomainName: peer2Config.DomainName,
		IPAddr:     customIP,
	})
	ts.NoError(err)
	err = peer1.app.AuthStatus.ExchangeNewStatusInfo(context.Background(), peer2.app.P2p.PeerID(), config.KnownPeer{})
	ts.NoError(err)
	knownPeer, _ = peer1.app.Conf.GetPeer(peer2.PeerID())
	ts.Equal(customIP, knownPeer.IPAddr)
}

// TestLegacyOwnIPNotTaken covers a node upgraded from an older version: it
// keeps 10.66.0.1, which every such node has. Others give it the address
// derived from its peer ID instead.
func TestLegacyOwnIPNotTaken(t *testing.T) {
	ts := NewTestSuite(t)

	peer1 := ts.NewTestPeer(false)
	peer2 := ts.NewTestPeerWithConfig(func(c *config.Config) {
		// what setDefaults leaves of the old default 10.66.0.1/16
		c.VPNConfig.IPNet = "10.66.0.1/11"
	})
	ts.Equal("10.66.0.1", ownIP(peer2))

	ts.makeFriends(peer1, peer2)

	derived, ok := peer2.app.Conf.DerivedVPNAddr()
	ts.True(ok)
	knownPeer, _ := peer1.app.Conf.GetPeer(peer2.PeerID())
	ts.Equal(derived.String(), knownPeer.IPAddr)
}

func TestUniquePeerAlias(t *testing.T) {
	ts := NewTestSuite(t)

	peer1 := ts.NewTestPeer(false)
	peer2 := ts.NewTestPeer(false)
	peer3 := ts.NewTestPeer(false)
	ts.ensurePeersAvailableInDHT(peer1, peer2)
	ts.ensurePeersAvailableInDHT(peer2, peer3)

	err := peer1.api.SendFriendRequest(entity.FriendRequest{PeerID: peer2.PeerID(), Alias: "peer"})
	ts.NoError(err)

	time.Sleep(200 * time.Millisecond)

	err = peer1.api.SendFriendRequest(entity.FriendRequest{PeerID: peer3.PeerID(), Alias: "peer"})
	ts.EqualError(err, "status code: 400, error: "+api.ErrorPeerAliasIsNotUniq)
}

// TestUniquePeerDomainName: a new peer's domain name is made of its alias. The
// aliases below differ in case, so both are allowed, but they would make one
// domain name: the second peer gets it with a suffix.
func TestUniquePeerDomainName(t *testing.T) {
	ts := NewTestSuite(t)

	peer1 := ts.NewTestPeer(false)
	peer2 := ts.NewTestPeer(false)
	peer3 := ts.NewTestPeer(false)

	for _, req := range []entity.FriendRequest{
		{PeerID: peer2.PeerID(), Alias: "Ноутбук"},
		{PeerID: peer3.PeerID(), Alias: "НОУТБУК"},
	} {
		ts.NoError(peer1.api.SendFriendRequest(req))
	}

	peer2Config, err := peer1.api.KnownPeerConfig(peer2.PeerID())
	ts.NoError(err)
	ts.Equal("ноутбук", peer2Config.DomainName)
	peer3Config, err := peer1.api.KnownPeerConfig(peer3.PeerID())
	ts.NoError(err)
	ts.Equal("ноутбук_0", peer3Config.DomainName)
}

func TestUpdateUseAsExitNodeConfig(t *testing.T) {
	ts := NewTestSuite(t)

	peer1 := ts.NewTestPeer(false)
	peer2 := ts.NewTestPeer(false)

	ts.makeFriends(peer2, peer1)

	info, err := peer1.api.PeerInfo()
	ts.NoError(err)
	ts.Equal("", info.SOCKS5.UsingPeerID)

	availableProxies, err := peer1.api.ListAvailableProxies()
	ts.NoError(err)
	ts.Len(availableProxies, 0)

	peer1Config, err := peer2.api.KnownPeerConfig(peer1.PeerID())
	ts.NoError(err)
	ts.Equal(false, peer1Config.AllowedUsingAsExitNode)

	// allow, check that peer1 got our config
	err = peer2.api.UpdatePeerSettings(entity.UpdatePeerSettingsRequest{
		PeerID:               peer1.PeerID(),
		Alias:                peer1Config.Alias,
		DomainName:           peer1Config.DomainName,
		IPAddr:               peer1Config.IPAddr,
		AllowUsingAsExitNode: true,
	})
	ts.NoError(err)

	var peer2Config *config.KnownPeer
	ts.Eventually(func() bool {
		peer2Config, err = peer1.api.KnownPeerConfig(peer2.PeerID())
		ts.NoError(err)

		return peer2Config.AllowedUsingAsExitNode
	}, 15*time.Second, 100*time.Millisecond)

	// peer2 allowing us does NOT select it as our exit node — the choice is always explicit
	info, err = peer1.api.PeerInfo()
	ts.NoError(err)
	ts.Equal("", info.SOCKS5.UsingPeerID)

	availableProxies, err = peer1.api.ListAvailableProxies()
	ts.NoError(err)
	ts.Len(availableProxies, 1)

	err = peer1.api.UpdateProxySettings(peer2.PeerID())
	ts.NoError(err)

	info, err = peer1.api.PeerInfo()
	ts.NoError(err)
	ts.Equal(peer2.PeerID(), info.SOCKS5.UsingPeerID)

	// allow from peer1, check that peer2 got our config
	err = peer1.api.UpdatePeerSettings(entity.UpdatePeerSettingsRequest{
		PeerID:               peer2.PeerID(),
		Alias:                peer2Config.Alias,
		DomainName:           peer2Config.DomainName,
		IPAddr:               peer2Config.IPAddr,
		AllowUsingAsExitNode: true,
	})
	ts.NoError(err)

	ts.Eventually(func() bool {
		peer1Config, err := peer2.api.KnownPeerConfig(peer1.PeerID())
		ts.NoError(err)

		return peer1Config.AllowedUsingAsExitNode && peer1Config.WeAllowUsingAsExitNode
	}, 15*time.Second, 100*time.Millisecond)

	ts.Equal("", peer2.app.SOCKS5.GetProxyPeerID())

	// peer2 has to pick peer1 explicitly too; the checks below proxy through it.
	err = peer2.api.UpdateProxySettings(peer1.PeerID())
	ts.NoError(err)
	ts.Equal(peer1.PeerID(), peer2.app.SOCKS5.GetProxyPeerID())

	// disallow from peer2, check that peer1 got our new config
	err = peer2.api.UpdatePeerSettings(entity.UpdatePeerSettingsRequest{
		PeerID:               peer1.PeerID(),
		Alias:                peer1Config.Alias,
		DomainName:           peer1Config.DomainName,
		IPAddr:               peer1Config.IPAddr,
		AllowUsingAsExitNode: false,
	})
	ts.NoError(err)

	ts.Eventually(func() bool {
		peer2Config, err := peer1.api.KnownPeerConfig(peer2.PeerID())
		ts.NoError(err)

		return !peer2Config.AllowedUsingAsExitNode && peer2Config.WeAllowUsingAsExitNode
	}, 15*time.Second, 100*time.Millisecond)

	peer1.app.Conf.Lock()
	peer1Socks5UsingPeerID := peer1.app.Conf.SOCKS5.UsingPeerID
	peer1.app.Conf.Unlock()
	ts.Equal("", peer1Socks5UsingPeerID)

	availableProxies, err = peer1.api.ListAvailableProxies()
	ts.NoError(err)
	ts.Len(availableProxies, 0)

	// The test server is on 127.0.0.1: the clients have to send it to the exit node.
	peer1.app.SOCKS5.SetBypassLocalAwl(false)
	peer2.app.SOCKS5.SetBypassLocalAwl(false)
	testSOCKS5Proxy(ts, ts.socks5Addr(peer1), fmt.Sprintf("%s %s", "unknown error", "general SOCKS server failure"))

	testSOCKS5Proxy(ts, ts.socks5Addr(peer2), fmt.Sprintf("%s %s", "unknown error", "connection not allowed by ruleset"))

	peer1.app.SOCKS5.SetExitNodeRulesEnabled(false)
	testSOCKS5Proxy(ts, ts.socks5Addr(peer2), "")
	peer1.app.SOCKS5.SetExitNodeRulesEnabled(true)

	// Testing API
	err = peer1.api.UpdateProxySettings(peer2.PeerID())
	ts.ErrorContains(err, "peer doesn't allow using as exit node")

	err = peer2.api.UpdateProxySettings("asd")
	ts.ErrorContains(err, "peer not found")

	info, err = peer2.api.PeerInfo()
	ts.NoError(err)
	ts.Equal(peer1.PeerID(), info.SOCKS5.UsingPeerID)

	err = peer2.api.UpdateProxySettings("")
	ts.NoError(err)

	info, err = peer2.api.PeerInfo()
	ts.NoError(err)
	ts.Equal("", info.SOCKS5.UsingPeerID)
}

// TestAddPeerWithExitNodePermission covers granting AllowUsingAsExitNode at add
// time — in the outgoing invite and in the reply to an incoming one — instead of
// a follow-up update_settings call. The permission has to reach the other side
// through the regular status exchange.
func TestAddPeerWithExitNodePermission(t *testing.T) {
	ts := NewTestSuite(t)

	peer1 := ts.NewTestPeer(false)
	peer2 := ts.NewTestPeer(false)
	peer3 := ts.NewTestPeer(false)
	ts.ensurePeersAvailableInDHT(peer1, peer2)
	ts.ensurePeersAvailableInDHT(peer1, peer3)

	t.Run("InviteWithExitNode", func(t *testing.T) {
		err := peer1.api.SendFriendRequest(entity.FriendRequest{
			PeerID:               peer2.PeerID(),
			Alias:                "peer_2",
			AllowUsingAsExitNode: true,
		})
		ts.NoError(err)

		peer2OnPeer1, err := peer1.api.KnownPeerConfig(peer2.PeerID())
		ts.NoError(err)
		ts.True(peer2OnPeer1.WeAllowUsingAsExitNode)

		var authRequests []entity.AuthRequest
		ts.Eventually(func() bool {
			authRequests, err = peer2.api.AuthRequests()
			ts.NoError(err)
			return len(authRequests) == 1
		}, 15*time.Second, 50*time.Millisecond)
		err = peer2.api.ReplyFriendRequest(entity.FriendRequestReply{
			PeerID: authRequests[0].PeerID,
			Alias:  "peer_1",
		})
		ts.NoError(err)

		// peer2 learns the permission from the status exchange, without anyone
		// calling update_settings.
		ts.Eventually(func() bool {
			peer1OnPeer2, err := peer2.api.KnownPeerConfig(peer1.PeerID())
			ts.NoError(err)
			return peer1OnPeer2.AllowedUsingAsExitNode
		}, 15*time.Second, 100*time.Millisecond)

		peer1OnPeer2, err := peer2.api.KnownPeerConfig(peer1.PeerID())
		ts.NoError(err)
		ts.False(peer1OnPeer2.WeAllowUsingAsExitNode, "the permission is one-way")

		// Being allowed is not the same as being selected, see clearSelectedExitNode.
		availableProxies, err := peer2.api.ListAvailableProxies()
		ts.NoError(err)
		ts.Len(availableProxies, 1)
		info, err := peer2.api.PeerInfo()
		ts.NoError(err)
		ts.Equal("", info.SOCKS5.UsingPeerID)
	})

	t.Run("AcceptWithExitNode", func(t *testing.T) {
		err := peer3.api.SendFriendRequest(entity.FriendRequest{
			PeerID: peer1.PeerID(),
			Alias:  "peer_1",
		})
		ts.NoError(err)

		var authRequests []entity.AuthRequest
		ts.Eventually(func() bool {
			authRequests, err = peer1.api.AuthRequests()
			ts.NoError(err)
			return len(authRequests) == 1
		}, 15*time.Second, 50*time.Millisecond)
		err = peer1.api.ReplyFriendRequest(entity.FriendRequestReply{
			PeerID:               authRequests[0].PeerID,
			Alias:                "peer_3",
			AllowUsingAsExitNode: true,
		})
		ts.NoError(err)

		peer3OnPeer1, err := peer1.api.KnownPeerConfig(peer3.PeerID())
		ts.NoError(err)
		ts.True(peer3OnPeer1.WeAllowUsingAsExitNode)

		ts.Eventually(func() bool {
			peer1OnPeer3, err := peer3.api.KnownPeerConfig(peer1.PeerID())
			ts.NoError(err)
			return peer1OnPeer3.AllowedUsingAsExitNode
		}, 15*time.Second, 100*time.Millisecond)
	})
}

// TestStatusExchangeAnnouncesCurrentSettings: a status exchange is handed a copy
// of the peer's settings, taken before it connects and opens a stream. A
// settings update may land in between; the exchange must announce what is in
// the config by then, or it takes the update back on the other side.
func TestStatusExchangeAnnouncesCurrentSettings(t *testing.T) {
	ts := NewTestSuite(t)

	peer1 := ts.NewTestPeer(false)
	peer2 := ts.NewTestPeer(false)
	ts.makeFriends(peer2, peer1)

	// The copy an exchange already on its way holds.
	outdated, _ := peer1.app.Conf.GetPeer(peer2.PeerID())
	ts.False(outdated.WeAllowUsingAsExitNode)

	err := peer1.api.UpdatePeerSettings(entity.UpdatePeerSettingsRequest{
		PeerID:               peer2.PeerID(),
		Alias:                outdated.Alias,
		DomainName:           outdated.DomainName,
		IPAddr:               outdated.IPAddr,
		AllowUsingAsExitNode: true,
	})
	ts.NoError(err)
	var peer1OnPeer2 config.KnownPeer
	ts.Eventually(func() bool {
		peer1OnPeer2, _ = peer2.app.Conf.GetPeer(peer1.PeerID())
		return peer1OnPeer2.AllowedUsingAsExitNode
	}, 15*time.Second, 50*time.Millisecond)
	seenBefore := peer1OnPeer2.LastSeen

	err = peer1.app.AuthStatus.ExchangeNewStatusInfo(context.Background(), peer2.app.P2p.PeerID(), outdated)
	ts.NoError(err)

	// peer2 applies what it has received after it answers, so wait for that.
	ts.Eventually(func() bool {
		peer1OnPeer2, _ = peer2.app.Conf.GetPeer(peer1.PeerID())
		return peer1OnPeer2.LastSeen.After(seenBefore)
	}, 15*time.Second, 10*time.Millisecond)
	ts.True(peer1OnPeer2.AllowedUsingAsExitNode, "the late exchange must not take the permission back")
}

// TestAddPeerViaInviteLink is the invite link happy path: the creator makes a
// link, the redeemer adds the creator with the token from it, and both sides end
// up confirmed with the invite's settings applied — accept_peer is never called
// anywhere in this test.
func TestAddPeerViaInviteLink(t *testing.T) {
	ts := NewTestSuite(t)

	creator := ts.NewTestPeer(false)
	peer2 := ts.NewTestPeer(false)
	peer3 := ts.NewTestPeer(false)
	ts.ensurePeersAvailableInDHT(creator, peer2)
	ts.ensurePeersAvailableInDHT(creator, peer3)

	err := creator.api.UpdateMySettings("alice")
	ts.NoError(err)

	invite, err := creator.api.CreateInvite(entity.CreateInviteRequest{
		Label:                "my laptop",
		Alias:                "laptop",
		AllowUsingAsExitNode: true,
		ExpiresInSeconds:     int64(time.Hour.Seconds()),
	})
	ts.NoError(err)

	link, err := entity.ParseInviteLink(invite.Link)
	ts.NoError(err)
	ts.Equal(creator.PeerID(), link.PeerID)
	ts.Equal("alice", link.Name)

	err = peer2.api.SendFriendRequest(entity.FriendRequest{
		PeerID: link.PeerID,
		Alias:  link.Name,
		Token:  link.Token,
	})
	ts.NoError(err)

	ts.Eventually(func() bool {
		knownPeer, exists := peer2.app.Conf.GetPeer(creator.PeerID())
		return exists && knownPeer.Confirmed
	}, 15*time.Second, 50*time.Millisecond)

	ts.Len(creator.app.AuthStatus.GetIngoingAuthRequests(), 0, "the request was never queued for a manual accept")

	peer2OnCreator, exists := creator.app.Conf.GetPeer(peer2.PeerID())
	ts.True(exists)
	ts.True(peer2OnCreator.Confirmed)
	ts.Equal("laptop", peer2OnCreator.Alias, "the alias comes from the invite")
	ts.True(peer2OnCreator.WeAllowUsingAsExitNode)
	ts.Equal(invite.ID, peer2OnCreator.InviteID)

	creatorOnPeer2, exists := peer2.app.Conf.GetPeer(creator.PeerID())
	ts.True(exists)
	ts.Empty(creatorOnPeer2.PendingInviteToken, "the token is dropped once we are confirmed")
	ts.Empty(creatorOnPeer2.InviteID, "the marker belongs to the side that issued the link")

	// The permission from the invite reaches the peer through the status exchange.
	ts.Eventually(func() bool {
		knownPeer, _ := peer2.app.Conf.GetPeer(creator.PeerID())
		return knownPeer.AllowedUsingAsExitNode
	}, 15*time.Second, 50*time.Millisecond)
	ts.requireAddresses(creator, peer2)

	invites, err := creator.api.Invites()
	ts.NoError(err)
	ts.Len(invites, 1)
	ts.Equal(1, invites[0].UsedCount)
	ts.Equal(entity.InviteStatusUsedUp, invites[0].Status)

	knownPeers, err := creator.api.KnownPeers()
	ts.NoError(err)
	ts.Len(knownPeers, 1)
	ts.Equal(invite.ID, knownPeers[0].InviteID, "the peers list shows which invite let this peer in")

	// An invite whose alias is already taken must not lose the peer: AddPeer
	// rejects a duplicate alias outright, and nobody would see that error.
	t.Run("AliasCollision", func(t *testing.T) {
		secondInvite, err := creator.api.CreateInvite(entity.CreateInviteRequest{Alias: "laptop"})
		ts.NoError(err)
		secondLink, err := entity.ParseInviteLink(secondInvite.Link)
		ts.NoError(err)

		err = peer3.api.SendFriendRequest(entity.FriendRequest{
			PeerID: secondLink.PeerID,
			Alias:  "alice",
			Token:  secondLink.Token,
		})
		ts.NoError(err)

		ts.Eventually(func() bool {
			knownPeer, exists := creator.app.Conf.GetPeer(peer3.PeerID())
			return exists && knownPeer.Confirmed
		}, 15*time.Second, 50*time.Millisecond)

		peer3OnCreator, _ := creator.app.Conf.GetPeer(peer3.PeerID())
		ts.Equal("laptop_0", peer3OnCreator.Alias)
		ts.Equal(secondInvite.ID, peer3OnCreator.InviteID)
	})
}

// TestInviteLinkAlreadyKnownPeer covers the case where the redeemer is already
// in the creator's KnownPeers (the creator invited it the usual way earlier).
// An invite only ever lets a new peer in: the peer is already added, with
// settings the creator chose by hand, and a link presented afterwards changes
// nothing and costs the link nothing. The connection comes up regardless — the
// request confirms the redeemer on the creator's side and the answer, "you are
// in my KnownPeers", confirms the creator here, exactly as in any mutual add.
func TestInviteLinkAlreadyKnownPeer(t *testing.T) {
	ts := NewTestSuite(t)

	creator := ts.NewTestPeer(false)
	peer2 := ts.NewTestPeer(false)
	ts.ensurePeersAvailableInDHT(creator, peer2)

	// The creator invites peer2 the ordinary way; peer2 never replies to it.
	err := creator.api.SendFriendRequest(entity.FriendRequest{PeerID: peer2.PeerID(), Alias: "peer_2"})
	ts.NoError(err)
	ts.Eventually(func() bool {
		return len(peer2.app.AuthStatus.GetIngoingAuthRequests()) == 1
	}, 15*time.Second, 50*time.Millisecond)

	invite, err := creator.api.CreateInvite(entity.CreateInviteRequest{AllowUsingAsExitNode: true})
	ts.NoError(err)
	link, err := entity.ParseInviteLink(invite.Link)
	ts.NoError(err)

	err = peer2.api.SendFriendRequest(entity.FriendRequest{
		PeerID: link.PeerID,
		Alias:  "creator",
		Token:  link.Token,
	})
	ts.NoError(err)

	ts.Eventually(func() bool {
		knownPeer, exists := creator.app.Conf.GetPeer(peer2.PeerID())
		return exists && knownPeer.Confirmed
	}, 15*time.Second, 50*time.Millisecond)

	peer2OnCreator, _ := creator.app.Conf.GetPeer(peer2.PeerID())
	ts.Equal("peer_2", peer2OnCreator.Alias, "the alias the creator chose earlier stays")
	ts.False(peer2OnCreator.WeAllowUsingAsExitNode, "the link cannot grant anything to a peer already added by hand")
	ts.Empty(peer2OnCreator.InviteID, "the peer did not come in through the link")

	ts.Eventually(func() bool {
		knownPeer, exists := peer2.app.Conf.GetPeer(creator.PeerID())
		return exists && knownPeer.Confirmed
	}, 15*time.Second, 50*time.Millisecond)

	ts.Len(creator.app.AuthStatus.GetIngoingAuthRequests(), 0, "an already known peer is not queued for a manual accept")

	invites, err := creator.api.Invites()
	ts.NoError(err)
	ts.Equal(0, invites[0].UsedCount, "nothing was redeemed")
	ts.Equal(entity.InviteStatusActive, invites[0].Status, "the link is still good for somebody else")
}

// TestInviteLinkNotRedeemed checks that a token that no longer works degrades
// into an ordinary auth request instead of failing outright, and that a
// rejected token spends nothing.
func TestInviteLinkNotRedeemed(t *testing.T) {
	ts := NewTestSuite(t)

	creator := ts.NewTestPeer(false)
	peer2 := ts.NewTestPeer(false)
	peer3 := ts.NewTestPeer(false)
	ts.ensurePeersAvailableInDHT(creator, peer2)
	ts.ensurePeersAvailableInDHT(creator, peer3)

	requirePendingAuthRequest := func(from TestPeer) {
		var authRequests []entity.AuthRequest
		ts.Eventually(func() bool {
			var err error
			authRequests, err = creator.api.AuthRequests()
			ts.NoError(err)
			for _, req := range authRequests {
				if req.PeerID == from.PeerID() {
					return true
				}
			}
			return false
		}, 15*time.Second, 50*time.Millisecond)

		for _, req := range authRequests {
			ts.Empty(req.Token, "the auth requests endpoint must never hand out a token")
		}
		_, exists := creator.app.Conf.GetPeer(from.PeerID())
		ts.False(exists, "the peer waits for a manual accept")
	}

	t.Run("Revoked", func(t *testing.T) {
		invite, err := creator.api.CreateInvite(entity.CreateInviteRequest{})
		ts.NoError(err)
		link, err := entity.ParseInviteLink(invite.Link)
		ts.NoError(err)
		ts.NoError(creator.api.RevokeInvite(invite.ID))

		err = peer2.api.SendFriendRequest(entity.FriendRequest{
			PeerID: link.PeerID,
			Alias:  "creator",
			Token:  link.Token,
		})
		ts.NoError(err)

		requirePendingAuthRequest(peer2)

		stored, exists := creator.app.Conf.GetInvite(invite.ID)
		ts.True(exists)
		ts.Equal(0, stored.UsedCount)
	})

	t.Run("Expired", func(t *testing.T) {
		invite, err := creator.api.CreateInvite(entity.CreateInviteRequest{ExpiresInSeconds: 60})
		ts.NoError(err)
		link, err := entity.ParseInviteLink(invite.Link)
		ts.NoError(err)

		// Move the expiry into the past instead of waiting for it.
		creator.app.Conf.Lock()
		stored := creator.app.Conf.Invites[invite.ID]
		stored.ExpiresAt = time.Now().Add(-time.Hour)
		creator.app.Conf.Invites[invite.ID] = stored
		creator.app.Conf.Unlock()

		err = peer3.api.SendFriendRequest(entity.FriendRequest{
			PeerID: link.PeerID,
			Alias:  "creator",
			Token:  link.Token,
		})
		ts.NoError(err)

		requirePendingAuthRequest(peer3)

		stored, _ = creator.app.Conf.GetInvite(invite.ID)
		ts.Equal(0, stored.UsedCount)
	})
}

// TestInviteLinkSingleUse: the second holder of a single-use link gets nothing
// but the ordinary manual path.
func TestInviteLinkSingleUse(t *testing.T) {
	ts := NewTestSuite(t)

	creator := ts.NewTestPeer(false)
	peer2 := ts.NewTestPeer(false)
	peer3 := ts.NewTestPeer(false)
	ts.ensurePeersAvailableInDHT(creator, peer2)
	ts.ensurePeersAvailableInDHT(creator, peer3)

	invite, err := creator.api.CreateInvite(entity.CreateInviteRequest{MaxUses: 1})
	ts.NoError(err)
	link, err := entity.ParseInviteLink(invite.Link)
	ts.NoError(err)

	err = peer2.api.SendFriendRequest(entity.FriendRequest{
		PeerID: link.PeerID, Alias: "creator", Token: link.Token,
	})
	ts.NoError(err)
	ts.Eventually(func() bool {
		knownPeer, exists := creator.app.Conf.GetPeer(peer2.PeerID())
		return exists && knownPeer.Confirmed
	}, 15*time.Second, 50*time.Millisecond)

	err = peer3.api.SendFriendRequest(entity.FriendRequest{
		PeerID: link.PeerID, Alias: "creator", Token: link.Token,
	})
	ts.NoError(err)
	ts.Eventually(func() bool {
		authRequests, err := creator.api.AuthRequests()
		ts.NoError(err)
		return len(authRequests) == 1 && authRequests[0].PeerID == peer3.PeerID()
	}, 15*time.Second, 50*time.Millisecond)

	_, exists := creator.app.Conf.GetPeer(peer3.PeerID())
	ts.False(exists)

	stored, _ := creator.app.Conf.GetInvite(invite.ID)
	ts.Equal(1, stored.UsedCount, "a spent link cannot be spent again")
}

// TestInviteLinkFromBlockedPeer: blocking outranks an invite. The blocked peer
// is declined as usual, the creator is not even told about it, and the link is
// left untouched.
func TestInviteLinkFromBlockedPeer(t *testing.T) {
	ts := NewTestSuite(t)

	creator := ts.NewTestPeer(false)
	peer2 := ts.NewTestPeer(false)
	ts.ensurePeersAvailableInDHT(creator, peer2)

	creator.app.Conf.UpsertBlockedPeer(peer2.PeerID(), "unwanted")

	invite, err := creator.api.CreateInvite(entity.CreateInviteRequest{AllowUsingAsExitNode: true})
	ts.NoError(err)
	link, err := entity.ParseInviteLink(invite.Link)
	ts.NoError(err)

	err = peer2.api.SendFriendRequest(entity.FriendRequest{
		PeerID: link.PeerID,
		Alias:  "creator",
		Token:  link.Token,
	})
	ts.NoError(err)

	// The declined answer is what tells us the creator has processed the request.
	ts.Eventually(func() bool {
		knownPeer, exists := peer2.app.Conf.GetPeer(creator.PeerID())
		return exists && knownPeer.Declined
	}, 15*time.Second, 50*time.Millisecond)

	_, exists := creator.app.Conf.GetPeer(peer2.PeerID())
	ts.False(exists)
	ts.Len(creator.app.AuthStatus.GetIngoingAuthRequests(), 0, "a blocked peer is not offered for a manual accept either")

	stored, _ := creator.app.Conf.GetInvite(invite.ID)
	ts.Equal(0, stored.UsedCount, "a blocked peer must not spend a use")

	// A declined peer stops retrying, so its token is not presented again.
	_, outgoing := peer2.app.AuthStatus.GetAuthRequestCounts()
	ts.Equal(0, outgoing)
}

// TestRemovePeerStopsInviteTokenRetries: removing a peer we added by link must
// also stop the auth retries carrying the invite token. Otherwise the token
// keeps being handed to a peer the user got rid of, and once that peer comes
// online it auto-accepts a request nobody wanted any more.
func TestRemovePeerStopsInviteTokenRetries(t *testing.T) {
	ts := NewTestSuite(t)

	creator := ts.NewTestPeer(false)
	peer2 := ts.NewTestPeer(false)
	ts.ensurePeersAvailableInDHT(creator, peer2)

	invite, err := creator.api.CreateInvite(entity.CreateInviteRequest{})
	ts.NoError(err)
	link, err := entity.ParseInviteLink(invite.Link)
	ts.NoError(err)

	// Revoked, so the creator queues a manual request instead of confirming and
	// the redeemer keeps retrying with the token.
	ts.NoError(creator.api.RevokeInvite(invite.ID))

	err = peer2.api.SendFriendRequest(entity.FriendRequest{
		PeerID: link.PeerID,
		Alias:  "creator",
		Token:  link.Token,
	})
	ts.NoError(err)

	ts.Eventually(func() bool {
		_, outgoing := peer2.app.AuthStatus.GetAuthRequestCounts()
		return outgoing == 1
	}, 15*time.Second, 50*time.Millisecond)

	err = peer2.api.RemovePeer(creator.PeerID())
	ts.NoError(err)

	_, outgoing := peer2.app.AuthStatus.GetAuthRequestCounts()
	ts.Equal(0, outgoing, "no retry may carry the token to a removed peer")

	// A retry that was already on its way when the peer was removed goes
	// nowhere either, and does not put the request back.
	err = peer2.app.AuthStatus.SendAuthRequest(context.Background(), creator.app.P2p.PeerID(), protocol.AuthPeer{
		Name:  "peer_2",
		Token: link.Token,
	})
	ts.ErrorIs(err, service.ErrUnknownPeer)
	_, outgoing = peer2.app.AuthStatus.GetAuthRequestCounts()
	ts.Equal(0, outgoing)
}

// TestInviteLinkWithAutoAccept: a valid token applies the invite's settings even
// when AutoAcceptAuthRequests would have let the peer in anyway. Without this,
// turning on the global auto-accept would silently drop the invite's settings
// and leave the link unspent.
func TestInviteLinkWithAutoAccept(t *testing.T) {
	ts := NewTestSuite(t)

	creator := ts.NewTestPeer(false)
	peer2 := ts.NewTestPeer(false)
	ts.ensurePeersAvailableInDHT(creator, peer2)

	creator.app.Conf.Lock()
	creator.app.Conf.P2pNode.AutoAcceptAuthRequests = true
	creator.app.Conf.Unlock()

	// Plain auto-accept names a peer after itself, so an alias of "bob" would
	// mean the invite was ignored.
	err := peer2.api.UpdateMySettings("bob")
	ts.NoError(err)

	invite, err := creator.api.CreateInvite(entity.CreateInviteRequest{
		Alias:                "laptop",
		AllowUsingAsExitNode: true,
	})
	ts.NoError(err)
	link, err := entity.ParseInviteLink(invite.Link)
	ts.NoError(err)

	err = peer2.api.SendFriendRequest(entity.FriendRequest{
		PeerID: link.PeerID,
		Alias:  "creator",
		Token:  link.Token,
	})
	ts.NoError(err)

	ts.Eventually(func() bool {
		knownPeer, exists := creator.app.Conf.GetPeer(peer2.PeerID())
		return exists && knownPeer.Confirmed
	}, 15*time.Second, 50*time.Millisecond)

	peer2OnCreator, _ := creator.app.Conf.GetPeer(peer2.PeerID())
	ts.Equal("laptop", peer2OnCreator.Alias, "the invite's alias wins over the auto-accept default")
	ts.True(peer2OnCreator.WeAllowUsingAsExitNode)
	ts.Equal(invite.ID, peer2OnCreator.InviteID)

	stored, _ := creator.app.Conf.GetInvite(invite.ID)
	ts.Equal(1, stored.UsedCount, "the link is spent, not bypassed by auto-accept")
}

// TestInviteLinkUseAccounting covers who spends a use of a link and who does not.
func TestInviteLinkUseAccounting(t *testing.T) {
	ts := NewTestSuite(t)

	creator := ts.NewTestPeer(false)
	peer2 := ts.NewTestPeer(false)
	peer3 := ts.NewTestPeer(false)
	ts.ensurePeersAvailableInDHT(creator, peer2)
	ts.ensurePeersAvailableInDHT(creator, peer3)

	invite, err := creator.api.CreateInvite(entity.CreateInviteRequest{MaxUses: 2})
	ts.NoError(err)
	link, err := entity.ParseInviteLink(invite.Link)
	ts.NoError(err)

	// One link rolling out several devices: both are added, and only then is it
	// used up.
	t.Run("MultiUse", func(t *testing.T) {
		for _, redeemer := range []TestPeer{peer2, peer3} {
			err = redeemer.api.SendFriendRequest(entity.FriendRequest{
				PeerID: link.PeerID,
				Alias:  "creator",
				Token:  link.Token,
			})
			ts.NoError(err)

			ts.Eventually(func() bool {
				knownPeer, exists := creator.app.Conf.GetPeer(redeemer.PeerID())
				return exists && knownPeer.Confirmed
			}, 15*time.Second, 50*time.Millisecond)

			knownPeer, _ := creator.app.Conf.GetPeer(redeemer.PeerID())
			ts.Equal(invite.ID, knownPeer.InviteID)
		}

		invites, err := creator.api.Invites()
		ts.NoError(err)
		ts.Len(invites, 1)
		ts.Equal(2, invites[0].UsedCount)
		ts.Equal(entity.InviteStatusUsedUp, invites[0].Status)
	})

	// A peer already in KnownPeers has nothing to redeem: a retry carrying a
	// token must not eat a use of an unrelated link.
	t.Run("KnownPeerKeepsUse", func(t *testing.T) {
		freshInvite, err := creator.api.CreateInvite(entity.CreateInviteRequest{})
		ts.NoError(err)
		freshLink, err := entity.ParseInviteLink(freshInvite.Link)
		ts.NoError(err)

		err = peer2.app.AuthStatus.SendAuthRequest(context.Background(), creator.app.P2p.PeerID(), protocol.AuthPeer{
			Name:  "peer_2",
			Token: freshLink.Token,
		})
		ts.NoError(err)

		stored, _ := creator.app.Conf.GetInvite(freshInvite.ID)
		ts.Equal(0, stored.UsedCount)

		peer2OnCreator, _ := creator.app.Conf.GetPeer(peer2.PeerID())
		ts.Equal(invite.ID, peer2OnCreator.InviteID, "the marker keeps pointing at the link the peer actually came from")
	})
}

// TestInviteTokenSurvivesRestart: a peer added through a link stays unconfirmed
// until the creator sees it, so its auth request is retried in the background —
// and that retry is rebuilt from the config on every start
// (restoreOutgoingAuths). If the token were not stored alongside the peer, a
// restart before the creator ever came online would leave a dead "not accepted"
// entry that no retry could revive.
//
// The restart is imitated rather than performed: every test peer gets a fresh
// data dir, but the config modifier runs before app.Init — hence before
// AuthStatus reads the config, which is the whole of what this test is about.
func TestInviteTokenSurvivesRestart(t *testing.T) {
	ts := NewTestSuite(t)

	creator := ts.NewTestPeer(false)
	err := creator.api.UpdateMySettings("alice")
	ts.NoError(err)

	invite, err := creator.api.CreateInvite(entity.CreateInviteRequest{
		Alias:                "laptop",
		AllowUsingAsExitNode: true,
	})
	ts.NoError(err)
	link, err := entity.ParseInviteLink(invite.Link)
	ts.NoError(err)

	peer2 := ts.NewTestPeerWithConfig(func(conf *config.Config) {
		// What AddPeer stored before the restart, plus the fields setDefaults
		// fills in while loading a config from disk. No address yet: the peer
		// gets it on the first status exchange.
		conf.KnownPeers[link.PeerID] = config.KnownPeer{
			PeerID:             link.PeerID,
			Name:               link.Name,
			Alias:              link.Name,
			DomainName:         awldns.NormalizeDomainName(link.Name),
			CreatedAt:          time.Now(),
			PendingInviteToken: link.Token,
		}
	})
	ts.ensurePeersAvailableInDHT(creator, peer2)

	// Connecting by hand rather than waiting for MaintainBackgroundConnections,
	// which does the same thing up to five seconds later: either way it is
	// onPeerConnected that sends the restored auth request.
	err = peer2.app.P2p.ConnectPeer(context.Background(), creator.app.P2p.PeerID())
	ts.NoError(err)

	ts.Eventually(func() bool {
		knownPeer, exists := creator.app.Conf.GetPeer(peer2.PeerID())
		return exists && knownPeer.Confirmed
	}, 15*time.Second, 50*time.Millisecond)

	peer2OnCreator, _ := creator.app.Conf.GetPeer(peer2.PeerID())
	ts.Equal("laptop", peer2OnCreator.Alias, "the restored retry carried the token, so the invite applied")
	ts.True(peer2OnCreator.WeAllowUsingAsExitNode)
	ts.Equal(invite.ID, peer2OnCreator.InviteID)

	ts.Eventually(func() bool {
		knownPeer, _ := peer2.app.Conf.GetPeer(creator.PeerID())
		return knownPeer.Confirmed && knownPeer.PendingInviteToken == ""
	}, 15*time.Second, 50*time.Millisecond)

	invites, err := creator.api.Invites()
	ts.NoError(err)
	ts.Equal(1, invites[0].UsedCount)
}

// TestAddPeerRedeemsInvite exercises the redemption invariant at the one place
// that owns it: an invite is spent inside AddPeer's critical section, so a use
// can only ever be counted together with the peer that spent it. None of these
// races can be provoked through the network, hence the direct calls.
func TestAddPeerRedeemsInvite(t *testing.T) {
	ts := NewTestSuite(t)

	creator := ts.NewTestPeer(false)
	auth := creator.app.AuthStatus

	// Two holders of a single-use link arriving together: one gets in, the rest
	// cost the link nothing.
	t.Run("Concurrent", func(t *testing.T) {
		invite, err := creator.app.Conf.CreateInvite(config.CreateInviteParams{
			MaxUses:              1,
			Alias:                "laptop",
			AllowUsingAsExitNode: true,
		})
		ts.NoError(err)

		const redeemers = 20
		peerIDs := make([]peer.ID, redeemers)
		for i := range peerIDs {
			peerIDs[i] = generateTestPeerID(ts)
		}

		var wg sync.WaitGroup
		errs := make([]error, redeemers)
		start := make(chan struct{})
		for i, peerID := range peerIDs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				errs[i] = auth.AddPeer(context.Background(), service.AddPeerParams{
					PeerID:            peerID,
					Name:              fmt.Sprintf("redeemer-%d", i),
					Confirmed:         true,
					UniquifyAlias:     true,
					RedeemInviteToken: invite.Token,
				})
			}()
		}
		close(start)
		wg.Wait()

		succeeded := 0
		for _, err := range errs {
			if err == nil {
				succeeded++
			}
		}
		ts.Equal(1, succeeded)

		added := make([]config.KnownPeer, 0, 1)
		for _, peerID := range peerIDs {
			if knownPeer, exists := creator.app.Conf.GetPeer(peerID.String()); exists {
				added = append(added, knownPeer)
			}
		}
		ts.Len(added, 1, "a single-use invite admits exactly one peer")
		ts.Equal("laptop", added[0].Alias, "its settings come from the invite")
		ts.True(added[0].WeAllowUsingAsExitNode)
		ts.Equal(invite.ID, added[0].InviteID)

		stored, _ := creator.app.Conf.GetInvite(invite.ID)
		ts.Equal(1, stored.UsedCount)
	})

	// A retry meeting onPeerConnected makes two auth streams from one peer; the
	// loser gets "peer has already been added" and must not burn a use.
	t.Run("AlreadyAdded", func(t *testing.T) {
		invite, err := creator.app.Conf.CreateInvite(config.CreateInviteParams{MaxUses: 2})
		ts.NoError(err)

		params := service.AddPeerParams{
			PeerID:            generateTestPeerID(ts),
			Name:              "twice",
			Confirmed:         true,
			UniquifyAlias:     true,
			RedeemInviteToken: invite.Token,
		}
		ts.NoError(auth.AddPeer(context.Background(), params))
		ts.Error(auth.AddPeer(context.Background(), params))

		stored, _ := creator.app.Conf.GetInvite(invite.ID)
		ts.Equal(1, stored.UsedCount)
	})

	// The check in the auth handler is advisory only. If the link goes bad
	// between it and the redemption, the peer is not quietly let in without what
	// the link promised.
	t.Run("Unusable", func(t *testing.T) {
		invite, err := creator.app.Conf.CreateInvite(config.CreateInviteParams{MaxUses: 1})
		ts.NoError(err)
		ts.True(creator.app.Conf.RevokeInvite(invite.ID))

		peerID := generateTestPeerID(ts)
		err = auth.AddPeer(context.Background(), service.AddPeerParams{
			PeerID:            peerID,
			Name:              "revoked",
			Confirmed:         true,
			UniquifyAlias:     true,
			RedeemInviteToken: invite.Token,
		})
		ts.ErrorIs(err, config.ErrInviteRevoked)

		_, exists := creator.app.Conf.GetPeer(peerID.String())
		ts.False(exists)
	})
}

// generateTestPeerID returns a valid peer ID for peers that never connect.
// AddPeer feeds the peer list, the DNS table and the VPN, so a fabricated
// string would be planted in all three.
func generateTestPeerID(ts *TestSuite) peer.ID {
	_, pubKey, err := crypto.GenerateEd25519Key(rand.Reader)
	ts.NoError(err)
	peerID, err := peer.IDFromPublicKey(pubKey)
	ts.NoError(err)

	return peerID
}

func TestSOCKS5ProxyFallbackToOldProtocol(t *testing.T) {
	ts := NewTestSuite(t)

	peer1 := ts.NewTestPeer(false) // client
	peer2 := ts.NewTestPeer(false) // server (simulates old version)

	ts.makeFriends(peer2, peer1)

	// Remove new protocol handler from peer2 to simulate old peer
	peer2.app.P2p.Host().RemoveStreamHandler(protocol.Socks5NoAuthMethod)

	// Wait until peer1's peerstore reflects the removal (identify-push). Otherwise
	// NewStreamMulti optimistically negotiates the stale /socks5-noauth/ against a
	// peer that no longer handles it, and the dial fails with EOF.
	ts.Eventually(func() bool {
		supported, err := peer1.app.P2p.Host().Peerstore().
			SupportsProtocols(peer2.app.P2p.PeerID(), protocol.Socks5NoAuthMethod)
		ts.NoError(err)
		return len(supported) == 0
	}, 15*time.Second, 100*time.Millisecond)

	// Allow peer1 to use peer2 as exit node
	peer1Config, err := peer2.api.KnownPeerConfig(peer1.PeerID())
	ts.NoError(err)

	err = peer2.api.UpdatePeerSettings(entity.UpdatePeerSettingsRequest{
		PeerID:               peer1.PeerID(),
		Alias:                peer1Config.Alias,
		DomainName:           peer1Config.DomainName,
		IPAddr:               peer1Config.IPAddr,
		AllowUsingAsExitNode: true,
	})
	ts.NoError(err)

	ts.Eventually(func() bool {
		peer2Config, err := peer1.api.KnownPeerConfig(peer2.PeerID())
		ts.NoError(err)
		return peer2Config.AllowedUsingAsExitNode
	}, 15*time.Second, 100*time.Millisecond)

	peer1.app.SOCKS5.SetProxyPeerID(peer2.PeerID())
	peer1.app.SOCKS5.SetBypassLocalAwl(false)
	peer2.app.SOCKS5.SetExitNodeRulesEnabled(false)

	// Verify SOCKS5 still works via fallback to old protocol
	testSOCKS5Proxy(ts, ts.socks5Addr(peer1), "")
}

// TestSOCKS5ListenAddressTaken: awl starts when the address of the local SOCKS5
// proxy is taken, and the API reports the proxy as off.
func TestSOCKS5ListenAddressTaken(t *testing.T) {
	ts := NewTestSuite(t)

	taken, err := net.Listen("tcp", "127.0.0.1:0")
	ts.NoError(err)
	defer taken.Close()

	peer := ts.NewTestPeerWithConfig(func(c *config.Config) {
		c.SOCKS5.ListenAddress = taken.Addr().String()
	})

	info, err := peer.api.PeerInfo()
	ts.NoError(err)
	ts.True(info.SOCKS5.ListenerEnabled)
	ts.Empty(info.SOCKS5.ListenAddress)
}

func TestSOCKS5ProxyWithLocalAuth(t *testing.T) {
	ts := NewTestSuite(t)

	peer1 := ts.NewTestPeerWithConfig(func(c *config.Config) {
		c.SOCKS5 = config.SOCKS5Config{
			ListenerEnabled: true,
			ProxyingEnabled: true,
			ListenAddress:   "127.0.0.1:0",
			Username:        "testuser",
			Password:        "testpass",
		}
	})
	peer2 := ts.NewTestPeer(false)

	ts.makeFriends(peer2, peer1)

	// Allow peer1 to use peer2 as exit node
	peer1Config, err := peer2.api.KnownPeerConfig(peer1.PeerID())
	ts.NoError(err)

	err = peer2.api.UpdatePeerSettings(entity.UpdatePeerSettingsRequest{
		PeerID:               peer1.PeerID(),
		Alias:                peer1Config.Alias,
		DomainName:           peer1Config.DomainName,
		IPAddr:               peer1Config.IPAddr,
		AllowUsingAsExitNode: true,
	})
	ts.NoError(err)

	ts.Eventually(func() bool {
		peer2Config, err := peer1.api.KnownPeerConfig(peer2.PeerID())
		ts.NoError(err)
		return peer2Config.AllowedUsingAsExitNode
	}, 15*time.Second, 100*time.Millisecond)

	peer1.app.SOCKS5.SetProxyPeerID(peer2.PeerID())
	peer1.app.SOCKS5.SetBypassLocalAwl(false)
	peer2.app.SOCKS5.SetExitNodeRulesEnabled(false)

	proxyAddr := ts.socks5Addr(peer1)

	// Correct credentials — should succeed
	testSOCKS5ProxyWithAuth(ts, proxyAddr, &proxy.Auth{User: "testuser", Password: "testpass"}, 1, "")

	// Wrong password — should fail with auth error
	testSOCKS5ProxyWithAuth(ts, proxyAddr, &proxy.Auth{User: "testuser", Password: "wrong"}, 1, "username/password authentication failed")

	// No credentials — should fail (server requires user/pass, client offers no auth only)
	testSOCKS5ProxyWithAuth(ts, proxyAddr, nil, 1, "no acceptable authentication methods")
}

// TestSOCKS5ExitNodeRefusesLocalTargets is the end-to-end S1 test: a peer
// allowed to use the exit node cannot reach the exit node's API through
// 0.0.0.0, nor the exit node's awl peers by address or by .awl name.
func TestSOCKS5ExitNodeRefusesLocalTargets(t *testing.T) {
	ts := NewTestSuite(t)
	client := ts.NewTestPeer(true)
	exitNode := ts.NewTestPeer(true)
	ts.makeFriends(exitNode, client)
	clientIP := grantExitNodePermission(ts, exitNode, client)
	client.app.SOCKS5.SetProxyPeerID(exitNode.PeerID())
	// The client would handle these targets itself.
	client.app.SOCKS5.SetBypassLocalAwl(false)

	_, apiPort, err := net.SplitHostPort(exitNode.app.Api.Address())
	ts.NoError(err)
	dialer, err := proxy.SOCKS5("tcp", ts.socks5Addr(client), nil, nil)
	ts.NoError(err)
	dial := func(target string) error {
		conn, err := dialer.Dial("tcp", target)
		if err == nil {
			conn.Close()
		}
		return err
	}

	for target, wantErr := range map[string]string{
		net.JoinHostPort("0.0.0.0", apiPort):   "not allowed by ruleset",
		net.JoinHostPort("127.0.0.1", apiPort): "not allowed by ruleset",
		net.JoinHostPort(clientIP, "80"):       "not allowed by ruleset",
		"peer.awl:80":                          "host unreachable",
	} {
		err := dial(target)
		ts.Error(err, target)
		ts.ErrorContains(err, wantErr, target)
	}

	// The control: with the rules off, the API is reached the same way.
	exitNode.app.SOCKS5.SetExitNodeRulesEnabled(false)
	ts.NoError(dial(net.JoinHostPort("127.0.0.1", apiPort)))
}

// TestSOCKS5ClientHandlesLocalTargets: the proxy client connects to its own
// localhost itself, with or without an exit node, and refuses .awl names it
// does not know. Other targets still go to the exit node.
func TestSOCKS5ClientHandlesLocalTargets(t *testing.T) {
	ts := NewTestSuite(t)
	client := ts.NewTestPeer(true)
	exitNode := ts.NewTestPeer(true)

	_, apiPort, err := net.SplitHostPort(client.app.Api.Address())
	ts.NoError(err)
	dialer, err := proxy.SOCKS5("tcp", ts.socks5Addr(client), nil, nil)
	ts.NoError(err)
	dial := func(target string) error {
		conn, err := dialer.Dial("tcp", target)
		if err == nil {
			conn.Close()
		}
		return err
	}
	checkLocalTargets := func() {
		ts.NoError(dial(net.JoinHostPort("127.0.0.1", apiPort)))
		ts.NoError(dial(net.JoinHostPort("localhost", apiPort)))
		ts.ErrorContains(dial("unknown.awl:80"), "host unreachable")
	}

	// No exit node is chosen.
	checkLocalTargets()
	ts.ErrorContains(dial(net.JoinHostPort("0.0.0.0", apiPort)), "general SOCKS server failure")

	ts.makeFriends(exitNode, client)
	grantExitNodePermission(ts, exitNode, client)
	client.app.SOCKS5.SetProxyPeerID(exitNode.PeerID())

	checkLocalTargets()
	ts.ErrorContains(dial(net.JoinHostPort("0.0.0.0", apiPort)), "not allowed by ruleset")

	// The exit node is gone: no connect is tried, the request fails at once.
	exitNode.Close()
	ts.Eventually(func() bool {
		return !client.app.P2p.IsConnected(exitNode.app.P2p.PeerID())
	}, 15*time.Second, 50*time.Millisecond)
	ts.ErrorContains(dial("192.0.2.1:80"), "general SOCKS server failure")
	ts.Contains(ts.fetchMetrics(client), `awl_socks5_errors_total{direction="client",reason="peer_offline"}`)
}

func TestUpdatePeerSettingsIPAddr(t *testing.T) {
	ts := NewTestSuite(t)

	peer1 := ts.NewTestPeer(false)
	peer2 := ts.NewTestPeer(false)
	peer3 := ts.NewTestPeer(false)

	// Make peer2 and peer1 friends using the helper
	ts.makeFriends(peer2, peer1)

	// Make peer3 and peer1 friends
	ts.makeFriendsWithAliases(peer3, peer1, "peer_3", "peer_1")

	time.Sleep(500 * time.Millisecond)

	// Get initial peer configurations
	peer2Config, err := peer1.api.KnownPeerConfig(peer2.PeerID())
	ts.NoError(err)
	peer3Config, err := peer1.api.KnownPeerConfig(peer3.PeerID())
	ts.NoError(err)

	initialPeer2IP := peer2Config.IPAddr
	initialPeer3IP := peer3Config.IPAddr

	t.Run("ValidIPUpdate", func(t *testing.T) {
		newIP := "10.66.0.100"
		err := peer1.api.UpdatePeerSettings(entity.UpdatePeerSettingsRequest{
			PeerID:               peer2.PeerID(),
			Alias:                peer2Config.Alias,
			DomainName:           peer2Config.DomainName,
			IPAddr:               newIP,
			AllowUsingAsExitNode: peer2Config.WeAllowUsingAsExitNode,
		})
		ts.NoError(err)

		// Verify the IP was updated
		updatedConfig, err := peer1.api.KnownPeerConfig(peer2.PeerID())
		ts.NoError(err)
		ts.Equal(newIP, updatedConfig.IPAddr)

		// Restore original IP for other tests
		err = peer1.api.UpdatePeerSettings(entity.UpdatePeerSettingsRequest{
			PeerID:               peer2.PeerID(),
			Alias:                peer2Config.Alias,
			DomainName:           peer2Config.DomainName,
			IPAddr:               initialPeer2IP,
			AllowUsingAsExitNode: peer2Config.WeAllowUsingAsExitNode,
		})
		ts.NoError(err)
	})

	t.Run("InvalidIPFormat", func(t *testing.T) {
		testCases := []struct {
			name     string
			ip       string
			errorMsg string
		}{
			{"invalid format", "invalid", "Field validation for 'IPAddr' failed on the 'ipv4' tag"},
			{"out of range octets", "256.1.1.1", "Field validation for 'IPAddr' failed on the 'ipv4' tag"},
			{"incomplete IP", "10.66.0", "Field validation for 'IPAddr' failed on the 'ipv4' tag"},
			{"too many octets", "10.66.0.1.1", "Field validation for 'IPAddr' failed on the 'ipv4' tag"},
		}

		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				err := peer1.api.UpdatePeerSettings(entity.UpdatePeerSettingsRequest{
					PeerID:               peer2.PeerID(),
					Alias:                peer2Config.Alias,
					DomainName:           peer2Config.DomainName,
					IPAddr:               tc.ip,
					AllowUsingAsExitNode: peer2Config.WeAllowUsingAsExitNode,
				})
				ts.Error(err)
				ts.ErrorContains(err, tc.errorMsg)
			})
		}
	})

	t.Run("IPOutsideVPNRange", func(t *testing.T) {
		testCases := []struct {
			name string
			ip   string
		}{
			{"different network", "192.168.1.1"},
			{"next network up", "10.96.0.5"},
			{"next network down", "10.63.255.255"},
		}

		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				err := peer1.api.UpdatePeerSettings(entity.UpdatePeerSettingsRequest{
					PeerID:               peer2.PeerID(),
					Alias:                peer2Config.Alias,
					DomainName:           peer2Config.DomainName,
					IPAddr:               tc.ip,
					AllowUsingAsExitNode: peer2Config.WeAllowUsingAsExitNode,
				})
				ts.Error(err)
				ts.ErrorContains(err, "IP "+tc.ip+" does not belong to subnet 10.64.0.0/11")
			})
		}
	})

	t.Run("DuplicateIPAcrossPeers", func(t *testing.T) {
		// Try to set peer2's IP to peer3's IP
		err := peer1.api.UpdatePeerSettings(entity.UpdatePeerSettingsRequest{
			PeerID:               peer2.PeerID(),
			Alias:                peer2Config.Alias,
			DomainName:           peer2Config.DomainName,
			IPAddr:               initialPeer3IP,
			AllowUsingAsExitNode: peer2Config.WeAllowUsingAsExitNode,
		})
		ts.Error(err)
		ts.ErrorContains(err, "IP "+initialPeer3IP+" is already used by peer")

		// Verify peer2's IP wasn't changed
		unchangedConfig, err := peer1.api.KnownPeerConfig(peer2.PeerID())
		ts.NoError(err)
		ts.Equal(initialPeer2IP, unchangedConfig.IPAddr)
	})

	t.Run("EmptyKeepsAddress", func(t *testing.T) {
		newAlias := "renamed_peer2"
		err := peer1.api.UpdatePeerSettings(entity.UpdatePeerSettingsRequest{
			PeerID:               peer2.PeerID(),
			Alias:                newAlias,
			DomainName:           peer2Config.DomainName,
			AllowUsingAsExitNode: peer2Config.WeAllowUsingAsExitNode,
		})
		ts.NoError(err)

		updatedConfig, err := peer1.api.KnownPeerConfig(peer2.PeerID())
		ts.NoError(err)
		ts.Equal(newAlias, updatedConfig.Alias)
		ts.Equal(initialPeer2IP, updatedConfig.IPAddr)

		err = peer1.api.UpdatePeerSettings(entity.UpdatePeerSettingsRequest{
			PeerID:               peer2.PeerID(),
			Alias:                peer2Config.Alias,
			DomainName:           peer2Config.DomainName,
			AllowUsingAsExitNode: peer2Config.WeAllowUsingAsExitNode,
		})
		ts.NoError(err)
	})

	t.Run("SamePeerKeepsSameIP", func(t *testing.T) {
		// Update other settings while keeping the same IP
		newAlias := "updated_peer2"
		err := peer1.api.UpdatePeerSettings(entity.UpdatePeerSettingsRequest{
			PeerID:               peer2.PeerID(),
			Alias:                newAlias,
			DomainName:           peer2Config.DomainName,
			IPAddr:               initialPeer2IP, // Same IP
			AllowUsingAsExitNode: peer2Config.WeAllowUsingAsExitNode,
		})
		ts.NoError(err)

		// Verify the alias was updated but IP stayed the same
		updatedConfig, err := peer1.api.KnownPeerConfig(peer2.PeerID())
		ts.NoError(err)
		ts.Equal(newAlias, updatedConfig.Alias)
		ts.Equal(initialPeer2IP, updatedConfig.IPAddr)

		// Restore original alias
		err = peer1.api.UpdatePeerSettings(entity.UpdatePeerSettingsRequest{
			PeerID:               peer2.PeerID(),
			Alias:                peer2Config.Alias,
			DomainName:           peer2Config.DomainName,
			IPAddr:               initialPeer2IP,
			AllowUsingAsExitNode: peer2Config.WeAllowUsingAsExitNode,
		})
		ts.NoError(err)
	})

	t.Run("SequentialIPUpdates", func(t *testing.T) {
		// Use a completely different free IP to avoid any conflicts
		freeIP := "10.66.0.200"

		// Update peer2: A → free IP
		err := peer1.api.UpdatePeerSettings(entity.UpdatePeerSettingsRequest{
			PeerID:               peer2.PeerID(),
			Alias:                peer2Config.Alias,
			DomainName:           peer2Config.DomainName,
			IPAddr:               freeIP,
			AllowUsingAsExitNode: peer2Config.WeAllowUsingAsExitNode,
		})
		ts.NoError(err)

		// Verify peer2 has new IP
		updatedPeer2Config, err := peer1.api.KnownPeerConfig(peer2.PeerID())
		ts.NoError(err)
		ts.Equal(freeIP, updatedPeer2Config.IPAddr)

		// Now update peer3 to a different free IP
		anotherFreeIP := "10.66.0.201"
		err = peer1.api.UpdatePeerSettings(entity.UpdatePeerSettingsRequest{
			PeerID:               peer3.PeerID(),
			Alias:                peer3Config.Alias,
			DomainName:           peer3Config.DomainName,
			IPAddr:               anotherFreeIP,
			AllowUsingAsExitNode: peer3Config.WeAllowUsingAsExitNode,
		})
		ts.NoError(err)

		// Verify peer3 has the new IP
		updatedPeer3Config, err := peer1.api.KnownPeerConfig(peer3.PeerID())
		ts.NoError(err)
		ts.Equal(anotherFreeIP, updatedPeer3Config.IPAddr)

		// Now verify we can reuse the original IPs by updating back
		err = peer1.api.UpdatePeerSettings(entity.UpdatePeerSettingsRequest{
			PeerID:               peer2.PeerID(),
			Alias:                peer2Config.Alias,
			DomainName:           peer2Config.DomainName,
			IPAddr:               initialPeer2IP,
			AllowUsingAsExitNode: peer2Config.WeAllowUsingAsExitNode,
		})
		ts.NoError(err)

		err = peer1.api.UpdatePeerSettings(entity.UpdatePeerSettingsRequest{
			PeerID:               peer3.PeerID(),
			Alias:                peer3Config.Alias,
			DomainName:           peer3Config.DomainName,
			IPAddr:               initialPeer3IP,
			AllowUsingAsExitNode: peer3Config.WeAllowUsingAsExitNode,
		})
		ts.NoError(err)
	})

	t.Run("ReservedIPs", func(t *testing.T) {
		testCases := []struct {
			ip       string
			errorMsg string
		}{
			{"10.64.0.0", "is the network address of subnet 10.64.0.0/11"},
			{"10.95.255.255", "is the broadcast address of subnet 10.64.0.0/11"},
			{ownIP(peer1), "is the local node's own address"},
		}
		for _, tc := range testCases {
			err := peer1.api.UpdatePeerSettings(entity.UpdatePeerSettingsRequest{
				PeerID:               peer2.PeerID(),
				Alias:                peer2Config.Alias,
				DomainName:           peer2Config.DomainName,
				IPAddr:               tc.ip,
				AllowUsingAsExitNode: peer2Config.WeAllowUsingAsExitNode,
			})
			ts.ErrorContains(err, tc.errorMsg)
		}
	})

	t.Run("IPChangeWithTunnelPackets", func(t *testing.T) {
		const packetSize = 1500
		const packetsCount = 10
		newIP := "10.66.0.150"

		// Update peer2's IP address
		err := peer1.api.UpdatePeerSettings(entity.UpdatePeerSettingsRequest{
			PeerID:               peer2.PeerID(),
			Alias:                peer2Config.Alias,
			DomainName:           peer2Config.DomainName,
			IPAddr:               newIP,
			AllowUsingAsExitNode: peer2Config.WeAllowUsingAsExitNode,
		})
		ts.NoError(err)

		// Verify the IP was updated
		updatedConfig, err := peer1.api.KnownPeerConfig(peer2.PeerID())
		ts.NoError(err)
		ts.Equal(newIP, updatedConfig.IPAddr)

		// Configure tunnel for packet testing
		peer1.tun.SetInboundCapture(packetSize, nil)
		peer2.tun.SetInboundCapture(packetSize, nil)
		peer1.tun.ClearInboundCount()
		peer2.tun.ClearInboundCount()

		// Wait for IP change to propagate
		time.Sleep(100 * time.Millisecond)

		// Send packets from peer1 to peer2
		packet := testPacketWithDest(packetSize, newIP)
		for i := 0; i < packetsCount; i++ {
			peer1.tun.Outbound <- [][]byte{packet}
		}

		// Wait for packet processing
		time.Sleep(500 * time.Millisecond)

		// Verify packet reception
		received := peer2.tun.InboundCount()
		ts.EqualValues(packetsCount, received)

		// Restore original IP for other tests
		err = peer1.api.UpdatePeerSettings(entity.UpdatePeerSettingsRequest{
			PeerID:               peer2.PeerID(),
			Alias:                peer2Config.Alias,
			DomainName:           peer2Config.DomainName,
			IPAddr:               initialPeer2IP,
			AllowUsingAsExitNode: peer2Config.WeAllowUsingAsExitNode,
		})
		ts.NoError(err)
	})
}

func TestDisableVPNInterface(t *testing.T) {
	ts := NewTestSuite(t)

	peer1 := ts.NewTestPeer(false)

	// Create peer2 with disabled VPN
	peer2 := ts.NewTestPeerWithConfig(func(c *config.Config) {
		c.VPNConfig.DisableVPNInterface = true
	})

	// Verify peer2 has no VPN/Tunnel
	ts.Nil(peer2.app.vpnDevice)
	ts.Nil(peer2.app.Tunnel)
	peer2Status, err := peer2.api.PeerInfo()
	ts.NoError(err)
	ts.False(peer2Status.VPN.VPNInterfaceEnabled)
	ts.NotEmpty(peer2Status.VPN.InterfaceName)
	ts.Equal(peer2.app.Conf.VPNPrefix().String(), peer2Status.VPN.IPNet)

	ts.makeFriends(peer2, peer1)

	// Try to send traffic from peer1 (enabled) to peer2 (disabled)
	const packetSize = 100
	peer1.tun.SetInboundCapture(packetSize, nil)
	peer2.tun.ClearInboundCount()

	// Send packet
	p2Conf, err := peer1.api.KnownPeerConfig(peer2.app.P2p.PeerID().String())
	ts.NoError(err)
	peer2IP := p2Conf.IPAddr

	packet := testPacketWithDest(packetSize, peer2IP)
	peer1.tun.Outbound <- [][]byte{packet}

	// Wait and verify nothing received on peer2's TUN
	time.Sleep(1 * time.Second)
	ts.EqualValues(0, peer2.tun.InboundCount())
}

func testSOCKS5Proxy(ts *TestSuite, proxyAddr string, expectSocksErr string) {
	testSOCKS5ProxyWithAuth(ts, proxyAddr, nil, 20, expectSocksErr)
}

func testSOCKS5ProxyWithAuth(ts *TestSuite, proxyAddr string, auth *proxy.Auth, iterations int, expectSocksErr string) {
	// setup mock server
	expectedBody := strings.Repeat("test text", 10_000)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	ts.NoError(err)
	addr := l.Addr().String()

	mux := http.NewServeMux()
	mux.HandleFunc("/test", func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, expectedBody)
	})
	//nolint
	httpServer := &http.Server{Handler: mux}
	go func() {
		_ = httpServer.Serve(l)
	}()
	defer func() {
		httpServer.Shutdown(context.Background())
	}()

	// client
	dialer, err := proxy.SOCKS5("tcp", proxyAddr, auth, nil)
	ts.NoError(err)
	httpTransport := &http.Transport{DialContext: dialer.(proxy.ContextDialer).DialContext}
	httpClient := http.Client{Transport: httpTransport}

	// test
	for range iterations {
		response, err := httpClient.Get(fmt.Sprintf("http://%s/test", addr))
		if expectSocksErr != "" {
			ts.Error(err)

			var urlErr *url.Error
			ts.ErrorAs(err, &urlErr)
			var netErr *net.OpError
			ts.ErrorAs(urlErr.Err, &netErr)

			ts.Equal("socks connect", netErr.Op)
			ts.Contains(netErr.Err.Error(), expectSocksErr)

			continue
		}

		ts.NoError(err)
		body, err := io.ReadAll(response.Body)
		ts.NoError(err)
		err = response.Body.Close()
		ts.NoError(err)

		ts.Equal(expectedBody, string(body))
	}
}

func TestTunnelPackets(t *testing.T) {
	if israce.Enabled && runtime.GOOS == "windows" {
		t.Skip("race mode on windows is too slow for this test")
	}

	ts := NewTestSuite(t)

	peer1 := ts.NewTestPeerWithConfig(enableIPv6)
	peer2 := ts.NewTestPeerWithConfig(enableIPv6)

	ts.makeFriends(peer2, peer1)

	const packetSize = 2500
	const packetsCount = 2600 // approx 1.1 p2p streams

	peer1.tun.SetInboundCapture(packetSize, nil)
	peer2.tun.SetInboundCapture(packetSize, nil)

	wg := &sync.WaitGroup{}

	sendPackets := func(peer, to TestPeer) {
		defer wg.Done()
		packet := testPacketToPeer(packetSize, peer, to)
		packetsBatch := make([][]byte, TestTUNBatchSize)
		for i := range packetsBatch {
			packetsBatch[i] = packet
		}

		for i := 0; i < packetsCount/TestTUNBatchSize; i++ {
			peer.tun.Outbound <- packetsBatch
			// to avoid packet loss
			time.Sleep(100 * time.Millisecond)
		}
	}

	wg.Add(2)
	go sendPackets(peer1, peer2)
	go sendPackets(peer2, peer1)
	wg.Wait()

	ts.EventuallyWithT(func(c *assert.CollectT) {
		assert.EqualValues(c, packetsCount, peer1.tun.InboundCount())
		assert.EqualValues(c, packetsCount, peer2.tun.InboundCount())
	}, 10*time.Second, 50*time.Millisecond)

	// --- IPv6 Routing Test ---
	peer2ConfigInPeer1, _ := peer1.app.Conf.GetPeer(peer2.PeerID())
	peer1ConfigInPeer2, _ := peer2.app.Conf.GetPeer(peer1.PeerID())

	peer1IPv6Str := peer1ConfigInPeer2.IPAddrV6
	peer2IPv6Str := peer2ConfigInPeer1.IPAddrV6

	peer1.tun.ClearInboundCount()
	peer2.tun.ClearInboundCount()

	// Send IPv6 packets from peer1 to peer2
	const ipv6PacketsCount = 10
	ipv6Packet := testPacketWithSrcDestV6(packetSize, peer1IPv6Str, peer2IPv6Str)

	for i := 0; i < ipv6PacketsCount; i++ {
		peer1.tun.Outbound <- [][]byte{ipv6Packet}
		time.Sleep(10 * time.Millisecond)
	}

	time.Sleep(1 * time.Second)
	receivedIPv6 := peer2.tun.InboundCount()
	ts.EqualValues(ipv6PacketsCount, receivedIPv6, "peer2 should receive exactly %d IPv6 packets", ipv6PacketsCount)
}

// TestDisableVPNTunneling checks that packets between two peers stop going
// both ways while one of them has VPN tunneling disabled for the other, that
// peer settings updates without the field keep it, and that the peers stay
// connected.
func TestDisableVPNTunneling(t *testing.T) {
	ts := NewTestSuite(t)
	peer1 := ts.NewTestPeer(false)
	peer2 := ts.NewTestPeer(false)
	ts.makeFriends(peer2, peer1)

	const packetsCount = 10
	// sendPackets sends packets from peer1 to peer2 and back, and returns how
	// many each one received.
	sendPackets := func() (received1, received2 int64) {
		peer1.tun.ClearInboundCount()
		peer2.tun.ClearInboundCount()
		for i := 0; i < packetsCount; i++ {
			peer1.tun.Outbound <- [][]byte{testPacketToPeer(100, peer1, peer2)}
			peer2.tun.Outbound <- [][]byte{testPacketToPeer(100, peer2, peer1)}
			time.Sleep(10 * time.Millisecond)
		}
		time.Sleep(500 * time.Millisecond)
		return peer1.tun.InboundCount(), peer2.tun.InboundCount()
	}
	updateSettings := func(disable *bool) {
		kp, err := peer1.api.KnownPeerConfig(peer2.PeerID())
		ts.NoError(err)
		err = peer1.api.UpdatePeerSettings(entity.UpdatePeerSettingsRequest{
			PeerID:               peer2.PeerID(),
			Alias:                kp.Alias,
			DomainName:           kp.DomainName,
			IPAddr:               kp.IPAddr,
			AllowUsingAsExitNode: kp.WeAllowUsingAsExitNode,
			DisableVPNTunneling:  disable,
		})
		ts.NoError(err)
	}
	requireDisabled := func(disabled bool) {
		knownPeers, err := peer1.api.KnownPeers()
		ts.NoError(err)
		ts.Len(knownPeers, 1)
		ts.Equal(disabled, knownPeers[0].DisableVPNTunneling)
	}

	// The tunnel picks a settings change up asynchronously, from the event bus.
	requireDelivered := func(want int64) {
		ts.EventuallyWithT(func(c *assert.CollectT) {
			received1, received2 := sendPackets()
			assert.EqualValues(c, want, received1, "packets from peer2 to peer1")
			assert.EqualValues(c, want, received2, "packets from peer1 to peer2")
		}, 10*time.Second, 50*time.Millisecond)
	}

	requireDelivered(packetsCount)

	disabled, enabled := true, false
	updateSettings(&disabled)
	requireDisabled(true)
	requireDelivered(0)
	ts.True(peer1.app.P2p.IsConnected(peer2.app.P2p.PeerID()), "the peers should stay connected")

	// An update without the field, from an older client, keeps it.
	updateSettings(nil)
	requireDisabled(true)
	requireDelivered(0)

	updateSettings(&enabled)
	requireDisabled(false)
	requireDelivered(packetsCount)
}

// enableIPv6 is a ConfigModifier that turns the IPv6 overlay on, in the default
// subnet: a new config has it off.
func enableIPv6(c *config.Config) {
	c.VPNConfig.IPNetV6 = config.DefaultVPNNetworkSubnet6
}

// ownIPv6 returns the peer's own IPv6 overlay address.
func ownIPv6(p TestPeer) netip.Addr {
	prefix, _ := p.app.Conf.VPNPrefixV6()
	return prefix.Addr()
}

// waitPeerIPv6 waits until owner has an IPv6 address for peer that it routes
// to, and returns it.
func waitPeerIPv6(ts *TestSuite, owner, peer TestPeer) netip.Addr {
	var addr netip.Addr
	ts.Eventually(func() bool {
		kp, ok := owner.app.Conf.GetPeer(peer.PeerID())
		if !ok || !kp.RemoteIPv6Enabled || kp.IPAddrV6 == "" {
			return false
		}
		addr = netip.MustParseAddr(kp.IPAddrV6)
		return true
	}, 5*time.Second, 20*time.Millisecond)
	return addr
}

// setOwnIPNetV6 changes vpnConfig.ipNetV6 of a running peer. Only the address
// the peer announces in its status changes: its TUN and tunnel keep the one
// they started with.
func setOwnIPNetV6(p TestPeer, ipNetV6 string) {
	p.app.Conf.Lock()
	p.app.Conf.VPNConfig.IPNetV6 = ipNetV6
	p.app.Conf.Unlock()
}

// exchangeStatus makes owner ask peer for its status and returns owner's view
// of peer afterwards; the reply is processed before the exchange returns.
func exchangeStatus(ts *TestSuite, owner, peer TestPeer) config.KnownPeer {
	kp, _ := owner.app.Conf.GetPeer(peer.PeerID())
	ts.NoError(owner.app.AuthStatus.ExchangeNewStatusInfo(context.Background(), peer.app.P2p.PeerID(), kp))
	owner.app.Tunnel.RefreshPeersList()
	kp, _ = owner.app.Conf.GetPeer(peer.PeerID())
	return kp
}

// TestIPv6DifferentSubnets checks that peers with different IPv6 subnets can
// talk: each rejects the address the other announced (outside its own subnet),
// assigns one in its own subnet, and the rewrite on receive makes both views
// work.
func TestIPv6DifferentSubnets(t *testing.T) {
	ts := NewTestSuite(t)

	subnet1 := netip.MustParsePrefix("fd00:77::/48")
	subnet2 := netip.MustParsePrefix(config.DefaultVPNNetworkSubnet6)
	peer1 := ts.NewTestPeerWithConfig(func(c *config.Config) {
		c.VPNConfig.IPNetV6 = subnet1.String()
	})
	peer2 := ts.NewTestPeerWithConfig(enableIPv6)
	ts.makeFriends(peer1, peer2)

	own1, own2 := ownIPv6(peer1), ownIPv6(peer2)
	ts.True(subnet1.Contains(own1), own1)
	ts.True(subnet2.Contains(own2), own2)

	peer2InPeer1 := waitPeerIPv6(ts, peer1, peer2)
	peer1InPeer2 := waitPeerIPv6(ts, peer2, peer1)
	ts.True(subnet1.Contains(peer2InPeer1), peer2InPeer1)
	ts.True(subnet2.Contains(peer1InPeer2), peer1InPeer2)

	send := func(from, to TestPeer, src, dst, wantSrc, wantDst netip.Addr) {
		ch := captureInbound(to, 10)
		from.tun.Outbound <- [][]byte{testPacketWithSrcDestV6(gatewayTestPacketSize, src.String(), dst.String())}
		pkt, ok := recvPacketWithTimeout(ch)
		ts.True(ok, "packet was not delivered")
		gotSrc, gotDst := parsePacketIPs(pkt)
		ts.Equal(wantSrc.String(), gotSrc.String(), "src must be the receiver's view of the sender")
		ts.Equal(wantDst.String(), gotDst.String(), "dst must be the receiver's own address")
	}
	send(peer1, peer2, own1, peer2InPeer1, peer1InPeer2, own2)
	send(peer2, peer1, own2, peer1InPeer2, peer2InPeer1, own1)
}

// TestIPv6AssignedOnceAndCapability checks that the announced address is
// adopted once and kept (TOFU), and that a peer that stops announcing IPv6 is
// no longer routed or resolved over IPv6 but gets the same address back later.
func TestIPv6AssignedOnceAndCapability(t *testing.T) {
	ts := NewTestSuite(t)

	peer1 := ts.NewTestPeerWithConfig(enableIPv6)
	peer2 := ts.NewTestPeerWithConfig(enableIPv6)
	ts.makeFriends(peer1, peer2)

	assigned := waitPeerIPv6(ts, peer2, peer1)
	ts.Equal(ownIPv6(peer1), assigned, "a valid announced address is adopted")

	peer1.app.Conf.RLock()
	origIPNetV6 := peer1.app.Conf.VPNConfig.IPNetV6
	peer1.app.Conf.RUnlock()

	// A different announced address does not replace the assigned one.
	setOwnIPNetV6(peer1, "fd00:66::5/48")
	kp := exchangeStatus(ts, peer2, peer1)
	ts.True(kp.RemoteIPv6Enabled)
	ts.Equal(assigned.String(), kp.IPAddrV6)

	// The peer stops announcing IPv6: the address is kept but not used.
	setOwnIPNetV6(peer1, "")
	kp = exchangeStatus(ts, peer2, peer1)
	ts.False(kp.RemoteIPv6Enabled)
	ts.Equal(assigned.String(), kp.IPAddrV6)
	ts.NotContains(peer2.app.Conf.DNSNamesMappingV6(), peer1.PeerID())

	resetInboundCounter(peer1)
	peer2.tun.Outbound <- [][]byte{testPacketWithSrcDestV6(gatewayTestPacketSize, ownIPv6(peer2).String(), assigned.String())}
	expectNoInbound(ts, peer1, time.Second, "IPv6 must not be routed to a peer that does not announce it")

	// IPv6 enabled again: the same address is used.
	setOwnIPNetV6(peer1, origIPNetV6)
	kp = exchangeStatus(ts, peer2, peer1)
	ts.True(kp.RemoteIPv6Enabled)
	ts.Equal(assigned.String(), kp.IPAddrV6)
	ts.Equal(assigned, peer2.app.Conf.DNSNamesMappingV6()[peer1.PeerID()])
}

// TestIPv6AnnouncedAddressRejected checks that an announced address which is
// not a free address in our subnet is neither adopted nor routed: the peer gets
// the address derived from its peer ID, and other peers keep theirs.
func TestIPv6AnnouncedAddressRejected(t *testing.T) {
	ts := NewTestSuite(t)

	peer1 := ts.NewTestPeerWithConfig(enableIPv6)
	peer2 := ts.NewTestPeerWithConfig(enableIPv6)
	peer3 := ts.NewTestPeerWithConfig(enableIPv6)
	ts.makeFriends(peer1, peer2)
	ts.makeFriendsWithAliases(peer3, peer2, "peer_3", "peer_2")

	subnet := netip.MustParsePrefix(config.DefaultVPNNetworkSubnet6)
	own2 := ownIPv6(peer2)
	peer3InPeer2 := waitPeerIPv6(ts, peer2, peer3)
	// Both use the default subnet, so the address peer1 derived for itself is
	// also the one peer2 falls back to.
	derived1 := waitPeerIPv6(ts, peer2, peer1)
	ts.Equal(ownIPv6(peer1), derived1)

	cases := []struct {
		name      string
		announced netip.Addr
	}{
		{"AnotherPeersAddress", peer3InPeer2},
		{"OurOwnAddress", own2},
		{"SubnetRouterAnycast", subnet.Masked().Addr()},
		{"OutsideSubnet", netip.MustParseAddr("fd00:77::5")},
		{"PublicAddress", netip.MustParseAddr("2606:4700:4700::1111")},
		{"Loopback", netip.IPv6Loopback()},
	}
	for _, tc := range cases {
		// peer1 announces the address, and peer2 has none assigned to it yet.
		setOwnIPNetV6(peer1, netip.PrefixFrom(tc.announced, subnet.Bits()).String())
		peer2.app.Conf.UpdatePeerFields(peer1.PeerID(), func(p *config.KnownPeer) {
			p.IPAddrV6 = ""
		})
		kp := exchangeStatus(ts, peer2, peer1)
		ts.True(kp.RemoteIPv6Enabled, tc.name)
		ts.Equal(derived1.String(), kp.IPAddrV6, "%s: must fall back to the derived address", tc.name)

		kp3, _ := peer2.app.Conf.GetPeer(peer3.PeerID())
		ts.Equal(peer3InPeer2.String(), kp3.IPAddrV6, tc.name)
		dnsMapping := peer2.app.Conf.DNSNamesMappingV6()
		ts.Equal(derived1, dnsMapping[peer1.PeerID()], tc.name)
		ts.Equal(peer3InPeer2, dnsMapping[peer3.PeerID()], tc.name)

		// A packet to the announced address does not reach peer1: it still goes
		// to the peer that owns the address, if any.
		resetInboundCounter(peer1)
		peer3Inbound := captureInbound(peer3, 10)
		peer2.tun.Outbound <- [][]byte{testPacketWithSrcDestV6(gatewayTestPacketSize, own2.String(), tc.announced.String())}
		if tc.announced == peer3InPeer2 {
			_, ok := recvPacketWithTimeout(peer3Inbound)
			ts.True(ok, "%s: packet must still be delivered to the owner of the address", tc.name)
		}
		expectNoInbound(ts, peer1, 500*time.Millisecond, "%s: packet to the announced address must not be routed to the announcer", tc.name)

		// peer1 is reachable by the address assigned instead.
		peer1Inbound := captureInbound(peer1, 10)
		peer2.tun.Outbound <- [][]byte{testPacketWithSrcDestV6(gatewayTestPacketSize, own2.String(), derived1.String())}
		_, ok := recvPacketWithTimeout(peer1Inbound)
		ts.True(ok, "%s: packet to the assigned address must be delivered", tc.name)
	}
}

// TestIPv6DisabledOnOneSide checks that IPv6 is off in a new config, and that
// no IPv6 address is assigned when either side has IPv6 off.
func TestIPv6DisabledOnOneSide(t *testing.T) {
	ts := NewTestSuite(t)

	peer1 := ts.NewTestPeer(true)
	peer2 := ts.NewTestPeerWithConfig(enableIPv6)
	ts.makeFriends(peer1, peer2)

	_, hasIPv6 := peer1.app.Conf.VPNPrefixV6()
	ts.False(hasIPv6, "IPv6 must be off by default")

	// peer2 announces IPv6, but peer1 has no subnet to assign it an address in.
	var kp config.KnownPeer
	ts.Eventually(func() bool {
		kp, _ = peer1.app.Conf.GetPeer(peer2.PeerID())
		return kp.RemoteIPv6Enabled
	}, 5*time.Second, 20*time.Millisecond)
	ts.Empty(kp.IPAddrV6)

	// peer1 announces nothing, so peer2 assigns nothing.
	kp, _ = peer2.app.Conf.GetPeer(peer1.PeerID())
	ts.False(kp.RemoteIPv6Enabled)
	ts.Empty(kp.IPAddrV6)
	ts.Empty(peer2.app.Conf.DNSNamesMappingV6())
}

func TestIPv6InvalidIPNetV6FailsInit(t *testing.T) {
	ts := NewTestSuite(t)

	_, err := ts.NewTestPeerExpectingInitError(func(c *config.Config) {
		c.VPNConfig.IPNetV6 = "10.66.0.1/16"
	}, nil)
	ts.ErrorContains(err, "vpn.ipNetV6")
}

func BenchmarkTunnelPackets(b *testing.B) {
	packetSizes := []int{40, 300, 800, 1300, 1800, 2300, 2800, 3500}
	for _, packetSize := range packetSizes {
		b.Run(fmt.Sprintf("%d bytes per package", packetSize), func(b *testing.B) {
			ts := NewTestSuite(b)

			peer1 := ts.NewTestPeer(true)
			peer2 := ts.NewTestPeer(true)

			ts.makeFriends(peer2, peer1)
			b.ResetTimer()

			b.SetBytes(int64(packetSize))
			packet := testPacketToPeer(packetSize, peer1, peer2)
			peer2.tun.SetInboundCapture(len(packet), nil)
			peer2.tun.ClearInboundCount()
			packetsBatch := make([][]byte, TestTUNBatchSize*10)
			for i := range packetsBatch {
				packetsBatch[i] = packet
			}

			for i := 0; i < b.N; i++ {
				peer1.tun.Outbound <- packetsBatch
				// to have packet_loss at reasonable level (but more than 0)
				const sleepEvery = 100
				if i != 0 && i%sleepEvery == 0 {
					time.Sleep(1 * time.Millisecond)
				}
			}
			received := peer2.tun.InboundCount()
			sent := peer1.tun.OutboundCount()
			packetLoss := (float64(1) - float64(received)/float64(sent)) * 100
			bandwidth := float64(received) * float64(packetSize) / 1024 / 1024
			b.ReportMetric(bandwidth, "MB/s")
			b.ReportMetric(float64(received), "packets/s")
			b.ReportMetric(packetLoss, "packet_loss")
		})
	}
}

func TestMetricsEndpoint(t *testing.T) {
	// NOTE: all tests use the same metrics register - so we can't rely on metrics values here
	ts := NewTestSuite(t)

	peer1 := ts.NewTestPeer(true)

	// Make some API requests first so counter metrics get populated
	_, _ = peer1.api.PeerInfo()

	metricsOutput := ts.fetchMetrics(peer1)

	// Verify AWL-specific metrics are present
	ts.Contains(metricsOutput, "awl_node_info")
	ts.Contains(metricsOutput, "awl_node_start_timestamp")
	ts.Contains(metricsOutput, "awl_node_uptime_seconds")
	ts.Contains(metricsOutput, "awl_peers_known_total")
	ts.Contains(metricsOutput, "awl_api_request_duration_seconds_bucket")

	// Verify libp2p built-in metrics are present
	ts.Contains(metricsOutput, "libp2p_")
}

func TestMetricsEndpointKadDHT(t *testing.T) {
	ts := NewTestSuite(t)

	peer1 := ts.NewTestPeer(true)
	peer2 := ts.NewTestPeer(true)

	// A lookup makes the peers send FIND_NODE requests and the bootstrap node,
	// which lives in the same process, serve them
	ts.ensurePeersAvailableInDHT(peer1, peer2)

	metricsOutput := ts.fetchMetrics(peer1)

	ts.Contains(metricsOutput, `libp2p_kad_dht_rpc_outbound_requests_total{message_type="FIND_NODE"}`)
	ts.Contains(metricsOutput, `libp2p_kad_dht_rpc_inbound_messages_total{message_type="FIND_NODE"}`)

	// The exporter is set up to keep its own labels and metrics out
	ts.NotContains(metricsOutput, "otel_scope")
	ts.NotContains(metricsOutput, "target_info")
}

func TestChooseDNSPolicy(t *testing.T) {
	const upstreamCfg = "9.9.9.9:53"
	listenerIP := netip.MustParseAddr("10.95.255.254")
	base := []netip.Addr{netip.MustParseAddr("192.168.0.1"), netip.MustParseAddr("8.8.8.8")}

	tests := []struct {
		name             string
		forceUpstream    bool
		supportsSplitDNS bool
		base             []netip.Addr
		wantCapturesAll  bool // MatchDomains == nil
		wantUpstream     string
	}{
		{
			name:             "gateway on captures everything to configured upstream",
			forceUpstream:    true,
			supportsSplitDNS: true,
			base:             base,
			wantCapturesAll:  true,
			wantUpstream:     upstreamCfg,
		},
		{
			name:             "gateway on ignores split dns support",
			forceUpstream:    true,
			supportsSplitDNS: false,
			base:             base,
			wantCapturesAll:  true,
			wantUpstream:     upstreamCfg,
		},
		{
			name:             "split dns captures only .awl",
			forceUpstream:    false,
			supportsSplitDNS: true,
			base:             base,
			wantCapturesAll:  false,
			wantUpstream:     upstreamCfg,
		},
		{
			name:             "no split dns forwards to system base resolver",
			forceUpstream:    false,
			supportsSplitDNS: false,
			base:             base,
			wantCapturesAll:  true,
			wantUpstream:     "192.168.0.1:" + awldns.DefaultDNSPort,
		},
		{
			name:            "no split dns skips our own address in the base config",
			base:            []netip.Addr{listenerIP, base[0]},
			wantCapturesAll: true,
			wantUpstream:    "192.168.0.1:" + awldns.DefaultDNSPort,
		},
		{
			name:            "no split dns with only our own address falls back to configured upstream",
			base:            []netip.Addr{listenerIP},
			wantCapturesAll: true,
			wantUpstream:    upstreamCfg,
		},
		{
			name:             "no split dns with empty base falls back to configured upstream",
			forceUpstream:    false,
			supportsSplitDNS: false,
			base:             nil,
			wantCapturesAll:  true,
			wantUpstream:     upstreamCfg,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			matchDomains, upstream := chooseDNSPolicy(tt.forceUpstream, tt.supportsSplitDNS, tt.base, upstreamCfg, listenerIP)

			gotCapturesAll := matchDomains == nil
			if gotCapturesAll != tt.wantCapturesAll {
				t.Errorf("captures all queries = %v, want %v (matchDomains=%v)", gotCapturesAll, tt.wantCapturesAll, matchDomains)
			}
			if !tt.wantCapturesAll {
				// split-DNS: must capture exactly the .awl zone
				if len(matchDomains) != 1 || matchDomains[0].WithoutTrailingDot() != awldns.LocalDomain {
					t.Errorf("split-DNS match domains = %v, want [%s]", matchDomains, awldns.LocalDomain)
				}
			}
			if upstream != tt.wantUpstream {
				t.Errorf("upstream = %q, want %q", upstream, tt.wantUpstream)
			}
		})
	}
}

// netstackHandlerFunc adapts a function to service.NetstackPacketHandler.
type netstackHandlerFunc func(packet []byte)

func (f netstackHandlerFunc) HandlePacket(packet []byte) { f(packet) }

// TestNetstackHandlerTunnelFilter checks that only packets from our AWL IP
// to the netstack address reach the installed handler.
func TestNetstackHandlerTunnelFilter(t *testing.T) {
	ts := NewTestSuite(t)
	peer1 := ts.NewTestPeer(true)

	dnsIP := peer1.app.Conf.NetstackDNSIP()
	ts.NotNil(dnsIP)

	intercepted := make(chan []byte, 16)
	dnsAddr, _ := netip.AddrFromSlice(dnsIP)
	peer1.app.Tunnel.SetNetstackHandler(dnsAddr, netstackHandlerFunc(func(packet []byte) {
		intercepted <- append([]byte{}, packet...)
	}))

	netstackPacket := testPacketWithSrcDest(0, ownIP(peer1), dnsIP.String())
	foreignPacket := testPacketWithSrcDest(0, "192.168.0.1", dnsIP.String())
	otherPacket := testPacketWithSrcDest(0, ownIP(peer1), "10.66.0.50")
	broadcastPacket := testPacketWithSrcDest(0, ownIP(peer1), "10.95.255.255")
	peer1.tun.Outbound <- [][]byte{foreignPacket, otherPacket, broadcastPacket, netstackPacket}

	select {
	case got := <-intercepted:
		ts.Equal(netstackPacket, got)
	case <-time.After(5 * time.Second):
		ts.FailNow("packet to the netstack was not intercepted")
	}
}

type testDNSOSConfigurator struct {
	configs  []tsdns.OSConfig
	onSetDNS func()
}

func (c *testDNSOSConfigurator) SetDNS(cfg tsdns.OSConfig) error {
	c.configs = append(c.configs, cfg)
	if c.onSetDNS != nil {
		c.onSetDNS()
	}
	return nil
}

func (*testDNSOSConfigurator) SupportsSplitDNS() bool { return true }
func (*testDNSOSConfigurator) GetBaseConfig() (tsdns.OSConfig, error) {
	return tsdns.OSConfig{}, tsdns.ErrGetBaseConfigNotSupported
}
func (*testDNSOSConfigurator) Close() error { return nil }

func TestDNSGatewayResetsUpstreamBeforeSetDNS(t *testing.T) {
	t.Setenv(config.AppDataDirEnvKey, t.TempDir())
	conf := config.NewConfigReadOnly(config.AppTypeAwl)
	service := NewDNSService(conf, eventbus.NewBus(), t.Context(), log.Logger("test"))
	t.Cleanup(service.Close)
	query := gatewayDNSQuery(t, service)
	osDNS := &testDNSOSConfigurator{}
	service.setupSystemDNS("test", netip.MustParseAddr("127.0.0.1"), func(string, *tseventbus.Bus) (tsdns.OSConfigurator, error) {
		return osDNS, nil
	})

	// Routes have already changed by the time the OS starts applying DNS.
	for _, enabled := range []bool{true, false} {
		before := query()
		var during string
		osDNS.onSetDNS = func() { during = query() }
		require.NoError(t, service.ForceUpstreamDNS(enabled))
		require.NotEmpty(t, during)
		require.NotEqual(t, before, during)
		require.Equal(t, during, query(), "keep the connection opened on the new route")
	}
}

// The first DNS packet is queued before Init. The resolver must answer it
// through the TUN, and the OS configurator must publish the same address.
func TestDNSNetstackAtStartup(t *testing.T) {
	ts := NewTestSuite(t)
	peer2 := ts.NewTestPeer(true)
	testTUN := NewTestTUN()
	inbound := make(chan []byte, 16)
	testTUN.SetInboundCapture(0, inbound)

	query := new(dns.Msg)
	query.SetQuestion("laptop.awl.", dns.TypeA)
	payload, err := query.Pack()
	ts.NoError(err)
	localIP := net.IP{10, 66, 0, 1}
	const clientPort = 40000
	const peerIP = "10.66.0.2"
	var dnsIP net.IP
	osDNS := &testDNSOSConfigurator{}
	listenAddrs := []multiaddr.Multiaddr{multiaddr.StringCast("/ip4/127.0.0.1/tcp/0")}
	peer1, err := ts.buildTestPeer(true, listenAddrs, nil, func(c *config.Config) {
		c.VPNConfig.IPNet = localIP.String() + "/11"
		c.KnownPeers[peer2.PeerID()] = config.KnownPeer{
			PeerID: peer2.PeerID(), DomainName: "laptop", IPAddr: peerIP,
		}
		c.DNS.DisableDNS = false
		// An old listenAddress alone still selects the default netstack listener.
		c.DNS.ListenAddress = "invalid"
		dnsIP = c.NetstackDNSIP()
		ts.NotNil(dnsIP)
		testTUN.outboundBuf = [][]byte{testUDPPacket(localIP, dnsIP, clientPort, 53, payload)}
	}, func(a *Application) {
		a.newDNSOSConfigurator = func(string, *tseventbus.Bus) (tsdns.OSConfigurator, error) {
			return osDNS, nil
		}
	}, testTUN)
	ts.NoError(err)
	ts.Equal(net.JoinHostPort(dnsIP.String(), awldns.DefaultDNSPort), peer1.app.Dns.AwlDNSAddress())
	ts.Equal(dnsIP, peer1.app.NetstackDNSServerIP())
	ts.True(peer1.app.Dns.IsAwlDNSSetAsSystem())
	if runtime.GOOS != "android" {
		ts.Len(osDNS.configs, 1)
		ts.Equal([]netip.Addr{netip.MustParseAddr(dnsIP.String())}, osDNS.configs[0].Nameservers)
		ts.Len(osDNS.configs[0].MatchDomains, 1)
		ts.Equal(awldns.LocalDomain, osDNS.configs[0].MatchDomains[0].WithoutTrailingDot())
	}

	timeout := time.After(10 * time.Second)
	for {
		var raw []byte
		select {
		case raw = <-inbound:
		case <-timeout:
			ts.FailNow("no DNS response arrived in TUN")
		}

		// Skip anything that is not a UDP packet from dnsIP:53 back to us.
		const udpHeaderLen = 8
		src, dst := parsePacketIPs(raw)
		ipHeaderLen := int(raw[0]&0x0f) << 2
		if raw[9] != vpn.IPProtocolUDP || len(raw) < ipHeaderLen+udpHeaderLen ||
			!src.Equal(dnsIP) || !dst.Equal(localIP) {
			continue
		}
		udpHeader := raw[ipHeaderLen:]
		ts.Equal(uint16(53), binary.BigEndian.Uint16(udpHeader[0:2]))
		ts.Equal(uint16(clientPort), binary.BigEndian.Uint16(udpHeader[2:4]))

		resp := new(dns.Msg)
		ts.NoError(resp.Unpack(udpHeader[udpHeaderLen:]))
		ts.Equal(query.Id, resp.Id)
		ts.Len(resp.Answer, 1)
		aRecord, ok := resp.Answer[0].(*dns.A)
		ts.True(ok)
		ts.Equal(peerIP, aRecord.A.String())
		return
	}
}

func TestDNSHostListener(t *testing.T) {
	if runtime.GOOS == "android" {
		t.Skip("Android DNS always uses the netstack")
	}
	ts := NewTestSuite(t)
	var bindAddr, queryAddr string
	peer := ts.NewTestPeerWithAppConfig(func(c *config.Config) {
		port := freeDNSHostPort(t)
		bindAddr = netip.AddrPortFrom(netip.IPv4Unspecified(), port).String()
		queryAddr = netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), port).String()
		c.DNS.DisableDNS = false
		c.DNS.UseHostListener = true
		c.DNS.ListenAddress = bindAddr
		c.DNS.UpstreamDNSAddress = queryAddr
	}, func(a *Application) {
		a.newDNSOSConfigurator = func(string, *tseventbus.Bus) (tsdns.OSConfigurator, error) {
			t.Fatal("a custom DNS port must not be installed as the system resolver")
			//nolint
			return nil, nil
		}
	})
	ts.Nil(peer.app.NetstackDNSServerIP())
	ts.Equal(bindAddr, peer.app.Dns.AwlDNSAddress())
	info, err := peer.api.PeerInfo()
	ts.NoError(err)
	ts.Empty(info.AwlDNSInactiveReason)
	ts.False(peer.app.Dns.IsAwlDNSSetAsSystem())
	ts.Equal(awldns.DefaultUpstreamDNSAddress, peer.app.Dns.configuredUpstream)

	for _, network := range []string{"udp", "tcp"} {
		query := new(dns.Msg)
		query.SetQuestion("admin.awl.", dns.TypeA)
		response, _, err := (&dns.Client{Net: network, Timeout: 5 * time.Second}).Exchange(query, queryAddr)
		ts.NoError(err)
		ts.Len(response.Answer, 1)
		ts.Equal(config.AdminHttpServerIP, response.Answer[0].(*dns.A).A.String())
	}
}

func TestDNSInactiveReason(t *testing.T) {
	if runtime.GOOS == "android" {
		t.Skip("uses a host listener to exercise setup failures")
	}
	ts := NewTestSuite(t)
	for _, disabled := range []bool{false, true} {
		peer := ts.NewTestPeerWithConfig(func(c *config.Config) {
			c.DNS.DisableDNS = disabled
			c.DNS.UseHostListener = true
			c.DNS.ListenAddress = "invalid"
		})
		peer.app.Dns.SetPrivateDNSStrict(true)
		info, err := peer.api.PeerInfo()
		ts.NoError(err)
		want := "setup_failed"
		if disabled {
			want = "disabled"
		}
		ts.Equal(want, info.AwlDNSInactiveReason)
	}
}

func TestDNSPrivateDNSStrict(t *testing.T) {
	conf := config.NewConfigReadOnly(config.AppTypeAwlAndroid)
	stack, err := netstack.New(netip.MustParseAddr("10.66.255.254"), conf.VPNConfig.MTU, func([]byte) error { return nil })
	require.NoError(t, err)
	t.Cleanup(stack.Close)
	service := NewDNSService(conf, eventbus.NewBus(), t.Context(), log.Logger("awl/test/dns"))
	t.Cleanup(service.Close)

	service.SetPrivateDNSStrict(true)
	require.False(t, service.IsAwlDNSSetAsSystem())
	service.SetPrivateDNSStrict(false)
	require.False(t, service.IsAwlDNSSetAsSystem())

	require.NoError(t, service.startNetstackDNS(stack))
	service.SetPrivateDNSStrict(false)
	require.True(t, service.IsAwlDNSSetAsSystem())
	addr := service.AwlDNSAddress()
	require.NotEmpty(t, addr)

	service.SetPrivateDNSStrict(true)
	require.False(t, service.IsAwlDNSSetAsSystem())
	require.Equal(t, addr, service.AwlDNSAddress())
	_, _, reason := service.DNSStatus()
	require.Equal(t, "private_dns", reason)

	service.SetPrivateDNSStrict(false)
	require.True(t, service.IsAwlDNSSetAsSystem())
	_, _, reason = service.DNSStatus()
	require.Empty(t, reason)
}

func TestAndroidDNSUpstream(t *testing.T) {
	t.Setenv(config.AppDataDirEnvKey, t.TempDir())
	const localIP = "10.66.255.254"
	const configuredUpstream = "192.0.2.53:5353"
	startDNS := func(t *testing.T, gatewayEnabled bool) (*DNSService, *observer.ObservedLogs) {
		t.Helper()
		conf := config.NewConfigReadOnly(config.AppTypeAwlAndroid)
		conf.DNS.UpstreamDNSAddress = configuredUpstream
		conf.VPNGateway.ClientEnabled = gatewayEnabled
		stack, err := netstack.New(netip.MustParseAddr(localIP), conf.VPNConfig.MTU, func([]byte) error { return nil })
		require.NoError(t, err)
		t.Cleanup(stack.Close)
		core, logs := observer.New(zap.InfoLevel)
		logger := &log.ZapEventLogger{SugaredLogger: *zap.New(core).Sugar()}
		dnsService := NewDNSService(conf, eventbus.NewBus(), t.Context(), logger)
		t.Cleanup(dnsService.Close)
		dnsService.SetAndroidSystemDNS([]netip.Addr{
			netip.MustParseAddr("fd00::53"),
			netip.IPv4Unspecified(),
			netip.MustParseAddr("127.0.0.1"),
			netip.MustParseAddr(localIP),
			netip.MustParseAddr("192.168.1.1"),
			netip.MustParseAddr("192.168.1.2"),
		})
		require.Empty(t, dnsService.AwlDNSAddress())
		require.NoError(t, dnsService.startNetstackDNS(stack))
		return dnsService, logs
	}

	t.Run("NetworkChanges", func(t *testing.T) {
		dnsService, _ := startDNS(t, false)
		require.Equal(t, "192.168.1.1:53", dnsService.upstreamDNS)

		dnsService.SetAndroidSystemDNS([]netip.Addr{netip.MustParseAddr("192.168.2.1")})
		require.Equal(t, "192.168.2.1:53", dnsService.upstreamDNS)
		dnsService.SetAndroidSystemDNS([]netip.Addr{netip.MustParseAddr("fd00::53")})
		require.Equal(t, configuredUpstream, dnsService.upstreamDNS)
		dnsService.SetAndroidSystemDNS([]netip.Addr{netip.MustParseAddr("192.168.3.1")})
		require.Equal(t, "192.168.3.1:53", dnsService.upstreamDNS)
		dnsService.SetAndroidSystemDNS(nil)
		require.Equal(t, configuredUpstream, dnsService.upstreamDNS)
		require.Equal(t, localIP+":53", dnsService.AwlDNSAddress())
	})

	t.Run("SameServerOnNewNetwork", func(t *testing.T) {
		conf := config.NewConfigReadOnly(config.AppTypeAwlAndroid)
		conf.VPNGateway.ClientEnabled = true
		service := NewDNSService(conf, eventbus.NewBus(), t.Context(), log.Logger("test"))
		t.Cleanup(service.Close)
		servers := []netip.Addr{netip.MustParseAddr("192.168.1.1")}
		service.SetAndroidSystemDNS(servers)
		query := gatewayDNSQuery(t, service)
		before := query()
		require.Equal(t, before, query())

		// Android reports the network switch even if both routers use the same DNS.
		service.SetAndroidSystemDNS(servers)
		after := query()
		require.NotEqual(t, before, after)
		require.Equal(t, after, query())
	})

	t.Run("GatewayChanges", func(t *testing.T) {
		dnsService, logs := startDNS(t, true)
		require.Equal(t, configuredUpstream, dnsService.upstreamDNS)
		dnsService.SetAndroidSystemDNS([]netip.Addr{netip.MustParseAddr("192.168.2.1")})
		require.Equal(t, configuredUpstream, dnsService.upstreamDNS)

		require.NoError(t, dnsService.ForceUpstreamDNS(false))
		require.Equal(t, "192.168.2.1:53", dnsService.upstreamDNS)

		require.NoError(t, dnsService.ForceUpstreamDNS(true))
		require.Equal(t, configuredUpstream, dnsService.upstreamDNS)

		logs.TakeAll()
		dnsService.SetAndroidSystemDNS(nil)
		require.NoError(t, dnsService.ForceUpstreamDNS(false))
		dnsService.SetAndroidSystemDNS(nil)
		entries := logs.FilterMessageSnippet("Android DNS upstream").All()
		require.Len(t, entries, 1)
		require.Contains(t, entries[0].Message, configuredUpstream+" (no suitable IPv4 network DNS)")
	})
}

func freeDNSHostPort(t *testing.T) uint16 {
	t.Helper()
	var lastErr error
	for range 50 {
		//nolint:gosec
		tcp, err := net.Listen("tcp", "0.0.0.0:0")
		require.NoError(t, err)
		port := uint16(tcp.Addr().(*net.TCPAddr).Port)
		addr := netip.AddrPortFrom(netip.IPv4Unspecified(), port)
		udp, err := net.ListenPacket("udp", addr.String())
		require.NoError(t, tcp.Close())
		if err == nil {
			require.NoError(t, udp.Close())
			return port
		}
		lastErr = err
	}
	t.Fatalf("could not find a port for both DNS listeners: %v", lastErr)
	return 0
}

// TestResourceLimitsCapInboundStreams: once maxInbound streams of a protocol
// are open, the next one is reset by libp2p before it reaches the handler, and
// streams are accepted again after the open ones close.
func TestResourceLimitsCapInboundStreams(t *testing.T) {
	cases := []struct {
		proto      libp2pProtocol.ID
		maxInbound int
		// Streams opened from one client, to stay under the per-peer limit
		perClient int
	}{
		{protocol.AuthMethod, maxInboundAuthStreams, maxInboundAuthStreamsPerPeer},
		{protocol.GetStatusMethod, maxInboundStatusStreams, maxInboundStatusStreamsPerPeer},
	}

	for _, tc := range cases {
		t.Run(string(tc.proto), func(t *testing.T) {
			server := newLimitsTestServer(t, tc.proto)

			open := make([]network.Stream, 0, tc.maxInbound)
			var client host.Host
			for i := range tc.maxInbound {
				if i%tc.perClient == 0 {
					client = server.newClient(t)
				}
				open = append(open, server.openStream(t, client))
				server.requireEntered(t)
			}

			// A fresh client, so that it is the protocol limit that is hit
			server.requireReset(t, server.newClient(t))

			for _, stream := range open {
				_ = stream.Close()
			}
			// The scopes are released asynchronously, as the streams finish
			client = server.newClient(t)
			require.Eventually(t, func() bool {
				stream := server.openStream(t, client)
				defer func() { _ = stream.Close() }()
				select {
				case <-server.entered:
					return true
				case <-time.After(time.Second):
					return false
				}
			}, 5*time.Second, 50*time.Millisecond)
		})
	}
}

// TestResourceLimitsCapInboundStreamsPerPeer: one peer cannot take more than
// maxPerPeer streams of a protocol, and other peers are still served.
func TestResourceLimitsCapInboundStreamsPerPeer(t *testing.T) {
	cases := []struct {
		proto      libp2pProtocol.ID
		maxPerPeer int
	}{
		{protocol.AuthMethod, maxInboundAuthStreamsPerPeer},
		{protocol.GetStatusMethod, maxInboundStatusStreamsPerPeer},
	}

	for _, tc := range cases {
		t.Run(string(tc.proto), func(t *testing.T) {
			server := newLimitsTestServer(t, tc.proto)

			greedy := server.newClient(t)
			for range tc.maxPerPeer {
				server.openStream(t, greedy)
				server.requireEntered(t)
			}
			server.requireReset(t, greedy)

			server.openStream(t, server.newClient(t))
			server.requireEntered(t)
		})
	}
}

// limitsTestServer runs resourceLimits and holds every stream of proto open
// until the client closes it.
type limitsTestServer struct {
	host.Host
	proto   libp2pProtocol.ID
	entered chan struct{}
}

func newLimitsTestServer(t *testing.T, proto libp2pProtocol.ID) *limitsTestServer {
	t.Helper()
	mgr, err := rcmgr.NewResourceManager(rcmgr.NewFixedLimiter(resourceLimits()))
	require.NoError(t, err)

	s := &limitsTestServer{
		Host:    newLimitsTestHost(t, libp2p.ResourceManager(mgr)),
		proto:   proto,
		entered: make(chan struct{}, maxInboundStatusStreams+1),
	}
	s.SetStreamHandler(proto, func(stream network.Stream) {
		s.entered <- struct{}{}
		_, _ = io.Copy(io.Discard, stream)
		_ = stream.Close()
	})

	return s
}

func (s *limitsTestServer) newClient(t *testing.T) host.Host {
	t.Helper()
	client := newLimitsTestHost(t)
	require.NoError(t, client.Connect(t.Context(), peer.AddrInfo{ID: s.ID(), Addrs: s.Addrs()}))

	return client
}

// openStream opens a stream of s.proto. Negotiation is lazy once the protocol
// is known: the first write sends it to the server.
func (s *limitsTestServer) openStream(t *testing.T, client host.Host) network.Stream {
	t.Helper()
	stream, err := client.NewStream(t.Context(), s.ID(), s.proto)
	require.NoError(t, err)
	_, err = stream.Write([]byte("{"))
	require.NoError(t, err)

	return stream
}

func (s *limitsTestServer) requireEntered(t *testing.T) {
	t.Helper()
	select {
	case <-s.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the handler did not get the stream")
	}
}

// requireReset opens a stream that must be reset by the resource manager,
// without reaching the handler.
func (s *limitsTestServer) requireReset(t *testing.T, client host.Host) {
	t.Helper()
	stream := s.openStream(t, client)
	require.NoError(t, stream.SetReadDeadline(time.Now().Add(5*time.Second)))
	_, err := stream.Read(make([]byte, 1))
	streamErr, ok := errors.AsType[*network.StreamError](err)
	require.True(t, ok, "want a stream reset, got %v", err)
	require.Equal(t, network.StreamResourceLimitExceeded, streamErr.ErrorCode)
	require.Empty(t, s.entered, "the handler must not see a stream over the limit")
}

func newLimitsTestHost(tb testing.TB, opts ...libp2p.Option) host.Host {
	tb.Helper()
	opts = append(opts, libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"), libp2p.DisableRelay())
	h, err := libp2p.New(opts...)
	require.NoError(tb, err)
	tb.Cleanup(func() { _ = h.Close() })

	return h
}
