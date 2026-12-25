package p2p

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http/httptest"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/test"
	"github.com/libp2p/go-libp2p/p2p/host/peerstore/pstoremem"
	"github.com/miekg/dns"
	ma "github.com/multiformats/go-multiaddr"
	"github.com/stretchr/testify/require"
)

func testDNSServer(t *testing.T, dot bool, handler dns.HandlerFunc) DNSServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := DNSServer{Address: ln.Addr().String()}
	if dot {
		// Use the standard library's test certificate and trust it only here.
		certs := httptest.NewTLSServer(nil)
		certs.Close()
		roots := x509.NewCertPool()
		roots.AddCert(certs.Certificate())
		server.TLSConfig = &tls.Config{ServerName: "example.com", RootCAs: roots, MinVersion: tls.VersionTLS12}
		ln = tls.NewListener(ln, &tls.Config{Certificates: certs.TLS.Certificates, MinVersion: tls.VersionTLS12})
	}
	ready := make(chan struct{})
	s := &dns.Server{Listener: ln, Handler: handler, NotifyStartedFunc: func() { close(ready) }}
	go func() { _ = s.ActivateAndServe() }()
	<-ready
	t.Cleanup(func() { _ = s.Shutdown() })
	return server
}

func TestParallelDNSResolverFirstMatchingPeer(t *testing.T) {
	ps := pstoremem.NewAddrBook()
	defer ps.Close()
	id := test.RandPeerIDFatal(t)
	other := test.RandPeerIDFatal(t)
	name := ma.StringCast("/dnsaddr/custom.invalid")
	want := ma.StringCast("/ip4/192.0.2.1/tcp/6150/p2p/" + id.String())
	header := dns.RR_Header{Name: "_dnsaddr.custom.invalid.", Rrtype: dns.TypeTXT, Class: dns.ClassINET}

	// The winning server waits for the others, including one blocked read.
	// Check that the winner cancels that read before the 3s deadline.
	silent, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer silent.Close()
	ready := make(chan struct{}, 3)
	closed := make(chan error, 1)
	go func() {
		conn, err := silent.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		d := dns.Conn{Conn: conn}
		if _, err := d.ReadMsg(); err != nil {
			closed <- err
			return
		}
		ready <- struct{}{}
		_, err = d.ReadMsg()
		closed <- err
	}()
	wrong := testDNSServer(t, false, func(w dns.ResponseWriter, req *dns.Msg) {
		reply := new(dns.Msg).SetReply(req)
		reply.Answer = []dns.RR{&dns.TXT{Hdr: header, Txt: []string{"dnsaddr=/ip4/192.0.2.2/tcp/6150/p2p/" + other.String()}}}
		_ = w.WriteMsg(reply)
		ready <- struct{}{}
	})
	empty := testDNSServer(t, true, func(w dns.ResponseWriter, req *dns.Msg) {
		_ = w.WriteMsg(new(dns.Msg).SetReply(req))
		ready <- struct{}{}
	})
	good := testDNSServer(t, true, func(w dns.ResponseWriter, req *dns.Msg) {
		for range 3 {
			select {
			case <-ready:
			case <-t.Context().Done():
				return
			}
		}
		reply := new(dns.Msg).SetReply(req)
		reply.Answer = []dns.RR{&dns.TXT{Hdr: header, Txt: []string{"dnsaddr=", want.String()}}}
		_ = w.WriteMsg(reply)
	})
	var marker countingControl
	r := NewDNSResolver(t.Context(), ps, nil, &net.Dialer{Control: marker.control},
		DNSServer{Address: silent.Addr().String()}, empty, wrong, good)
	for range 2 {
		got, err := r.ResolveDNSAddr(t.Context(), id, name, 4, 100)
		require.NoError(t, err)
		require.Equal(t, []ma.Multiaddr{want}, got)
	}
	require.EqualValues(t, 4, marker.calls.Load(), "one marked socket per server, second lookup cached")
	select {
	case err := <-closed:
		require.ErrorIs(t, err, io.EOF)
	case <-time.After(time.Second):
		t.Fatal("the losing connection was left open")
	}
}

func TestParallelDNSResolverIPFamilies(t *testing.T) {
	var v4, v6 atomic.Int32
	s := testDNSServer(t, false, func(w dns.ResponseWriter, req *dns.Msg) {
		reply := new(dns.Msg).SetReply(req)
		q := req.Question[0]
		h := dns.RR_Header{Name: q.Name, Rrtype: q.Qtype, Class: q.Qclass}
		switch q.Qtype {
		case dns.TypeA:
			v4.Add(1)
			reply.Answer = []dns.RR{&dns.A{Hdr: h, A: net.ParseIP("192.0.2.1")}}
		case dns.TypeAAAA:
			v6.Add(1)
			if q.Name == "v4.invalid." {
				reply.Rcode = dns.RcodeServerFailure
			} else {
				reply.Answer = []dns.RR{&dns.AAAA{Hdr: h, AAAA: net.ParseIP("2001:db8::1")}}
			}
		}
		_ = w.WriteMsg(reply)
	})
	var marker countingControl
	r := NewDNSResolver(t.Context(), nil, nil, &net.Dialer{Control: marker.control}, s)
	ip4 := ma.StringCast("/ip4/192.0.2.1/tcp/6150")
	ip6 := ma.StringCast("/ip6/2001:db8::1/tcp/6150")
	resolve := func(addr string, limit int, want ...ma.Multiaddr) {
		t.Helper()
		got, err := r.ResolveDNSComponent(t.Context(), ma.StringCast(addr+"/tcp/6150"), limit)
		require.NoError(t, err)
		require.ElementsMatch(t, want, got)
	}
	resolve("/dns4/host.invalid", 10, ip4)
	resolve("/dns6/host.invalid", 10, ip6)
	require.EqualValues(t, 1, v4.Load())
	require.EqualValues(t, 1, v6.Load())
	resolve("/dns/host.invalid", 1, ip4)
	resolve("/dns/host.invalid", 10, ip4, ip6)
	resolve("/dns/v4.invalid", 10, ip4)
	resolve("/dns/host.invalid", 0)
	require.EqualValues(t, 3, v4.Load())
	require.EqualValues(t, 3, v6.Load())
	require.EqualValues(t, 6, marker.calls.Load())
}

func TestParallelDNSResolverConcurrentLookups(t *testing.T) {
	// Both lookups use the same A resolver. Finishing the second lookup
	// must not cancel the first one or share its connection.
	started := make(chan struct{})
	s := testDNSServer(t, true, func(w dns.ResponseWriter, req *dns.Msg) {
		q := req.Question[0]
		if q.Name == "slow.invalid." {
			close(started)
			return
		}
		reply := new(dns.Msg).SetReply(req)
		reply.Answer = []dns.RR{&dns.A{
			Hdr: dns.RR_Header{Name: q.Name, Rrtype: dns.TypeA, Class: dns.ClassINET},
			A:   net.ParseIP("192.0.2.1"),
		}}
		_ = w.WriteMsg(reply)
	})
	var marker countingControl
	r := NewDNSResolver(t.Context(), nil, nil, &net.Dialer{Control: marker.control}, s)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := r.ResolveDNSComponent(ctx, ma.StringCast("/dns4/slow.invalid/tcp/6150"), 10)
		done <- err
	}()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("first lookup finished before reaching the server: %v", err)
	}

	got, err := r.ResolveDNSComponent(t.Context(), ma.StringCast("/dns4/fast.invalid/tcp/6150"), 10)
	require.NoError(t, err)
	require.Equal(t, []ma.Multiaddr{ma.StringCast("/ip4/192.0.2.1/tcp/6150")}, got)
	require.EqualValues(t, 2, marker.calls.Load())
	require.Empty(t, done)
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
}

func TestDNSClientRejectsInvalidResponses(t *testing.T) {
	s := testDNSServer(t, true, func(w dns.ResponseWriter, req *dns.Msg) {
		reply := new(dns.Msg).SetReply(req)
		switch req.Question[0].Name {
		case "wrong.invalid.":
			reply.Question[0].Name = "other.invalid."
		case "missing.invalid.":
			reply.Question = nil
		case "type.invalid.":
			reply.Question[0].Qtype = dns.TypeAAAA
		case "class.invalid.":
			reply.Question[0].Qclass = dns.ClassCHAOS
		case "truncated.invalid.":
			reply.Truncated = true
		case "nxdomain.invalid.":
			reply.Rcode = dns.RcodeNameError
		}
		_ = w.WriteMsg(reply)
	})
	r := NewDNSResolver(t.Context(), nil, nil, nil, s)
	for _, name := range []string{"wrong", "missing", "type", "class", "truncated", "nxdomain"} {
		addr := ma.StringCast("/dns4/" + name + ".invalid/tcp/6150")
		got, err := r.ResolveDNSComponent(t.Context(), addr, 100)
		require.Error(t, err, name)
		require.Empty(t, got)
	}
}

func TestDNSClientChecksTLSName(t *testing.T) {
	s := testDNSServer(t, true, func(w dns.ResponseWriter, req *dns.Msg) {
		_ = w.WriteMsg(new(dns.Msg).SetReply(req))
	})
	s.TLSConfig = s.TLSConfig.Clone()
	s.TLSConfig.ServerName = "wrong.invalid"
	r := NewDNSResolver(t.Context(), nil, nil, nil, s)
	_, err := r.ResolveDNSComponent(t.Context(), ma.StringCast("/dns4/host.invalid/tcp/6150"), 100)
	var mismatch x509.HostnameError
	require.ErrorAs(t, err, &mismatch)
}

func TestDNSResolverSharedDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Stop at socket setup, before any connection reaches the network.
		var calls atomic.Int32
		dialer := &net.Dialer{ControlContext: func(ctx context.Context, _, _ string, _ syscall.RawConn) error {
			calls.Add(1)
			<-ctx.Done()
			return ctx.Err()
		}}
		r := NewDNSResolver(t.Context(), nil, nil, dialer)
		check := func(addr string, wantWait time.Duration, wantCalls int32) {
			t.Helper()
			start := time.Now()
			_, err := r.ResolveDNSComponent(t.Context(), ma.StringCast(addr), 100)
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.Equal(t, wantWait, time.Since(start))
			require.Equal(t, wantCalls, calls.Load())
		}
		const tcp = "/dns/host.invalid/tcp/6150"
		const quic = "/dns/host.invalid/udp/6150/quic-v1"
		retryAt := time.Now().Add(5 * time.Second)
		check(tcp, 3*time.Second, 8) // four servers per family
		check(quic, 0, 8)            // same failure, no new sockets
		time.Sleep(time.Until(retryAt))
		check(quic, 3*time.Second, 16)
	})
}

func TestDNSResolverAllSilent(t *testing.T) {
	ps := pstoremem.NewAddrBook()
	defer ps.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	id := test.RandPeerIDFatal(t)
	ip := ma.StringCast("/ip4/192.0.2.1/tcp/6150")
	name := ma.StringCast("/dnsaddr/silent.invalid")
	started := make(chan struct{}, 4)
	servers := make([]DNSServer, 4)
	for i := range servers {
		servers[i] = testDNSServer(t, i%2 == 1, func(dns.ResponseWriter, *dns.Msg) {
			started <- struct{}{}
		})
	}
	r := NewDNSResolver(ctx, ps, []peer.AddrInfo{{ID: id, Addrs: []ma.Multiaddr{ip}}}, nil, servers...)
	wait, stop := context.WithTimeout(t.Context(), time.Second)
	defer stop()
	got, err := r.ResolveDNSAddr(wait, id, name, 4, 100)
	require.NoError(t, err)
	require.Equal(t, []ma.Multiaddr{ip}, got)
	for range servers {
		select {
		case <-started:
		case <-wait.Done():
			t.Fatal("not all DNS servers received the background query")
		}
	}
	cancel()
}
