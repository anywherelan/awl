package p2p

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/netip"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	ds "github.com/ipfs/go-datastore"
	"github.com/ipfs/go-log/v2"
	"github.com/libp2p/go-libp2p"
	dht "github.com/libp2p/go-libp2p-kad-dht"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/metrics"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/peerstore"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/libp2p/go-libp2p/core/routing"
	"github.com/libp2p/go-libp2p/core/transport"
	"github.com/libp2p/go-libp2p/p2p/host/autorelay"
	basichost "github.com/libp2p/go-libp2p/p2p/host/basic"
	"github.com/libp2p/go-libp2p/p2p/net/connmgr"
	"github.com/libp2p/go-libp2p/p2p/net/swarm"
	"github.com/libp2p/go-libp2p/p2p/protocol/ping"
	libp2pquic "github.com/libp2p/go-libp2p/p2p/transport/quic"
	"github.com/libp2p/go-libp2p/p2p/transport/quicreuse"
	"github.com/libp2p/go-libp2p/p2p/transport/tcp"
	"github.com/libp2p/go-libp2p/p2p/transport/tcpreuse"
	"github.com/multiformats/go-multiaddr"
	msmux "github.com/multiformats/go-multistream"

	awlmetrics "github.com/anywherelan/awl/metrics"
)

const (
	DesiredRelays  = 2
	RelayBootDelay = 20 * time.Second

	DHTProtocolPrefix protocol.ID = "/awl"

	protectedBootstrapPeerTag = "bootstrap"
	protectedPeerTag          = "known"

	// why the reconnection schedule is reset, a metric label
	networkBootstrapReturned = "bootstrap_returned"
	networkNotified          = "notified"

	triggerStart    = "start"
	triggerPeriodic = "periodic"

	// enoughBootstrapPeers is how many connected bootstrap peers make the
	// unreachable rest not worth trying every round: both the DHT and autorelay
	// want two.
	enoughBootstrapPeers = 2

	// bootstrapTimeout bounds the dial of each bootstrap peer at the start.
	bootstrapTimeout = 5 * time.Second
	// routingTableTimeout bounds the wait for the first peer in the DHT routing
	// table, see waitRoutingTable.
	routingTableTimeout = 5 * time.Second

	// Port is unassigned by IANA and seems quite unused.
	// https://www.iana.org/assignments/service-names-port-numbers/service-names-port-numbers.txt
	defaultP2pPort = 4363
)

type HostConfig struct {
	PrivKeyBytes             []byte
	ListenAddrs              []multiaddr.Multiaddr
	UserAgent                string
	BootstrapPeers           []peer.AddrInfo
	AllowEmptyBootstrapPeers bool
	EnableAutoRelay          bool

	// SocketControlFunc marks sockets (e.g., SO_MARK on Linux) so they bypass
	// the VPN gateway routes into the TUN. Nil leaves sockets unmarked.
	SocketControlFunc func(network, address string, c syscall.RawConn) error

	// VPNPrefixes are our addresses on the awl interface, IPv4 and IPv6, with
	// the prefix length of the awl subnets. These addresses are not announced
	// to other peers.
	VPNPrefixes []netip.Prefix

	Libp2pOpts  []libp2p.Option
	ConnManager struct {
		LowWater    int
		HighWater   int
		GracePeriod time.Duration
	}
	Peerstore    peerstore.Peerstore
	DHTDatastore ds.Batching
	DHTOpts      []dht.Option
}

type IDService interface {
	// IdentifyConn synchronously triggers an identify request on the connection and
	// waits for it to complete. If the connection is being identified by another
	// caller, this call will wait. If the connection has already been identified,
	// it will return immediately.
	IdentifyConn(network.Conn)
	// IdentifyWait triggers an identify (if the connection has not already been
	// identified) and returns a channel that is closed when the identify protocol
	// completes.
	IdentifyWait(network.Conn) <-chan struct{}
}

type P2p struct {
	logger    *log.ZapEventLogger
	ctx       context.Context
	ctxCancel func()

	host             host.Host
	basicHost        *basichost.BasicHost
	dht              *dht.IpfsDHT
	bandwidthCounter metrics.Reporter
	connManager      *connmgr.BasicConnMgr
	config           HostConfig
	bootstrapPeers   []peer.AddrInfo
	startedAt        time.Time
	bootstrapsInfo   atomic.Pointer[map[string]BootstrapPeerDebugInfo]
	history          connectionHistory

	// one per TCP transport instance: the main host plus the AutoNAT
	// dial-back hosts go-libp2p builds from the same transport options
	tcpDialersMu sync.Mutex
	tcpDialers   []*reuseportDialer

	// the addresses of the host to announce to other peers
	localAddrs *localAddrs

	// when to try the known and the bootstrap peers that could not be reached
	retries *retrySchedule
	// carries the reason, see NotifyNetworkChanged
	networkChanged chan string
	// known peers with a redial pending, see redialOnDisconnect
	redials sync.Map
	// not constants for the tests to shorten them
	maxRedialDelay  time.Duration
	relayRedialWait time.Duration
	firstRetryDelay time.Duration

	dhtBootstrapFinishedChan chan struct{}
}

func NewP2p(ctx context.Context) *P2p {
	newCtx, ctxCancel := context.WithCancel(ctx)
	logger := log.Logger("awl/p2p")
	return &P2p{
		ctx:       newCtx,
		ctxCancel: ctxCancel,
		logger:    logger,

		localAddrs:      &localAddrs{logger: logger, read: readInterfaces},
		retries:         newRetrySchedule(),
		networkChanged:  make(chan string, 1),
		maxRedialDelay:  defaultMaxRedialDelay,
		relayRedialWait: defaultRelayRedialWait,
		firstRetryDelay: defaultFirstRetryDelay,

		dhtBootstrapFinishedChan: make(chan struct{}),
	}
}

func (p *P2p) InitHost(hostConfig HostConfig) (host.Host, error) {
	var privKey crypto.PrivKey
	var err error
	if hostConfig.PrivKeyBytes == nil {
		privKey, _, err = crypto.GenerateEd25519Key(rand.Reader)
		if err != nil {
			return nil, err
		}
	} else {
		privKey, err = crypto.UnmarshalEd25519PrivateKey(hostConfig.PrivKeyBytes)
		if err != nil {
			return nil, err
		}
	}

	if !hostConfig.AllowEmptyBootstrapPeers && len(hostConfig.BootstrapPeers) == 0 {
		return nil, fmt.Errorf("zero bootstrap peers provided")
	}

	p.bandwidthCounter = metrics.NewBandwidthCounter()
	p.bootstrapPeers = hostConfig.BootstrapPeers

	p.connManager, err = connmgr.NewConnManager(
		hostConfig.ConnManager.LowWater,
		hostConfig.ConnManager.HighWater,
		connmgr.WithGracePeriod(hostConfig.ConnManager.GracePeriod),
	)
	if err != nil {
		return nil, fmt.Errorf("new conn manager: %v", err)
	}

	if len(hostConfig.ListenAddrs) == 0 {
		hostConfig.ListenAddrs = findListenAddrs()
	}

	if hostConfig.EnableAutoRelay {
		hostConfig.Libp2pOpts = append(hostConfig.Libp2pOpts,
			libp2p.EnableAutoRelayWithPeerSource(
				p.getAutoRelayPeerSource(),
				autorelay.WithNumRelays(DesiredRelays),
				autorelay.WithMinCandidates(DesiredRelays),
				autorelay.WithMaxCandidates(DesiredRelays),
				autorelay.WithBootDelay(RelayBootDelay),
			))
	}

	p.config = hostConfig
	p.localAddrs.vpnPrefixes = hostConfig.VPNPrefixes

	transportOpts := p.buildTransportOpts(hostConfig.SocketControlFunc)

	p2pHost, err := libp2p.New(
		libp2p.Peerstore(hostConfig.Peerstore),
		libp2p.Identity(privKey),
		libp2p.UserAgent(hostConfig.UserAgent),
		libp2p.BandwidthReporter(p.bandwidthCounter),
		libp2p.ConnectionManager(p.connManager),
		libp2p.SwarmOpts(swarm.WithDialRanker(p.getDialRanker())),
		libp2p.ListenAddrs(hostConfig.ListenAddrs...),
		libp2p.AddrsFactory(p.localAddrs.announced),
		libp2p.ChainOptions(transportOpts...),
		libp2p.Routing(func(h host.Host) (routing.PeerRouting, error) {
			opts := []dht.Option{
				dht.Datastore(hostConfig.DHTDatastore),
				dht.ProtocolPrefix(DHTProtocolPrefix),
				dht.BootstrapPeers(p.bootstrapPeers...),
			}
			opts = append(opts, hostConfig.DHTOpts...)
			kademliaDHT, err := dht.New(h, opts...)
			p.dht = kademliaDHT
			p.basicHost = h.(*basichost.BasicHost)
			return p.dht, err
		}),
		libp2p.DefaultMuxers,
		libp2p.DefaultSecurity,
		libp2p.ChainOptions(hostConfig.Libp2pOpts...),
	)
	if err != nil {
		return nil, err
	}
	p.host = p2pHost
	p.startedAt = time.Now()
	// libp2p fails to list the network interfaces on Android 11+
	// (go-libp2p#2986), see localAddrs.resolveListenAddrs
	if runtime.GOOS == "android" {
		hostListenAddrs := p2pHost.Network().ListenAddresses
		p.localAddrs.listenAddrs.Store(&hostListenAddrs)
	}

	return p2pHost, nil
}

// buildTransportOpts wires the socket-marking controlFunc into every place
// libp2p lets us: TCP dials (WithDialerForAddr) and UDP listen sockets
// (quicreuse.OverrideListenUDP — QUIC dials share the listen socket).
//
// WithDialerForAddr disables the stock reuseport dialing, so TCP dials go
// through reuseportDialer, which restores it. The TCP transport is built by
// our own constructor rather than by passing the option to libp2p.Transport:
// the dialer needs the swarm of the very transport it serves, and libp2p
// creates several from these options (see reuseportDialer).
//
// TODO(gateway): the TCP *listener* is NOT covered — go-libp2p's TCP
// transport has no listen hook (Listen goes straight to manet.Listen), so
// sockets accepted from it stay unmarked on every platform. With gateway
// client mode on, their replies are routed into the TUN and inbound direct
// TCP degrades (no leak; QUIC/dials/hole-punch/relay still work). Fixing it
// needs an upstream listen hook + marking the listener (accepted sockets
// inherit SO_MARK on Linux / listener options on Windows) — separate task
func (p *P2p) buildTransportOpts(controlFunc func(network, address string, c syscall.RawConn) error) []libp2p.Option {
	if controlFunc == nil {
		return []libp2p.Option{
			libp2p.Transport(libp2pquic.NewTransport),
			libp2p.Transport(tcp.NewTCPTransport),
		}
	}

	newTCPTransport := func(
		upgrader transport.Upgrader, rcmgr network.ResourceManager, sharedTCP *tcpreuse.ConnMgr, sw *swarm.Swarm,
	) (*tcp.TcpTransport, error) {
		dialer := &reuseportDialer{control: controlFunc, listenAddrs: sw.ListenAddresses, sw: sw}
		p.tcpDialersMu.Lock()
		p.tcpDialers = append(p.tcpDialers, dialer)
		p.tcpDialersMu.Unlock()

		tcpDialer := func(multiaddr.Multiaddr) (tcp.ContextDialer, error) {
			return dialer, nil
		}
		return tcp.NewTCPTransport(upgrader, rcmgr, sharedTCP, tcp.WithDialerForAddr(tcpDialer))
	}

	listenUDP := func(network string, laddr *net.UDPAddr) (net.PacketConn, error) {
		conn, err := net.ListenUDP(network, laddr)
		if err != nil {
			return nil, err
		}
		rawConn, err := conn.SyscallConn()
		if err != nil {
			_ = conn.Close()
			return nil, err
		}
		if err := controlFunc(network, laddr.String(), rawConn); err != nil {
			_ = conn.Close()
			return nil, err
		}
		return conn, nil
	}

	return []libp2p.Option{
		libp2p.QUICReuse(quicreuse.NewConnManager, quicreuse.OverrideListenUDP(listenUDP)),
		libp2p.Transport(libp2pquic.NewTransport),
		libp2p.Transport(newTCPTransport),
	}
}

func (p *P2p) Close() error {
	p.ctxCancel()
	var errs []error
	if p.dht != nil {
		errs = append(errs, p.dht.Close())
	}
	if p.host != nil {
		errs = append(errs, p.host.Close())
	}
	return errors.Join(errs...)
}

func (p *P2p) PeerID() peer.ID {
	return p.host.ID()
}

func (p *P2p) Host() host.Host {
	return p.host
}

func (p *P2p) IDService() IDService {
	return p.basicHost.IDService()
}

func (p *P2p) ClearBackoff(peerID peer.ID) {
	p.host.Network().(*swarm.Swarm).Backoff().Clear(peerID)
}

func (p *P2p) ConnectPeer(ctx context.Context, peerID peer.ID) error {
	attempt, err := p.connectPeer(ctx, peerID)
	p.recordAttempt(peerID, "on_demand", attempt)
	return err
}

func (p *P2p) connectPeer(ctx context.Context, peerID peer.ID) (ConnectionEvent, error) {
	if p.IsConnected(peerID) {
		return ConnectionEvent{}, nil
	}

	// FindPeer runs until peer is found in DHT or context is cancelled, so a timeout is mandatory
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	start := time.Now()
	peerInfo, err := p.FindPeer(ctx, peerID)
	elapsed := Duration(time.Since(start))
	if err != nil {
		attempt := failedAttempt(ctx, "find_peer_failed", err)
		attempt.FindPeerDuration = &elapsed
		return attempt, fmt.Errorf("could not find peer %s: %w", peerID.String(), err)
	}
	attempt, err := connect(ctx, p.host, peerInfo)
	attempt.FindPeerDuration = &elapsed
	return attempt, err
}

func connect(ctx context.Context, h host.Host, info peer.AddrInfo) (ConnectionEvent, error) {
	start := time.Now()
	err := h.Connect(ctx, info)
	elapsed := Duration(time.Since(start))
	attempt := ConnectionEvent{Result: "success"}
	if err != nil {
		attempt = failedAttempt(ctx, "connect_failed", err)
	}
	attempt.ConnectDuration = &elapsed
	if deadline, ok := ctx.Deadline(); ok {
		attempt.ConnectBudget = new(Duration(max(0, deadline.Sub(start))))
	}
	return attempt, err
}

func failedAttempt(ctx context.Context, result string, err error) ConnectionEvent {
	attempt := ConnectionEvent{Result: result, Error: shortError(err.Error())}
	if cause := ctx.Err(); cause != nil {
		attempt.ContextError = cause.Error()
	}
	return attempt
}

func (p *P2p) FindPeer(ctx context.Context, id peer.ID) (peer.AddrInfo, error) {
	return p.dht.FindPeer(ctx, id)
}

func (p *P2p) NewStream(ctx context.Context, id peer.ID, proto protocol.ID) (network.Stream, error) {
	ctx = network.WithAllowLimitedConn(ctx, "awl")
	return p.host.NewStream(ctx, id, proto)
}

func (p *P2p) NewStreamMulti(ctx context.Context, id peer.ID, protos ...protocol.ID) (network.Stream, error) {
	ctx = network.WithAllowLimitedConn(ctx, "awl")
	return p.host.NewStream(ctx, id, protos...)
}

func (p *P2p) NewStreamWithDedicatedConn(ctx context.Context, id peer.ID, proto protocol.ID) (network.Stream, error) {
	ctx = network.WithAllowLimitedConn(ctx, "awl")

	// mostly copied from NewStream()
	// github.com/libp2p/go-libp2p@v0.32.2/p2p/host/basic/basic_host.go:634
	conn, err := p.host.Network().DialPeer(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("failed to dial: %v", err)
	}

	stream, err := conn.NewStream(ctx)
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("failed to create new stream: %v", err)
	}

	err = stream.SetProtocol(proto)
	if err != nil {
		return nil, fmt.Errorf("failed to set protocol to stream: %v", err)
	}
	lzcon := msmux.NewMSSelect(stream, proto)

	return &streamWrapper{
		Stream: stream,
		rw:     lzcon,
	}, nil
}

func (p *P2p) IsConnected(peerID peer.ID) bool {
	return p.host.Network().Connectedness(peerID) != network.NotConnected
}

func (p *P2p) ProtectPeer(id peer.ID) {
	p.host.ConnManager().Protect(id, protectedPeerTag)
}

func (p *P2p) UnprotectPeer(id peer.ID) {
	p.host.ConnManager().Unprotect(id, protectedPeerTag)
}

func (p *P2p) RecordPeerLatency(id peer.ID, rtt time.Duration) {
	p.host.Peerstore().RecordLatency(id, rtt)
}

func (p *P2p) GetPeerLatency(id peer.ID) time.Duration {
	return p.host.Peerstore().LatencyEWMA(id)
}

func (p *P2p) SubscribeConnectionEvents(onConnected, onDisconnected func(network.Network, network.Conn)) {
	notifyBundle := &network.NotifyBundle{
		ConnectedF:    onConnected,
		DisconnectedF: onDisconnected,
	}
	p.host.Network().Notify(notifyBundle)
}

// Bootstrap connects to the bootstrap peers. It does not block: the rounds of
// MaintainBackgroundConnections start once one bootstrap peer is connected and
// the DHT routing table has a peer, or the waits run out.
func (p *P2p) Bootstrap() {
	ctx, cancel := context.WithTimeout(p.ctx, bootstrapTimeout)
	var wg sync.WaitGroup
	successfulConnectionsCh := make(chan struct{}, len(p.bootstrapPeers))

	p.logger.Debug("Start bootstrapping the DHT")
	for _, peerAddr := range p.bootstrapPeers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			connected := p.IsConnected(peerAddr.ID)
			attempt, err := connect(ctx, p.basicHost, peerAddr)
			if !connected {
				p.recordAttempt(peerAddr.ID, triggerStart, attempt)
			}
			if err != nil && !errors.Is(err, context.Canceled) {
				p.logger.Warnf("Failed to connect to bootstrap node %s: %v", peerAddr.ID, err)
			} else if err == nil {
				p.logger.Infof("Connection established with bootstrap node: %s", peerAddr.ID)
				successfulConnectionsCh <- struct{}{}
			}
		}()
	}

	allDone := make(chan struct{})
	go func() {
		wg.Wait()
		close(allDone)
	}()

	go func() {
		defer cancel()

		// One bootstrap peer is enough: the routing table fills from it
		select {
		case <-successfulConnectionsCh:
		case <-allDone:
		case <-ctx.Done():
		}
		p.waitRoutingTable()

		// Only now: the refresh it asks for fails at once on an empty routing
		// table, and with the table empty it makes the DHT dial the bootstrap
		// peers once more
		p.logger.Info("Bootstrapping the DHT")
		if err := p.dht.Bootstrap(p.ctx); err != nil {
			// from the code err is always nil for now
			p.logger.Warnf("Failed to bootstrap DHT: %v", err)
		}
		close(p.dhtBootstrapFinishedChan)

		<-allDone
		p.logger.Info("Finished connecting to all bootstrap nodes")
	}()
}

// waitRoutingTable waits for the first peer in the DHT routing table. Until
// then a DHT lookup fails at once, and so would every known peer in a round. A
// connected bootstrap peer gets into the table after identify and one DHT
// request, so with none of them connected there is nothing to wait for.
func (p *P2p) waitRoutingTable() {
	total, connected := p.BootstrapPeersStats()
	if total == 0 {
		return
	}
	if connected == 0 {
		p.logger.Infof("No bootstrap peers connected, not waiting for the DHT routing table")
		return
	}

	start := time.Now()
	timeout := time.NewTimer(routingTableTimeout)
	defer timeout.Stop()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		if size := p.dht.RoutingTable().Size(); size > 0 {
			_, connected = p.BootstrapPeersStats()
			p.logger.Infof("DHT routing table ready: %d peers, %d/%d bootstrap peers connected, waited %s",
				size, connected, total, time.Since(start).Round(time.Millisecond))
			return
		}
		select {
		case <-p.ctx.Done():
			return
		case <-timeout.C:
			_, connected = p.BootstrapPeersStats()
			p.logger.Infof("DHT routing table still empty after %s, %d/%d bootstrap peers connected",
				routingTableTimeout, connected, total)
			return
		case <-ticker.C:
		}
	}
}

// KnownPeer is a peer MaintainBackgroundConnections keeps a connection to.
type KnownPeer struct {
	ID peer.ID
	// Eager peers are tried every round with no backoff, however long they have
	// been unreachable.
	Eager bool
}

// MaintainBackgroundConnections keeps the node connected to its known and
// bootstrap peers. A peer that cannot be reached is retried less and less
// often, see retrySchedule; interval is both the pace of the rounds and the
// first pause of that backoff.
//
// knownPeersFunc lists the known peers for each round. isKnownPeer tells
// whether one peer is known, for the redials and the LAN dials.
func (p *P2p) MaintainBackgroundConnections(
	ctx context.Context, interval time.Duration, knownPeersFunc func() []KnownPeer, isKnownPeer func(peer.ID) bool,
) {
	const timeout = 5 * time.Second

	stopRedial := p.redialOnDisconnect(ctx, isKnownPeer)
	defer stopRedial()
	lan := newLANDialer(p, isKnownPeer)
	stopLAN := lan.start(ctx)
	defer stopLAN()

	// wait for bootstrapping
	select {
	case <-ctx.Done():
		return
	case <-p.dhtBootstrapFinishedChan:
	}

	round := func(reason string, force bool) roundResult {
		return p.connectToKnownPeers(ctx, timeout, interval, knownPeersFunc(), reason, force)
	}
	// startOver is for the start and for every time the network comes back,
	// which is no different from a start: whatever the schedule remembers about
	// the peers is stale, so everyone is tried again.
	startOver := func(reason string) (bootstrapConnected int) {
		p.retries.reset()
		lan.forgetFailures()
		p.localAddrs.forgetInterfaces()
		p.logger.Infof("reconnect round 1/2 (%s): %s", reason, round(reason, true))

		// retry once after a short delay in case of network instability
		select {
		case <-ctx.Done():
			return 0
		case <-time.After(p.firstRetryDelay):
		}
		result := round(reason, true)
		p.logger.Infof("reconnect round 2/2 (%s): %s", reason, result)

		return result.bootstrapAfter
	}

	p.logger.Info("connecting to known peers")
	bootstrapConnected := startOver(triggerStart)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case reason := <-p.networkChanged:
			awlmetrics.P2PReconnectResetsTotal.WithLabelValues(reason).Inc()
			p.logger.Infof("reconnect schedule reset, retrying all known and bootstrap peers, reason: %s", reason)
			bootstrapConnected = startOver(reason)
		case <-ticker.C:
			result := round(triggerPeriodic, false)
			// Having no bootstrap peer at all and then getting one back is how
			// the return of the network looks from here
			if result.bootstrapAfter > 0 && (result.bootstrapBefore == 0 || bootstrapConnected == 0) {
				p.signalNetworkChanged(networkBootstrapReturned)
			}
			bootstrapConnected = result.bootstrapAfter
		}
		ticker.Reset(interval)
	}
}

// NotifyNetworkChanged tells P2p that the network of the host has changed, for
// the case when the caller knows better than P2p can find out. Every known and
// bootstrap peer is then tried right away, with no regard to its backoff.
// It does not block, and calls that pile up are handled as one.
func (p *P2p) NotifyNetworkChanged() {
	p.signalNetworkChanged(networkNotified)
}

func (p *P2p) signalNetworkChanged(reason string) {
	select {
	case p.networkChanged <- reason:
	default:
	}
}

// roundResult is what one round of connectToKnownPeers did.
type roundResult struct {
	knownPeers, knownConnected int
	bootstrapPeers             int
	// connected bootstrap peers before and after the round
	bootstrapBefore, bootstrapAfter int
	// the size of the DHT routing table when the round began
	routingTable int
	took         time.Duration
	// failures counts the errors of the known peers by errorKind
	failures map[string]int
}

func (r roundResult) String() string {
	s := fmt.Sprintf("known peers %d/%d, bootstrap peers %d/%d, routing table %d, took %s",
		r.knownConnected, r.knownPeers, r.bootstrapAfter, r.bootstrapPeers, r.routingTable,
		r.took.Round(time.Millisecond))
	if len(r.failures) == 0 {
		return s
	}

	// An error with something of its own peer in the first line makes a kind
	// for every peer, so the line shows only some of them
	const maxKinds = 10
	kinds := slices.Sorted(maps.Keys(r.failures))
	more := len(kinds) - maxKinds
	kinds = kinds[:min(len(kinds), maxKinds)]
	for i, kind := range kinds {
		kinds[i] = fmt.Sprintf("%s (%d)", kind, r.failures[kind])
	}
	s += ", failed: " + strings.Join(kinds, "; ")
	if more > 0 {
		s += fmt.Sprintf("; %d more", more)
	}
	return s
}

// errorKind is the start of the first line of the error of a peer, without the
// peer ID, so that the same errors of different peers make one kind.
func errorKind(err error, id peer.ID) string {
	const maxLen = 80
	line, _, _ := strings.Cut(err.Error(), "\n")
	line = strings.ReplaceAll(line, " "+id.String(), "")
	if runes := []rune(line); len(runes) > maxLen {
		line = string(runes[:maxLen]) + "..."
	}
	return line
}

// connectToKnownPeers makes one round over the known and the bootstrap peers:
// tries the ones whose turn has come, or all of them on a restart, and pings the
// connected ones.
func (p *P2p) connectToKnownPeers(
	ctx context.Context, timeout, retryBase time.Duration, knownPeers []KnownPeer, trigger string, force bool,
) roundResult {
	now := time.Now()
	routingTable := p.dht.RoutingTable().Size()
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// Only a backoff or a pending redial skips this round. A connected
	// peer still gets a ping, but no new attempt in its history.
	tryConnect := func(
		id peer.ID, ignoreBackoff bool, dial func() (ConnectionEvent, error),
	) (attempted bool, err error) {
		if p.IsConnected(id) {
			p.retries.forget(id)
			return true, nil
		}
		if _, redialing := p.redials.Load(id); redialing {
			return false, nil
		}
		if !ignoreBackoff && !p.retries.due(id, now) {
			return false, nil
		}

		attempt, err := dial()
		if err != nil {
			attempt.BackoffUntil = p.retries.failed(id, time.Now(), retryBase, err)
		} else {
			p.retries.forget(id)
		}
		p.recordAttempt(id, trigger, attempt)
		return true, err
	}

	var wg sync.WaitGroup
	var failuresMu sync.Mutex
	failures := make(map[string]int)
	for _, knownPeer := range knownPeers {
		wg.Add(1)
		p.ProtectPeer(knownPeer.ID)
		go func() {
			defer wg.Done()
			if force {
				p.ClearBackoff(knownPeer.ID)
			}
			dial := func() (ConnectionEvent, error) {
				return p.connectPeer(ctx, knownPeer.ID)
			}
			attempted, err := tryConnect(knownPeer.ID, force || knownPeer.Eager, dial)
			if err != nil {
				failuresMu.Lock()
				failures[errorKind(err, knownPeer.ID)]++
				failuresMu.Unlock()
			}
			if !attempted || err != nil {
				return
			}

			p.pingPeer(ctx, knownPeer.ID)
		}()
	}

	_, bootstrapBefore := p.BootstrapPeersStats()
	// With too few bootstrap peers our own network may be down. Retry
	// them each round until enough are reachable to resume backoff.
	retryAllBootstrap := force || bootstrapBefore < enoughBootstrapPeers
	lastBootstrapsInfo := p.bootstrapsInfo.Load()
	bootstrapsInfo := make(map[string]BootstrapPeerDebugInfo)
	var mu sync.Mutex

	for _, peerAddr := range p.bootstrapPeers {
		wg.Add(1)
		p.host.ConnManager().Protect(peerAddr.ID, protectedBootstrapPeerTag)

		go func() {
			defer wg.Done()

			if retryAllBootstrap {
				p.ClearBackoff(peerAddr.ID)
			}

			// Bootstrap addresses come from the config. Use the basic host
			// to avoid a DHT lookup after a failed dial.
			dial := func() (ConnectionEvent, error) {
				return connect(ctx, p.basicHost, peerAddr)
			}
			attempted, err := tryConnect(peerAddr.ID, retryAllBootstrap, dial)

			var info BootstrapPeerDebugInfo
			if !attempted {
				// not its turn, keep what the last attempt reported
				if lastBootstrapsInfo != nil {
					info = (*lastBootstrapsInfo)[peerAddr.ID.String()]
				}
			} else {
				if err != nil {
					info.Error = err.Error()
				}
				info.Connections = p.peerAddressesString(peerAddr.ID)

				if err == nil {
					p.pingPeer(ctx, peerAddr.ID)
				}
				info.Ping = Duration(p.host.Peerstore().LatencyEWMA(peerAddr.ID))
			}

			mu.Lock()
			bootstrapsInfo[peerAddr.ID.String()] = info
			mu.Unlock()
		}()
	}

	wg.Wait()

	p.bootstrapsInfo.Store(&bootstrapsInfo)
	bootstrapPeers, bootstrapAfter := p.BootstrapPeersStats()
	knownConnected := 0
	for _, knownPeer := range knownPeers {
		if p.IsConnected(knownPeer.ID) {
			knownConnected++
		}
	}

	return roundResult{
		knownPeers:      len(knownPeers),
		knownConnected:  knownConnected,
		bootstrapPeers:  bootstrapPeers,
		bootstrapBefore: bootstrapBefore,
		bootstrapAfter:  bootstrapAfter,
		routingTable:    routingTable,
		took:            time.Since(now),
		failures:        failures,
	}
}

func (p *P2p) pingPeer(ctx context.Context, peerID peer.ID) {
	// Every connected known and bootstrap peer is pinged every round, so each
	// ping here is traffic for all of them. The latency is an average where a
	// new sample weighs 0.1: with two samples a round it takes a few minutes to
	// follow a change, such as a relayed connection replaced by a direct one.
	const desiredPings = 2

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// TODO: also calc jitter
	ch := ping.Ping(ctx, p.host, peerID)
	pingCount := 0
	for range ch {
		pingCount++
		if pingCount >= desiredPings {
			return
		}
	}
}

func (p *P2p) connsToPeer(peerID peer.ID) []network.Conn {
	return p.host.Network().ConnsToPeer(peerID)
}

func (p *P2p) peerAddressesString(peerID peer.ID) []string {
	conns := p.connsToPeer(peerID)
	addrs := make([]string, 0, len(conns))
	for _, conn := range conns {
		addrs = append(addrs, conn.RemoteMultiaddr().String())
	}
	return addrs
}

func (p *P2p) getAutoRelayPeerSource() func(_ context.Context, numPeers int) <-chan peer.AddrInfo {
	// TODO: discover relays from non-default bootstrap peers

	getAllCandidates := func() []peer.AddrInfo {
		bootstrapPeers := slices.Clone(p.bootstrapPeers)
		if p.host == nil {
			return bootstrapPeers
		}
		ps := p.host.Peerstore()

		bootstrapPeers = slices.DeleteFunc(bootstrapPeers, func(info peer.AddrInfo) bool {
			return !p.IsConnected(info.ID) || ps.LatencyEWMA(info.ID) == 0
		})

		slices.SortFunc(bootstrapPeers, func(a, b peer.AddrInfo) int {
			return int(ps.LatencyEWMA(a.ID) - ps.LatencyEWMA(b.ID))
		})

		return bootstrapPeers
	}

	var lastAddrInfos []peer.AddrInfo
	return func(_ context.Context, numPeers int) <-chan peer.AddrInfo {
		if len(lastAddrInfos) == 0 {
			lastAddrInfos = getAllCandidates()
		}

		if len(lastAddrInfos) < numPeers {
			numPeers = len(lastAddrInfos)
		}
		ch := make(chan peer.AddrInfo, numPeers)
		defer close(ch)

		for i := 0; i < numPeers; i++ {
			ch <- lastAddrInfos[i]
		}
		lastAddrInfos = lastAddrInfos[numPeers:]

		return ch
	}
}

func (p *P2p) getDialRanker() network.DialRanker {
	return func(addrs []multiaddr.Multiaddr) []network.AddrDelay {
		defaultDelays := swarm.DefaultDialRanker(addrs)

		hasClosestRelay := false
		var closestRelayID peer.ID
		var closestLatency time.Duration

		// finds the closest relay and adds 500 ms delay to all other relay addresses
		// TODO: when peers have relays other than the default bootstrap nodes
		// (known peers as relays, #103, or third-party bootstrap nodes), dial
		// through those first.
		for _, addrDelay := range defaultDelays {
			if !isRelayAddr(addrDelay.Addr) {
				continue
			}
			relayPIDString, err := addrDelay.Addr.ValueForProtocol(multiaddr.P_P2P)
			if err != nil {
				continue
			}
			relayPID, err := peer.Decode(relayPIDString)
			if err != nil {
				continue
			}

			latency := p.config.Peerstore.LatencyEWMA(relayPID)
			if latency != 0 && (!hasClosestRelay || latency < closestLatency) {
				closestRelayID = relayPID
				closestLatency = latency
				hasClosestRelay = true
			}
		}

		for i, addrDelay := range defaultDelays {
			if !isRelayAddr(addrDelay.Addr) {
				continue
			}

			relayPIDString, err := addrDelay.Addr.ValueForProtocol(multiaddr.P_P2P)
			if err != nil {
				continue
			}
			relayPID, err := peer.Decode(relayPIDString)
			if err != nil {
				continue
			}

			if hasClosestRelay && relayPID != closestRelayID {
				defaultDelays[i].Delay += 500 * time.Millisecond
			}
		}

		return defaultDelays
	}
}

func findListenAddrs() []multiaddr.Multiaddr {
	// check if default port is open on tcp and udp
	tcpListener, err := net.ListenTCP("tcp", &net.TCPAddr{Port: defaultP2pPort})
	if err != nil {
		return UnicastListenAddrs()
	}
	_ = tcpListener.Close()

	udpConn, err := net.ListenUDP("udp", &net.UDPAddr{Port: defaultP2pPort})
	if err != nil {
		return UnicastListenAddrs()
	}
	_ = udpConn.Close()

	return DefaultListenAddrs()
}

func UnicastListenAddrs() []multiaddr.Multiaddr {
	return []multiaddr.Multiaddr{
		multiaddr.StringCast("/ip4/0.0.0.0/tcp/0"),
		multiaddr.StringCast("/ip6/::/tcp/0"),
		multiaddr.StringCast("/ip4/0.0.0.0/udp/0/quic-v1"),
		multiaddr.StringCast("/ip6/::/udp/0/quic-v1"),
	}
}

func DefaultListenAddrs() []multiaddr.Multiaddr {
	return []multiaddr.Multiaddr{
		multiaddr.StringCast(fmt.Sprintf("/ip4/0.0.0.0/tcp/%d", defaultP2pPort)),
		multiaddr.StringCast(fmt.Sprintf("/ip6/::/tcp/%d", defaultP2pPort)),
		multiaddr.StringCast(fmt.Sprintf("/ip4/0.0.0.0/udp/%d/quic-v1", defaultP2pPort)),
		multiaddr.StringCast(fmt.Sprintf("/ip6/::/udp/%d/quic-v1", defaultP2pPort)),
	}
}

// copied from
// github.com/libp2p/go-libp2p@v0.32.2/p2p/host/basic/basic_host.go:1050
type streamWrapper struct {
	network.Stream
	rw io.ReadWriteCloser
}

func (s *streamWrapper) Read(b []byte) (int, error) {
	return s.rw.Read(b)
}

func (s *streamWrapper) Write(b []byte) (int, error) {
	return s.rw.Write(b)
}

func (s *streamWrapper) Close() error {
	return s.rw.Close()
}

func (s *streamWrapper) CloseWrite() error {
	// Flush the handshake before closing, but ignore the error. The other
	// end may have closed their side for reading.
	//
	// If something is wrong with the stream, the user will get on error on
	// read instead.
	if flusher, ok := s.rw.(interface{ Flush() error }); ok {
		_ = flusher.Flush()
	}
	return s.Stream.CloseWrite()
}
