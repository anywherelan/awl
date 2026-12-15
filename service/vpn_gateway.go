package service

import (
	"fmt"
	"net/netip"
	"runtime"
	"slices"
	"strings"
	"sync"

	"github.com/ipfs/go-log/v2"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/anywherelan/awl/config"
	"github.com/anywherelan/awl/entity"
	"github.com/anywherelan/awl/vpn"
)

// DNSReconfigurer is the narrow slice of the DNS service the gateway needs to
// prevent DNS leaks in client mode. Implemented by awl.DNSService; injected to
// avoid a service -> awl import cycle. May be nil.
type DNSReconfigurer interface {
	// ForceUpstreamDNS selects the configured upstream in gateway mode and
	// restores the normal DNS policy when the client is disabled.
	ForceUpstreamDNS(enabled bool) error
}

// NetManager is the slice of *netstate.Manager the gateway service needs: the
// runtime apply/revert of the OS-level client routes and server NAT. All
// methods are idempotent. Declared consumer-side so tests can substitute a
// bookkeeping-only fake.
type NetManager interface {
	EnableClientRoutes(tunIfName string) error
	DisableClientRoutes() error
	ClientRoutesActive() bool
	EnableServerNAT(awlPrefix, awlPrefix6 netip.Prefix, tunIfName string) error
	DisableServerNAT() error
	ServerNATActive() bool
	SetServerLANAccess(peers []netip.Addr) error
}

// VPNGateway owns the lifecycle of VPN gateway mode (both client and server
// sides): the glue that ties the OS-level state (applied via the netstate
// manager) to the persisted VPNGatewayConfig and the Tunnel's runtime peer
// state.
//
// Responsibility split:
//   - Tunnel owns the packet-path state (gateway peer pointer, fwmark
//     forwarding decisions, connectivity observation via p2p events).
//   - The netstate manager owns the OS-level state itself (routes, NAT).
//   - VPNGateway orchestrates: config, tunnel binding, DNS policy and the
//     manager calls, from the API and from Application.Init / Close.
//
// VPNGateway calls into Tunnel for the runtime bind/unbind operations
// (SetVPNGatewayPeer / ClearVPNGatewayPeer / SetVPNGatewayServerEnabled).
// When the VPN interface is disabled, Tunnel is nil and VPNGateway writes
// directly to the config — the API endpoints still succeed, persistence still
// works, and the next start with a real TUN will pick the values up.
type VPNGateway struct {
	conf       *config.Config
	tunnel     *Tunnel
	device     *vpn.Device
	p2p        P2p
	netManager NetManager
	dns        DNSReconfigurer
	logger     *log.ZapEventLogger

	// mu serialises apply/teardown transactions (config + tunnel binding +
	// DNS + manager calls) across the API, startup and shutdown paths.
	// Connectivity to the bound gateway peer is observed via p2p events
	// inside Tunnel — no background goroutine here.
	mu sync.Mutex
}

// NewVPNGateway constructs a VPNGateway service. tunnel may be nil when the
// VPN interface is disabled; the API methods still work but only update the
// persisted config.
func NewVPNGateway(conf *config.Config, tunnel *Tunnel, device *vpn.Device, p2p P2p, netManager NetManager, dns DNSReconfigurer) *VPNGateway {
	return &VPNGateway{
		conf:       conf,
		tunnel:     tunnel,
		device:     device,
		p2p:        p2p,
		netManager: netManager,
		dns:        dns,
		logger:     log.Logger("awl/service/vpn_gateway"),
	}
}

// VPNGatewayClientSupported reports whether client-side VPN gateway mode can run on this OS/build.
func VPNGatewayClientSupported() error {
	switch runtime.GOOS {
	case "linux", "android", "windows":
		return nil
	case "darwin":
		return fmt.Errorf("VPN gateway client mode is not yet supported on macOS")
	default:
		return fmt.Errorf("VPN gateway client mode is not supported on %s", runtime.GOOS)
	}
}

// VPNGatewayServerSupported reports whether server-side VPN gateway mode can
// run on this OS/build. Linux (iptables NAT) and Windows (WFP + WinNAT);
// Android exit-node support requires root or special system config, macOS
// lacks NAT/route glue.
func VPNGatewayServerSupported() error {
	switch runtime.GOOS {
	case "linux", "windows":
		return nil
	default:
		return fmt.Errorf("VPN gateway server mode is not supported on %s", runtime.GOOS)
	}
}

// VPNGatewaySupported reports whether any part of the VPN gateway feature set
// (client or server) can run on this OS/build. Callers that need a specific
// side must use VPNGatewayClientSupported / VPNGatewayServerSupported — the
// tray menu already gates client and server entries separately.
func VPNGatewaySupported() error {
	if VPNGatewayClientSupported() == nil || VPNGatewayServerSupported() == nil {
		return nil
	}
	return VPNGatewayServerSupported()
}

// ListAvailableVPNGateways returns peers that are currently a valid VPN
// gateway target — i.e. they allow being used as an exit node and have VPN
// gateway server enabled on their side. Peers that allow exit-node use only
// for SOCKS5 are not included here. Returned slice is sorted by connected
// first, then by display name.
func (g *VPNGateway) ListAvailableVPNGateways() []entity.AvailableVPNGateway {
	g.conf.RLock()
	gateways := []entity.AvailableVPNGateway{}
	for _, kp := range g.conf.KnownPeers {
		if !kp.CanUseAsVPNGateway() {
			continue
		}
		gateways = append(gateways, entity.AvailableVPNGateway{
			PeerID:    kp.PeerID,
			PeerName:  kp.DisplayName(),
			Connected: g.p2p.IsConnected(kp.PeerId()),
		})
	}
	g.conf.RUnlock()

	slices.SortFunc(gateways, func(a, b entity.AvailableVPNGateway) int {
		if a.Connected != b.Connected {
			if a.Connected {
				return -1
			}
			return 1
		}
		return strings.Compare(a.PeerName, b.PeerName)
	})
	return gateways
}

// EnableClient turns on VPN gateway client mode using the given peer as the
// gateway, applying OS-level routes immediately. Atomic: rolls back the
// tunnel binding on apply failure. The peer must allow us to use it as a
// gateway, see checkGatewayAllowed.
//
// On android the OS-level apply (the netstate manager's routes / marking) is a
// no-op — routing is owned by the host's VpnService.Builder. This call flips
// the in-memory tunnel binding and persists config; the host then re-establishes
// the VpnService with the new routes and hot-swaps the fresh tun fd into the
// running app (see cmd/gomobile-lib UpdateTunDevice and vpn.SwappableTUN), so the
// change takes effect without restarting the daemon.
func (g *VPNGateway) EnableClient(gatewayPeerID peer.ID) error {
	if err := VPNGatewayClientSupported(); err != nil {
		return err
	}
	if err := g.checkGatewayAllowed(gatewayPeerID); err != nil {
		return err
	}
	return g.bindClient(gatewayPeerID)
}

// checkGatewayAllowed returns an error if the peer does not allow us to use it
// as a VPN gateway, as of the last status exchange. An unknown peer is left to
// Tunnel.SetVPNGatewayPeer.
func (g *VPNGateway) checkGatewayAllowed(gatewayPeerID peer.ID) error {
	kp, ok := g.conf.GetPeer(gatewayPeerID.String())
	if !ok || kp.CanUseAsVPNGateway() {
		return nil
	}
	return fmt.Errorf("peer %s is not currently a valid VPN gateway "+
		"(AllowedUsingAsExitNode=%v, RemoteVPNGatewayServerEnabled=%v)",
		gatewayPeerID, kp.AllowedUsingAsExitNode, kp.RemoteVPNGatewayServerEnabled)
}

// bindClient is EnableClient without the permission check.
func (g *VPNGateway) bindClient(gatewayPeerID peer.ID) error {
	g.mu.Lock()
	defer g.mu.Unlock()

	if g.tunnel == nil {
		return fmt.Errorf("VPN interface is disabled, cannot enable gateway")
	}
	prevPeerID := g.clientGatewayPeerID()
	if err := g.tunnel.SetVPNGatewayPeer(gatewayPeerID); err != nil {
		return err
	}
	if err := g.applyClient(); err != nil {
		g.tunnel.ClearVPNGatewayPeer()
		return err
	}

	if prevPeerID == "" || prevPeerID == gatewayPeerID.String() {
		g.logger.Infof("VPN gateway client mode enabled, gateway peer: %s", g.peerLabel(gatewayPeerID.String()))
	} else {
		g.logger.Infof("VPN gateway peer changed from %s to %s", g.peerLabel(prevPeerID), g.peerLabel(gatewayPeerID.String()))
	}
	return nil
}

// clientGatewayPeerID returns the gateway peer ID from the config, or "" when
// client mode is off.
func (g *VPNGateway) clientGatewayPeerID() string {
	g.conf.RLock()
	defer g.conf.RUnlock()
	if !g.conf.VPNGateway.ClientEnabled {
		return ""
	}
	return g.conf.VPNGateway.GatewayPeerID
}

// peerLabel formats a peer for logs as "name (peer ID)".
func (g *VPNGateway) peerLabel(peerID string) string {
	kp, ok := g.conf.GetPeer(peerID)
	if !ok {
		return peerID
	}
	return fmt.Sprintf("%s (%s)", kp.DisplayName(), peerID)
}

// DisableClient turns off VPN gateway client mode and persists the choice.
// Tears OS-level state down first so return traffic from the gateway peer can
// still flow while we still hold the tunnel binding; once routes are gone,
// packets fall back to the regular awl path. Idempotent. Handles tunnel==nil
// (VPN interface disabled) by writing the config directly.
func (g *VPNGateway) DisableClient() {
	prevPeerID := g.clientGatewayPeerID()
	if g.tunnel != nil {
		g.teardownClient(true)
	} else {
		g.conf.Lock()
		g.conf.VPNGateway.ClientEnabled = false
		g.conf.VPNGateway.GatewayPeerID = ""
		g.conf.Save()
		g.conf.Unlock()
	}

	if prevPeerID == "" {
		g.logger.Infof("VPN gateway client mode disabled, it was not enabled")
	} else {
		g.logger.Infof("VPN gateway client mode disabled, gateway peer was: %s", g.peerLabel(prevPeerID))
	}
}

// SetServerEnabled toggles whether this node serves as a VPN gateway for
// permitted peers. Persisted; the new value propagates to other peers via the
// next status exchange. NAT / iptables state is (re)applied at runtime — no
// restart required. Handles tunnel==nil (VPN interface disabled) by writing
// the config directly.
func (g *VPNGateway) SetServerEnabled(enabled bool) error {
	if enabled {
		if err := VPNGatewayServerSupported(); err != nil {
			return err
		}
		if err := g.applyServer(); err != nil {
			return err
		}
		if g.tunnel != nil {
			g.tunnel.SetVPNGatewayServerEnabled(true)
		} else {
			g.conf.Lock()
			g.conf.VPNGateway.ServerEnabled = true
			g.conf.Save()
			g.conf.Unlock()
		}
		return nil
	}

	if g.tunnel != nil {
		g.tunnel.SetVPNGatewayServerEnabled(false)
	} else {
		g.conf.Lock()
		g.conf.VPNGateway.ServerEnabled = false
		g.conf.Save()
		g.conf.Unlock()
	}
	g.teardownServer()
	return nil
}

// SetupAtStartup is the boot-time path
func (g *VPNGateway) SetupAtStartup() error {
	g.conf.RLock()
	gw := g.conf.VPNGateway
	g.conf.RUnlock()

	if gw.ServerEnabled {
		if err := VPNGatewayServerSupported(); err != nil {
			g.logger.Errorf("VPN gateway server not enabled at startup: %v", err)
		} else if err := g.SetServerEnabled(true); err != nil {
			return fmt.Errorf("couldn't enable VPN gateway server at startup: %v", err)
		}
	}

	if gw.ClientEnabled && gw.GatewayPeerID != "" {
		return g.setupClientAtStartup(gw.GatewayPeerID)
	}

	return nil
}

// setupClientAtStartup binds the gateway peer saved in the config. A saved
// peer that can't be bound turns client mode off instead of failing startup.
func (g *VPNGateway) setupClientAtStartup(gatewayPeerIDStr string) error {
	if err := VPNGatewayClientSupported(); err != nil {
		g.logger.Errorf("VPN gateway client not enabled at startup: %v", err)
		return nil
	}
	gatewayPeerID, err := peer.Decode(gatewayPeerIDStr)
	if err != nil {
		g.logger.Errorf("failed to decode gateway peer id, disabling VPN gateway client and continue startup: %v", err)
		// removing invalid setting from config
		g.DisableClient()
		return nil
	}
	// A peer without an address is not in the tunnel. Happens only after
	// the address or the peer is removed from the config by hand: the
	// address comes with the same status exchange that lets us pick the
	// peer as the gateway.
	if kp, ok := g.conf.GetPeer(gatewayPeerIDStr); !ok || kp.IPAddr == "" {
		g.logger.Errorf("VPN gateway peer %s is not in known peers or has no VPN address, disabling VPN gateway client and continue startup",
			g.peerLabel(gatewayPeerIDStr))
		g.DisableClient()
		return nil
	}

	// Unlike EnableClient, keep the gateway even if the peer no longer
	// allows it, as we do when it revokes the permission while we run:
	// traffic waits for the gateway instead of going around it.
	if err := g.checkGatewayAllowed(gatewayPeerID); err != nil {
		g.logger.Warnf("%v: internet traffic will not go until the peer allows it again", err)
	}
	if err := g.bindClient(gatewayPeerID); err != nil {
		return fmt.Errorf("couldn't enable VPN gateway client at startup: %v", err)
	}

	return nil
}

// TeardownAtShutdown reverses SetupAtStartup. It only restores OS-level
// state (routes, NAT). It does NOT touch Tunnel's gateway peer pointer or the
// persisted config — the daemon should resume gateway mode on next start with
// the same gateway peer.
func (g *VPNGateway) TeardownAtShutdown() {
	g.teardownClient(false)
	g.teardownServer()
}

// IsClientActive reports whether client-side gateway routes are currently
// installed. Test-friendly accessor; production code should not depend on
// this — the canonical "is gateway on" signal is config.VPNGateway.ClientEnabled
// or PeerInfo.VPNGateway.
func (g *VPNGateway) IsClientActive() bool {
	return g.netManager.ClientRoutesActive()
}

// IsServerActive reports whether VPN gateway server NAT is currently installed.
// Test-friendly accessor.
func (g *VPNGateway) IsServerActive() bool {
	return g.netManager.ServerNATActive()
}

// UpdateLANAccess passes the peers with LAN access to the netstate manager,
// which applies them while the gateway server is on and keeps them for when it
// is turned on. Called on every change of the known peers.
func (g *VPNGateway) UpdateLANAccess() {
	g.mu.Lock()
	defer g.mu.Unlock()

	if err := g.netManager.SetServerLANAccess(g.lanAccessPeers()); err != nil {
		g.logger.Errorf("update LAN access of peers: %v", err)
	}
}

// lanAccessPeers returns our view of the addresses, IPv4 and IPv6, of the peers
// we allow to use us as an exit node and to reach our LAN. They are the source
// addresses of the packets these peers send through us.
func (g *VPNGateway) lanAccessPeers() []netip.Addr {
	g.conf.RLock()
	defer g.conf.RUnlock()

	var peers []netip.Addr
	for _, kp := range g.conf.KnownPeers {
		if !kp.WeAllowUsingAsExitNode || !kp.WeAllowLANAccess {
			continue
		}
		// Empty until the first status exchange.
		if addr, err := netip.ParseAddr(kp.IPAddr); err == nil {
			peers = append(peers, addr)
		}
		if addr, ok := g.conf.PeerIPv6Unlocked(kp); ok {
			peers = append(peers, addr)
		}
	}
	return peers
}

// applyServer brings up VPN gateway server NAT (iptables MASQUERADE +
// ip_forward + AWL-FORWARD chain), with the peers with LAN access as of now.
// Idempotent: if NAT is already configured, it is a no-op.
func (g *VPNGateway) applyServer() error {
	g.mu.Lock()
	defer g.mu.Unlock()

	if g.netManager.ServerNATActive() {
		return nil
	}
	if err := VPNGatewayServerSupported(); err != nil {
		return err
	}
	if g.device == nil {
		return fmt.Errorf("VPN interface is disabled, cannot serve as gateway")
	}

	tunName, err := g.device.InterfaceName()
	if err != nil {
		return fmt.Errorf("get TUN name for NAT: %w", err)
	}
	// Our address with the awl subnet length: the NAT rules need both.
	awlPrefix := g.conf.VPNPrefix()

	// Not valid if IPv6 is unconfigured.
	var awlPrefix6 netip.Prefix
	ipv6 := "off"
	if prefix, ok := g.conf.VPNPrefixV6(); ok {
		awlPrefix6, ipv6 = prefix, prefix.String()
	}

	// Kept by the manager for EnableServerNAT. UpdateLANAccess keeps it up to
	// date from here on.
	if err := g.netManager.SetServerLANAccess(g.lanAccessPeers()); err != nil {
		return err
	}
	if err := g.netManager.EnableServerNAT(awlPrefix, awlPrefix6, tunName); err != nil {
		return err
	}
	g.logger.Infof("VPN gateway server NAT configured for %s (IPv6: %s) on %s", awlPrefix, ipv6, tunName)
	return nil
}

// teardownServer reverses applyServer. Idempotent.
func (g *VPNGateway) teardownServer() {
	g.mu.Lock()
	defer g.mu.Unlock()

	wasActive := g.netManager.ServerNATActive()
	if err := g.netManager.DisableServerNAT(); err != nil {
		g.logger.Errorf("teardown NAT: %v", err)
		return
	}
	if wasActive {
		g.logger.Infof("VPN gateway server NAT removed")
	}
}

// applyClient installs the policy-routing rules + TUN default route. The
// Tunnel must already be bound to the gateway peer (Tunnel.SetVPNGatewayPeer)
// before calling this — applyClient reads the gateway peer ID from the config
// only to check that it is set and valid. The caller holds g.mu. If routes are
// already installed, they are reused.
func (g *VPNGateway) applyClient() error {
	if err := VPNGatewayClientSupported(); err != nil {
		return err
	}
	if g.tunnel == nil {
		return fmt.Errorf("VPN interface is disabled, cannot enable gateway")
	}

	g.conf.RLock()
	gatewayPeerIDStr := g.conf.VPNGateway.GatewayPeerID
	g.conf.RUnlock()
	if gatewayPeerIDStr == "" {
		return fmt.Errorf("no VPN gateway peer configured")
	}
	if _, err := peer.Decode(gatewayPeerIDStr); err != nil {
		return fmt.Errorf("invalid VPN gateway peer ID %q: %w", gatewayPeerIDStr, err)
	}

	if g.netManager.ClientRoutesActive() {
		return nil
	}

	tunName, err := g.device.InterfaceName()
	if err != nil {
		return fmt.Errorf("get TUN name for gateway routes: %w", err)
	}
	if err := g.netManager.EnableClientRoutes(tunName); err != nil {
		return err
	}

	// Route all DNS through the tunnel to prevent leaks. Done after routes are
	// up so a route failure never leaves DNS pointed at a public resolver with
	// no tunnel. A DNS failure is a leak (degradation), not loss of
	// connectivity, so we log it but do not fail EnableClient. On Android this
	// selects the configured upstream before VpnService replaces the TUN.
	if g.dns != nil {
		if err := g.dns.ForceUpstreamDNS(true); err != nil {
			g.logger.Errorf("force upstream DNS on gateway client enable (continuing, DNS may leak): %v", err)
		}
	}

	return nil
}

// teardownClient removes the gateway routes. When disabling the client at
// runtime, it clears the gateway peer before restoring network DNS.
func (g *VPNGateway) teardownClient(clearPeer bool) {
	g.mu.Lock()
	defer g.mu.Unlock()

	routesActive := g.netManager.ClientRoutesActive()
	if routesActive {
		if err := g.netManager.DisableClientRoutes(); err != nil {
			g.logger.Errorf("teardown gateway routes: %v", err)
		}
	}
	if clearPeer {
		g.tunnel.ClearVPNGatewayPeer()
	} else if !routesActive || g.conf.AppType() == config.AppTypeAwlAndroid {
		// On Android the resolver and VPN interface close during shutdown.
		return
	}

	// Android may still have the old default route. After the peer is cleared,
	// packets sent to a network DNS server through that route are dropped.
	if g.dns != nil {
		if err := g.dns.ForceUpstreamDNS(false); err != nil {
			g.logger.Errorf("restore DNS on gateway client teardown: %v", err)
		}
	}
}
