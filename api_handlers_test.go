package awl

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/p2p/protocol/holepunch"
	"github.com/multiformats/go-multiaddr"
	"github.com/stretchr/testify/assert"

	"github.com/anywherelan/awl/api"
	"github.com/anywherelan/awl/config"
	"github.com/anywherelan/awl/entity"
)

func TestExportServerConfiguration(t *testing.T) {
	ts := NewTestSuite(t)

	peer1 := ts.NewTestPeer(false)

	resp, err := http.Get(fmt.Sprintf("http://%s%s", peer1.app.Api.Address(), api.ExportServerConfigPath))
	ts.NoError(err)
	defer resp.Body.Close()

	ts.Equal(http.StatusOK, resp.StatusCode)
	ts.Contains(resp.Header.Get("Content-Type"), "application/json")

	var cfg config.Config
	err = json.NewDecoder(resp.Body).Decode(&cfg)
	ts.NoError(err)
	ts.Equal(peer1.PeerID(), cfg.P2pNode.PeerID)
}

func TestUpdateMySettings(t *testing.T) {
	ts := NewTestSuite(t)

	peer1 := ts.NewTestPeer(false)

	// Trimmed, as a peer would trim it on receive
	err := peer1.api.UpdateMySettings(" new-test-name ")
	ts.NoError(err)

	info, err := peer1.api.PeerInfo()
	ts.NoError(err)
	ts.Equal("new-test-name", info.Name)

	// A character that turns the text around, so that the name reads as another one
	err = peer1.api.UpdateMySettings("\u202Egnp.exe")
	ts.ErrorContains(err, "status code: 400")
	ts.ErrorContains(err, "no_control_chars")
}

func TestGetP2pDebugInfo(t *testing.T) {
	ts := NewTestSuite(t)

	peer1 := ts.NewTestPeer(false)

	start := time.Now()
	debugInfo, err := peer1.api.P2pDebugInfo()
	ts.NoError(err)
	ts.NotEmpty(debugInfo.General.Version)
	ts.NotEmpty(debugInfo.General.Uptime)
	ts.WithinRange(debugInfo.General.CapturedAt, start, time.Now())
	ts.Equal(runtime.GOOS, debugInfo.General.OS)
	ts.Equal(runtime.GOARCH, debugInfo.General.Arch)
	ts.Equal(runtime.Version(), debugInfo.General.GoVersion)
	ts.Equal("awl", debugInfo.General.AppType)
	ts.GreaterOrEqual(debugInfo.Connections.ConnectedPeersCount, 0)
	ts.GreaterOrEqual(debugInfo.Connections.OpenConnectionsCount, 0)
	ts.GreaterOrEqual(debugInfo.Connections.OpenStreamsCount, int64(0))
	ts.NotEmpty(debugInfo.DHT.Reachability)
	ts.Equal([]string{"/ip4/127.0.0.1/tcp/0", "/ip4/127.0.0.1/udp/0/quic-v1"}, debugInfo.DHT.RequestedListenAddresses)
	host := peer1.app.P2p.Host()
	bound := host.Network().ListenAddresses()
	ts.Len(debugInfo.DHT.BoundListenAddresses, len(bound))
	for _, addr := range bound {
		ts.Contains(debugInfo.DHT.BoundListenAddresses, addr.String())
	}
	announced := host.Addrs()
	ts.Len(debugInfo.DHT.ListenAddress, len(announced))
	for _, addr := range announced {
		ts.Contains(debugInfo.DHT.ListenAddress, addr.String())
	}
	ts.NotContains(string(peer1.app.LogBuffer.Bytes()), "No QUIC listener opened")
}

func TestGetP2pDebugInfo_UDPPortInUse(t *testing.T) {
	ts := NewTestSuite(t)
	udp, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	ts.NoError(err)
	defer udp.Close()

	// libp2p still starts when only the TCP listener can open.
	quic := fmt.Sprintf("/ip4/127.0.0.1/udp/%d/quic-v1", udp.LocalAddr().(*net.UDPAddr).Port)
	peer1 := ts.newTestPeerWithConfig(false, []multiaddr.Multiaddr{
		multiaddr.StringCast("/ip4/127.0.0.1/tcp/0"),
		multiaddr.StringCast(quic),
	}, nil, nil, nil)
	info, err := peer1.api.P2pDebugInfo()
	ts.NoError(err)
	ts.Contains(info.DHT.RequestedListenAddresses, quic)
	ts.NotContains(info.DHT.BoundListenAddresses, quic)
	ts.Equal(1, strings.Count(string(peer1.app.LogBuffer.Bytes()), "No QUIC listener opened"))
}

func TestGetP2pDebugInfo_HolePunch(t *testing.T) {
	ts := NewTestSuite(t)
	node := ts.NewTestPeer(true)
	id := ts.bootstrapAddrs[0].ID
	tracer := node.app.P2p.HolePunchTracer()
	event := &holepunch.Event{Remote: id, Timestamp: time.Now().UnixNano(), Evt: &holepunch.DirectDialEvt{Success: true}}
	tracer.Trace(event)
	snapshot := node.app.P2p.PeerDiagnostics(id).LastHolePunch
	ts.Nil(snapshot, "a bootstrap peer alone is not a friend")
	node.app.Conf.UpsertPeer(config.KnownPeer{PeerID: id.String()})
	for i, tc := range []struct {
		event  any
		result string
	}{
		{&holepunch.DirectDialEvt{Success: true}, "direct_dial_success"},
		{&holepunch.DirectDialEvt{Error: "timeout"}, "direct_dial_failed"},
		{&holepunch.ProtocolErrorEvt{Error: "protocol not supported"}, "protocol_error"},
		{&holepunch.EndHolePunchEvt{Error: "timeout"}, "failed"},
		{&holepunch.StartHolePunchEvt{}, "failed"}, // no result yet
		{&holepunch.EndHolePunchEvt{Success: true, EllapsedTime: time.Second}, "success"},
	} {
		event.Timestamp += int64(i + 1)
		event.Evt = tc.event
		tracer.Trace(event)
		info := node.app.P2p.PeerDiagnostics(id).LastHolePunch
		ts.NotNil(info)
		ts.Equal(tc.result, info.Result)
		if tc.result == "protocol_error" {
			ts.Nil(info.Duration)
			ts.Equal("protocol not supported", info.Error)
		}
	}
	snapshot = node.app.P2p.PeerDiagnostics(id).LastHolePunch
	ts.NotNil(snapshot)
	ts.NotNil(snapshot.Duration)
	*snapshot.Duration = 0 // must not affect the next export
	debugInfo, err := node.api.P2pDebugInfo()
	ts.NoError(err)
	last := debugInfo.KnownPeers[0].LastHolePunch
	ts.NotNil(last)
	ts.Equal("success", last.Result)
	ts.Empty(last.Error)
	ts.Equal(time.Second, time.Duration(*last.Duration))
	ts.Equal(event.Timestamp, last.At.UnixNano())
	ts.NotContains(rawAPIResponse(t, node, api.GetKnownPeersPath), `"LastHolePunch"`)
	ts.NoError(node.api.RemovePeer(id.String()))
	tracer.Trace(event)
	snapshot = node.app.P2p.PeerDiagnostics(id).LastHolePunch
	ts.Nil(snapshot)
}

func TestGetKnownPeers_Reconnect(t *testing.T) {
	ts := NewTestSuite(t)
	peer1 := ts.NewTestPeerWithConfig(func(c *config.Config) {
		c.P2pNode.ReconnectionIntervalSec = 1
	})

	// A peer we have just invited and that is nowhere to be found
	_, pubKey, err := crypto.GenerateEd25519Key(rand.Reader)
	ts.NoError(err)
	offlineID, err := peer.IDFromPublicKey(pubKey)
	ts.NoError(err)
	peer1.app.Conf.UpsertPeer(config.KnownPeer{PeerID: offlineID.String(), CreatedAt: time.Now()})

	var offline entity.KnownPeersResponse
	ts.Eventually(func() bool {
		knownPeers, err := peer1.api.KnownPeers()
		ts.NoError(err)
		ts.Len(knownPeers, 1)
		offline = knownPeers[0]
		return offline.Reconnect != nil
	}, 15*time.Second, 100*time.Millisecond)
	ts.GreaterOrEqual(offline.Reconnect.Failures, 1)
	ts.NotEmpty(offline.Reconnect.LastError)
	ts.True(offline.Reconnect.Eager)
	// Nobody has told us where to look for it
	ts.Empty(offline.PeerstoreAddrs)

	// The first reconnect can run while a bootstrap peer is still dialing.
	ts.EventuallyWithT(func(c *assert.CollectT) {
		info, err := peer1.api.P2pDebugInfo()
		if !assert.NoError(c, err) || !assert.Len(c, info.KnownPeers, 1) {
			return
		}
		assert.NotNil(c, info.KnownPeers[0].Reconnect)
		assert.NotEmpty(c, info.KnownPeers[0].ConnectionHistory)
		for _, boot := range ts.bootstrapAddrs {
			assert.NotEmpty(c, info.DHT.BootstrapPeers[boot.ID.String()].ConnectionHistory, "bootstrap peer %s", boot.ID)
		}
	}, 10*time.Second, 100*time.Millisecond)

	// The UI polls get_known. Only the debug export includes history.
	ts.Contains(rawAPIResponse(t, peer1, api.GetP2pDebugInfoPath), `"ConnectionHistory"`)
	ts.NotContains(rawAPIResponse(t, peer1, api.GetKnownPeersPath), `"ConnectionHistory"`)

	ts.NoError(peer1.api.RemovePeer(offlineID.String()))
	ts.Empty(peer1.app.P2p.PeerDiagnostics(offlineID).History)
	// A delayed dial to a removed peer must not recreate its history.
	_ = peer1.app.P2p.ConnectPeer(t.Context(), offlineID)
	ts.Empty(peer1.app.P2p.PeerDiagnostics(offlineID).History)
}

func rawAPIResponse(t *testing.T, node TestPeer, path string) string {
	t.Helper()
	resp, err := http.Get("http://" + node.app.Api.Address() + path)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s: status %d, error %v", path, resp.StatusCode, err)
	}
	return string(body)
}

func TestGetKnownPeers_PeerstoreAddrs(t *testing.T) {
	ts := NewTestSuite(t)
	peer1 := ts.NewTestPeer(false)
	peer2 := ts.NewTestPeer(false)
	ts.makeFriends(peer1, peer2)

	knownPeers, err := peer1.api.KnownPeers()
	ts.NoError(err)
	ts.Len(knownPeers, 1)
	ts.True(knownPeers[0].Connected)
	ts.Nil(knownPeers[0].Reconnect)
	for _, addr := range peer2.app.P2p.AnnouncedAs() {
		ts.Contains(knownPeers[0].PeerstoreAddrs, addr.String())
	}
}

func TestGetP2pDebugInfo_StatusExchange(t *testing.T) {
	ts := NewTestSuite(t)
	a, b := ts.NewTestPeer(true), ts.NewTestPeer(true)
	id := b.app.P2p.PeerID()
	ts.NoError(a.app.P2p.Host().Connect(t.Context(), peer.AddrInfo{ID: id, Addrs: b.app.P2p.AnnouncedAs()}))
	known := config.KnownPeer{PeerID: b.PeerID(), Confirmed: true}
	a.app.Conf.UpsertPeer(known)
	// B does not know A yet, so the exchange cannot complete.
	start := time.Now()
	ts.Error(a.app.AuthStatus.ExchangeNewStatusInfo(t.Context(), id, known))
	info, err := a.api.P2pDebugInfo()
	ts.NoError(err)
	ts.Nil(info.KnownPeers[0].LastStatusExchangeSuccessAt)
	ts.NotEmpty(info.KnownPeers[0].LastStatusExchangeError)
	ts.NotNil(info.KnownPeers[0].LastStatusExchangeErrorAt)
	ts.WithinRange(*info.KnownPeers[0].LastStatusExchangeErrorAt, start, time.Now())
	ts.NotContains(rawAPIResponse(t, a, api.GetKnownPeersPath), "LastStatusExchange")

	b.app.Conf.UpsertPeer(config.KnownPeer{PeerID: a.PeerID(), Confirmed: true})
	ts.NoError(a.app.AuthStatus.ExchangeNewStatusInfo(t.Context(), id, known))
	info, err = a.api.P2pDebugInfo()
	ts.NoError(err)
	ts.NotNil(info.KnownPeers[0].LastStatusExchangeSuccessAt)
	ts.Empty(info.KnownPeers[0].LastStatusExchangeError)
	ts.Nil(info.KnownPeers[0].LastStatusExchangeErrorAt)
	raw := rawAPIResponse(t, a, api.GetP2pDebugInfoPath)
	ts.Contains(raw, `"LastStatusExchangeSuccessAt"`)
	ts.NotContains(raw, "LastStatusExchangeError")
	ts.NotContains(rawAPIResponse(t, a, api.GetKnownPeersPath), "LastStatusExchange")
	ts.NoError(a.api.RemovePeer(b.PeerID()))
	ts.NotZero(a.app.AuthStatus.LastStatusExchange(id).LastSuccessAt)
	info, err = a.api.P2pDebugInfo()
	ts.NoError(err)
	ts.Empty(info.KnownPeers)
}

func TestGetDebugLog(t *testing.T) {
	ts := NewTestSuite(t)

	peer1 := ts.NewTestPeer(false)

	// Generate some log entries via API calls
	for range 5 {
		_, _ = peer1.api.PeerInfo()
	}

	allLogs, err := peer1.api.ApplicationLog(0, false)
	ts.NoError(err)
	ts.NotEmpty(allLogs)

	// Request last 1 line
	oneLog, err := peer1.api.ApplicationLog(1, false)
	ts.NoError(err)
	ts.NotEmpty(oneLog)
	lines := strings.Split(strings.TrimRight(oneLog, "\n"), "\n")
	ts.Len(lines, 1)

	// Request first 1 line
	firstLog, err := peer1.api.ApplicationLog(1, true)
	ts.NoError(err)
	ts.NotEmpty(firstLog)
	firstLines := strings.Split(strings.TrimRight(firstLog, "\n"), "\n")
	ts.Len(firstLines, 1)
}

func TestSendFriendRequest_ErrorCases(t *testing.T) {
	ts := NewTestSuite(t)

	peer1 := ts.NewTestPeer(false)

	t.Run("SelfAdd", func(t *testing.T) {
		err := peer1.api.SendFriendRequest(entity.FriendRequest{PeerID: peer1.PeerID(), Alias: "self"})
		ts.Error(err)
		ts.ErrorContains(err, "You can't add yourself")
	})

	t.Run("InvalidPeerID", func(t *testing.T) {
		err := peer1.api.SendFriendRequest(entity.FriendRequest{PeerID: "not-a-valid-peer-id", Alias: "alias"})
		ts.Error(err)
		ts.ErrorContains(err, "Invalid hex-encoded multihash")
	})

	t.Run("DirectionOverrideInAlias", func(t *testing.T) {
		peer2 := ts.NewTestPeer(false)
		err := peer1.api.SendFriendRequest(entity.FriendRequest{PeerID: peer2.PeerID(), Alias: "\u202Egnp.exe"})
		ts.ErrorContains(err, "status code: 400")
		ts.ErrorContains(err, "no_control_chars")
	})
}

func TestAcceptFriend_ErrorCases(t *testing.T) {
	ts := NewTestSuite(t)

	peer1 := ts.NewTestPeer(false)
	peer2 := ts.NewTestPeer(false)

	t.Run("NoPendingRequest", func(t *testing.T) {
		err := peer1.api.ReplyFriendRequest(entity.FriendRequestReply{PeerID: peer2.PeerID(), Alias: "peer_2"})
		ts.Error(err)
		ts.ErrorContains(err, "Peer did not send you friend request")
	})

	t.Run("SelfAdd", func(t *testing.T) {
		err := peer1.api.ReplyFriendRequest(entity.FriendRequestReply{PeerID: peer1.PeerID(), Alias: "self"})
		ts.Error(err)
		ts.ErrorContains(err, "You can't add yourself")
	})

	t.Run("InvalidPeerID", func(t *testing.T) {
		err := peer1.api.ReplyFriendRequest(entity.FriendRequestReply{PeerID: "bad-peer-id", Alias: "alias"})
		ts.Error(err)
		ts.ErrorContains(err, "Invalid hex-encoded multihash")
	})

	t.Run("AcceptWithoutAlias", func(t *testing.T) {
		err := peer1.api.ReplyFriendRequest(entity.FriendRequestReply{PeerID: peer2.PeerID()})
		ts.ErrorContains(err, "'Alias' failed on the 'required_if' tag")
	})

	t.Run("AcceptWithBlankAlias", func(t *testing.T) {
		err := peer1.api.ReplyFriendRequest(entity.FriendRequestReply{PeerID: peer2.PeerID(), Alias: "  "})
		ts.ErrorContains(err, "'Alias' failed on the 'trimmed_str_not_empty' tag")
	})

	t.Run("DeclineWithoutAlias", func(t *testing.T) {
		// Passes validation and gets as far as looking for the request.
		err := peer1.api.ReplyFriendRequest(entity.FriendRequestReply{PeerID: peer2.PeerID(), Decline: true})
		ts.ErrorContains(err, "Peer did not send you friend request")
	})
}

// TestInvitesAPI covers the invite link lifecycle through the API alone:
// creating a link, seeing it in the list and revoking it. Redeeming one takes
// two nodes and lives in application_test.go (TestAddPeerViaInviteLink and
// around it).
func TestInvitesAPI(t *testing.T) {
	ts := NewTestSuite(t)

	peer1 := ts.NewTestPeer(false)
	err := peer1.api.UpdateMySettings("alice")
	ts.NoError(err)

	invites, err := peer1.api.Invites()
	ts.NoError(err)
	ts.Len(invites, 0)

	created, err := peer1.api.CreateInvite(entity.CreateInviteRequest{
		Label:                "my laptop",
		Alias:                "laptop",
		AllowUsingAsExitNode: true,
		ExpiresInSeconds:     int64((24 * time.Hour).Seconds()),
	})
	ts.NoError(err)
	ts.Equal(1, created.MaxUses, "MaxUses defaults to single-use")
	ts.Equal(0, created.UsedCount)
	ts.Equal(entity.InviteStatusActive, created.Status)
	ts.True(created.AllowUsingAsExitNode)
	ts.False(created.Revoked)
	ts.WithinDuration(time.Now().Add(24*time.Hour), created.ExpiresAt, time.Minute)

	link, err := entity.ParseInviteLink(created.Link)
	ts.NoError(err)
	ts.Equal(peer1.PeerID(), link.PeerID)
	ts.Equal("alice", link.Name)
	ts.NotEmpty(link.Token)

	// The token only ever leaves through the link, never as a field of its own.
	withoutLink := *created
	withoutLink.Link = ""
	body, err := json.Marshal(withoutLink)
	ts.NoError(err)
	ts.NotContains(string(body), link.Token)

	invites, err = peer1.api.Invites()
	ts.NoError(err)
	ts.Len(invites, 1)
	ts.Equal(*created, invites[0])

	err = peer1.api.RevokeInvite(created.ID)
	ts.NoError(err)

	invites, err = peer1.api.Invites()
	ts.NoError(err)
	ts.Len(invites, 1)
	ts.True(invites[0].Revoked, "revoked invites stay in the list as history")
	ts.Equal(entity.InviteStatusRevoked, invites[0].Status)

	err = peer1.api.RevokeInvite("00000000")
	ts.Error(err)
	ts.ErrorContains(err, "invite not found")
}

func TestCreateInvite_ErrorCases(t *testing.T) {
	ts := NewTestSuite(t)

	peer1 := ts.NewTestPeer(false)

	t.Run("AliasWithMultiUse", func(t *testing.T) {
		_, err := peer1.api.CreateInvite(entity.CreateInviteRequest{MaxUses: 5, Alias: "laptop"})
		ts.Error(err)
		ts.ErrorContains(err, "alias can only be set for a single-use invite")
	})

	t.Run("TooManyUses", func(t *testing.T) {
		_, err := peer1.api.CreateInvite(entity.CreateInviteRequest{MaxUses: 1000})
		ts.Error(err)
	})

	t.Run("NegativeExpiry", func(t *testing.T) {
		_, err := peer1.api.CreateInvite(entity.CreateInviteRequest{ExpiresInSeconds: -1})
		ts.Error(err)
	})
}

func TestRemovePeer_PeerNotFound(t *testing.T) {
	ts := NewTestSuite(t)

	peer1 := ts.NewTestPeer(false)
	peer2 := ts.NewTestPeer(false)

	// peer2 is not a known peer of peer1
	err := peer1.api.RemovePeer(peer2.PeerID())
	ts.Error(err)
	ts.ErrorContains(err, "peer not found")
}

func TestUnblockPeer_ErrorCases(t *testing.T) {
	ts := NewTestSuite(t)

	peer1 := ts.NewTestPeer(false)
	peer2 := ts.NewTestPeer(false)

	t.Run("NotBlocked", func(t *testing.T) {
		// peer2 is not blocked by peer1
		err := peer1.api.UnblockPeer(peer2.PeerID())
		ts.EqualError(err, "status code: 404, error: peer is not blocked")
	})

	t.Run("InvalidPeerID", func(t *testing.T) {
		err := peer1.api.UnblockPeer("not-a-valid-peer-id")
		ts.Error(err)
		ts.ErrorContains(err, "Invalid hex-encoded multihash")
	})
}

func TestUpdatePeerSettings_ErrorCases(t *testing.T) {
	ts := NewTestSuite(t)

	peer1 := ts.NewTestPeer(false)
	peer2 := ts.NewTestPeer(false)

	t.Run("PeerNotFound", func(t *testing.T) {
		err := peer1.api.UpdatePeerSettings(entity.UpdatePeerSettingsRequest{
			PeerID:     peer2.PeerID(),
			Alias:      "peer_2",
			DomainName: "peer2.awl",
			IPAddr:     "10.66.0.2",
		})
		ts.Error(err)
		ts.ErrorContains(err, "peer not found")
	})

	t.Run("InvalidDomainName", func(t *testing.T) {
		ts.makeFriends(peer1, peer2)

		peer2Config, err := peer1.api.KnownPeerConfig(peer2.PeerID())
		ts.NoError(err)

		err = peer1.api.UpdatePeerSettings(entity.UpdatePeerSettingsRequest{
			PeerID:     peer2.PeerID(),
			Alias:      peer2Config.Alias,
			DomainName: "invalid domain!",
			IPAddr:     peer2Config.IPAddr,
		})
		ts.Error(err)
		ts.ErrorContains(err, "invalid domain name")
	})

	t.Run("DomainName", func(t *testing.T) {
		peer3 := ts.NewTestPeer(false)
		ts.makeFriendsWithAliases(peer1, peer3, "peer_3", "peer_1")
		peer3Config, err := peer1.api.KnownPeerConfig(peer3.PeerID())
		ts.NoError(err)

		peer2Config, err := peer1.api.KnownPeerConfig(peer2.PeerID())
		ts.NoError(err)
		update := func(domain string) error {
			return peer1.api.UpdatePeerSettings(entity.UpdatePeerSettingsRequest{
				PeerID:     peer2.PeerID(),
				Alias:      peer2Config.Alias,
				DomainName: domain,
				IPAddr:     peer2Config.IPAddr,
			})
		}

		// Not normalized: the API takes a domain name as it is stored
		for _, domain := range []string{"Laptop", "НОУТБУК", "-laptop", "laptop..home", "xn--90asheufc"} {
			ts.ErrorContains(update(domain), "invalid domain name", domain)
		}
		for _, domain := range []string{peer3Config.DomainName, strings.ToLower(peer3.PeerID()), config.AdminHttpServerDomainName} {
			ts.ErrorContains(update(domain), api.ErrorPeerDomainNameIsNotUniq, domain)
		}

		for _, domain := range []string{"ноутбук", "my_laptop", "laptop.home"} {
			ts.NoError(update(domain), domain)
			peer2Config, err = peer1.api.KnownPeerConfig(peer2.PeerID())
			ts.NoError(err)
			ts.Equal(domain, peer2Config.DomainName)
		}
	})
}
