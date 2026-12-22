package p2p

import (
	"context"
	"net"
	"slices"
	"sync"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/peerstore"
	"github.com/miekg/dns"
	ma "github.com/multiformats/go-multiaddr"
)

const (
	dnsLookupTimeout   = 3 * time.Second
	dnsRefreshInterval = time.Minute
	dnsRetryInterval   = 5 * time.Second
	// Match swarm's maximumResolvedAddresses. Each caller may have a
	// smaller remaining budget, which only applies to its own result.
	maxDNSAddrs = 100
	// Peers can advertise arbitrary names. Bound the state we keep per host.
	maxDNSLookups = 256
)

type dnsResolver struct {
	source        network.MultiaddrDNSResolver
	ctx           context.Context
	peers         peerstore.AddrBook
	configuredIPs map[peer.ID][]ma.Multiaddr

	mu      sync.Mutex
	lookups map[dnsKey]*dnsLookup
}

type dnsKey struct {
	id     peer.ID
	name   string
	suffix string
	depth  int
}

// Keep the result until the next refresh. A peer's next dial can be
// several minutes away, longer than peerstore.TempAddrTTL.
type dnsLookup struct {
	started time.Time
	done    chan struct{}
	addrs   []ma.Multiaddr
	err     error
}

// NewDNSResolver uses the transport dialer's socket control for peer DNS.
// Known IPs and existing relay connections remain usable while DNS is down.
func NewDNSResolver(ctx context.Context, peers peerstore.AddrBook, bootstrap []peer.AddrInfo, dialer *net.Dialer, servers ...DNSServer) network.MultiaddrDNSResolver {
	source := newParallelDNSResolver(dialer, servers)
	return newDNSResolver(ctx, peers, bootstrap, source)
}

func newDNSResolver(ctx context.Context, peers peerstore.AddrBook, bootstrap []peer.AddrInfo, source network.MultiaddrDNSResolver) *dnsResolver {
	r := &dnsResolver{
		source:        source,
		ctx:           ctx,
		peers:         peers,
		configuredIPs: make(map[peer.ID][]ma.Multiaddr),
		lookups:       make(map[dnsKey]*dnsLookup),
	}
	// A relay dial can supply only a name after the peerstore IPs expire.
	for _, p := range bootstrap {
		r.configuredIPs[p.ID] = ma.FilterAddrs(p.Addrs, isDialableIP)
	}
	return r
}

func (r *dnsResolver) ResolveDNSAddr(ctx context.Context, id peer.ID, addr ma.Multiaddr, recursionLimit, outputLimit int) ([]ma.Multiaddr, error) {
	if outputLimit <= 0 {
		return nil, nil
	}
	if len(addr) == 0 {
		return nil, nil
	}
	if addr[0].Protocol().Code != ma.P_DNSADDR || recursionLimit <= 0 {
		return []ma.Multiaddr{addr}, nil
	}
	// Swarm resolves /dnsaddr before asking the circuit transport to
	// skip resolution. Let that transport dial the relay if necessary.
	if len(addr) == 3 && addr[1].Protocol().Code == ma.P_P2P && addr[2].Protocol().Code == ma.P_CIRCUIT {
		return []ma.Multiaddr{addr}, nil
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := r.ctx.Err(); err != nil {
		return nil, err
	}
	// Swarm already has the peerstore addresses. They may be stale, so
	// always include the configured IPs and let swarm deduplicate them.
	addrs := slices.Clone(r.configuredIPs[id])
	hasIP := len(addrs) > 0 || slices.ContainsFunc(r.peers.Addrs(id), isDialableIP)

	// The standard resolver filters TXT records by peer ID and by every
	// component following /dnsaddr. Only share equivalent lookups.
	key := dnsKey{id, dns.CanonicalName(addr[0].Value()), string(addr[1:].Bytes()), recursionLimit}
	r.mu.Lock()
	lookup := r.lookups[key]
	if lookup != nil && lookup.finished() {
		// Swarm handles names such as /dns4 and /dns6 in a later step.
		addrs = append(addrs, lookup.addrs...)
		interval := dnsRefreshInterval
		if !hasIP && !slices.ContainsFunc(lookup.addrs, isDialableIP) {
			interval = dnsRetryInterval
		}
		if time.Since(lookup.started) >= interval {
			delete(r.lookups, key)
			lookup = nil
		}
	}
	if lookup == nil && r.makeRoom() {
		lookup = r.startLookup(id, addr, recursionLimit)
		r.lookups[key] = lookup
	}
	r.mu.Unlock()

	if hasIP || len(addrs) > 0 {
		addrs = ma.Unique(addrs)
		return addrs[:min(len(addrs), outputLimit)], nil
	}
	if lookup == nil {
		// All slots are busy. A peer without an IP still needs DNS.
		lookup = r.startLookup(id, addr, recursionLimit)
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-lookup.done:
		return slices.Clone(lookup.addrs[:min(len(lookup.addrs), outputLimit)]), lookup.err
	}
}

// Swarm resolves /dns, /dns4 and /dns6 separately, without a peer ID.
func (r *dnsResolver) ResolveDNSComponent(ctx context.Context, addr ma.Multiaddr, limit int) ([]ma.Multiaddr, error) {
	if err := r.ctx.Err(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, dnsLookupTimeout)
	defer cancel()
	stop := context.AfterFunc(r.ctx, cancel)
	defer stop()
	return r.source.ResolveDNSComponent(ctx, addr, limit)
}

// makeRoom evicts the oldest completed lookup. Never evict a lookup
// while other dials can still join it. Called with mu held.
func (r *dnsResolver) makeRoom() bool {
	if len(r.lookups) < maxDNSLookups {
		return true
	}
	var oldest dnsKey
	var started time.Time
	for key, lookup := range r.lookups {
		if lookup.finished() && (started.IsZero() || lookup.started.Before(started)) {
			oldest, started = key, lookup.started
		}
	}
	if started.IsZero() {
		return false
	}
	delete(r.lookups, oldest)
	return true
}

// A successful IP dial cancels the caller's context. The refresh
// still needs to finish for the next dial.
func (r *dnsResolver) startLookup(id peer.ID, addr ma.Multiaddr, recursionLimit int) *dnsLookup {
	lookup := &dnsLookup{started: time.Now(), done: make(chan struct{})}
	ctx, cancel := context.WithTimeout(r.ctx, dnsLookupTimeout)
	go func() {
		defer close(lookup.done)
		defer cancel()
		lookup.addrs, lookup.err = r.source.ResolveDNSAddr(ctx, id, addr, recursionLimit, maxDNSAddrs)
	}()
	return lookup
}

func (l *dnsLookup) finished() bool {
	select {
	case <-l.done:
		return true
	default:
		return false
	}
}

// Only skip waiting for DNS if we have a direct address for an AWL transport.
func isDialableIP(addr ma.Multiaddr) bool {
	addr, _ = peer.SplitAddr(addr)
	ip, ok := directIP(addr)
	if !ok || ip.IsUnspecified() || ip.Is6() && ip.IsLinkLocalUnicast() {
		return false
	}
	return len(addr) == 2 && addr[1].Protocol().Code == ma.P_TCP ||
		len(addr) == 3 && addr[1].Protocol().Code == ma.P_UDP && addr[2].Protocol().Code == ma.P_QUIC_V1
}
