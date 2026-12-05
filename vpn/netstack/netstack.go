// Package netstack connects a userspace TCP/IP stack to the VPN tunnel.
package netstack

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"sync"
	"time"

	"github.com/ipfs/go-log/v2"
	"golang.zx2c4.com/wireguard/tun"
	wgnetstack "golang.zx2c4.com/wireguard/tun/netstack"

	"github.com/anywherelan/awl/metrics"
)

// closeDrainDelay lets the packet reader drain pending sends before Close
// destroys the wireguard-go netstack.
const closeDrainDelay = 100 * time.Millisecond

type Stack struct {
	addr        netip.Addr
	mtu         int
	dev         tun.Device
	network     *wgnetstack.Net
	writePacket func(packet []byte) error
	done        chan struct{}
	logger      *log.ZapEventLogger

	mu     sync.Mutex // serializes packet injection and listener creation with Close
	closed bool
}

// New starts a stack on addr. writePacket receives each IP packet emitted by
// the stack and must not retain the slice. mtu should match the VPN interface.
func New(addr netip.Addr, mtu int, writePacket func(packet []byte) error) (*Stack, error) {
	device, network, err := wgnetstack.CreateNetTUN([]netip.Addr{addr}, nil, mtu)
	if err != nil {
		return nil, fmt.Errorf("create netstack: %w", err)
	}
	stack := &Stack{
		addr:        addr,
		mtu:         mtu,
		dev:         device,
		network:     network,
		writePacket: writePacket,
		done:        make(chan struct{}),
		logger:      log.Logger("awl/netstack"),
	}
	go stack.readPackets()
	return stack, nil
}

func (s *Stack) Addr() netip.Addr {
	return s.addr
}

// ListenUDP opens a packet socket on the stack's IP. The caller closes it
// before closing the stack.
func (s *Stack) ListenUDP(port uint16) (net.PacketConn, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, net.ErrClosed
	}
	conn, err := s.network.ListenUDPAddrPort(netip.AddrPortFrom(s.addr, port))
	if err != nil {
		return nil, err
	}
	return conn, nil
}

// ListenTCP opens a listener on the stack's IP. The caller closes it and its
// connections before closing the stack.
func (s *Stack) ListenTCP(port uint16) (net.Listener, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, net.ErrClosed
	}
	listener, err := s.network.ListenTCPAddrPort(netip.AddrPortFrom(s.addr, port))
	if err != nil {
		return nil, err
	}
	return listener, nil
}

// HandlePacket injects an IP packet into the stack. The caller may reuse its
// buffer when this returns. Safe to call concurrently with Close.
func (s *Stack) HandlePacket(packet []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || len(packet) == 0 {
		return
	}
	_, err := s.dev.Write([][]byte{bytes.Clone(packet)}, 0)
	if err != nil {
		metrics.NetstackPacketsDroppedTotal.WithLabelValues("netstack_write").Inc()
		s.logger.Debugf("write packet to netstack: %v", err)
	}
}

// Close stops packet injection and waits for the output goroutine to exit.
func (s *Stack) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		<-s.done
		return
	}
	s.closed = true
	s.mu.Unlock()

	// wireguard-go closes its outgoing packet channel without waiting for
	// in-flight sends. Keep draining it after packet injection has stopped so
	// that pending sends from the stack can finish before closing the device.
	time.Sleep(closeDrainDelay)
	_ = s.dev.Close()
	<-s.done
}

func (s *Stack) readPackets() {
	defer close(s.done)
	// The netstack device reads one packet per call.
	bufs := [][]byte{make([]byte, s.mtu)}
	sizes := make([]int, 1)
	for {
		n, err := s.dev.Read(bufs, sizes, 0)
		if errors.Is(err, os.ErrClosed) {
			return
		}
		if err != nil {
			s.logger.Errorf("read from netstack: %v", err)
			continue
		}
		if n == 0 || sizes[0] == 0 {
			continue
		}
		if err := s.writePacket(bufs[0][:sizes[0]]); err != nil {
			metrics.NetstackPacketsDroppedTotal.WithLabelValues("tun_write").Inc()
			s.logger.Debugf("write netstack packet to TUN: %v", err)
			continue
		}
		metrics.NetstackPacketsSentTotal.Inc()
	}
}
