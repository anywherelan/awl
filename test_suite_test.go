package awl

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	ds "github.com/ipfs/go-datastore"
	dssync "github.com/ipfs/go-datastore/sync"
	"github.com/ipfs/go-log/v2"
	"github.com/libp2p/go-libp2p"
	dht "github.com/libp2p/go-libp2p-kad-dht"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/p2p/host/eventbus"
	"github.com/libp2p/go-libp2p/p2p/host/peerstore/pstoremem"
	rcmgr "github.com/libp2p/go-libp2p/p2p/host/resource-manager"
	"github.com/libp2p/go-libp2p/x/simlibp2p"
	"github.com/marcopolo/simnet"
	"github.com/multiformats/go-multiaddr"
	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"
	"go.uber.org/zap/zapcore"
	"golang.zx2c4.com/wireguard/tun"

	"github.com/anywherelan/awl/api/apiclient"
	"github.com/anywherelan/awl/config"
	"github.com/anywherelan/awl/entity"
	"github.com/anywherelan/awl/p2p"
	"github.com/anywherelan/awl/vpn"
)

const TestTUNBatchSize = 100

type TestSuite struct {
	*require.Assertions

	t                 testing.TB
	isSimnet          bool
	bootstrapAddrs    []peer.AddrInfo
	bootstrapAddrsStr []string
}

func NewTestSuite(t testing.TB) *TestSuite {
	// Snapshot goroutine state before anything starts. Because t.Cleanup is LIFO,
	// registering here means this check runs last — after all peers and bootstrap
	// nodes have been closed — so it reliably detects goroutine leaks.
	//
	// libp2p.NATPortMap() spawns a short-lived UPnP SSDP discovery goroutine
	// (koron/go-ssdp.Search) with a 5-second timeout. It exits on its own and
	// is not a real leak, so we filter it out.
	ignoreCurrent := goleak.IgnoreCurrent()
	t.Cleanup(func() {
		goleak.VerifyNone(t, ignoreCurrent,
			// UPnP/NAT discovery (Linux): spawned by libp2p.NATPortMap(), self-terminates
			// after its timeout (~5s). koron/go-ssdp#6 (closed invalid) rejected adding
			// context.Context to Search(), so there is no way to cancel it earlier.
			goleak.IgnoreAnyFunction("github.com/koron/go-ssdp.Search"),
			// NAT-PMP discovery (macOS/Windows): also spawned by libp2p.NATPortMap(),
			// blocks on a UDP read waiting for a router response until its ~10s timeout.
			// jackpal/go-nat-pmp has no context/cancellation support and no upstream
			// issue tracking this.
			goleak.IgnoreAnyFunction("github.com/jackpal/go-nat-pmp.(*Client).GetExternalAddress"),
			// go-flow-metrics sweeper: package-level singleton started lazily by
			// libp2p bandwidth tracking; intentionally lives for the process lifetime.
			// No upstream issue exists for making it stoppable (the closest is
			// libp2p/go-flow-metrics#23 which asks for a customizable sweeper but
			// does not address stopping it).
			goleak.IgnoreAnyFunction("github.com/libp2p/go-flow-metrics.(*sweeper).runActive"),
		)
	})

	ts := &TestSuite{t: t, Assertions: require.New(t)}
	ts.initBootstrapNode()
	ts.initBootstrapNode()

	return ts
}

func NewSimnetTestSuite(t testing.TB) *TestSuite {
	ts := &TestSuite{t: t, Assertions: require.New(t), isSimnet: true}

	return ts
}

type TestPeer struct {
	app *Application
	api *apiclient.Client
	tun *TestTUN
}

func (tp TestPeer) Close() {
	tp.app.Close()
}

func (tp TestPeer) PeerID() string {
	return tp.app.Conf.P2pNode.PeerID
}

func (ts *TestSuite) NewTestPeer(disableLogging bool) TestPeer {
	listenAddrs := []multiaddr.Multiaddr{
		multiaddr.StringCast("/ip4/127.0.0.1/tcp/0"),
		multiaddr.StringCast("/ip4/127.0.0.1/udp/0/quic-v1"),
	}
	return ts.newTestPeerWithConfig(disableLogging, listenAddrs, nil, nil, nil)
}

type ConfigModifier func(*config.Config)

func (ts *TestSuite) NewTestPeerWithConfig(configModifier ConfigModifier) TestPeer {
	listenAddrs := []multiaddr.Multiaddr{
		multiaddr.StringCast("/ip4/127.0.0.1/tcp/0"),
		multiaddr.StringCast("/ip4/127.0.0.1/udp/0/quic-v1"),
	}
	return ts.newTestPeerWithConfig(true, listenAddrs, nil, configModifier, nil)
}

// AppModifier is a test hook for tweaking the Application before Init runs
// (e.g. replacing the NetManager double or libp2p options).
type AppModifier func(*Application)

func (ts *TestSuite) NewTestPeerWithAppConfig(configModifier ConfigModifier, appModifier AppModifier) TestPeer {
	listenAddrs := []multiaddr.Multiaddr{
		multiaddr.StringCast("/ip4/127.0.0.1/tcp/0"),
		multiaddr.StringCast("/ip4/127.0.0.1/udp/0/quic-v1"),
	}
	return ts.newTestPeerWithConfig(true, listenAddrs, nil, configModifier, appModifier)
}

// SOCKS5PeerConfig configures SOCKS5 settings for test peers
type SOCKS5PeerConfig struct {
	ListenerEnabled bool
	ProxyingEnabled bool
}

func (ts *TestSuite) newTestPeerWithSOCKS5(disableLogging bool, listenAddrs []multiaddr.Multiaddr, extraLibp2pOpts []libp2p.Option, socks5Conf *SOCKS5PeerConfig) TestPeer {
	return ts.newTestPeerWithConfig(disableLogging, listenAddrs, extraLibp2pOpts, func(c *config.Config) {
		if socks5Conf != nil {
			c.SOCKS5 = config.SOCKS5Config{
				ListenerEnabled: socks5Conf.ListenerEnabled,
				ProxyingEnabled: socks5Conf.ProxyingEnabled,
				ListenAddress:   "127.0.0.1:0",
				UsingPeerID:     "",
			}
		}
	}, nil)
}

func (ts *TestSuite) newTestPeerWithConfig(disableLogging bool, listenAddrs []multiaddr.Multiaddr, extraLibp2pOpts []libp2p.Option, configModifier ConfigModifier, appModifier AppModifier) TestPeer {
	tp, err := ts.buildTestPeer(disableLogging, listenAddrs, extraLibp2pOpts, configModifier, appModifier, nil)
	ts.NoError(err)
	return tp
}

// NewTestPeerExpectingInitError builds a peer with the same defaults as
// NewTestPeerWithAppConfig but does NOT assert that Init succeeded — it
// returns the Init error to the caller. The Application is registered for
// cleanup either way, so callers do not need to call Close themselves.
//
// Use this when a test needs to exercise the failure path of Application.Init
// (e.g. a malformed config that must propagate, not be silently fixed).
func (ts *TestSuite) NewTestPeerExpectingInitError(configModifier ConfigModifier, appModifier AppModifier) (TestPeer, error) {
	listenAddrs := []multiaddr.Multiaddr{
		multiaddr.StringCast("/ip4/127.0.0.1/tcp/0"),
		multiaddr.StringCast("/ip4/127.0.0.1/udp/0/quic-v1"),
	}
	return ts.buildTestPeer(true, listenAddrs, nil, configModifier, appModifier, nil)
}

func (ts *TestSuite) buildTestPeer(disableLogging bool, listenAddrs []multiaddr.Multiaddr, extraLibp2pOpts []libp2p.Option, configModifier ConfigModifier, appModifier AppModifier, testTUN *TestTUN) (TestPeer, error) {
	tempDir := ts.t.TempDir()
	ts.t.Setenv(config.AppDataDirEnvKey, tempDir)
	tempConf := config.NewConfig(config.AppTypeAwl, eventbus.NewBus())
	if disableLogging {
		tempConf.LoggerLevel = "fatal"
		log.SetAllLoggers(log.LevelFatal)
	}
	tempConf.Close()

	app := New()
	app.AllowEmptyBootstrapPeers = ts.isSimnet
	// Bookkeeping-only NetManager: no OS state is touched (see testNetManager).
	app.NetManager = &testNetManager{}
	app.ExtraLibp2pOpts = extraLibp2pOpts

	app.SetupLoggerAndConfig(config.AppTypeAwl)
	if disableLogging {
		log.SetupLogging(zapcore.NewNopCore(), func(string) zapcore.Level {
			return zapcore.FatalLevel
		})
	}
	app.Conf.HttpListenAddress = "127.0.0.1:0"
	app.Conf.HttpListenOnAdminHost = false
	app.Conf.SetListenAddresses(listenAddrs)
	app.Conf.P2pNode.BootstrapPeers = ts.bootstrapAddrsStr
	t := true
	app.Conf.P2pNode.IgnoreDefaultBootstrapPeers = &t
	app.Conf.P2pNode.ParallelSendingStreamsCount = 1
	app.Conf.P2pNode.UseDedicatedConnForEachStream = false

	if ts.isSimnet {
		app.Conf.SOCKS5 = config.SOCKS5Config{
			ListenerEnabled: false,
			ProxyingEnabled: false,
		}
	} else {
		app.Conf.SOCKS5 = config.SOCKS5Config{
			ListenerEnabled: true,
			ProxyingEnabled: true,
			ListenAddress:   "127.0.0.1:0",
			UsingPeerID:     "",
		}
	}

	app.Conf.DNS.DisableDNS = true

	if configModifier != nil {
		configModifier(app.Conf)
	}

	if appModifier != nil {
		appModifier(app)
	}

	if testTUN == nil {
		testTUN = NewTestTUN()
	}
	initErr := app.Init(context.Background(), testTUN.TUN())

	tp := TestPeer{
		app: app,
		tun: testTUN,
	}
	if initErr == nil {
		tp.api = apiclient.NewWithAuth(app.Api.Address(), app.Conf.HttpBasicAuth.Username, app.Conf.HttpBasicAuth.Password)
	}

	ts.t.Cleanup(func() {
		tp.Close()
	})

	return tp, initErr
}

// TODO: rewrite bootstrap node using newTestPeer
func (ts *TestSuite) initBootstrapNode() {
	peerstore, err := pstoremem.NewPeerstore()
	ts.NoError(err)
	resourceLimitsConfig := rcmgr.InfiniteLimits
	mgr, err := rcmgr.NewResourceManager(rcmgr.NewFixedLimiter(resourceLimitsConfig))
	ts.NoError(err)

	hostConfig := p2p.HostConfig{
		PrivKeyBytes: nil,
		ListenAddrs: []multiaddr.Multiaddr{
			multiaddr.StringCast("/ip4/127.0.0.1/tcp/0"),
			multiaddr.StringCast("/ip4/127.0.0.1/udp/0/quic-v1"),
		},
		UserAgent:                config.UserAgent,
		BootstrapPeers:           ts.bootstrapAddrs,
		AllowEmptyBootstrapPeers: true,
		Libp2pOpts: []libp2p.Option{
			libp2p.DisableRelay(),
			libp2p.ForceReachabilityPublic(),
			libp2p.ResourceManager(mgr),
		},
		Peerstore:    peerstore,
		DHTDatastore: dssync.MutexWrap(ds.NewMapDatastore()),
		DHTOpts: []dht.Option{
			dht.Mode(dht.ModeServer),
		},
	}

	p2pSrv := p2p.NewP2p(context.Background())
	p2pHost, err := p2pSrv.InitHost(hostConfig)
	ts.NoError(err)
	p2pSrv.Bootstrap()

	peerInfo := peer.AddrInfo{ID: p2pHost.ID(), Addrs: p2pHost.Addrs()}
	ts.bootstrapAddrs = append(ts.bootstrapAddrs, peerInfo)
	addrs, err := peer.AddrInfoToP2pAddrs(&peerInfo)
	ts.NoError(err)
	for _, addr := range addrs {
		ts.bootstrapAddrsStr = append(ts.bootstrapAddrsStr, addr.String())
	}

	ts.t.Cleanup(func() {
		_ = p2pSrv.Close()
	})
}

func (ts *TestSuite) ensurePeersAvailableInDHT(peer1, peer2 TestPeer) {
	ts.Eventually(func() bool {
		_, err1 := peer1.app.P2p.FindPeer(context.Background(), peer2.app.P2p.PeerID())
		_, err2 := peer2.app.P2p.FindPeer(context.Background(), peer1.app.P2p.PeerID())

		return err1 == nil && err2 == nil
	}, 20*time.Second, 100*time.Millisecond)
}

func (ts *TestSuite) fetchMetrics(peer TestPeer) string {
	metricsURL := fmt.Sprintf("http://%s/metrics", peer.app.Api.Address())
	resp, err := http.Get(metricsURL) //nolint:gosec
	ts.NoError(err)
	defer resp.Body.Close()

	ts.Equal(http.StatusOK, resp.StatusCode)

	body, err := io.ReadAll(resp.Body)
	ts.NoError(err)

	return string(body)
}

func (ts *TestSuite) makeFriends(peer1, peer2 TestPeer) {
	ts.makeFriendsWithAliases(peer1, peer2, "peer_1", "peer_2")
}

// makeFriendsWithAliases is the same as makeFriends but lets the caller pick
// the per-side aliases. Tests that wire up more than two peers per Application
// need distinct aliases — awl rejects duplicate names.
func (ts *TestSuite) makeFriendsWithAliases(peer1, peer2 TestPeer, alias1, alias2 string) {
	ts.ensurePeersAvailableInDHT(peer1, peer2)
	ts.sendAndAcceptFriendRequest(peer1, peer2, alias1, alias2)
}

func (ts *TestSuite) makeFriendsSimnet(peer1, peer2 TestPeer) {
	// Direct connection in simlibp2p/simnet
	// Can't use DHT here because we don't have bootstrap peers

	p2Info := peer.AddrInfo{
		ID:    peer2.app.P2p.PeerID(),
		Addrs: peer2.app.P2p.Host().Addrs(),
	}
	ctx, cancel := context.WithTimeout(peer1.app.Ctx(), 5*time.Second)
	defer cancel()
	err := peer1.app.P2p.Host().Connect(ctx, p2Info)
	ts.NoError(err)

	ts.sendAndAcceptFriendRequest(peer1, peer2, "peer_1", "peer_2")
}

// NewSimnetPeerPair creates two peers connected over a simulated network with configurable
// latency and bandwidth. Both peers are made friends automatically.
func (ts *TestSuite) NewSimnetPeerPair(latency time.Duration, bandwidthBps int, socks5Conf1, socks5Conf2 *SOCKS5PeerConfig) (TestPeer, TestPeer) {
	simNet := &simnet.Simnet{}
	simNet.LatencyFunc = simnet.StaticLatency(latency)
	simNet.Start()

	ts.t.Cleanup(simNet.Close)

	linkSettings := simnet.NodeBiDiLinkSettings{
		Downlink: simnet.LinkSettings{BitsPerSecond: bandwidthBps},
		Uplink:   simnet.LinkSettings{BitsPerSecond: bandwidthBps},
	}

	extraLibp2pOpts := []libp2p.Option{
		simlibp2p.QUICSimnet(simNet, linkSettings),
	}

	listenAddrs1 := []multiaddr.Multiaddr{
		multiaddr.StringCast("/ip4/1.2.3.1/udp/1234/quic-v1"),
	}
	peer1 := ts.newTestPeerWithSOCKS5(true, listenAddrs1, extraLibp2pOpts, socks5Conf1)

	listenAddrs2 := []multiaddr.Multiaddr{
		multiaddr.StringCast("/ip4/1.2.3.2/udp/1234/quic-v1"),
	}
	peer2 := ts.newTestPeerWithSOCKS5(true, listenAddrs2, extraLibp2pOpts, socks5Conf2)

	ts.makeFriendsSimnet(peer1, peer2)

	return peer1, peer2
}

// sendAndAcceptFriendRequest drives the auth handshake from peer1's side.
// alias1 is how peer2 will know peer1 (set in the reply); alias2 is how peer1
// will know peer2 (set in the outbound friend request).
func (ts *TestSuite) sendAndAcceptFriendRequest(peer1, peer2 TestPeer, alias1, alias2 string) {
	err := peer1.api.SendFriendRequest(entity.FriendRequest{PeerID: peer2.PeerID(), Alias: alias2})
	ts.NoError(err)

	var authRequests []entity.AuthRequest
	ts.Eventually(func() bool {
		authRequests, err = peer2.api.AuthRequests()
		ts.NoError(err)
		return len(authRequests) == 1
	}, 15*time.Second, 50*time.Millisecond)
	err = peer2.api.ReplyFriendRequest(entity.FriendRequestReply{PeerID: authRequests[0].PeerID, Alias: alias1})
	ts.NoError(err)

	ts.Eventually(func() bool {
		knownPeer, exists := peer1.app.Conf.GetPeer(peer2.PeerID())
		return exists && knownPeer.Confirmed
	}, time.Second, 20*time.Millisecond)

	ts.Len(peer2.app.AuthStatus.GetIngoingAuthRequests(), 0)
	knownPeer, exists := peer2.app.Conf.GetPeer(peer1.PeerID())
	ts.True(exists)
	ts.True(knownPeer.Confirmed)

	// Each side gets the address of the other with the status exchange, which
	// may finish on peer2 a bit later.
	ts.Eventually(func() bool {
		p2, _ := peer1.app.Conf.GetPeer(peer2.PeerID())
		p1, _ := peer2.app.Conf.GetPeer(peer1.PeerID())
		return p2.IPAddr != "" && p1.IPAddr != ""
	}, 5*time.Second, 20*time.Millisecond)
}

type TestTUN struct {
	Outbound    chan [][]byte
	outboundBuf [][]byte

	// mu protects referenceInboundPacketLen and inboundPackets from concurrent access
	// between test setup goroutines and backgroundInboundHandler goroutines calling Write().
	mu                        sync.Mutex
	referenceInboundPacketLen int
	inboundPackets            chan []byte

	inboundCount  int64
	outboundCount int64
	isClosed      atomic.Bool
	events        chan tun.Event
	tun           *testTun
}

// SetInboundCapture configures the TestTUN to capture inbound packets for content verification.
// It must be called before injecting packets that will trigger inbound writes.
func (c *TestTUN) SetInboundCapture(referenceLen int, ch chan []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.referenceInboundPacketLen = referenceLen
	c.inboundPackets = ch
}

// GetInboundPackets returns the channel set by SetInboundCapture.
func (c *TestTUN) GetInboundPackets() chan []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.inboundPackets
}

func NewTestTUN() *TestTUN {
	c := &TestTUN{
		Outbound: make(chan [][]byte),
		events:   make(chan tun.Event, 1),
		tun:      &testTun{},
	}
	c.events <- tun.EventUp

	c.tun.t = c

	return c
}

func (c *TestTUN) TUN() tun.Device {
	return c.tun
}

func (c *TestTUN) OutboundCount() int64 {
	return atomic.LoadInt64(&c.outboundCount)
}

func (c *TestTUN) InboundCount() int64 {
	return atomic.LoadInt64(&c.inboundCount)
}

func (c *TestTUN) ClearInboundCount() {
	atomic.StoreInt64(&c.inboundCount, 0)
}

type testTun struct {
	t *TestTUN
}

func (t *testTun) File() *os.File { return nil }

func (t *testTun) Read(bufs [][]byte, sizes []int, offset int) (n int, err error) {
	if t.t.isClosed.Load() {
		return 0, os.ErrClosed
	}
	if len(t.t.outboundBuf) == 0 {
		var ok bool
		t.t.outboundBuf, ok = <-t.t.Outbound
		if !ok {
			return 0, os.ErrClosed
		}
	}

	for i := range min(len(bufs), len(t.t.outboundBuf)) {
		outboundMsg := t.t.outboundBuf[i]
		copyN := copy(bufs[i][offset:], outboundMsg)
		sizes[i] = copyN
		n++
	}

	t.t.outboundBuf = t.t.outboundBuf[n:]
	atomic.AddInt64(&t.t.outboundCount, int64(n))

	return n, nil
}

func (t *testTun) Write(bufs [][]byte, offset int) (n int, err error) {
	if t.t.isClosed.Load() {
		return 0, os.ErrClosed
	}

	t.t.mu.Lock()
	refLen := t.t.referenceInboundPacketLen
	ch := t.t.inboundPackets
	t.t.mu.Unlock()

	for _, buf := range bufs {
		msg := buf[offset:]
		if refLen != 0 && len(msg) != refLen {
			return n, errors.New("packets length mismatch")
		}

		if ch != nil {
			packetCopy := make([]byte, len(msg))
			copy(packetCopy, msg)
			select {
			case ch <- packetCopy:
			default:
			}
		}

		atomic.AddInt64(&t.t.inboundCount, 1)
		n++
	}

	return n, nil
}

func (t *testTun) BatchSize() int {
	return TestTUNBatchSize
}

func (t *testTun) Flush() error             { return nil }
func (t *testTun) MTU() (int, error)        { return vpn.MaxInterfaceMTU, nil }
func (t *testTun) Name() (string, error)    { return "testTun", nil }
func (t *testTun) Events() <-chan tun.Event { return t.t.events }
func (t *testTun) Close() error {
	if t.t.isClosed.Swap(true) {
		return nil
	}
	close(t.t.Outbound)
	close(t.t.events)
	return nil
}

// socks5Addr returns the address the local SOCKS5 proxy of tp listens on, as
// the API reports it. Test peers listen on port 0, so the port is known only
// after the start.
func (ts *TestSuite) socks5Addr(tp TestPeer) string {
	info, err := tp.api.PeerInfo()
	ts.NoError(err)
	ts.NotEmpty(info.SOCKS5.ListenAddress, "socks5 proxy is off")
	return info.SOCKS5.ListenAddress
}

// ownIP returns the awl IPv4 address of p.
func ownIP(p TestPeer) string {
	return p.app.Conf.VPNPrefix().Addr().String()
}

// testPacketToPeer returns a packet from the address of from to its view of
// the address of to.
func testPacketToPeer(length int, from, to TestPeer) []byte {
	knownPeer, ok := from.app.Conf.GetPeer(to.PeerID())
	if !ok || knownPeer.IPAddr == "" {
		panic(fmt.Sprintf("peer %s has no address for %s", from.PeerID(), to.PeerID()))
	}
	return testPacketWithSrcDest(length, ownIP(from), knownPeer.IPAddr)
}

func buildPacketFromHex(length int, srcIP, destIP net.IP, hexStr string) []byte {
	data, err := hex.DecodeString(hexStr)
	if err != nil {
		panic(err)
	}

	packet := data
	if length > len(data) {
		packet = make([]byte, length)
		copy(packet, data)
		_, err = rand.Read(packet[len(data):])
		if err != nil {
			panic(err)
		}
	}

	vpnPacket := vpn.Packet{}
	_, err = vpnPacket.ReadFrom(bytes.NewReader(packet))
	if err != nil {
		panic(err)
	}
	vpnPacket.Parse()

	if srcIP != nil {
		copy(vpnPacket.Src, srcIP)
	}
	if destIP != nil {
		copy(vpnPacket.Dst, destIP)
	}

	vpnPacket.RecalculateChecksum()

	return vpnPacket.Packet
}

func testPacketWithSrcDest(length int, srcIP, destIP string) []byte {
	srcIPParsed := net.ParseIP(srcIP).To4()
	if srcIPParsed == nil {
		panic(fmt.Sprintf("invalid source IP: %s", srcIP))
	}
	destIPParsed := net.ParseIP(destIP).To4()
	if destIPParsed == nil {
		panic(fmt.Sprintf("invalid destination IP: %s", destIP))
	}
	return buildPacketFromHex(length, srcIPParsed, destIPParsed, "4500002828f540004011fd490a4200010a420002a9d0238200148bfd68656c6c6f20776f726c6421")
}

func testPacketWithDest(length int, destIP string) []byte {
	return testPacketWithSrcDest(length, "10.66.0.1", destIP)
}

func testPacketWithSrcDestV6(length int, srcIP, destIP string) []byte {
	srcIPParsed := net.ParseIP(srcIP).To16()
	if srcIPParsed == nil {
		panic(fmt.Sprintf("invalid source IPv6: %s", srcIP))
	}
	destIPParsed := net.ParseIP(destIP).To16()
	if destIPParsed == nil {
		panic(fmt.Sprintf("invalid destination IPv6: %s", destIP))
	}
	packet := buildPacketFromHex(length, srcIPParsed, destIPParsed, "6000000000141140fd000000000000000000000000000001fd00000000000000000000000000000204d2162e0014000068656c6c6f20776f726c6421")
	if length > 40 {
		payloadLen := uint16(length - 40)
		binary.BigEndian.PutUint16(packet[4:], payloadLen)
		binary.BigEndian.PutUint16(packet[44:], payloadLen)

		// Recalculate checksum after modifying lengths
		vpnPacket := vpn.Packet{}
		vpnPacket.Packet = packet
		if vpnPacket.Parse() {
			vpnPacket.RecalculateChecksum()
		}
	}
	return packet
}

// testUDPPacket builds an IPv4/UDP packet with the given payload and correct
// checksums (e.g. a DNS query for the interceptor tests).
func testUDPPacket(srcIP, dstIP net.IP, srcPort, dstPort uint16, payload []byte) []byte {
	const ipHeaderLen = 20
	const udpHeaderLen = 8
	raw := make([]byte, ipHeaderLen+udpHeaderLen+len(payload))
	raw[0] = 0x45 // IPv4, IHL 5
	binary.BigEndian.PutUint16(raw[2:], uint16(len(raw)))
	raw[8] = 64 // TTL
	raw[9] = vpn.IPProtocolUDP
	copy(raw[12:16], srcIP.To4())
	copy(raw[16:20], dstIP.To4())
	binary.BigEndian.PutUint16(raw[20:], srcPort)
	binary.BigEndian.PutUint16(raw[22:], dstPort)
	binary.BigEndian.PutUint16(raw[24:], uint16(udpHeaderLen+len(payload)))
	copy(raw[28:], payload)

	pkt := vpn.Packet{}
	if _, err := pkt.ReadFrom(bytes.NewReader(raw)); err != nil {
		panic(err)
	}
	if !pkt.Parse() {
		panic("failed to parse built UDP packet")
	}
	pkt.RecalculateChecksum()

	return append([]byte{}, pkt.Packet...)
}

// parsePacketIPs extracts src and dst IPs from a raw IPv4 packet.
func parsePacketIPs(rawPacket []byte) (src, dst net.IP) {
	pkt := vpn.Packet{}
	pkt.Packet = rawPacket
	if !pkt.Parse() {
		return nil, nil
	}
	return append([]byte{}, pkt.Src...), append([]byte{}, pkt.Dst...)
}

// testNetManager is a NetManager test double: it tracks the enabled/disabled
// state and counts OS-level installs, but never touches the OS. Two reasons
// tests can't use the real netstate.Manager: production wiring sets
// SocketControlFunc whenever the VPN interface is on, and tests run as a
// non-root user where SO_MARK fails with EPERM, which would break libp2p
// dials and leave QUIC reuse goroutines hanging past the goleak window; the
// routes/NAT setup likewise needs root and a real TUN. The enable counters
// let tests assert idempotence (re-enable must not reinstall OS state).
type testNetManager struct {
	mu                sync.Mutex
	clientActive      bool
	serverActive      bool
	clientEnableCount int
	serverEnableCount int
	lanPeers          []netip.Addr
}

func (m *testNetManager) Start(_ context.Context) error { return nil }
func (m *testNetManager) ControlFunc() func(network, address string, c syscall.RawConn) error {
	return nil
}

func (m *testNetManager) EnableClientRoutes(_ string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.clientActive {
		m.clientActive = true
		m.clientEnableCount++
	}
	return nil
}

func (m *testNetManager) DisableClientRoutes() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.clientActive = false
	return nil
}

func (m *testNetManager) ClientRoutesActive() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.clientActive
}

func (m *testNetManager) EnableServerNAT(_, _ netip.Prefix, _ string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.serverActive {
		m.serverActive = true
		m.serverEnableCount++
	}
	return nil
}

func (m *testNetManager) DisableServerNAT() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.serverActive = false
	return nil
}

func (m *testNetManager) ServerNATActive() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.serverActive
}

func (m *testNetManager) SetServerLANAccess(peers []netip.Addr) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lanPeers = slices.Clone(peers)
	return nil
}

// LANPeers returns the peers with LAN access as last set by the gateway
// service.
func (m *testNetManager) LANPeers() []netip.Addr {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.lanPeers)
}

// ClientEnables returns how many times client routes were actually installed
// (idempotent re-enables don't count).
func (m *testNetManager) ClientEnables() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.clientEnableCount
}
