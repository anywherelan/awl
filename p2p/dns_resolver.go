package p2p

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/peerstore"
	"github.com/libp2p/go-libp2p/p2p/net/swarm"
	"github.com/miekg/dns"
	ma "github.com/multiformats/go-multiaddr"
	madns "github.com/multiformats/go-multiaddr-dns"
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
	swarm.ResolverFromMaDNS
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

// NewDNSResolver lets the client dial known peer IPs and use existing
// relay connections while the system DNS resolver is slow or unavailable.
// A nil resolver uses the default system resolver.
func NewDNSResolver(ctx context.Context, peers peerstore.AddrBook, bootstrap []peer.AddrInfo, resolver *madns.Resolver) network.MultiaddrDNSResolver {
	if resolver == nil {
		resolver = madns.DefaultResolver
	}
	r := &dnsResolver{
		ResolverFromMaDNS: swarm.ResolverFromMaDNS{Resolver: resolver},
		ctx:               ctx,
		peers:             peers,
		configuredIPs:     make(map[peer.ID][]ma.Multiaddr),
		lookups:           make(map[dnsKey]*dnsLookup),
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
	if len(addr) == 0 || addr[0].Protocol().Code != ma.P_DNSADDR || recursionLimit <= 0 {
		return r.ResolverFromMaDNS.ResolveDNSAddr(ctx, id, addr, recursionLimit, outputLimit)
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
		lookup.addrs, lookup.err = r.ResolverFromMaDNS.ResolveDNSAddr(ctx, id, addr, recursionLimit, maxDNSAddrs)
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
