package awl

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/netip"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/anywherelan/ts-dns/control/controlknobs"
	// Watch /etc/resolv.conf in direct mode on linux and report when another
	// program overwrites it. Does nothing on other OSes.
	_ "github.com/anywherelan/ts-dns/feature/linuxdnsfight"
	"github.com/anywherelan/ts-dns/net/dns"
	"github.com/anywherelan/ts-dns/util/dnsname"
	tseventbus "github.com/anywherelan/ts-dns/util/eventbus"
	"github.com/anywherelan/ts-dns/util/syspolicy/policyclient"
	ds "github.com/ipfs/go-datastore"
	dssync "github.com/ipfs/go-datastore/sync"
	"github.com/ipfs/go-log/v2"
	"github.com/libp2p/go-libp2p-kad-dht"
	"github.com/multiformats/go-multiaddr"
	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"golang.zx2c4.com/wireguard/tun"

	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
	libp2pProtocol "github.com/libp2p/go-libp2p/core/protocol"
	"github.com/libp2p/go-libp2p/p2p/host/eventbus"
	"github.com/libp2p/go-libp2p/p2p/host/peerstore/pstoremem"
	rcmgr "github.com/libp2p/go-libp2p/p2p/host/resource-manager"
	"github.com/libp2p/go-libp2p/p2p/protocol/holepunch"

	"github.com/anywherelan/awl/api"
	"github.com/anywherelan/awl/awldns"
	"github.com/anywherelan/awl/awlevent"
	"github.com/anywherelan/awl/config"
	"github.com/anywherelan/awl/metrics"
	"github.com/anywherelan/awl/p2p"
	"github.com/anywherelan/awl/protocol"
	"github.com/anywherelan/awl/ringbuffer"
	"github.com/anywherelan/awl/service"
	"github.com/anywherelan/awl/vpn"
	"github.com/anywherelan/awl/vpn/netstack"
	"github.com/anywherelan/awl/vpn/netstate"
)

const (
	logBufSize = 1 << 20
	dnsPort    = 53
)

//	@title			Anywherelan API
//	@version		0.1
//	@description	Anywherelan API

//	@Host		localhost:8639
//	@BasePath	/api/v0/

//go:generate go run github.com/swaggo/swag/cmd/swag@latest init --parseDependency -g application.go
//go:generate rm -f docs/docs.go docs/swagger.json

type Application struct {
	LogBuffer *ringbuffer.RingBuffer
	logger    *log.ZapEventLogger
	Conf      *config.Config
	Eventbus  awlevent.Bus

	// For tests only:
	ExtraLibp2pOpts          []libp2p.Option
	AllowEmptyBootstrapPeers bool
	p2pDNSServers            []p2p.DNSServer
	newDNSOSConfigurator     func(string, *tseventbus.Bus) (dns.OSConfigurator, error)

	ctx        context.Context
	ctxCancel  context.CancelFunc
	vpnDevice  *vpn.Device
	netstack   *netstack.Stack
	P2p        *p2p.P2p
	Api        *api.Handler
	AuthStatus *service.AuthStatus
	Tunnel     *service.Tunnel
	SOCKS5     *service.SOCKS5
	VPNGateway *service.VPNGateway
	Dns        *DNSService

	// InitialAndroidSystemDNS seeds the resolver before Init starts reading the TUN.
	InitialAndroidSystemDNS []netip.Addr

	// NetManager owns the OS-level network state behind VPN gateway mode:
	// socket marking plus the runtime client routes / server NAT. Callers may
	// set it before Init to inject a non-default implementation —
	// cmd/gomobile-lib wires the Android protector via
	// netstate.NewAndroidManager, tests inject a bookkeeping-only fake (they
	// run without root against a mock TUN, so the real OS setup cannot run).
	// Init falls back to netstate.NewManager() if left nil.
	NetManager NetManager
}

// NetManager is the surface of *netstate.Manager consumed by Application and
// its services (service.NetManager and service.SocketMarker are subsets of
// it). Declared consumer-side so tests can substitute a fake.
type NetManager interface {
	Start(ctx context.Context) error
	ControlFunc() func(network, address string, c syscall.RawConn) error
	EnableClientRoutes(tunIfName string) error
	DisableClientRoutes() error
	ClientRoutesActive() bool
	EnableServerNAT(awlPrefix, awlPrefix6 netip.Prefix, tunIfName string) error
	DisableServerNAT() error
	ServerNATActive() bool
}

func New() *Application {
	return &Application{}
}

func (a *Application) Init(ctx context.Context, tunDevice tun.Device) error {
	a.logger.Info("Application initialization started")

	// Before the NAT and DNS setup: both run system tools found via PATH.
	appendSystemToolDirsToPath(a.logger)

	if err := a.Conf.ValidateForStartup(); err != nil {
		return fmt.Errorf("invalid config: %w", err)
	}

	a.ctx, a.ctxCancel = context.WithCancel(ctx)
	if a.NetManager == nil {
		a.NetManager = netstate.NewManager()
	}
	// Start before InitHost so the very first libp2p sockets are already
	// marked (on Windows: bound to the detected uplink). An offline start is
	// not an error — see netstate.Manager.Start; only hard failures abort Init.
	if err := a.NetManager.Start(a.ctx); err != nil {
		return fmt.Errorf("start socket marker: %v", err)
	}
	// Not fatal: without it the node only lacks the libp2p_kad_dht_* metrics.
	if err := metrics.ExportKadDHTMetrics(); err != nil {
		a.logger.Errorf("failed to export kad-dht metrics: %v", err)
	}
	a.P2p = p2p.NewP2p(a.ctx)
	// The host config takes our IPv6 address on the awl interface, and it is
	// derived from the peer ID. So on the first start create the identity
	// before the host.
	if a.Conf.PrivKey() == nil {
		privKey, _, err := crypto.GenerateEd25519Key(rand.Reader)
		if err != nil {
			return fmt.Errorf("generate identity: %v", err)
		}
		id, err := peer.IDFromPrivateKey(privKey)
		if err != nil {
			return fmt.Errorf("generate identity: %v", err)
		}
		a.Conf.SetIdentity(privKey, id)
	}
	p2pHost, err := a.P2p.InitHost(a.makeP2pHostConfig())
	if err != nil {
		return err
	}

	a.P2p.TrackConnectionHistory(a.isKnownPeer)
	privKey := p2pHost.Peerstore().PrivKey(p2pHost.ID())
	a.Conf.SetIdentity(privKey, p2pHost.ID())
	a.logger.Infof("P2P host initialized. My peer_id: %s", p2pHost.ID().String())
	a.logger.Infof("P2P announced addresses: %v", p2pHost.Addrs())
	requested, bound := a.P2p.ListenAddresses()
	if hasQUICListener(requested) && !hasQUICListener(bound) {
		a.logger.Warnf("No QUIC listener opened. Requested %v, listening on %v", requested, bound)
	}
	if prefix := a.Conf.VPNPrefix(); prefix.IsValid() {
		derived, ok := a.Conf.DerivedVPNAddr()
		if ok && derived != prefix.Addr() {
			a.logger.Infof("VPN address is %s, the address derived from the peer ID is %s. To switch to it, stop awl and set vpn.ipNet in the config to %s",
				prefix.Addr(), derived, prefix.Masked())
		}
	}

	a.Dns = NewDNSService(a.Conf, a.Eventbus, a.ctx, a.logger)
	if a.Conf.AppType() == config.AppTypeAwlAndroid {
		a.Dns.SetAndroidSystemDNS(a.InitialAndroidSystemDNS)
	}
	if a.Conf.DNS.DisableDNS {
		a.Dns.inactiveReason = "disabled"
	}
	var systemDNSIP netip.Addr
	//nolint:nestif
	if a.Conf.VPNConfig.DisableVPNInterface {
		a.logger.Info("VPN interface is disabled from config")
	} else {
		prefix := a.Conf.VPNPrefix()
		prefixV6, hasIPv6 := a.Conf.VPNPrefixV6()
		interfaceName := a.Conf.VPNConfig.InterfaceName
		a.vpnDevice, err = vpn.NewDevice(tunDevice, interfaceName, a.Conf.VPNConfig.MTU, prefix, prefixV6)
		if err != nil {
			return fmt.Errorf("failed to init vpn: %v", err)
		}
		a.logger.Infof("VPN interface created. Name: %s CIDR: %s", interfaceName, prefix)
		if hasIPv6 {
			a.logger.Infof("VPN interface IPv6: %s", prefixV6)
		}

		a.Tunnel = service.NewTunnel(a.P2p, a.vpnDevice, a.Conf, a.Eventbus)
		if !a.Conf.DNS.DisableDNS {
			systemDNSIP, err = a.setupDNS()
			if err != nil {
				a.logger.Error(err)
				a.Dns.inactiveReason = "setup_failed"
			}
		}
		go a.vpnDevice.ReadTUNPackets(a.Tunnel.HandleReadPackets)
	}

	a.P2p.Bootstrap()

	a.AuthStatus = service.NewAuthStatus(a.P2p, a.Conf, a.Eventbus)
	a.SOCKS5 = service.NewSOCKS5(a.P2p, a.Conf, a.socketMarker())

	p2pHost.SetStreamHandler(protocol.GetStatusMethod, a.AuthStatus.StatusStreamHandler)
	p2pHost.SetStreamHandler(protocol.AuthMethod, a.AuthStatus.AuthStreamHandler)
	if a.Tunnel != nil {
		p2pHost.SetStreamHandler(protocol.TunnelPacketMethod, a.Tunnel.StreamHandler)
	}
	p2pHost.SetStreamHandler(protocol.Socks5PacketMethod, a.SOCKS5.ProxyStreamHandler)
	p2pHost.SetStreamHandler(protocol.Socks5NoAuthMethod, a.SOCKS5.ProxyStreamHandler)

	if a.Tunnel != nil {
		awlevent.WrapSubscriptionToCallback(a.ctx, func(_ interface{}) {
			a.Tunnel.RefreshPeersList()
		}, a.Eventbus, new(awlevent.KnownPeerChanged))
	}

	a.VPNGateway = service.NewVPNGateway(a.Conf, a.Tunnel, a.vpnDevice, a.P2p, a.NetManager, a.Dns)

	// Metrics. Read on every scrape of /metrics, so set up before the API.
	metrics.CollectFrom(
		metrics.NodeInfo{Version: config.Version, PeerID: p2pHost.ID().String(), App: a.Conf.AppType().String()},
		&configMetricsAdapter{conf: a.Conf, authStatus: a.AuthStatus},
		a.P2p,
	)

	handler := api.NewHandler(a.Conf, a.P2p, a.AuthStatus, a.Tunnel, a.SOCKS5, a.LogBuffer, a.Dns, a.VPNGateway)
	a.Api = handler
	err = handler.SetupAPI()
	if err != nil {
		return fmt.Errorf("failed to setup api: %v", err)
	}

	go a.P2p.MaintainBackgroundConnections(a.ctx, a.Conf.P2pNode.ReconnectionIntervalSec*time.Second, a.knownPeersToMaintain, a.isKnownPeer)
	go a.AuthStatus.BackgroundRetryAuthRequests(a.ctx)
	go a.AuthStatus.BackgroundExchangeStatusInfo(a.ctx)
	go a.SOCKS5.ServeConns(a.ctx)

	if systemDNSIP.IsValid() {
		interfaceName, err := a.vpnDevice.InterfaceName()
		if err != nil {
			a.logger.Errorf("failed to get TUN interface name: %v", err)
		} else {
			a.Dns.setupSystemDNS(interfaceName, systemDNSIP, a.newDNSOSConfigurator)
		}
	}

	// VPN Gateway mode setup
	err = a.VPNGateway.SetupAtStartup()
	if err != nil {
		return fmt.Errorf("setup gateway: %v", err)
	}

	a.logger.Info("Application initialized successfully")

	return nil
}

// setupDNS starts the resolver before TUN reads and returns the IP to register
// with the desktop OS, if any.
func (a *Application) setupDNS() (netip.Addr, error) {
	if runtime.GOOS != "android" && a.Conf.DNS.UseHostListener {
		addr, err := a.Dns.startHostDNS()
		if err != nil {
			return netip.Addr{}, fmt.Errorf("start host DNS listener: %w", err)
		}
		if addr.Port() != dnsPort {
			a.logger.Warnf("DNS listens on %s. System DNS requires port %d", a.Conf.DNS.ListenAddress, dnsPort)
			return netip.Addr{}, nil
		}
		return addr.Addr(), nil
	}

	dnsIP := a.Conf.NetstackDNSIP()
	if dnsIP == nil {
		return netip.Addr{}, fmt.Errorf("no free IP for the DNS server in VPN subnet %s, DNS is disabled", a.Conf.VPNConfig.IPNet)
	}
	dnsAddr, ok := netip.AddrFromSlice(dnsIP.To4())
	prefix := a.Conf.VPNPrefix()
	if !ok || !prefix.Contains(dnsAddr) || dnsAddr == prefix.Addr() {
		return netip.Addr{}, fmt.Errorf("invalid DNS server IP %v for %s, DNS is disabled", dnsIP, prefix)
	}
	stack, err := netstack.New(dnsAddr, a.Conf.VPNConfig.MTU, a.vpnDevice.WriteRawPacket)
	if err != nil {
		return netip.Addr{}, fmt.Errorf("create DNS netstack, DNS is disabled: %w", err)
	}
	if err := a.Dns.startNetstackDNS(stack); err != nil {
		stack.Close()
		return netip.Addr{}, fmt.Errorf("start DNS on the netstack, DNS is disabled: %w", err)
	}
	a.netstack = stack
	a.Tunnel.SetNetstackHandler(stack.Addr(), stack)
	if runtime.GOOS == "android" {
		// VpnService registers this address via addDnsServer before Init.
		// The unprotected upstream socket follows the VPN in gateway client mode.
		a.Dns.mu.Lock()
		a.Dns.isAwlDNSSetAsSystem = true
		a.Dns.mu.Unlock()
		return netip.Addr{}, nil
	}
	return stack.Addr(), nil
}

func (a *Application) SetupLoggerAndConfig(appType config.AppType) *log.ZapEventLogger {
	a.Eventbus = eventbus.NewBus()
	// Config
	conf, loadConfigErr := config.LoadConfig(appType, a.Eventbus)
	if loadConfigErr != nil {
		conf = config.NewConfig(appType, a.Eventbus)
	}

	// Logger
	a.LogBuffer = ringbuffer.New(logBufSize)
	syncer := zapcore.NewMultiWriteSyncer(
		zapcore.Lock(zapcore.AddSync(os.Stdout)),
		zapcore.AddSync(a.LogBuffer),
	)

	encoderConfig := zap.NewDevelopmentEncoderConfig()
	encoderConfig.EncodeTime = func(t time.Time, enc zapcore.PrimitiveArrayEncoder) {
		enc.AppendString(t.Format("2006-01-02 15:04:05.99"))
	}
	consoleEncoder := zapcore.NewConsoleEncoder(encoderConfig)
	zapCore := zapcore.NewCore(consoleEncoder, syncer, zapcore.InfoLevel)

	lvl := conf.LogLevel()
	opts := []zap.Option{zap.AddStacktrace(zapcore.ErrorLevel)}
	if conf.DevMode() {
		opts = append(opts, zap.Development())
	}

	log.SetupLogging(zapCore, func(name string) zapcore.Level {
		if strings.HasPrefix(name, "awl") {
			return lvl
		}
		switch name {
		case "swarm2", "relay", "connmgr", "autonat":
			return zapcore.WarnLevel
		default:
			return zapcore.InfoLevel
		}
	},
		opts...,
	)

	a.logger = log.Logger("awl")
	a.Conf = conf

	if errors.Is(loadConfigErr, fs.ErrNotExist) {
		// First run: there is simply no config yet.
		a.logger.Infof("no config file found, creating new one")
	} else if loadConfigErr != nil {
		// The file is there but unusable. We are about to run with a new
		// identity and no known peers, and the first save will overwrite the
		// old file, so this is data loss and must not read as a routine
		// warning. LoadConfig has already copied a corrupted config aside.
		a.logger.Errorf("failed to read existing config file, starting with a new one "+
			"(previous identity and known peers will not be used): %v", loadConfigErr)
	}
	a.logger.Infof("Anywherelan %s (%s %s-%s)", config.Version, runtime.Version(), runtime.GOOS, runtime.GOARCH)
	a.logger.Infof("Initializing app in %s directory", conf.DataDir())

	return a.logger
}

func (a *Application) Ctx() context.Context {
	return a.ctx
}

// NetstackDNSServerIP returns the in-tunnel DNS server address used by Android,
// or nil when no DNS resolver is running on the netstack.
func (a *Application) NetstackDNSServerIP() net.IP {
	if a.netstack == nil || a.Dns.AwlDNSAddress() == "" {
		return nil
	}
	return net.IP(a.netstack.Addr().AsSlice())
}

func (a *Application) Close() {
	a.Conf.Save()
	// Teardown VPN gateway routes first (restore direct internet before shutting down P2P)
	if a.VPNGateway != nil {
		a.VPNGateway.TeardownAtShutdown()
	}
	if a.ctxCancel != nil {
		a.ctxCancel()
	}
	if a.Api != nil {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		err := a.Api.Shutdown(ctx)
		if err != nil {
			a.logger.Errorf("closing api server: %v", err)
		}
	}
	metrics.StopCollecting()

	// Restore system DNS while the resolver and the TUN are still reachable.
	if a.Dns != nil {
		a.Dns.Close()
	}
	if a.Tunnel != nil {
		a.Tunnel.Close()
	}
	if a.SOCKS5 != nil {
		a.SOCKS5.Close()
	}

	if a.P2p != nil {
		err := a.P2p.Close()
		if err != nil {
			a.logger.Errorf("closing p2p server: %v", err)
		}
	}
	if a.netstack != nil {
		a.netstack.Close()
	}
	if a.vpnDevice != nil {
		err := a.vpnDevice.Close()
		if err != nil {
			a.logger.Errorf("closing vpn: %v", err)
		}
	}
	a.Conf.Close()
}

// Inbound stream limits for the auth and status protocols, see resourceLimits.
const (
	maxInboundAuthStreams          = 32
	maxInboundAuthStreamsPerPeer   = 2
	maxInboundStatusStreams        = 128
	maxInboundStatusStreamsPerPeer = 4
)

// resourceLimits leaves everything unlimited except the number of concurrent
// inbound auth and status streams, in total and per peer. The per-peer limit
// keeps one peer from taking every slot. Status allows more per peer: a peer
// starts an exchange on each new connection, and it often has several.
//
// A stream over the limit is reset before our handler; the sender retries
// with the next background exchange.
func resourceLimits() rcmgr.ConcreteLimitConfig {
	return rcmgr.PartialLimitConfig{
		Protocol: map[libp2pProtocol.ID]rcmgr.ResourceLimits{
			protocol.AuthMethod:      {StreamsInbound: maxInboundAuthStreams},
			protocol.GetStatusMethod: {StreamsInbound: maxInboundStatusStreams},
		},
		ProtocolPeer: map[libp2pProtocol.ID]rcmgr.ResourceLimits{
			protocol.AuthMethod:      {StreamsInbound: maxInboundAuthStreamsPerPeer},
			protocol.GetStatusMethod: {StreamsInbound: maxInboundStatusStreamsPerPeer},
		},
	}.Build(rcmgr.InfiniteLimits)
}

// socketMarker returns what marks awl's own sockets, libp2p and exit node
// dials, so their traffic bypasses the VPN gateway client routes. Marking
// happens on every new socket, so connections opened before the gateway client
// is turned on at runtime are already exempt. It is nil when the VPN interface
// is disabled: there is no gateway client then, and on Linux SO_MARK needs
// CAP_NET_ADMIN or CAP_NET_RAW, which awl without root doesn't have.
func (a *Application) socketMarker() service.SocketMarker {
	if a.Conf.VPNConfig.DisableVPNInterface {
		return nil
	}
	return a.NetManager
}

func hasQUICListener(addrs []multiaddr.Multiaddr) bool {
	for _, addr := range addrs {
		if len(addr) == 0 {
			continue
		}
		switch addr[len(addr)-1].Protocol().Code {
		case multiaddr.P_QUIC_V1, multiaddr.P_QUIC:
			return true
		}
	}
	return false
}

func (a *Application) makeP2pHostConfig() p2p.HostConfig {
	// TODO: use persistent datastore. Check out badger2. Old badger datastore constantly use disk io
	peerstore, err := pstoremem.NewPeerstore()
	if err != nil {
		panic(err)
	}

	mgr, err := rcmgr.NewResourceManager(rcmgr.NewFixedLimiter(resourceLimits()))
	if err != nil {
		panic(err)
	}

	var socketControl func(network, address string, c syscall.RawConn) error
	if marker := a.socketMarker(); marker != nil {
		socketControl = marker.ControlFunc()
	}

	dhtMode := dht.ModeAuto
	if a.Conf.P2pNode.DHTMode == config.DHTModeClient {
		dhtMode = dht.ModeClient
	}

	bootstrapPeers := a.Conf.GetBootstrapPeers()
	resolver := p2p.NewDNSResolver(a.ctx, peerstore, bootstrapPeers, &net.Dialer{Control: socketControl}, a.p2pDNSServers...)
	return p2p.HostConfig{
		PrivKeyBytes:             a.Conf.PrivKey(),
		ListenAddrs:              a.Conf.GetListenAddresses(),
		UserAgent:                config.UserAgent,
		BootstrapPeers:           bootstrapPeers,
		AllowEmptyBootstrapPeers: a.AllowEmptyBootstrapPeers,
		EnableAutoRelay:          true,
		SocketControlFunc:        socketControl,
		VPNPrefixes:              a.vpnPrefixes(),
		Libp2pOpts: append([]libp2p.Option{
			libp2p.MultiaddrResolver(resolver),
			libp2p.EnableRelay(),
			libp2p.EnableAutoNATv2(),
			libp2p.ResourceManager(mgr),
			// WithTracer alone replaces the default Prometheus tracer.
			libp2p.EnableHolePunching(holepunch.WithMetricsAndEventTracer(
				holepunch.NewMetricsTracer(holepunch.WithRegisterer(prometheus.DefaultRegisterer)),
				a.P2p.HolePunchTracer(),
			)),
			libp2p.NATPortMap(),
			libp2p.PrometheusRegisterer(prometheus.DefaultRegisterer),
		}, a.ExtraLibp2pOpts...),
		ConnManager: struct {
			LowWater    int
			HighWater   int
			GracePeriod time.Duration
		}{
			LowWater:    50,
			HighWater:   100,
			GracePeriod: time.Minute,
		},
		Peerstore:    peerstore,
		DHTDatastore: dssync.MutexWrap(ds.NewMapDatastore()),
		DHTOpts:      []dht.Option{dht.Mode(dhtMode)},
	}
}

// vpnPrefixes returns our IPv4 and IPv6 addresses on the awl interface with
// the prefix length of the awl subnets.
func (a *Application) vpnPrefixes() []netip.Prefix {
	var prefixes []netip.Prefix
	if prefix := a.Conf.VPNPrefix(); prefix.IsValid() {
		prefixes = append(prefixes, prefix)
	}
	if prefixV6, ok := a.Conf.VPNPrefixV6(); ok {
		prefixes = append(prefixes, prefixV6)
	}

	return prefixes
}

// knownPeersToMaintain lists the known peers for P2p to keep connected.
func (a *Application) knownPeersToMaintain() []p2p.KnownPeer {
	a.Conf.RLock()
	defer a.Conf.RUnlock()

	now := time.Now()
	knownPeers := make([]p2p.KnownPeer, 0, len(a.Conf.KnownPeers))
	for _, kp := range a.Conf.KnownPeers {
		p := p2p.KnownPeer{
			ID:    kp.PeerId(),
			Eager: kp.ReconnectEagerly(now),
		}
		knownPeers = append(knownPeers, p)
	}

	return knownPeers
}

// isKnownPeer tells P2p whether the peer is known.
func (a *Application) isKnownPeer(peerID peer.ID) bool {
	_, ok := a.Conf.GetPeer(peerID.String())
	return ok
}

type DNSService struct {
	conf     *config.Config
	eventbus awlevent.Bus
	ctx      context.Context
	logger   *log.ZapEventLogger

	mu                    sync.Mutex
	systemDNSIP           netip.Addr
	dnsOsConfigurator     dns.OSConfigurator
	dnsResolver           *awldns.Resolver
	configuredUpstream    string
	upstreamDNS           string
	androidSystemDNS      []netip.Addr
	androidUpstreamReason string
	isAwlDNSSetAsSystem   bool
	inactiveReason        string
	// forceUpstream selects the configured upstream in gateway mode. On desktop
	// it also enables full DNS capture.
	forceUpstream bool
}

func NewDNSService(conf *config.Config, eventbus awlevent.Bus, ctx context.Context, logger *log.ZapEventLogger) *DNSService {
	return &DNSService{conf: conf, eventbus: eventbus, ctx: ctx, logger: logger}
}

func (a *DNSService) startNetstackDNS(stack *netstack.Stack) error {
	udpConn, err := stack.ListenUDP(dnsPort)
	if err != nil {
		return fmt.Errorf("listen on UDP port %d: %w", dnsPort, err)
	}
	tcpListener, err := stack.ListenTCP(dnsPort)
	if err != nil {
		_ = udpConn.Close()
		return fmt.Errorf("listen on TCP port %d: %w", dnsPort, err)
	}
	addr := netip.AddrPortFrom(stack.Addr(), dnsPort)
	return a.startDNS(udpConn, tcpListener, addr, addr)
}

// startHostDNS returns the address to query, using loopback for a wildcard bind.
func (a *DNSService) startHostDNS() (netip.AddrPort, error) {
	addr, err := netip.ParseAddrPort(a.conf.DNS.ListenAddress)
	if err != nil || addr.Port() == 0 {
		return netip.AddrPort{}, fmt.Errorf("invalid dns.listenAddress %q, expected an IP address and a nonzero port", a.conf.DNS.ListenAddress)
	}
	udpConn, err := net.ListenPacket("udp", addr.String())
	if err != nil {
		return netip.AddrPort{}, fmt.Errorf("listen on UDP %s: %w", addr, err)
	}
	tcpListener, err := net.Listen("tcp", addr.String())
	if err != nil {
		_ = udpConn.Close()
		return netip.AddrPort{}, fmt.Errorf("listen on TCP %s: %w", addr, err)
	}
	queryIP := addr.Addr().Unmap()
	switch queryIP {
	case netip.IPv4Unspecified():
		queryIP = netip.AddrFrom4([4]byte{127, 0, 0, 1})
	case netip.IPv6Unspecified():
		queryIP = netip.IPv6Loopback()
	}
	queryAddr := netip.AddrPortFrom(queryIP, addr.Port())
	return queryAddr, a.startDNS(udpConn, tcpListener, addr, queryAddr)
}

func (a *DNSService) startDNS(udpConn net.PacketConn, tcpListener net.Listener, bindAddr, queryAddr netip.AddrPort) error {
	a.mu.Lock()
	defer a.mu.Unlock()

	resolver, err := awldns.NewResolverFromListeners(udpConn, tcpListener, bindAddr.String())
	if err != nil {
		return err
	}
	a.dnsResolver = resolver
	a.inactiveReason = ""
	a.configuredUpstream = a.checkDNSUpstream(bindAddr, queryAddr)
	a.upstreamDNS = a.configuredUpstream
	if a.conf.AppType() == config.AppTypeAwlAndroid {
		a.conf.RLock()
		a.forceUpstream = a.conf.VPNGateway.ClientEnabled
		a.conf.RUnlock()
	}
	a.refreshDNSConfigLocked()
	a.subscribeToDNSNamesChanges()

	return nil
}

func (a *DNSService) setupSystemDNS(interfaceName string, ip netip.Addr, newConfigurator func(string, *tseventbus.Bus) (dns.OSConfigurator, error)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.conf.RLock()
	a.forceUpstream = a.conf.VPNGateway.ClientEnabled
	a.conf.RUnlock()

	// In direct mode on Linux the configurator watches /etc/resolv.conf and
	// publishes TrampleDNS when another program overwrites it. Events come
	// asynchronously and may arrive after Close.
	dnsBus := tseventbus.New()
	tseventbus.SubscribeFunc(dnsBus.Client("awl"), func(dns.TrampleDNS) {
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.dnsOsConfigurator == nil || !a.isAwlDNSSetAsSystem {
			return
		}
		a.logger.Infof("system dns config was overwritten by another program, setting awl dns again")
		a.applyOSDNSConfigLocked()
	})

	if newConfigurator == nil {
		newConfigurator = func(interfaceName string, bus *tseventbus.Bus) (dns.OSConfigurator, error) {
			tsLogger := log.Logger("ts/dnsconf")
			return dns.NewOSConfigurator(tsLogger.Infof, nil, bus, policyclient.NoPolicyClient{}, &controlknobs.Knobs{}, interfaceName)
		}
	}
	configurator, err := newConfigurator(interfaceName, dnsBus)
	if err != nil {
		a.logger.Errorf("unable to create dns os configurator: %v", err)
		return
	}
	a.dnsOsConfigurator = configurator
	a.systemDNSIP = ip
	a.applyOSDNSConfigLocked()
}

func (a *DNSService) checkDNSUpstream(bindAddr, queryAddr netip.AddrPort) string {
	upstream := a.conf.DNS.UpstreamDNSAddress
	addr, err := netip.ParseAddrPort(upstream)
	if err != nil {
		return upstream
	}
	addr = netip.AddrPortFrom(addr.Addr().Unmap(), addr.Port())
	bindAddr = netip.AddrPortFrom(bindAddr.Addr().Unmap(), bindAddr.Port())
	if addr != bindAddr && addr != queryAddr {
		return upstream
	}
	fallback := netip.MustParseAddrPort(awldns.DefaultUpstreamDNSAddress)
	if fallback == bindAddr || fallback == queryAddr {
		a.logger.Warnf("configured DNS upstream %s points to the local resolver, set a different upstream", upstream)
		return ""
	}
	a.logger.Warnf("configured DNS upstream %s points to the local resolver, using %s", upstream, fallback)
	return awldns.DefaultUpstreamDNSAddress
}

// applyOSDNSConfigLocked selects the upstream before publishing the DNS
// policy to the OS. Caller must hold a.mu and have a non-nil dnsOsConfigurator.
func (a *DNSService) applyOSDNSConfigLocked() {
	supportsSplitDNS := a.dnsOsConfigurator.SupportsSplitDNS()

	var baseNameservers []netip.Addr
	var baseSearchDomains []dnsname.FQDN
	if !supportsSplitDNS {
		baseOSConfig, err := a.dnsOsConfigurator.GetBaseConfig()
		if err != nil {
			a.logger.Errorf("get base config from os configurator, abort setting os dns: %v", err)
			return
		}
		a.logger.Infof("os does not support split dns. base config: %v", baseOSConfig)
		baseNameservers = baseOSConfig.Nameservers
		// Our config replaces the system one here, so keep its search domains:
		// short LAN names like "nas" must still expand to "nas.lan".
		baseSearchDomains = baseOSConfig.SearchDomains
	}

	matchDomains, upstream := chooseDNSPolicy(a.forceUpstream, supportsSplitDNS, baseNameservers, a.configuredUpstream, a.systemDNSIP)
	if upstream != a.upstreamDNS {
		a.upstreamDNS = upstream
		a.refreshDNSConfigLocked()
	}

	// TODO: consider setting SearchDomains = ["awl."] so peers resolve by bare
	// short name (e.g. "mypeer" -> "mypeer.awl") instead of requiring the full
	// .awl suffix. SearchDomains expands single-label queries into FQDNs and is
	// additive to the OS's existing search list (distinct from MatchDomains,
	// which only routes which zones reach the awl resolver). Would likely want a
	// config toggle to gate it.
	//
	// TODO: consider pushing admin.awl into Hosts (a static FQDN->IP map applied
	// to /etc/hosts) instead of (or in addition to) injecting
	// AdminHttpServerDomainName into the resolver name mapping in
	// Config.DNSNamesMapping — that would make the admin UI name resolvable even
	// when the awl :53 resolver itself is not reachable.
	newOSConfig := dns.OSConfig{
		Nameservers:   []netip.Addr{a.systemDNSIP},
		SearchDomains: baseSearchDomains,
		MatchDomains:  matchDomains,
	}
	if err := a.dnsOsConfigurator.SetDNS(newOSConfig); err != nil {
		a.logger.Errorf("set dns config to os configurator: %v", err)
		return
	}
	a.logger.Infof("successfully set dns config to os (forceUpstream=%v, upstream=%s, matchDomains=%v)",
		a.forceUpstream, a.upstreamDNS, matchDomains)
	a.isAwlDNSSetAsSystem = true
}

// chooseDNSPolicy decides which domains the awl resolver should capture and
// which upstream it forwards non-.awl queries to.
//
//   - forceUpstream (VPN gateway client mode): capture everything
//     (MatchDomains=nil) and forward to the configured public upstream so DNS
//     goes through the tunnel — no leak.
//   - split-DNS supported: capture only .awl; other queries are handled by the
//     OS resolver directly, so the awl upstream is unused (kept as the
//     configured default for completeness).
//   - split-DNS unsupported: capture everything and forward to the system's
//     first base nameserver, falling back to the configured default when the OS
//     reports none.
func chooseDNSPolicy(forceUpstream, supportsSplitDNS bool, base []netip.Addr, upstreamCfg string, listenerIP netip.Addr) (matchDomains []dnsname.FQDN, upstream string) {
	awlFQDN, err := dnsname.ToFQDN(awldns.LocalDomain)
	if err != nil {
		panic(err)
	}

	if forceUpstream {
		return nil, upstreamCfg
	}
	if supportsSplitDNS {
		return []dnsname.FQDN{awlFQDN}, upstreamCfg
	}
	// No split DNS: use the first base nameserver other than our own
	// listener, which can remain in the OS configuration after a crash.
	// TODO: use all nameservers in awldns resolver proxy
	for _, addr := range base {
		if addr.Unmap() != listenerIP {
			return nil, net.JoinHostPort(addr.String(), awldns.DefaultDNSPort)
		}
	}
	return nil, upstreamCfg
}

// ForceUpstreamDNS selects the configured upstream for gateway traffic. On
// desktop it also updates the system DNS settings to route all queries to awl.
func (a *DNSService) ForceUpstreamDNS(enabled bool) error {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.dnsResolver == nil || a.forceUpstream == enabled {
		return nil
	}
	a.forceUpstream = enabled
	if a.conf.AppType() == config.AppTypeAwlAndroid {
		a.resetAndroidUpstreamLocked()
		return nil
	}

	// Routes have already changed. Drop old sockets before any blocking OS calls.
	a.dnsResolver.ResetUpstream()
	if a.dnsOsConfigurator != nil && a.isAwlDNSSetAsSystem {
		a.applyOSDNSConfigLocked()
	}
	return nil
}

// NotifyNetworkChanged drops DNS connections after a change of network,
// exit node or TUN that leaves the DNS policy unchanged.
func (a *DNSService) NotifyNetworkChanged() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.dnsResolver != nil {
		a.dnsResolver.ResetUpstream()
	}
}

// SetPrivateDNSStrict updates the system DNS status after Android installs its VPN interface.
func (a *DNSService) SetPrivateDNSStrict(strict bool) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.dnsResolver == nil {
		return
	}
	if strict {
		a.inactiveReason = "private_dns"
	} else {
		a.inactiveReason = ""
	}
	enabled := !strict
	if a.isAwlDNSSetAsSystem == enabled {
		return
	}
	a.isAwlDNSSetAsSystem = enabled
	if strict {
		a.logger.Info("Android Private DNS is set to a hostname, awl DNS is off and .awl names do not resolve")
	} else {
		a.logger.Info("Android Private DNS is no longer in strict mode. awl DNS handles .awl names again")
	}
}

// SetAndroidSystemDNS also signals a change of physical network, even when
// the new network advertises the same DNS servers.
func (a *DNSService) SetAndroidSystemDNS(servers []netip.Addr) {
	a.mu.Lock()
	defer a.mu.Unlock()

	a.androidSystemDNS = slices.Clone(servers)
	if a.dnsResolver != nil {
		a.resetAndroidUpstreamLocked()
	}
}

func (a *DNSService) resetAndroidUpstreamLocked() {
	prev := a.upstreamDNS
	a.refreshDNSConfigLocked()
	if a.upstreamDNS == prev {
		// ReceiveConfiguration already replaces the client when the address changes.
		a.dnsResolver.ResetUpstream()
	}
}

func (a *DNSService) androidUpstreamLocked() (address, reason string) {
	if a.forceUpstream {
		return a.configuredUpstream, "gateway enabled"
	}
	local := a.dnsResolver.DNSAddress()
	for _, ip := range a.androidSystemDNS {
		ip = ip.Unmap()
		if !ip.Is4() || !ip.IsGlobalUnicast() {
			continue
		}
		addr := netip.AddrPortFrom(ip, dnsPort).String()
		if addr != local {
			return addr, "physical network DNS"
		}
	}
	return a.configuredUpstream, "no suitable IPv4 network DNS"
}

// subscribeToDNSNamesChanges refreshes the resolver whenever the names it
// serves change: those of known peers and our own name.
func (a *DNSService) subscribeToDNSNamesChanges() {
	refresh := func(_ interface{}) {
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.dnsResolver != nil {
			a.refreshDNSConfigLocked()
		}
	}
	awlevent.WrapSubscriptionToCallback(a.ctx, refresh, a.eventbus, new(awlevent.KnownPeerChanged))
	awlevent.WrapSubscriptionToCallback(a.ctx, refresh, a.eventbus, new(awlevent.NodeNameChanged))
}

func (a *DNSService) refreshDNSConfigLocked() {
	if a.dnsResolver == nil {
		a.logger.DPanicf("called refreshDNSConfig with nil resolver %v", a.dnsResolver)
		return
	}
	if a.conf.AppType() == config.AppTypeAwlAndroid {
		upstream, reason := a.androidUpstreamLocked()
		if upstream != a.upstreamDNS || reason != a.androidUpstreamReason {
			a.logger.Infof("Android DNS upstream %s (%s)", upstream, reason)
			a.upstreamDNS, a.androidUpstreamReason = upstream, reason
		}
	}
	dnsNamesMapping := a.conf.DNSNamesMapping()
	dnsNamesMappingV6 := a.conf.DNSNamesMappingV6()
	a.dnsResolver.ReceiveConfiguration(a.upstreamDNS, dnsNamesMapping, dnsNamesMappingV6)
}

func (a *DNSService) Close() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.dnsOsConfigurator != nil {
		err := a.dnsOsConfigurator.Close()
		if err != nil {
			a.logger.Errorf("closing dns configurator: %v", err)
		}
		a.dnsOsConfigurator = nil
	}
	if a.dnsResolver != nil {
		a.dnsResolver.Close()
		a.dnsResolver = nil
	}
	a.isAwlDNSSetAsSystem = false
	a.inactiveReason = ""
}

// AwlDNSAddress returns the resolver address (ip:port) to display in the
// status API/UI/CLI, empty until both resolver servers are up.
func (a *DNSService) AwlDNSAddress() string {
	address, _, _ := a.DNSStatus()
	return address
}

func (a *DNSService) IsAwlDNSSetAsSystem() bool {
	_, installed, _ := a.DNSStatus()
	return installed
}

// DNSStatus snapshots the related fields for peer_info under one lock.
func (a *DNSService) DNSStatus() (address string, installed bool, inactiveReason string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.dnsResolver != nil {
		address = a.dnsResolver.DNSAddress()
	}
	return address, a.isAwlDNSSetAsSystem, a.inactiveReason
}

// configMetricsAdapter implements metrics.ConfigMetrics by combining Config and AuthStatus.
type configMetricsAdapter struct {
	conf       *config.Config
	authStatus *service.AuthStatus
}

func (a *configMetricsAdapter) GetKnownPeersSnapshot() (total, confirmed int, peerIDs []peer.ID) {
	a.conf.RLock()
	defer a.conf.RUnlock()
	total = len(a.conf.KnownPeers)
	peerIDs = make([]peer.ID, 0, total)
	for _, kp := range a.conf.KnownPeers {
		peerIDs = append(peerIDs, kp.PeerId())
		if kp.Confirmed {
			confirmed++
		}
	}
	return
}

func (a *configMetricsAdapter) GetBlockedPeersCount() int {
	a.conf.RLock()
	defer a.conf.RUnlock()
	return len(a.conf.BlockedPeers)
}

func (a *configMetricsAdapter) GetAuthRequestCounts() (ingoing, outgoing int) {
	return a.authStatus.GetAuthRequestCounts()
}
