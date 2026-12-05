package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ipfs/go-log/v2"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/multiformats/go-multiaddr"

	"github.com/anywherelan/awl/awlevent"
	"github.com/anywherelan/awl/config"
	"github.com/anywherelan/awl/metrics"
	"github.com/anywherelan/awl/protocol"
	"github.com/anywherelan/awl/vpn"
)

const (
	// approx 6.6 MiB
	packetHandlersChanCap = 2000
)

type Tunnel struct {
	p2p    P2p
	conf   *config.Config
	device *vpn.Device
	logger *log.ZapEventLogger

	isClosed     atomic.Bool
	peersLock    sync.RWMutex
	peerIDToPeer map[peer.ID]*VpnPeer
	// netIPToPeer maps the IPv4 and IPv6 addresses of peers to a VpnPeer.
	netIPToPeer      map[netip.Addr]*VpnPeer
	udpBroadcastAddr netip.Addr

	// VPN gateway mode fields (protected by peersLock).
	vpnGatewayClientEnabled bool     // client side: we're using a gateway
	vpnGatewayPeerID        peer.ID  // client side: which peer is our gateway
	vpnGatewayPeer          *VpnPeer // resolved VpnPeer for outbound gateway traffic; rebound on RefreshPeersList
	vpnGatewayServerEnabled bool     // server side: we serve as a VPN gateway for others
	// awlSubnet and awlSubnet6 are our addresses with the prefix lengths of
	// the awl subnets. awlSubnet6 is invalid when IPv6 is off. Set once in
	// NewTunnel and never mutated afterwards.
	awlSubnet  netip.Prefix
	awlSubnet6 netip.Prefix

	// gatewayConnEmitter emits awlevent.VPNGatewayConnectivityChanged. May be
	// nil if the event bus had no emitter. vpnGatewayConnected holds the last
	// emitted connectivity state so onPeerConnected/onPeerDisconnected only fire
	// on real transitions (they run on every libp2p per-stream event).
	gatewayConnEmitter  awlevent.Emitter
	vpnGatewayConnected atomic.Bool

	// Installed after the netstack listeners are ready, while the TUN may
	// already be reading packets.
	netstackHandler atomic.Pointer[netstackHandler]
}

// NetstackPacketHandler receives IP packets for the local netstack.
type NetstackPacketHandler interface {
	// HandlePacket must copy any packet data it retains past the call.
	HandlePacket(packet []byte)
}

type netstackHandler struct {
	ip      netip.Addr
	handler NetstackPacketHandler
}

var ipv4Broadcast = netip.AddrFrom4([4]byte{255, 255, 255, 255})

func NewTunnel(p2pService P2p, device *vpn.Device, conf *config.Config, eventbus awlevent.Bus) *Tunnel {
	awlSubnet := conf.VPNPrefix()
	udpBroadcastAddr := vpn.GetIPv4BroadcastAddress(awlSubnet)
	awlSubnet6, _ := conf.VPNPrefixV6()

	emitter, err := eventbus.Emitter(new(awlevent.VPNGatewayConnectivityChanged))
	if err != nil {
		panic(err)
	}

	tunnel := &Tunnel{
		p2p:                     p2pService,
		conf:                    conf,
		device:                  device,
		logger:                  log.Logger("awl/service/tunnel"),
		peerIDToPeer:            make(map[peer.ID]*VpnPeer),
		netIPToPeer:             make(map[netip.Addr]*VpnPeer),
		udpBroadcastAddr:        udpBroadcastAddr,
		vpnGatewayServerEnabled: conf.VPNGateway.ServerEnabled,
		awlSubnet:               awlSubnet,
		awlSubnet6:              awlSubnet6,
		gatewayConnEmitter:      emitter,
	}
	tunnel.RefreshPeersList()
	p2pService.SubscribeConnectionEvents(tunnel.onPeerConnected, tunnel.onPeerDisconnected)

	return tunnel
}

// SetNetstackHandler installs h as the receiver of packets addressed to addr.
// Safe to call concurrently with packet processing.
func (t *Tunnel) SetNetstackHandler(addr netip.Addr, h NetstackPacketHandler) {
	t.netstackHandler.Store(&netstackHandler{ip: addr, handler: h})
}

func (t *Tunnel) StreamHandler(stream network.Stream) {
	defer func() {
		_ = stream.Close()
	}()

	peerID := stream.Conn().RemotePeer()
	t.peersLock.RLock()
	_, ok := t.peerIDToPeer[peerID]
	t.peersLock.RUnlock()
	if !ok {
		t.logger.Infof("Unknown peer %s tried to tunnel packet", peerID)
		return
	}

	var header [8]byte
	wrappedStream := &io.LimitedReader{}
	for {
		packet := t.device.GetTempPacket()
		packetSize, dir, err := protocol.ReadPacketHeader(stream, &header)
		if err != nil {
			if !errors.Is(err, io.EOF) {
				t.logger.Warnf("read packet header: %v", err)
			}
			t.device.PutTempPacket(packet)
			return
		}
		wrappedStream.R = stream
		wrappedStream.N = int64(packetSize)
		_, err = packet.ReadFrom(wrappedStream)
		if err != nil {
			t.logger.Warnf("read to packet: %v", err)
			t.device.PutTempPacket(packet)
			return
		}
		packet.GatewayDir = dir

		t.peersLock.RLock()
		vpnPeer, ok := t.peerIDToPeer[peerID]
		if !ok {
			t.device.PutTempPacket(packet)
			t.peersLock.RUnlock()
			return
		}

		select {
		case vpnPeer.inboundCh <- packet:
		default:
			metrics.VPNPacketsDroppedTotal.WithLabelValues("inbound_channel_full").Inc()
			t.logger.Warnf("inbound reader dropped packet for peer %s", peerID)
			t.device.PutTempPacket(packet)
		}
		t.peersLock.RUnlock()
	}
}

func (t *Tunnel) RefreshPeersList() {
	t.peersLock.Lock()
	defer t.peersLock.Unlock()

	if t.isClosed.Load() {
		return
	}

	t.conf.RLock()
	defer t.conf.RUnlock()
	for _, knownPeer := range t.conf.KnownPeers {
		peerID := knownPeer.PeerId()
		if knownPeer.IPAddr == "" {
			// The peer gets an address on the first status exchange.
			continue
		}
		newLocalIP, err := netip.ParseAddr(knownPeer.IPAddr)
		if err != nil || !newLocalIP.Is4() {
			t.logger.Errorf("Known peer %q has invalid IP %s in conf", knownPeer.DisplayName(), knownPeer.IPAddr)
			continue
		}
		newLocalIPv6, _ := t.conf.PeerIPv6Unlocked(knownPeer)

		prevPeer, exists := t.peerIDToPeer[peerID]
		if !exists {
			// add new peer
			vpnPeer := NewVpnPeer(peerID, newLocalIP, newLocalIPv6)
			t.peerIDToPeer[peerID] = vpnPeer
			t.netIPToPeer[newLocalIP] = vpnPeer
			if newLocalIPv6.IsValid() {
				t.netIPToPeer[newLocalIPv6] = vpnPeer
				t.logger.Debugf("mapping peer %s (%s) to IPv6 %s", peerID, newLocalIP, newLocalIPv6)
			}
			vpnPeer.Start(t)
			continue
		}

		oldLocalIP := *prevPeer.localIP.Load()
		var oldLocalIPv6 netip.Addr
		if p := prevPeer.localIPv6.Load(); p != nil {
			oldLocalIPv6 = *p
		}

		ipChanged := oldLocalIP != newLocalIP
		ipv6Changed := oldLocalIPv6 != newLocalIPv6

		if !ipChanged && !ipv6Changed {
			// no changes
			continue
		}

		// IP changed: update both IPv4 and IPv6 mappings
		if ipChanged {
			delete(t.netIPToPeer, oldLocalIP)
			prevPeer.localIP.Store(&newLocalIP)
			t.netIPToPeer[newLocalIP] = prevPeer
		}

		if ipv6Changed {
			if oldLocalIPv6.IsValid() {
				delete(t.netIPToPeer, oldLocalIPv6)
			}
			if newLocalIPv6.IsValid() {
				prevPeer.localIPv6.Store(&newLocalIPv6)
				t.netIPToPeer[newLocalIPv6] = prevPeer
			} else {
				prevPeer.localIPv6.Store(nil)
			}
		}
	}

	// delete unknown peers
	for _, vpnPeer := range t.peerIDToPeer {
		_, exists := t.conf.KnownPeers[vpnPeer.peerID.String()]
		if exists {
			continue
		}
		vpnPeer.Close(t)
		delete(t.peerIDToPeer, vpnPeer.peerID)
		t.deletePeerAddrs(vpnPeer)
	}

	// Rebind gateway pointer to the (possibly new) VpnPeer for the configured gateway peer.
	if t.vpnGatewayClientEnabled {
		gwPeer, ok := t.peerIDToPeer[t.vpnGatewayPeerID]
		if !ok {
			t.logger.Warnf("VPN gateway peer %s no longer in KnownPeers, disabling gateway client mode", t.vpnGatewayPeerID)
			t.vpnGatewayClientEnabled = false
			t.vpnGatewayPeerID = ""
			t.vpnGatewayPeer = nil
			t.vpnGatewayConnected.Store(false)
		} else {
			t.vpnGatewayPeer = gwPeer
		}
	}

	// Recompute the per-peer settings for every peer. WeAllowUsingAsExitNode
	// and DisableVPNTunneling may have changed for any peer (peer settings
	// update path)
	for _, kp := range t.conf.KnownPeers {
		vp, ok := t.peerIDToPeer[kp.PeerId()]
		if !ok {
			continue
		}
		vp.weAllowUsingAsExitNode.Store(kp.WeAllowUsingAsExitNode)
		vp.tunnelingDisabled.Store(kp.DisableVPNTunneling)
	}
}

func (t *Tunnel) Close() {
	t.peersLock.Lock()
	defer t.peersLock.Unlock()

	t.isClosed.Store(true)

	for _, vpnPeer := range t.peerIDToPeer {
		vpnPeer.Close(t)
		delete(t.peerIDToPeer, vpnPeer.peerID)
		t.deletePeerAddrs(vpnPeer)
	}
}

// deletePeerAddrs removes the addresses of vp from netIPToPeer. Caller must
// hold peersLock for writing.
func (t *Tunnel) deletePeerAddrs(vp *VpnPeer) {
	delete(t.netIPToPeer, *vp.localIP.Load())
	if p := vp.localIPv6.Load(); p != nil {
		delete(t.netIPToPeer, *p)
	}
}

// HandleReadPackets for successfully handled packets it sets packet in slice as nil
func (t *Tunnel) HandleReadPackets(packets []*vpn.Packet) {
	t.peersLock.RLock()
	defer t.peersLock.RUnlock()

	if t.isClosed.Load() {
		return
	}
	netstack := t.netstackHandler.Load()

	for i, packet := range packets {
		if packet == nil {
			continue
		}

		dst := packet.DstAddr()

		// Netstack traffic is local, even in gateway client mode.
		if netstack != nil && dst == netstack.ip {
			metrics.NetstackPacketsReceivedTotal.Inc()
			localIP := t.awlSubnet.Addr()
			if dst.Is6() {
				localIP = t.awlSubnet6.Addr()
			}
			if packet.SrcAddr() != localIP {
				metrics.NetstackPacketsDroppedTotal.WithLabelValues("foreign_src").Inc()
				continue
			}
			netstack.handler.HandlePacket(packet.Packet)
			continue
		}

		// P2P broadcast/unicast lookup
		vpnPeer, isP2P := t.netIPToPeer[dst]
		if isP2P {
			if vpnPeer.tunnelingDisabled.Load() {
				metrics.VPNPacketsDroppedTotal.WithLabelValues("tunneling_disabled").Inc()
				continue
			}
			// VPN gateway server: tag NAT-returned packets so the client peer
			// applies a dst-only rewrite on receive. Discriminator: peer is
			// our gateway client AND src is outside our awl subnet (i.e. came
			// from the internet via NAT, not our own p2p initiative to the
			// same peer). Subnet check is local to this side — no cross-side
			// dependency on the client's awl subnet.
			srcFromInternet := !t.isAWLSubnet(packet.SrcAddr())

			if vpnPeer.weAllowUsingAsExitNode.Load() && t.vpnGatewayServerEnabled && srcFromInternet {
				packet.GatewayDir = vpn.GatewayDirReturn
			}
			select {
			case vpnPeer.outboundCh <- packet:
				packets[i] = nil
			default:
				metrics.VPNPacketsDroppedTotal.WithLabelValues("outbound_channel_full").Inc()
			}
			continue
		}

		// IPv4 broadcast
		if dst == t.udpBroadcastAddr || dst == ipv4Broadcast {
			for _, vpnPeer := range t.peerIDToPeer {
				if vpnPeer.tunnelingDisabled.Load() || !t.p2p.IsConnected(vpnPeer.peerID) {
					continue
				}
				copyPacket := t.device.GetTempPacket()
				packet.CopyTo(copyPacket)
				select {
				case vpnPeer.outboundCh <- copyPacket:
				default:
					metrics.VPNPacketsDroppedTotal.WithLabelValues("outbound_channel_full").Inc()
					t.device.PutTempPacket(copyPacket)
				}
			}
			continue
		}

		// IPv6 neighbor discovery, mDNS and the like. The OS sends them to the
		// TUN all the time, so they are not counted.
		if isNonRoutableIP(dst) {
			continue
		}
		// No peer has this address: it was removed, or the address is wrong.
		if t.isAWLSubnet(dst) {
			metrics.VPNPacketsDroppedTotal.WithLabelValues("unknown_address").Inc()
			continue
		}

		// VPN gateway client mode: forward non-local packets to the gateway peer.
		if t.vpnGatewayClientEnabled && t.vpnGatewayPeer != nil {
			// Like a gateway that stopped allowing us: traffic waits for the
			// gateway instead of going around it.
			if t.vpnGatewayPeer.tunnelingDisabled.Load() {
				metrics.VPNPacketsDroppedTotal.WithLabelValues("tunneling_disabled").Inc()
				continue
			}
			packet.GatewayDir = vpn.GatewayDirForward
			select {
			case t.vpnGatewayPeer.outboundCh <- packet:
				packets[i] = nil
			default:
				metrics.VPNPacketsDroppedTotal.WithLabelValues("gateway_channel_full").Inc()
			}
			continue
		}
		// Without a gateway only the awl subnet is routed to the TUN. A packet
		// here means the routes do not match the tunnel.
		metrics.VPNPacketsDroppedTotal.WithLabelValues("gateway_client_disabled").Inc()
	}
}

func (t *Tunnel) makeTunnelStream(ctx context.Context, peerID peer.ID) (network.Stream, error) {
	err := t.p2p.ConnectPeer(ctx, peerID)
	if err != nil {
		return nil, err
	}

	newStreamFunc := t.p2p.NewStream
	if t.conf.P2pNode.UseDedicatedConnForEachStream {
		newStreamFunc = t.p2p.NewStreamWithDedicatedConn
	}

	stream, err := newStreamFunc(ctx, peerID, protocol.TunnelPacketMethod)
	if err != nil {
		return nil, err
	}

	return stream, nil
}

// isAWLSubnet reports whether ip is in our IPv4 or IPv6 awl subnet. An
// IPv4-mapped IPv6 address matches neither.
func (t *Tunnel) isAWLSubnet(ip netip.Addr) bool {
	return t.awlSubnet.Contains(ip) || t.awlSubnet6.Contains(ip)
}

type VpnPeer struct {
	peerID peer.ID
	// localIP and localIPv6 are our view of the peer's addresses. localIPv6 is
	// nil while either side has IPv6 off.
	localIP                atomic.Pointer[netip.Addr]
	localIPv6              atomic.Pointer[netip.Addr]
	weAllowUsingAsExitNode atomic.Bool
	// tunnelingDisabled is KnownPeer.DisableVPNTunneling: packets to and from
	// the peer are dropped.
	tunnelingDisabled atomic.Bool

	inboundCh  chan *vpn.Packet // from remote peer to us
	outboundCh chan *vpn.Packet // from us to remote

	ctx       context.Context
	ctxCancel context.CancelFunc
}

func NewVpnPeer(peerID peer.ID, localIP, localIPv6 netip.Addr) *VpnPeer {
	ctx, cancel := context.WithCancel(context.Background())
	p := &VpnPeer{
		peerID:     peerID,
		inboundCh:  make(chan *vpn.Packet, packetHandlersChanCap),
		outboundCh: make(chan *vpn.Packet, packetHandlersChanCap),
		ctx:        ctx,
		ctxCancel:  cancel,
	}

	p.localIP.Store(&localIP)
	if localIPv6.IsValid() {
		p.localIPv6.Store(&localIPv6)
	}

	return p
}

// TODO: remove Tunnel from VpnPeer dependencies
func (vp *VpnPeer) Start(t *Tunnel) {
	go vp.backgroundInboundHandler(t)

	for i := 0; i < t.conf.P2pNode.ParallelSendingStreamsCount; i++ {
		go vp.backgroundOutboundHandler(t)
	}
}

func (vp *VpnPeer) Close(t *Tunnel) {
	vp.ctxCancel()
	close(vp.inboundCh)
	close(vp.outboundCh)
	for packet := range vp.inboundCh {
		t.device.PutTempPacket(packet)
	}
	for packet := range vp.outboundCh {
		t.device.PutTempPacket(packet)
	}
}

func (vp *VpnPeer) backgroundOutboundHandler(t *Tunnel) {
	const (
		idleStreamTimeout = 30 * time.Second
		// approx 340 KiB
		packetsBatchSize = 100
	)
	var (
		stream network.Stream
		// streamOnRelay is whether the stream was opened on a relay connection
		streamOnRelay bool
		// batchesSinceTick counts the batches sent since the last idleTicker tick
		batchesSinceTick int
		bytesBuf         []byte
		packetsBuf       = make([]*vpn.Packet, packetsBatchSize)
	)

	sendPacket := func(packets []*vpn.Packet) (err error) {
		if stream == nil {
			ctx, cancel := context.WithTimeout(vp.ctx, 2*time.Second)
			stream, err = t.makeTunnelStream(ctx, vp.peerID)
			cancel()
			if err != nil {
				metrics.VPNStreamOpenErrorsTotal.Inc()
				return fmt.Errorf("make tunnel stream: %v", err)
			}
			streamOnRelay = isRelayConn(stream.Conn())

			bytesBuf = make([]byte, 0, packetsBatchSize*(vpn.MaxInterfaceMTU+8))
		}

		data := bytesBuf[:0]
		for _, packet := range packets {
			data = protocol.AppendPacketToBuf(data, packet.Packet, packet.GatewayDir)
		}
		_, err = stream.Write(data)
		dataLen := len(data)
		bytesBuf = data[:0]

		if err == nil {
			metrics.VPNPacketsSentTotal.Add(float64(len(packets)))
			metrics.VPNBytesSentTotal.Add(float64(dataLen))
		}

		return err
	}

	closeStream := func() {
		if stream != nil {
			_ = stream.Close()
			stream = nil
		}
		// free buffer when idle
		bytesBuf = nil
	}

	clearTempPackets := func(packets []*vpn.Packet) {
		for i := 0; i < len(packets); i++ {
			t.device.PutTempPacket(packets[i])
			packets[i] = nil
		}
	}

	defer closeStream()
	idleTicker := time.NewTicker(idleStreamTimeout)
	defer idleTicker.Stop()
	for {
		select {
		case packet, open := <-vp.outboundCh:
			if !open {
				return
			}

			packetsBuf[0] = packet
			packetsBatch := readBatchFromChan(vp.outboundCh, packetsBuf, 1)

			if !t.p2p.IsConnected(vp.peerID) {
				// we should be connected beforehand, e.g. in p2p.MaintainBackgroundConnections
				metrics.VPNPacketsDroppedTotal.WithLabelValues("peer_offline").Add(float64(len(packetsBatch)))
				clearTempPackets(packetsBatch)
				continue
			}

			if stream != nil && stream.Conn().IsClosed() {
				// The peer has reconnected and the stream is left from the old
				// connection. A write to it fails and the batch is lost.
				closeStream()
			}

			batchesSinceTick++
			err := sendPacket(packetsBatch)
			if err != nil {
				metrics.VPNPacketsDroppedTotal.WithLabelValues("stream_error").Add(float64(len(packetsBatch)))
				localIP := *vp.localIP.Load()
				t.logger.Warnf("failed to send %d packets to peerID (%s) local ip (%s): %v", len(packetsBatch), vp.peerID, localIP, err)
				closeStream()
			}

			clearTempPackets(packetsBatch)
		case <-idleTicker.C:
			switch {
			case stream == nil:
			case batchesSinceTick == 0:
				closeStream()
			case streamOnRelay && t.p2p.HasDirectConnection(vp.peerID):
				// A stream stays on its connection for life. The next batch
				// opens a new one, and a new stream goes to the direct connection.
				localIP := *vp.localIP.Load()
				t.logger.Infof("moving the tunnel stream to peerID (%s) local ip (%s) from the relay to the direct connection", vp.peerID, localIP)
				closeStream()
			}
			batchesSinceTick = 0
		}
	}
}

// isRelayConn reports whether conn goes through a relay. A connection through
// a relay without limits does not have Stat().Limited set, so look at the address.
func isRelayConn(conn network.Conn) bool {
	_, err := conn.RemoteMultiaddr().ValueForProtocol(multiaddr.P_CIRCUIT)
	return err == nil
}

func (vp *VpnPeer) backgroundInboundHandler(t *Tunnel) {
	batchSize := t.device.BatchSize()
	bytesBufs := make([][]byte, 0, batchSize)
	packetsBufs := make([]*vpn.Packet, batchSize)

	for {
		firstPacket, open := <-vp.inboundCh
		if !open {
			return
		}
		localIP := *vp.localIP.Load()

		packetsBufs[0] = firstPacket
		packetsBatch := readBatchFromChan(vp.inboundCh, packetsBufs, 1)

		newLen := 0
		for i, packet := range packetsBatch {
			ok := packet.Parse()
			if !ok {
				metrics.VPNPacketsDroppedTotal.WithLabelValues("parse_error").Inc()
				t.logger.Warnf("got invalid packet from peerID (%s) local ip (%s)", vp.peerID, localIP)
				t.device.PutTempPacket(packet)
				packetsBatch[i] = nil
				continue
			}
			packetsBatch[newLen] = packet
			newLen++
		}
		filteredPackets := packetsBatch[:newLen]

		if len(filteredPackets) > 0 {
			err := t.writeInboundBatch(filteredPackets, bytesBufs, localIP, vp)
			if err != nil {
				t.logger.Warnf("write packets batch to vpn for local ip %s: %v", localIP, err)
			} else {
				metrics.VPNPacketsReceivedTotal.Add(float64(len(filteredPackets)))
				packetsLen := 0
				for _, p := range filteredPackets {
					packetsLen += len(p.Packet)
				}
				metrics.VPNBytesReceivedTotal.Add(float64(packetsLen))
			}
		}

		for i, packet := range filteredPackets {
			if packet == nil {
				continue
			}
			t.device.PutTempPacket(packet)
			filteredPackets[i] = nil
		}
	}
}

// SetVPNGatewayServerEnabled enables or disables VPN gateway server mode on
// this tunnel and persists the choice in the config. The decision propagates
// to other peers on the next status exchange so their UI reflects whether
// this node is currently offering VPN gateway server.
func (t *Tunnel) SetVPNGatewayServerEnabled(enabled bool) {
	t.peersLock.Lock()
	t.vpnGatewayServerEnabled = enabled
	t.conf.Lock()
	t.conf.VPNGateway.ServerEnabled = enabled
	t.conf.Save()
	t.conf.Unlock()
	t.peersLock.Unlock()
}

// SetVPNGatewayPeer enables VPN gateway client mode using the existing VpnPeer
// for the given gateway peer and persists the choice in the config.
//
// The peer must be in KnownPeers. Whether it allows us to use it as a gateway
// is up to VPNGateway, see VPNGateway.EnableClient.
func (t *Tunnel) SetVPNGatewayPeer(gatewayPeerID peer.ID) error {
	t.peersLock.Lock()
	defer t.peersLock.Unlock()

	if _, ok := t.conf.GetPeer(gatewayPeerID.String()); !ok {
		return fmt.Errorf("peer %s is not in known peers", gatewayPeerID)
	}

	gwPeer, ok := t.peerIDToPeer[gatewayPeerID]
	if !ok {
		return fmt.Errorf("peer %s not found in peerIDToPeer", gatewayPeerID)
	}

	t.vpnGatewayClientEnabled = true
	t.vpnGatewayPeerID = gatewayPeerID
	t.vpnGatewayPeer = gwPeer

	t.conf.Lock()
	t.conf.VPNGateway.ClientEnabled = true
	t.conf.VPNGateway.GatewayPeerID = gatewayPeerID.String()
	t.conf.Save()
	t.conf.Unlock()

	// Seed connectivity from the current state and emit it, so the UI gets an
	// immediate signal for the common case where the peer is not connected
	// when the gateway is enabled.
	connected := t.p2p.IsConnected(gatewayPeerID)
	t.vpnGatewayConnected.Store(connected)
	if !connected {
		t.emitGatewayConnectivity(connected, gatewayPeerID)
	}

	return nil
}

// ClearVPNGatewayPeer disables VPN gateway client mode and persists the choice.
func (t *Tunnel) ClearVPNGatewayPeer() {
	t.peersLock.Lock()
	defer t.peersLock.Unlock()

	t.vpnGatewayClientEnabled = false
	t.vpnGatewayPeerID = ""
	t.vpnGatewayPeer = nil
	t.vpnGatewayConnected.Store(false)

	t.conf.Lock()
	t.conf.VPNGateway.ClientEnabled = false
	t.conf.VPNGateway.GatewayPeerID = ""
	t.conf.Save()
	t.conf.Unlock()
}

func (t *Tunnel) onPeerConnected(_ network.Network, conn network.Conn) {
	t.peersLock.RLock()
	enabled := t.vpnGatewayClientEnabled
	gatewayPeerID := t.vpnGatewayPeerID
	t.peersLock.RUnlock()
	if !enabled || gatewayPeerID == "" || conn.RemotePeer() != gatewayPeerID {
		return
	}
	// libp2p fires this per connection; dedup so we emit only on the
	// disconnected -> connected transition.
	if t.vpnGatewayConnected.CompareAndSwap(false, true) {
		t.logger.Infof("VPN gateway peer %s connected", gatewayPeerID)
		t.emitGatewayConnectivity(true, gatewayPeerID)
	}
}

func (t *Tunnel) onPeerDisconnected(_ network.Network, conn network.Conn) {
	t.peersLock.RLock()
	enabled := t.vpnGatewayClientEnabled
	gatewayPeerID := t.vpnGatewayPeerID
	t.peersLock.RUnlock()
	if !enabled || gatewayPeerID == "" || conn.RemotePeer() != gatewayPeerID {
		return
	}
	// libp2p emits a disconnect per stream — this fires whenever the last
	// connection to the peer goes away. Re-check IsConnected to suppress
	// noise from transient stream closes that leave another conn alive.
	if t.p2p.IsConnected(gatewayPeerID) {
		return
	}
	if t.vpnGatewayConnected.CompareAndSwap(true, false) {
		t.logger.Warnf("VPN gateway peer %s disconnected", gatewayPeerID)
		t.emitGatewayConnectivity(false, gatewayPeerID)
	}
}

// emitGatewayConnectivity publishes a VPNGatewayConnectivityChanged edge event.
// Best-effort: emit errors are non-fatal (GatewayInfo polling remains the
// canonical source of truth).
func (t *Tunnel) emitGatewayConnectivity(connected bool, gatewayPeerID peer.ID) {
	if t.gatewayConnEmitter == nil {
		return
	}
	_ = t.gatewayConnEmitter.Emit(awlevent.VPNGatewayConnectivityChanged{
		Connected: connected,
		PeerID:    gatewayPeerID.String(),
	})
}

// writeInboundBatch rewrites IP headers per packet and writes the whole batch
// to TUN in a single syscall. Per-packet behavior is selected by the wire-level
// GatewayDir tag, which the sender stamped into the length prefix:
//
//   - GatewayDirForward (sender = gateway client → us): we must be acting as a
//     VPN gateway server AND have granted this peer exit-node permission. src
//     is rewritten to senderIP (the client's awl IP); dst is preserved so the
//     kernel can NAT-forward to the internet. Forward packets without role or
//     permission are dropped with a labelled metric.
//
//   - GatewayDirReturn (sender = our gateway server → us): we must be in
//     gateway client mode AND the sender must be our configured gateway peer.
//     dst is rewritten to localIP; src is preserved so apps see the real
//     internet source. Returns from a non-gateway peer are dropped with a
//     labelled metric.
//
//   - GatewayDirNone: normal awl peer-to-peer — full src/dst rewrite.
//
// With VPN tunneling disabled for the peer the whole batch is dropped, in any
// direction.
//
// awl subnet inspection is intentionally absent here. The on-wire tag carries
// the sender's intent explicitly, so this side does not need to re-derive it
// from packet IPs and is not exposed to a subnet mismatch between peers.
//
// The rewrite is what makes awl addressing local to each node: src always
// becomes our view of the sender (KnownPeer.IPAddr / IPAddrV6, which lie in
// our subnet) and dst our own address. Correctness therefore never depends on
// peers agreeing on addresses: an IPv6 address a peer announces for itself is
// only a hint that we may or may not adopt (see Config.AllocPeerIPv6Unlocked).
func (t *Tunnel) writeInboundBatch(packets []*vpn.Packet, bufs [][]byte, senderIP netip.Addr, vp *VpnPeer) error {
	if vp.tunnelingDisabled.Load() {
		metrics.VPNPacketsDroppedTotal.WithLabelValues("tunneling_disabled").Add(float64(len(packets)))
		return nil
	}

	t.peersLock.RLock()
	serverEnabled := t.vpnGatewayServerEnabled
	isOurGateway := t.vpnGatewayClientEnabled && vp.peerID == t.vpnGatewayPeerID
	t.peersLock.RUnlock()

	allowGateway := vp.weAllowUsingAsExitNode.Load()
	netstack := t.netstackHandler.Load()

	for _, packet := range packets {
		// Our address and our view of the sender in the packet's IP version.
		// Invalid when IPv6 is off on our side or on the sender's.
		var localIP, sender netip.Addr
		if packet.IsIPv6 {
			localIP = t.awlSubnet6.Addr()
			if p := vp.localIPv6.Load(); p != nil {
				sender = *p
			}
		} else {
			localIP = t.awlSubnet.Addr()
			sender = senderIP
		}
		if !localIP.IsValid() {
			metrics.VPNPacketsDroppedTotal.WithLabelValues("ipv6_disabled").Inc()
			continue // No local IP for this family
		}

		switch packet.GatewayDir {
		case vpn.GatewayDirForward:
			if !serverEnabled {
				metrics.VPNPacketsDroppedTotal.WithLabelValues("gateway_server_disabled").Inc()
				continue
			}
			if !allowGateway {
				metrics.VPNPacketsDroppedTotal.WithLabelValues("gateway_not_allowed").Inc()
				continue
			}
			if !sender.IsValid() {
				metrics.VPNPacketsDroppedTotal.WithLabelValues("ipv6_disabled").Inc()
				continue
			}
			if netstack != nil && packet.DstAddr() == netstack.ip {
				metrics.VPNPacketsDroppedTotal.WithLabelValues("gateway_forward_to_netstack").Inc()
				continue
			}
			packet.RewriteAddrs(sender, netip.Addr{})
			// dst preserved (internet destination)
		case vpn.GatewayDirReturn:
			if !isOurGateway {
				metrics.VPNPacketsDroppedTotal.WithLabelValues("gateway_return_from_non_gateway").Inc()
				continue
			}
			packet.RewriteAddrs(netip.Addr{}, localIP)
			// src preserved
		default: // P2P
			if !sender.IsValid() {
				metrics.VPNPacketsDroppedTotal.WithLabelValues("ipv6_disabled").Inc()
				continue
			}
			packet.RewriteAddrs(sender, localIP)
		}
		bufs = append(bufs, packet.Buf())
	}

	return t.device.WriteBufs(bufs)
}

// isNonRoutableIP returns true for IPs that should not be forwarded through the gateway.
//
// TODO(gateway): add client-side drop of
// private destinations (10/8, 172.16/12, 192.168/16, CGNAT, link-local)
// before sending to the gateway: fast local refusal instead of a silent drop
// at the exit node's filter. Not a replacement for the server-side filtering
// (iptables on Linux, WFP on Windows) — the server cannot trust clients.
func isNonRoutableIP(ip netip.Addr) bool {
	return ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast()
}

func readBatchFromChan(ch chan *vpn.Packet, buf []*vpn.Packet, offset int) []*vpn.Packet {
	i := offset
	for {
		if i == len(buf) {
			return buf[:i]
		}
		select {
		case packet, ok := <-ch:
			if !ok {
				return buf[:i]
			}
			buf[i] = packet
			i++
		default:
			return buf[:i]
		}
	}
}
