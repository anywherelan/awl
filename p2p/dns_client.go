package p2p

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"

	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/p2p/net/swarm"
	"github.com/miekg/dns"
	ma "github.com/multiformats/go-multiaddr"
	madns "github.com/multiformats/go-multiaddr-dns"
)

// DNSServer uses TCP to a numeric IP address. A non-nil TLSConfig enables DoT.
type DNSServer struct {
	Address   string
	TLSConfig *tls.Config
}

// Some networks intercept all DNS on port 53, others block specific providers.
var defaultDNSServers = []DNSServer{
	{Address: "8.8.8.8:53"},
	{Address: "1.1.1.1:853", TLSConfig: &tls.Config{ServerName: "one.one.one.one", MinVersion: tls.VersionTLS12}},
	{Address: "119.29.29.29:53"},
	{Address: "9.9.9.10:8853", TLSConfig: &tls.Config{ServerName: "dns10.quad9.net", MinVersion: tls.VersionTLS12}},
}

// madns.BasicResolver doesn't pass the requested IP family to LookupIPAddr.
// Bind each resolver to a record type when we set up the host.
type parallelDNSResolver struct {
	txt  []swarm.ResolverFromMaDNS
	a    []swarm.ResolverFromMaDNS
	aaaa []swarm.ResolverFromMaDNS
}

func newParallelDNSResolver(dialer *net.Dialer, servers []DNSServer) *parallelDNSResolver {
	if len(servers) == 0 {
		servers = defaultDNSServers
	}
	r := &parallelDNSResolver{}
	for _, server := range servers {
		client := &dns.Client{Net: "tcp", Dialer: dialer, Timeout: dnsLookupTimeout}
		if server.TLSConfig != nil {
			client.Net = "tcp-tls"
			client.TLSConfig = server.TLSConfig
		}
		r.txt = append(r.txt, newRecordResolver(server.Address, client, dns.TypeTXT))
		r.a = append(r.a, newRecordResolver(server.Address, client, dns.TypeA))
		r.aaaa = append(r.aaaa, newRecordResolver(server.Address, client, dns.TypeAAAA))
	}
	return r
}

func newRecordResolver(addr string, client *dns.Client, qtype uint16) swarm.ResolverFromMaDNS {
	source := dnsClient{addr: addr, client: client, qtype: qtype}
	resolver, err := madns.NewResolver(madns.WithDefaultResolver(source))
	if err != nil {
		// WithDefaultResolver only assigns the resolver and cannot fail.
		panic(err)
	}
	return swarm.ResolverFromMaDNS{Resolver: resolver}
}

func (r *parallelDNSResolver) ResolveDNSAddr(ctx context.Context, id peer.ID, addr ma.Multiaddr, depth, limit int) ([]ma.Multiaddr, error) {
	// Let libp2p resolve nested names and check the suffix and peer ID
	// before accepting a server's answer.
	return resolveFirstNonEmpty(ctx, r.txt, func(ctx context.Context, server swarm.ResolverFromMaDNS) ([]ma.Multiaddr, error) {
		return server.ResolveDNSAddr(ctx, id, addr, depth, limit)
	})
}

func (r *parallelDNSResolver) ResolveDNSComponent(ctx context.Context, addr ma.Multiaddr, limit int) ([]ma.Multiaddr, error) {
	if limit <= 0 || len(addr) == 0 {
		return nil, nil
	}
	switch addr[0].Protocol().Code {
	case ma.P_DNS4:
		return resolveIPFamily(ctx, r.a, addr, limit)
	case ma.P_DNS6:
		return resolveIPFamily(ctx, r.aaaa, addr, limit)
	default:
		return r.resolveBothFamilies(ctx, addr, limit)
	}
}

func resolveIPFamily(ctx context.Context, servers []swarm.ResolverFromMaDNS, addr ma.Multiaddr, limit int) ([]ma.Multiaddr, error) {
	return resolveFirstNonEmpty(ctx, servers, func(ctx context.Context, server swarm.ResolverFromMaDNS) ([]ma.Multiaddr, error) {
		return server.ResolveDNSComponent(ctx, addr, limit)
	})
}

// /dns waits for both families under one deadline. Keep whichever succeeded.
func (r *parallelDNSResolver) resolveBothFamilies(ctx context.Context, addr ma.Multiaddr, limit int) ([]ma.Multiaddr, error) {
	var v6 []ma.Multiaddr
	var err6 error
	done := make(chan struct{})
	go func() {
		defer close(done)
		v6, err6 = resolveIPFamily(ctx, r.aaaa, addr, limit)
	}()
	v4, err4 := resolveIPFamily(ctx, r.a, addr, limit)
	<-done

	addrs := slices.Concat(v4, v6)
	if len(addrs) == 0 {
		return nil, errors.Join(err4, err6)
	}
	return addrs[:min(len(addrs), limit)], nil
}

func resolveFirstNonEmpty(
	ctx context.Context,
	servers []swarm.ResolverFromMaDNS,
	resolve func(context.Context, swarm.ResolverFromMaDNS) ([]ma.Multiaddr, error),
) ([]ma.Multiaddr, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	type result struct {
		addrs []ma.Multiaddr
		err   error
	}
	// Every sender can finish even after we return the winning answer.
	results := make(chan result, len(servers))
	for _, server := range servers {
		go func() {
			addrs, err := resolve(ctx, server)
			results <- result{addrs, err}
		}()
	}

	var errs []error
	for range servers {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case res := <-results:
			if res.err != nil {
				errs = append(errs, res.err)
			} else if len(res.addrs) > 0 {
				return res.addrs, nil
			}
		}
	}
	return nil, errors.Join(errs...)
}

// dnsClient adapts one server and record type to madns.BasicResolver.
type dnsClient struct {
	addr   string
	client *dns.Client
	qtype  uint16
}

func (c dnsClient) LookupTXT(ctx context.Context, name string) ([]string, error) {
	answers, err := c.exchange(ctx, name)
	var records []string
	for _, rr := range answers {
		if txt, ok := rr.(*dns.TXT); ok {
			records = append(records, strings.Join(txt.Txt, ""))
		}
	}
	return records, err
}

func (c dnsClient) LookupIPAddr(ctx context.Context, name string) ([]net.IPAddr, error) {
	answers, err := c.exchange(ctx, name)
	var ips []net.IPAddr
	for _, rr := range answers {
		switch ip := rr.(type) {
		case *dns.A:
			ips = append(ips, net.IPAddr{IP: ip.A})
		case *dns.AAAA:
			ips = append(ips, net.IPAddr{IP: ip.AAAA})
		}
	}
	return ips, err
}

func (c dnsClient) exchange(ctx context.Context, name string) ([]dns.RR, error) {
	req := new(dns.Msg).SetQuestion(dns.Fqdn(name), c.qtype)
	conn, err := c.client.DialContext(ctx, c.addr)
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	// ExchangeWithConnContext applies the deadline, but cancellation
	// after a different server wins must also interrupt a blocked read.
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()

	resp, _, err := c.client.ExchangeWithConnContext(ctx, req, conn)
	if err != nil {
		return nil, err
	}
	if err := c.validateResponse(req.Question[0], resp); err != nil {
		return nil, err
	}
	return slices.DeleteFunc(resp.Answer, func(rr dns.RR) bool {
		return rr.Header().Class != dns.ClassINET || rr.Header().Rrtype != c.qtype
	}), nil
}

// ExchangeWithConnContext already checks the message ID.
func (c dnsClient) validateResponse(want dns.Question, resp *dns.Msg) error {
	if !resp.Response || resp.Opcode != dns.OpcodeQuery || resp.Truncated || len(resp.Question) != 1 {
		return fmt.Errorf("invalid DNS response from %s", c.addr)
	}
	got := resp.Question[0]
	if got.Qclass != want.Qclass || got.Qtype != want.Qtype || !strings.EqualFold(got.Name, want.Name) {
		return fmt.Errorf("invalid DNS response from %s", c.addr)
	}
	if resp.Rcode != dns.RcodeSuccess {
		return fmt.Errorf("DNS response from %s: %s", c.addr, dns.RcodeToString[resp.Rcode])
	}
	return nil
}
