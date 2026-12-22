package awldns

import (
	"context"
	"io"
	"net"
	"os"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/miekg/dns"
	"github.com/stretchr/testify/require"

	"github.com/anywherelan/awl/metrics"
)

func dnsQueryErrors(t *testing.T) float64 {
	t.Helper()
	families, err := metrics.Registry.Gather()
	require.NoError(t, err)
	for _, family := range families {
		if family.GetName() == "awl_dns_query_errors_total" {
			return family.GetMetric()[0].GetCounter().GetValue()
		}
	}
	t.Fatal("missing DNS error counter")
	return 0
}

func TestUpstreamTimeout(t *testing.T) {
	require.Equal(t, 4*time.Second, upstreamTimeout)
	for _, network := range []string{netUDP, netTCP} {
		t.Run(network, func(t *testing.T) {
			addr := newTestUpstream(t, network, func(w dns.ResponseWriter, req *dns.Msg) {
				if req.Question[0].Name == "silent.invalid." {
					return
				}
				time.Sleep(20 * time.Millisecond)
				_ = w.WriteMsg(new(dns.Msg).SetReply(req))
			})
			client := newUpstreamClient(addr, 200*time.Millisecond)
			defer client.close()
			resp, err := client.exchange(network, new(dns.Msg).SetQuestion("delayed.invalid.", dns.TypeA))
			require.NoError(t, err)
			require.Equal(t, dns.RcodeSuccess, resp.Rcode)

			_, err = client.exchange(network, new(dns.Msg).SetQuestion("silent.invalid.", dns.TypeA))
			require.Error(t, err)
			require.True(t, os.IsTimeout(err), "unexpected error: %v", err)
		})
	}
}

func TestUpstreamTCPReuse(t *testing.T) {
	remote := make(chan string, 1)
	addr := newTestUpstream(t, netTCP, func(w dns.ResponseWriter, req *dns.Msg) {
		remote <- w.RemoteAddr().String()
		_ = w.WriteMsg(new(dns.Msg).SetReply(req))
	})
	r := newTestResolver(t)
	r.ReceiveConfiguration(addr, nil, nil)
	query := func(qtype uint16) string {
		t.Helper()
		reply := exchange(t, netTCP, r.DNSAddress(), "test.invalid.", qtype)
		require.Equal(t, dns.RcodeSuccess, reply.Rcode)
		return <-remote
	}

	first := query(dns.TypeA)
	r.ReceiveConfiguration(addr, testNames, testNamesV6)
	for range 4 {
		require.Equal(t, first, query(dns.TypeA))
	}
	for _, qtype := range []uint16{dns.TypeAXFR, dns.TypeIXFR, dns.TypeTKEY} {
		require.NotEqual(t, first, query(qtype))
	}
	notify := new(dns.Msg).SetNotify("test.invalid.")
	reply, _, err := (&dns.Client{Net: netTCP}).Exchange(notify, r.DNSAddress())
	require.NoError(t, err)
	require.Equal(t, dns.RcodeSuccess, reply.Rcode)
	require.NotEqual(t, first, <-remote)
	require.Equal(t, first, query(dns.TypeA))
	r.ResetUpstream()
	require.NotEqual(t, first, query(dns.TypeA))
}

func TestUpstreamTCPRetry(t *testing.T) {
	for _, tc := range []struct {
		name         string
		reuse        bool
		wrongID      bool
		wantAttempts int32
		wantRcode    int
	}{
		{"broken reused connection", true, false, 2, dns.RcodeSuccess},
		{"broken fresh connection", false, false, 1, dns.RcodeServerFailure},
		{"wrong ID", true, true, 1, dns.RcodeServerFailure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var attempts atomic.Int32
			addr := newTestUpstream(t, netTCP, func(w dns.ResponseWriter, req *dns.Msg) {
				reply := new(dns.Msg).SetReply(req)
				if req.Question[0].Name == "retry.invalid." && attempts.Add(1) == 1 {
					if !tc.wrongID {
						_ = w.Close()
						return
					}
					reply.Id++
				}
				_ = w.WriteMsg(reply)
			})
			r := newTestResolver(t)
			r.ReceiveConfiguration(addr, nil, nil)
			if tc.reuse {
				resp := exchange(t, netTCP, r.DNSAddress(), "warm.invalid.", dns.TypeA)
				require.Equal(t, dns.RcodeSuccess, resp.Rcode)
			}
			before := dnsQueryErrors(t)
			resp := exchange(t, netTCP, r.DNSAddress(), "retry.invalid.", dns.TypeA)
			require.Equal(t, tc.wantRcode, resp.Rcode)
			require.Equal(t, tc.wantAttempts, attempts.Load())
			if tc.wantRcode == dns.RcodeServerFailure {
				require.Equal(t, before+1, dnsQueryErrors(t))
			}
		})
	}
}

func TestUpstreamTCPRetrySharesDeadline(t *testing.T) {
	var attempts atomic.Int32
	addr := newTestUpstream(t, netTCP, func(w dns.ResponseWriter, req *dns.Msg) {
		if req.Question[0].Name == "retry.invalid." {
			attempt := attempts.Add(1)
			// Each attempt fits on its own, but both exceed the budget.
			time.Sleep(300 * time.Millisecond)
			if attempt == 1 {
				_ = w.Close()
				return
			}
		}
		_ = w.WriteMsg(new(dns.Msg).SetReply(req))
	})
	client := newUpstreamClient(addr, 500*time.Millisecond)
	defer client.close()
	_, err := client.exchange(netTCP, new(dns.Msg).SetQuestion("warm.invalid.", dns.TypeA))
	require.NoError(t, err)
	_, err = client.exchange(netTCP, new(dns.Msg).SetQuestion("retry.invalid.", dns.TypeA))
	require.Error(t, err)
	require.True(t, os.IsTimeout(err), "unexpected error: %v", err)
	require.EqualValues(t, 2, attempts.Load())
}

func TestUpstreamTCPConcurrentReuse(t *testing.T) {
	received := make(chan string, 2)
	release := make(chan struct{}, 2)
	defer close(release)
	addr := newTestUpstream(t, netTCP, func(w dns.ResponseWriter, req *dns.Msg) {
		received <- w.RemoteAddr().String()
		<-release
		_ = w.WriteMsg(new(dns.Msg).SetReply(req))
	})
	r := newTestResolver(t)
	r.ReceiveConfiguration(addr, nil, nil)

	// Hold both replies until both queries reach the server. The second
	// pair should use the same two sockets in either order.
	pair := func() []string {
		t.Helper()
		conns := []*dns.Conn{
			sendTestQuery(t, netTCP, r.DNSAddress(), "one.invalid."),
			sendTestQuery(t, netTCP, r.DNSAddress(), "two.invalid."),
		}
		peers := make([]string, len(conns))
		for i := range conns {
			select {
			case peers[i] = <-received:
			case <-time.After(2 * time.Second):
				t.Fatal("concurrent queries did not reach upstream")
			}
		}
		for range conns {
			release <- struct{}{}
		}
		for _, conn := range conns {
			resp, err := conn.ReadMsg()
			require.NoError(t, err)
			require.Equal(t, dns.RcodeSuccess, resp.Rcode)
		}
		return peers
	}
	first := pair()
	require.NotEqual(t, first[0], first[1])
	require.ElementsMatch(t, first, pair())
}

func TestUpstreamCloseCancelsExchange(t *testing.T) {
	for _, network := range []string{netUDP, netTCP} {
		t.Run(network, func(t *testing.T) {
			received := make(chan struct{}, 1)
			addr := newTestUpstream(t, network, func(dns.ResponseWriter, *dns.Msg) {
				received <- struct{}{}
			})
			client := newUpstreamClient(addr, upstreamTimeout)
			defer client.close()
			query := func() error {
				_, err := client.exchange(network, new(dns.Msg).SetQuestion("pending.invalid.", dns.TypeA))
				return err
			}
			done := make(chan error, 1)
			go func() { done <- query() }()
			select {
			case <-received:
			case <-time.After(2 * time.Second):
				t.Fatal("upstream did not receive the query")
			}
			client.close()
			require.Equal(t, context.Canceled, <-done)
			require.Equal(t, context.Canceled, query(), "dial after close")
		})
	}
}

func TestUpstreamChangeCancelsQueries(t *testing.T) {
	for _, network := range []string{netUDP, netTCP} {
		t.Run(network, func(t *testing.T) {
			received := make(chan struct{})
			release := make(chan struct{})
			a := newTestUpstream(t, network, func(w dns.ResponseWriter, req *dns.Msg) {
				close(received)
				<-release
				_ = w.WriteMsg(new(dns.Msg).SetReply(req))
			})
			b := newTestUpstream(t, network, func(w dns.ResponseWriter, req *dns.Msg) {
				_ = w.WriteMsg(new(dns.Msg).SetReply(req))
			})
			defer close(release)
			r := newTestResolver(t)
			r.ReceiveConfiguration(a, nil, nil)
			before := dnsQueryErrors(t)
			conn := sendTestQuery(t, network, r.DNSAddress(), "pending.invalid.")
			select {
			case <-received:
			case <-time.After(2 * time.Second):
				t.Fatal("upstream did not receive the query")
			}
			r.ReceiveConfiguration(b, nil, nil)
			resp := exchange(t, network, r.DNSAddress(), "new.invalid.", dns.TypeA)
			require.Equal(t, dns.RcodeSuccess, resp.Rcode)
			r.ReceiveConfiguration(a, nil, nil)
			resp, err := conn.ReadMsg()
			require.NoError(t, err)
			require.Equal(t, dns.RcodeServerFailure, resp.Rcode)
			require.Equal(t, before, dnsQueryErrors(t))
		})
	}
}

func sendTestQuery(t *testing.T, network, addr, name string) *dns.Conn {
	t.Helper()
	conn, err := dns.Dial(network, addr)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	require.NoError(t, conn.SetDeadline(time.Now().Add(2*time.Second)))
	require.NoError(t, conn.WriteMsg(new(dns.Msg).SetQuestion(name, dns.TypeA)))
	return conn
}

func TestUpstreamTCPIdleTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newUpstreamClient("test", upstreamTimeout)
		defer c.close()
		first, firstPeer := net.Pipe()
		defer firstPeer.Close()
		conn := &dns.Conn{Conn: first}
		c.putTCP(conn)
		time.Sleep(9 * time.Second)
		require.Same(t, conn, c.takeTCP())
		c.putTCP(conn)
		time.Sleep(2 * time.Second)
		require.Same(t, conn, c.takeTCP(), "the first timer must not retire the socket")
		c.putTCP(conn)

		time.Sleep(time.Second)
		second, secondPeer := net.Pipe()
		defer secondPeer.Close()
		other := &dns.Conn{Conn: second}
		c.putTCP(other)
		time.Sleep(9 * time.Second)
		synctest.Wait()
		require.Same(t, other, c.takeTCP(), "only the first socket was idle for ten seconds")
		require.Nil(t, c.takeTCP())
		_, err := firstPeer.Read(make([]byte, 1))
		require.ErrorIs(t, err, io.EOF)
		_ = other.Close()
	})
}

func TestUpstreamClose(t *testing.T) {
	c := newUpstreamClient("test", upstreamTimeout)
	idle, idlePeer := net.Pipe()
	defer idlePeer.Close()
	busy, busyPeer := net.Pipe()
	defer busyPeer.Close()
	require.NoError(t, idlePeer.SetReadDeadline(time.Now().Add(time.Second)))
	require.NoError(t, busyPeer.SetReadDeadline(time.Now().Add(time.Second)))
	c.putTCP(&dns.Conn{Conn: idle})
	c.close()
	c.putTCP(&dns.Conn{Conn: busy}) // an exchange finished during shutdown
	require.Nil(t, c.takeTCP())
	for _, peer := range []net.Conn{idlePeer, busyPeer} {
		_, err := peer.Read(make([]byte, 1))
		require.ErrorIs(t, err, io.EOF)
	}
}
