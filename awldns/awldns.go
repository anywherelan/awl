package awldns

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ipfs/go-log/v2"
	"github.com/miekg/dns"

	"github.com/anywherelan/awl/metrics"
)

const (
	upstreamTimeout   = 4 * time.Second
	defaultTTL        = 60 * time.Second
	defaultTTLSeconds = uint32(defaultTTL / time.Second)
	ptrV4Suffix       = ".in-addr.arpa."
	ptrV6Suffix       = ".ip6.arpa."
)

const (
	netUDP = "udp"
	netTCP = "tcp"

	LocalDomain               = "awl"
	DefaultDNSAddress         = "127.0.0.66:53"
	DefaultDNSPort            = "53"
	DefaultUpstreamDNSAddress = "1.1.1.1:53"
)

type Resolver struct {
	ctx       context.Context
	cancel    context.CancelFunc
	udpServer *dns.Server
	tcpServer *dns.Server
	udpClient *dns.Client
	tcpClient *dns.Client
	cfg       atomic.Pointer[config]
	logger    *log.ZapEventLogger

	udpServerWorking atomic.Bool
	tcpServerWorking atomic.Bool

	dnsAddress string
}

type config struct {
	upstreamDNS     string
	directMapping   map[string]netip.Addr
	directMappingV6 map[string]netip.Addr
	reverseMapping  map[netip.Addr]string
}

// NewResolverFromListeners takes ownership of both listeners and starts
// serving before it returns. DNSAddress reports dnsAddress while both
// servers are running.
func NewResolverFromListeners(udpConn net.PacketConn, tcpListener net.Listener, dnsAddress string) (*Resolver, error) {
	r := newResolver(dnsAddress)
	r.udpServer.PacketConn = udpConn
	r.tcpServer.Listener = tcpListener
	if err := r.startServer(r.udpServer, netUDP, &r.udpServerWorking); err != nil {
		r.cancel()
		_ = udpConn.Close()
		_ = tcpListener.Close()
		return nil, err
	}
	if err := r.startServer(r.tcpServer, netTCP, &r.tcpServerWorking); err != nil {
		r.cancel()
		_ = r.udpServer.Shutdown()
		_ = tcpListener.Close()
		return nil, err
	}
	return r, nil
}

func newResolver(dnsAddress string) *Resolver {
	ctx, cancel := context.WithCancel(context.Background())
	r := &Resolver{
		ctx:    ctx,
		cancel: cancel,
		logger: log.Logger("awl/dns"),
		udpClient: &dns.Client{
			Net:         netUDP,
			ReadTimeout: upstreamTimeout,
		},
		tcpClient: &dns.Client{
			Net:         netTCP,
			ReadTimeout: upstreamTimeout,
		},
		dnsAddress: dnsAddress,
	}
	r.cfg.Store(&config{})

	mux := dns.NewServeMux()
	mux.HandleFunc(LocalDomain, r.dnsLocalDomainHandler)
	mux.HandleFunc(strings.TrimPrefix(ptrV4Suffix, "."), r.ptrHandler)
	mux.HandleFunc(strings.TrimPrefix(ptrV6Suffix, "."), r.ptrHandler)
	mux.HandleFunc(".", r.dnsProxyHandler)

	r.udpServer = &dns.Server{Handler: mux}
	r.tcpServer = &dns.Server{Handler: mux}
	return r
}

func (r *Resolver) startServer(server *dns.Server, network string, working *atomic.Bool) error {
	ready := make(chan struct{})
	stopped := make(chan error, 1)
	server.NotifyStartedFunc = func() {
		working.Store(true)
		close(ready)
		r.logger.Infof("%s server has started on %s", network, r.dnsAddress)
	}
	go func() {
		err := server.ActivateAndServe()
		working.Store(false)
		stopped <- err
		if err != nil {
			r.logger.Errorf("serve %s on %s: %v", network, r.dnsAddress, err)
		}
	}()

	select {
	case <-ready:
		return nil
	case err := <-stopped:
		return fmt.Errorf("serve %s on %s: %w", network, r.dnsAddress, err)
	}
}

// ReceiveConfiguration replaces the names the resolver serves: namesMapping
// holds IPv4 and namesMappingV6 IPv6 addresses, by names without the .awl
// suffix.
func (r *Resolver) ReceiveConfiguration(upstreamDNS string, namesMapping, namesMappingV6 map[string]netip.Addr) {
	cfg := config{
		upstreamDNS:     upstreamDNS,
		directMapping:   make(map[string]netip.Addr, len(namesMapping)),
		directMappingV6: make(map[string]netip.Addr, len(namesMappingV6)),
		reverseMapping:  make(map[netip.Addr]string, len(namesMapping)+len(namesMappingV6)),
	}
	cfg.addNames(r.logger, cfg.directMapping, namesMapping)
	cfg.addNames(r.logger, cfg.directMappingV6, namesMappingV6)
	r.cfg.Store(&cfg)
}

// addNames adds names to direct and to the reverse mapping, in their ASCII
// form: that is what clients ask for, and what miekg/dns compares, see domainNameToASCII.
func (cfg *config) addNames(logger *log.ZapEventLogger, direct, names map[string]netip.Addr) {
	for name, addr := range names {
		asciiName, err := domainNameToASCII(name)
		if err != nil {
			logger.Warnf("skipping domain name %q: %v", name, err)
			continue
		}
		canonicalName := dns.CanonicalName(asciiName + "." + LocalDomain)
		direct[canonicalName] = addr
		// we always have at least two names for one ip: peerName and peerID
		// for consistency we will take the shortest one (usually peerName, which is more human-readable)
		if existing, ok := cfg.reverseMapping[addr]; !ok || len(canonicalName) < len(existing) {
			cfg.reverseMapping[addr] = canonicalName
		}
	}
}

func (r *Resolver) DNSAddress() string {
	if !r.tcpServerWorking.Load() || !r.udpServerWorking.Load() {
		return ""
	}

	return r.dnsAddress
}

func (r *Resolver) Close() {
	r.cancel()
	err := r.udpServer.Shutdown()
	if err != nil {
		r.logger.Warnf("shutdown udp server: %v", err)
	}
	err = r.tcpServer.Shutdown()
	if err != nil {
		r.logger.Warnf("shutdown tcp server: %v", err)
	}
}

func (r *Resolver) dnsLocalDomainHandler(resp dns.ResponseWriter, req *dns.Msg) {
	metrics.DNSQueriesTotal.WithLabelValues("awl").Inc()
	start := time.Now()
	defer func() {
		metrics.DNSQueryDurationSeconds.WithLabelValues("awl").Observe(time.Since(start).Seconds())
	}()

	if len(req.Question) == 0 {
		return
	}
	cfg := r.loadConfig()

	m := new(dns.Msg)
	m.SetReply(req)

	for _, question := range req.Question {
		wantA := question.Qtype == dns.TypeA || question.Qtype == dns.TypeANY
		wantAAAA := question.Qtype == dns.TypeAAAA || question.Qtype == dns.TypeANY
		if !wantA && !wantAAAA {
			continue
		}

		hostname := question.Name
		hostnameLower := strings.ToLower(hostname)
		addr, found := cfg.directMapping[hostnameLower]
		addrV6, foundV6 := cfg.directMappingV6[hostnameLower]
		if !found && !foundV6 {
			m.SetRcode(req, dns.RcodeNameError)
			continue
		}

		// A name without an address of the asked family gets NOERROR with no answers (NODATA).
		if wantA && found {
			m.Answer = append(m.Answer, addrRR(hostname, addr))
		}
		if wantAAAA && foundV6 {
			m.Answer = append(m.Answer, addrRR(hostname, addrV6))
		}
	}

	processOwnResponse(req, resp, m)

	_ = resp.WriteMsg(m)
}

// ptrHandler answers reverse queries for the addresses of our peers. Any other
// query it forwards, and that one is counted as proxy only.
func (r *Resolver) ptrHandler(resp dns.ResponseWriter, req *dns.Msg) {
	start := time.Now()
	if len(req.Question) == 0 || req.Question[0].Qtype != dns.TypePTR {
		r.dnsProxyHandler(resp, req)
		return
	}

	name := req.Question[0].Name
	cfg := r.loadConfig()

	addr := ptrNameToAddr(name)
	mappedName, found := cfg.reverseMapping[addr]
	if !addr.IsValid() || !found {
		r.dnsProxyHandler(resp, req)
		return
	}

	metrics.DNSQueriesTotal.WithLabelValues("awl_ptr").Inc()
	defer func() {
		metrics.DNSQueryDurationSeconds.WithLabelValues("awl_ptr").Observe(time.Since(start).Seconds())
	}()

	m := new(dns.Msg)
	m.SetReply(req)

	ptr := &dns.PTR{
		Hdr: dns.RR_Header{
			Name:   name,
			Rrtype: dns.TypePTR,
			Class:  dns.ClassINET,
			Ttl:    defaultTTLSeconds,
		},
		Ptr: mappedName,
	}
	m.Answer = append(m.Answer, ptr)

	processOwnResponse(req, resp, m)

	_ = resp.WriteMsg(m)
}

func (r *Resolver) dnsProxyHandler(resp dns.ResponseWriter, req *dns.Msg) {
	metrics.DNSQueriesTotal.WithLabelValues("proxy").Inc()
	start := time.Now()
	defer func() {
		metrics.DNSQueryDurationSeconds.WithLabelValues("proxy").Observe(time.Since(start).Seconds())
	}()

	cfg := r.loadConfig()

	dnsClient := r.udpClient
	if _, ok := resp.RemoteAddr().(*net.TCPAddr); ok {
		dnsClient = r.tcpClient
	}

	upstreamResp, err := r.exchangeUpstream(dnsClient, req, cfg.upstreamDNS)
	if err != nil {
		if r.ctx.Err() == nil {
			metrics.DNSQueryErrorsTotal.Inc()
			r.logger.Warnf("forward %s to upstream dns %s over %s: %v", describeQuery(req), cfg.upstreamDNS, dnsClient.Net, err)
		}
		m := new(dns.Msg)
		m.SetRcode(req, dns.RcodeServerFailure)
		_ = resp.WriteMsg(m)
		return
	}

	_ = resp.WriteMsg(upstreamResp)
}

func (r *Resolver) exchangeUpstream(client *dns.Client, req *dns.Msg, addr string) (*dns.Msg, error) {
	// Dialing spends part of the time available for the reply.
	ctx, cancel := context.WithTimeout(r.ctx, client.ReadTimeout)
	defer cancel()
	conn, err := client.DialContext(ctx, addr)
	if err != nil {
		return nil, err
	}

	// ExchangeWithConnContext sets I/O deadlines. Close the socket on
	// shutdown so a pending read doesn't wait for its deadline.
	stop := context.AfterFunc(r.ctx, func() { _ = conn.Close() })
	resp, _, err := client.ExchangeWithConnContext(ctx, req, conn)
	if stop() {
		_ = conn.Close()
	}
	return resp, err
}

// describeQuery returns the first question of req for the log, as
// "A example.com.".
func describeQuery(req *dns.Msg) string {
	if len(req.Question) == 0 {
		return "a query with no question"
	}
	question := req.Question[0]
	return dns.Type(question.Qtype).String() + " " + question.Name
}

func (r *Resolver) loadConfig() config {
	cfg := r.cfg.Load()
	if cfg == nil {
		return config{}
	}
	return *cfg
}

func processOwnResponse(req *dns.Msg, respWriter dns.ResponseWriter, resp *dns.Msg) {
	maxSize := dns.MinMsgSize
	if respWriter.LocalAddr().Network() == netTCP {
		maxSize = dns.MaxMsgSize
	} else {
		if optRR := req.IsEdns0(); optRR != nil {
			udpsize := int(optRR.UDPSize())
			if udpsize > maxSize {
				maxSize = udpsize
			}
		}
	}
	resp.Truncate(maxSize)

	resp.Authoritative = true
	resp.RecursionAvailable = true
}

// addrRR returns the record, A or AAAA by the family of addr, mapping name to addr.
func addrRR(name string, addr netip.Addr) dns.RR {
	hdr := dns.RR_Header{
		// we should return original name from the request as some clients expect that
		Name:  name,
		Class: dns.ClassINET,
		Ttl:   defaultTTLSeconds,
	}
	if addr.Is4() {
		hdr.Rrtype = dns.TypeA
		return &dns.A{Hdr: hdr, A: addr.AsSlice()}
	}
	hdr.Rrtype = dns.TypeAAAA
	return &dns.AAAA{Hdr: hdr, AAAA: addr.AsSlice()}
}

// ptrNameToAddr returns the address a PTR query name (in-addr.arpa or
// ip6.arpa) is about, or an invalid address if the name is malformed.
func ptrNameToAddr(name string) netip.Addr {
	name = strings.ToLower(name)
	if labels, ok := strings.CutSuffix(name, ptrV6Suffix); ok {
		return ptrV6LabelsToAddr(labels)
	}
	return ptrV4LabelsToAddr(strings.TrimSuffix(name, ptrV4Suffix))
}

// ptrV4LabelsToAddr parses the octets of an in-addr.arpa name, in reverse
// order: "4.3.2.1" is 1.2.3.4.
func ptrV4LabelsToAddr(labels string) netip.Addr {
	reversed, err := netip.ParseAddr(labels)
	if err != nil || !reversed.Is4() {
		return netip.Addr{}
	}
	b := reversed.As4()
	return netip.AddrFrom4([4]byte{b[3], b[2], b[1], b[0]})
}

// ptrV6LabelsToAddr parses the 32 nibbles of an ip6.arpa name, one hex digit
// per label, least significant first.
func ptrV6LabelsToAddr(labels string) netip.Addr {
	nibbles := strings.Split(labels, ".")
	if len(nibbles) != 32 {
		return netip.Addr{}
	}
	var b [16]byte
	for i, nibble := range nibbles {
		if len(nibble) != 1 {
			return netip.Addr{}
		}
		v, err := strconv.ParseUint(nibble, 16, 8)
		if err != nil {
			return netip.Addr{}
		}
		pos := 31 - i // nibble position in the address, most significant first
		if pos%2 == 0 {
			v <<= 4
		}
		b[pos/2] |= byte(v)
	}
	return netip.AddrFrom16(b)
}
