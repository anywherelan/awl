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
	dnsRefreshInterval = time.Hour
	dnsRetryWithAddrs  = time.Minute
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
	protocol int
	name     string
	// Only /dnsaddr filters records by peer, suffix and recursion depth.
	id     peer.ID
	suffix string
	depth  int
}

// Each attempt starts with the last successful result. Under mu we can
// read it even during a refresh. After done closes all fields are final.
type dnsLookup struct {
	started time.Time
	done    chan struct{}
	addrs   []ma.Multiaddr
	success bool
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

	// Swarm already has the peerstore addresses. They may be stale, so
	// always include the configured IPs.
	configured := r.configuredIPs[id]
	hasIP := len(configured) > 0 || slices.ContainsFunc(r.peers.Addrs(id), isDialableIP)

	// The standard resolver filters TXT records by peer ID and by every
	// component following /dnsaddr. Only share equivalent lookups.
	key := dnsKey{
		protocol: ma.P_DNSADDR,
		name:     dns.CanonicalName(addr[0].Value()),
		id:       id,
		suffix:   string(addr[1:].Bytes()),
		depth:    recursionLimit,
	}
	resolved, err := r.lookup(ctx, key, addr, hasIP)
	if err != nil {
		return nil, err
	}
	addrs := ma.Unique(slices.Concat(configured, resolved))
	return addrs[:min(len(addrs), outputLimit)], nil
}

// Swarm resolves /dns, /dns4 and /dns6 separately, without a peer ID.
// Cache just the IPs so TCP and QUIC can share the same lookup.
func (r *dnsResolver) ResolveDNSComponent(ctx context.Context, addr ma.Multiaddr, limit int) ([]ma.Multiaddr, error) {
	if limit <= 0 || len(addr) == 0 {
		return nil, nil
	}
	protocol := addr[0].Protocol().Code
	if protocol != ma.P_DNS && protocol != ma.P_DNS4 && protocol != ma.P_DNS6 {
		return []ma.Multiaddr{addr}, nil
	}
	key := dnsKey{protocol: protocol, name: dns.CanonicalName(addr[0].Value())}
	ips, err := r.lookup(ctx, key, addr[:1], false)
	if err != nil {
		return nil, err
	}
	addrs := make([]ma.Multiaddr, min(len(ips), limit))
	for i := range addrs {
		addrs[i] = ips[i].Encapsulate(addr[1:])
	}
	return addrs, nil
}

// The returned slice belongs to the cache. Callers apply their own limits
// and transport suffixes without changing it.
func (r *dnsResolver) lookup(ctx context.Context, key dnsKey, addr ma.Multiaddr, hasIP bool) ([]ma.Multiaddr, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := r.ctx.Err(); err != nil {
		return nil, err
	}

	lookup, cached := r.sharedLookup(key, addr, hasIP)
	if hasIP || len(cached) > 0 {
		return cached, nil
	}
	if lookup == nil {
		// A peer without an IP still needs DNS when the cache is full.
		lookup = r.startLookup(key, addr, nil)
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-lookup.done:
		return lookup.addrs, lookup.err
	}
}

// sharedLookup returns the current lookup and a snapshot of the cached addresses.
// It returns nil, nil if a new key can't fit because all lookups are in flight.
func (r *dnsResolver) sharedLookup(key dnsKey, addr ma.Multiaddr, hasIP bool) (*dnsLookup, []ma.Multiaddr) {
	r.mu.Lock()
	defer r.mu.Unlock()

	var cached []ma.Multiaddr
	if prev := r.lookups[key]; prev != nil {
		if !prev.needsRefresh(hasIP) {
			return prev, prev.addrs
		}
		cached = prev.addrs
	} else if !r.makeRoom() {
		return nil, nil
	}

	lookup := r.startLookup(key, addr, cached)
	r.lookups[key] = lookup
	return lookup, cached
}

func (l *dnsLookup) needsRefresh(hasIP bool) bool {
	if !l.finished() {
		return false
	}
	interval := dnsRetryInterval
	if l.success {
		interval = dnsRefreshInterval
	} else if hasIP || len(l.addrs) > 0 {
		interval = dnsRetryWithAddrs
	}
	return time.Since(l.started) >= interval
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
func (r *dnsResolver) startLookup(key dnsKey, addr ma.Multiaddr, cached []ma.Multiaddr) *dnsLookup {
	lookup := &dnsLookup{started: time.Now(), done: make(chan struct{}), addrs: cached}
	ctx, cancel := context.WithTimeout(r.ctx, dnsLookupTimeout)
	go func() {
		defer cancel()
		var addrs []ma.Multiaddr
		var err error
		if key.protocol == ma.P_DNSADDR {
			addrs, err = r.source.ResolveDNSAddr(ctx, key.id, addr, key.depth, maxDNSAddrs)
		} else {
			addrs, err = r.source.ResolveDNSComponent(ctx, addr, maxDNSAddrs)
		}
		r.mu.Lock()
		if err == nil && len(addrs) > 0 {
			lookup.addrs = addrs
			lookup.success = true
		}
		lookup.err = err
		close(lookup.done)
		r.mu.Unlock()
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
