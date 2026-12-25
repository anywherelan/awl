package p2p

import (
	"context"
	"net"
	"strconv"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	ds "github.com/ipfs/go-datastore"
	dssync "github.com/ipfs/go-datastore/sync"
	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/peerstore"
	"github.com/libp2p/go-libp2p/core/test"
	"github.com/libp2p/go-libp2p/p2p/host/peerstore/pstoremem"
	"github.com/libp2p/go-libp2p/p2p/net/swarm"
	"github.com/libp2p/go-libp2p/p2p/protocol/circuitv2/client"
	"github.com/libp2p/go-libp2p/p2p/protocol/circuitv2/relay"
	ma "github.com/multiformats/go-multiaddr"
	madns "github.com/multiformats/go-multiaddr-dns"
	"github.com/stretchr/testify/require"
)

type testDNS struct {
	lookup   func(context.Context, string) ([]string, error)
	lookupIP func(context.Context, string) ([]net.IPAddr, error)
}

func (d testDNS) LookupTXT(ctx context.Context, name string) ([]string, error) {
	return d.lookup(ctx, name)
}

func (d testDNS) LookupIPAddr(ctx context.Context, name string) ([]net.IPAddr, error) {
	return d.lookupIP(ctx, name)
}

func testResolver(t *testing.T, ctx context.Context, ps peerstore.AddrBook, peers []peer.AddrInfo, source madns.BasicResolver) network.MultiaddrDNSResolver {
	t.Helper()
	resolver, err := madns.NewResolver(madns.WithDefaultResolver(source))
	require.NoError(t, err)
	return newDNSResolver(ctx, ps, peers, swarm.ResolverFromMaDNS{Resolver: resolver})
}

func TestDNSResolverKnownIP(t *testing.T) {
	for _, tc := range []struct {
		name, listen string
		bootstrap    bool
	}{
		{"bootstrap TCP", "/ip4/127.0.0.1/tcp/0", true},
		{"bootstrap QUIC", "/ip4/127.0.0.1/udp/0/quic-v1", true},
		{"peerstore TCP", "/ip4/127.0.0.1/tcp/0", false},
		{"peerstore QUIC", "/ip4/127.0.0.1/udp/0/quic-v1", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := addrInfo(newTestP2p(t, nil, tc.listen))
			target.Addrs = append(target.Addrs, ma.StringCast("/dnsaddr/peer.invalid"))
			var peers []peer.AddrInfo
			if tc.bootstrap {
				peers = []peer.AddrInfo{target}
			}
			ps, err := pstoremem.NewPeerstore()
			require.NoError(t, err)
			p := NewP2p(t.Context())
			started := make(chan struct{})
			stopped := make(chan error, 1)
			r := testResolver(t, p.ctx, ps, peers, &testDNS{lookup: func(ctx context.Context, name string) ([]string, error) {
				close(started)
				<-ctx.Done()
				stopped <- ctx.Err()
				return nil, ctx.Err()
			}})
			_, err = p.InitHost(HostConfig{
				ListenAddrs:              []ma.Multiaddr{ma.StringCast(tc.listen)},
				BootstrapPeers:           peers,
				AllowEmptyBootstrapPeers: !tc.bootstrap,
				Peerstore:                ps,
				DHTDatastore:             dssync.MutexWrap(ds.NewMapDatastore()),
				Libp2pOpts:               []libp2p.Option{libp2p.MultiaddrResolver(r)},
			})
			require.NoError(t, err)
			t.Cleanup(func() { _ = p.Close() })

			if !tc.bootstrap {
				ps.AddAddrs(target.ID, target.Addrs, peerstore.TempAddrTTL)
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				_, err = p.Host().Network().DialPeer(ctx, target.ID)
				require.NoError(t, err)
			}
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("the dial did not start the TXT lookup")
			}
			if tc.bootstrap {
				// kad-dht starts the first dial before AWL calls Bootstrap.
				p.Bootstrap()
			}
			require.Eventually(t, func() bool { return p.IsConnected(target.ID) }, 5*time.Second, 10*time.Millisecond)
			require.Empty(t, stopped, "the IP dial must finish while TXT is still pending")
			p.ctxCancel()
			select {
			case err := <-stopped:
				require.ErrorIs(t, err, context.Canceled)
			case <-time.After(time.Second):
				t.Fatal("shutdown did not cancel TXT")
			}
		})
	}
}

func TestDNSResolverRelay(t *testing.T) {
	const listen = "/ip4/127.0.0.1/tcp/0"
	hop := newTestP2p(t, nil, listen)
	service, err := relay.New(hop.Host())
	require.NoError(t, err)
	t.Cleanup(func() { _ = service.Close() })
	dest := newTestP2p(t, nil, listen)
	_, err = client.Reserve(t.Context(), dest.Host(), addrInfo(hop))
	require.NoError(t, err)

	suffix := "/p2p/" + hop.PeerID().String()
	circuit := ma.StringCast("/dnsaddr/relay.invalid" + suffix + "/p2p-circuit")
	for _, tc := range []struct {
		name                 string
		connected, includeIP bool
		wantLookups          int32
	}{
		{"connected", true, false, 0},
		{"connected with both addresses", true, true, 0},
		{"dial relay by name", false, false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var lookups atomic.Int32
			ps, err := pstoremem.NewPeerstore()
			require.NoError(t, err)
			r := testResolver(t, t.Context(), ps, nil, &testDNS{lookup: func(context.Context, string) ([]string, error) {
				lookups.Add(1)
				return []string{"dnsaddr=" + hop.Host().Addrs()[0].String() + suffix}, nil
			}})
			h, err := libp2p.New(libp2p.ListenAddrStrings(listen), libp2p.EnableRelay(), libp2p.Peerstore(ps), libp2p.MultiaddrResolver(r))
			require.NoError(t, err)
			t.Cleanup(func() { _ = h.Close() })
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			if tc.connected {
				require.NoError(t, h.Connect(ctx, addrInfo(hop)))
			}
			addrs := []ma.Multiaddr{circuit}
			if tc.includeIP {
				addrs = append(addrs, ma.StringCast(hop.Host().Addrs()[0].String()+suffix+"/p2p-circuit"))
			}
			h.Peerstore().AddAddrs(dest.PeerID(), addrs, peerstore.TempAddrTTL)
			conn, err := h.Network().DialPeer(ctx, dest.PeerID())
			require.NoError(t, err)
			require.True(t, isRelayAddr(conn.RemoteMultiaddr()))
			require.Equal(t, tc.wantLookups, lookups.Load())
			require.Len(t, h.Network().ConnsToPeer(dest.PeerID()), 1)
		})
	}
}

func TestDNSResolverRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ps := pstoremem.NewAddrBook()
		defer ps.Close()
		id := test.RandPeerIDFatal(t)
		name := ma.StringCast("/dnsaddr/seed.invalid")
		old := ma.StringCast("/ip4/192.0.2.1/tcp/1234")
		fresh := ma.StringCast("/ip6/2001:db8::1/udp/1234/quic-v1")
		peers := []peer.AddrInfo{{ID: id, Addrs: []ma.Multiaddr{name, old}}}
		var calls int
		r := testResolver(t, t.Context(), ps, peers, &testDNS{lookup: func(ctx context.Context, name string) ([]string, error) {
			calls++
			return []string{"dnsaddr=" + fresh.String()}, nil
		}})
		resolve := func() []ma.Multiaddr {
			addrs, err := r.ResolveDNSAddr(t.Context(), id, name, 4, 100)
			require.NoError(t, err)
			synctest.Wait()
			return addrs
		}
		require.Equal(t, []ma.Multiaddr{old}, resolve())
		require.Empty(t, ps.Addrs(id), "only swarm should write to the peerstore")
		time.Sleep(time.Hour - time.Second)
		require.Equal(t, 1, calls, "no periodic refresh")
		require.ElementsMatch(t, []ma.Multiaddr{old, fresh}, resolve())
		require.Equal(t, 1, calls)
		time.Sleep(time.Second)
		// A different IP in the peerstore must not hide the configured one.
		ps.AddAddr(id, ma.StringCast("/ip4/192.0.2.2/tcp/1234"), peerstore.TempAddrTTL)
		require.ElementsMatch(t, []ma.Multiaddr{old, fresh}, resolve())
		require.Equal(t, 2, calls)

		// A later dial may supply only the name after the peerstore IP expires.
		time.Sleep(peerstore.TempAddrTTL)
		require.Empty(t, ps.Addrs(id))
		require.ElementsMatch(t, []ma.Multiaddr{old, fresh}, resolve())
		require.Equal(t, 2, calls)
	})
}

func TestDNSResolverFailedRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ps := pstoremem.NewAddrBook()
		defer ps.Close()
		id := test.RandPeerIDFatal(t)
		name := ma.StringCast("/dnsaddr/seed.invalid")
		old := ma.StringCast("/ip4/192.0.2.1/tcp/6150")
		fresh := ma.StringCast("/ip4/192.0.2.2/tcp/6150")
		var calls int
		r := testResolver(t, t.Context(), ps, nil, &testDNS{lookup: func(ctx context.Context, _ string) ([]string, error) {
			calls++
			switch calls {
			case 1:
				return []string{"dnsaddr=" + old.String()}, nil
			case 2:
				<-ctx.Done()
				return nil, ctx.Err()
			case 3:
				return nil, nil
			default:
				return []string{"dnsaddr=" + fresh.String()}, nil
			}
		}})
		start := time.Now()
		checkAt := func(at time.Duration, want ma.Multiaddr, wantCalls int) {
			t.Helper()
			time.Sleep(time.Until(start.Add(at)))
			got, err := r.ResolveDNSAddr(t.Context(), id, name, 4, 100)
			require.NoError(t, err)
			require.Equal(t, []ma.Multiaddr{want}, got)
			require.Equal(t, at, time.Since(start), "a cached address must not wait for DNS")
			synctest.Wait()
			require.Equal(t, wantCalls, calls)
		}

		const refresh = time.Hour
		const retry = refresh + time.Minute
		checkAt(0, old, 1)
		checkAt(refresh, old, 2)
		checkAt(refresh, old, 2) // another dial during the refresh
		checkAt(refresh+dnsLookupTimeout, old, 2)
		checkAt(retry-time.Second, old, 2)
		checkAt(retry, old, 3) // empty answer
		checkAt(retry+time.Minute, old, 4)
		checkAt(retry+time.Minute, fresh, 4)
	})
}

func TestDNSResolverCachedNames(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ps := pstoremem.NewAddrBook()
		defer ps.Close()
		id := test.RandPeerIDFatal(t)
		name := ma.StringCast("/dnsaddr/seed.invalid")
		configured := ma.StringCast("/ip4/192.0.2.1/tcp/6150")
		peers := []peer.AddrInfo{{ID: id, Addrs: []ma.Multiaddr{name, configured}}}
		v4 := ma.StringCast("/dns4/new.invalid/tcp/6150")
		v6 := ma.StringCast("/dns6/new.invalid/udp/7250/quic-v1")
		r := testResolver(t, t.Context(), ps, peers, &madns.MockResolver{
			TXT: map[string][]string{"_dnsaddr.seed.invalid": {"dnsaddr=" + v4.String(), "dnsaddr=" + v6.String()}},
			IP:  map[string][]net.IPAddr{"new.invalid": {{IP: net.ParseIP("192.0.2.3")}, {IP: net.ParseIP("2001:db8::3")}}},
		})

		got, err := r.ResolveDNSAddr(t.Context(), id, name, 4, 100)
		require.NoError(t, err)
		require.Equal(t, []ma.Multiaddr{configured}, got)
		synctest.Wait()

		ps.AddAddr(id, ma.StringCast("/ip4/192.0.2.2/tcp/6150"), peerstore.TempAddrTTL)
		got, err = r.ResolveDNSAddr(t.Context(), id, name, 4, 100)
		require.NoError(t, err)
		require.ElementsMatch(t, []ma.Multiaddr{configured, v4, v6}, got)

		// Swarm resolves these names in the next stage.
		for _, addr := range []ma.Multiaddr{v4, v6} {
			ips, err := r.ResolveDNSComponent(t.Context(), addr, 100)
			require.NoError(t, err)
			require.Len(t, ips, 1)
			require.True(t, isDialableIP(ips[0]))
		}
	})
}

func TestDNSResolverSharesIPLookup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		r := testResolver(t, t.Context(), nil, nil, &testDNS{lookupIP: func(ctx context.Context, _ string) ([]net.IPAddr, error) {
			if calls.Add(1) > 1 {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			time.Sleep(time.Second)
			return []net.IPAddr{{IP: net.ParseIP("192.0.2.1")}, {IP: net.ParseIP("192.0.2.2")}}, nil
		}})
		tcp := ma.StringCast("/dns4/Host.invalid/tcp/6150")
		quic := ma.StringCast("/dns4/host.invalid./udp/7250/quic-v1")
		var tcpAddrs []ma.Multiaddr
		var tcpErr error
		go func() {
			tcpAddrs, tcpErr = r.ResolveDNSComponent(t.Context(), tcp, 1)
		}()
		synctest.Wait()
		got, err := r.ResolveDNSComponent(t.Context(), quic, 100)
		synctest.Wait()
		require.NoError(t, tcpErr)
		require.Equal(t, []ma.Multiaddr{ma.StringCast("/ip4/192.0.2.1/tcp/6150")}, tcpAddrs)
		require.NoError(t, err)
		require.Equal(t, []ma.Multiaddr{
			ma.StringCast("/ip4/192.0.2.1/udp/7250/quic-v1"),
			ma.StringCast("/ip4/192.0.2.2/udp/7250/quic-v1"),
		}, got)
		require.EqualValues(t, 1, calls.Load())

		// A failed refresh must leave both IPs available to the next dial.
		time.Sleep(time.Hour)
		_, err = r.ResolveDNSComponent(t.Context(), quic, 1)
		require.NoError(t, err)
		time.Sleep(dnsLookupTimeout)
		got, err = r.ResolveDNSComponent(t.Context(), tcp, 100)
		require.NoError(t, err)
		require.Equal(t, []ma.Multiaddr{
			ma.StringCast("/ip4/192.0.2.1/tcp/6150"),
			ma.StringCast("/ip4/192.0.2.2/tcp/6150"),
		}, got)
		require.EqualValues(t, 2, calls.Load())
	})
}

func TestDNSResolverSharesLookup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ps := pstoremem.NewAddrBook()
		defer ps.Close()
		id := test.RandPeerIDFatal(t)
		name := ma.StringCast("/dnsaddr/seed.invalid")
		ip := ma.StringCast("/ip4/192.0.2.1/tcp/1234")
		peers := []peer.AddrInfo{{ID: id, Addrs: []ma.Multiaddr{name}}}
		release := make(chan struct{})
		var calls atomic.Int32
		r := testResolver(t, t.Context(), ps, peers, &testDNS{lookup: func(ctx context.Context, name string) ([]string, error) {
			calls.Add(1)
			select {
			case <-release:
				return []string{"dnsaddr=" + ip.String()}, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		canceled := make(chan error, 1)
		go func() {
			_, err := r.ResolveDNSAddr(ctx, id, name, 4, 100)
			canceled <- err
		}()
		synctest.Wait()
		result := make(chan []ma.Multiaddr, 1)
		go func() {
			addrs, _ := r.ResolveDNSAddr(t.Context(), id, name, 4, 100)
			result <- addrs
		}()
		synctest.Wait()
		cancel()
		require.ErrorIs(t, <-canceled, context.Canceled)

		// Swarm can dial the IP directly. Don't wait or return it a second time.
		ps.AddAddr(id, ip, peerstore.TempAddrTTL)
		got, err := r.ResolveDNSAddr(t.Context(), id, name, 4, 100)
		require.NoError(t, err)
		require.Empty(t, got)
		close(release)
		require.Equal(t, []ma.Multiaddr{ip}, <-result)
		require.EqualValues(t, 1, calls.Load())
	})
}

func TestDNSResolverRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ps := pstoremem.NewAddrBook()
		defer ps.Close()
		id := test.RandPeerIDFatal(t)
		name := ma.StringCast("/dnsaddr/seed.invalid")
		var calls int
		r := testResolver(t, t.Context(), ps, nil, &testDNS{lookup: func(ctx context.Context, name string) ([]string, error) {
			calls++
			<-ctx.Done()
			return nil, ctx.Err()
		}})
		resolve := func() {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			_, err := r.ResolveDNSAddr(ctx, id, name, 4, 100)
			require.ErrorIs(t, err, context.DeadlineExceeded)
		}
		start := time.Now()
		resolve()
		resolve()
		require.Equal(t, 3*time.Second, time.Since(start))
		require.Equal(t, 1, calls)
		time.Sleep(2 * time.Second)
		resolve()
		require.Equal(t, 2, calls)
	})
}

func TestDNSResolverPeerNames(t *testing.T) {
	ps := pstoremem.NewAddrBook()
	defer ps.Close()
	a, b := test.RandPeerIDFatal(t), test.RandPeerIDFatal(t)
	seed := ma.StringCast("/dnsaddr/seed.invalid")
	peers := []peer.AddrInfo{{ID: a, Addrs: []ma.Multiaddr{seed}}}
	tcp := ma.StringCast("/ip4/192.0.2.1/tcp/6150/p2p/" + a.String())
	quic := ma.StringCast("/ip4/192.0.2.1/udp/6150/quic-v1/p2p/" + a.String())
	other := ma.StringCast("/ip4/192.0.2.2/tcp/6150/p2p/" + b.String())
	r := testResolver(t, t.Context(), ps, peers, &madns.MockResolver{TXT: map[string][]string{
		"_dnsaddr.seed.invalid":   {"dnsaddr=/dnsaddr/nested.invalid"},
		"_dnsaddr.nested.invalid": {"dnsaddr=" + tcp.String(), "dnsaddr=" + quic.String(), "dnsaddr=" + other.String()},
		"_dnsaddr.custom.invalid": {"dnsaddr=" + quic.String()},
	}})
	// Neither a relay address nor plain UDP is a direct dial candidate.
	ps.AddAddrs(a, []ma.Multiaddr{
		ma.StringCast("/ip4/192.0.2.3/udp/1234"),
		ma.StringCast(other.String() + "/p2p-circuit"),
	}, peerstore.TempAddrTTL)

	resolve := func(id peer.ID, addr ma.Multiaddr, depth, limit int) []ma.Multiaddr {
		t.Helper()
		got, err := r.ResolveDNSAddr(t.Context(), id, addr, depth, limit)
		require.NoError(t, err)
		return got
	}
	require.Empty(t, resolve(a, seed, 4, 0))
	require.Equal(t, []ma.Multiaddr{seed}, resolve(a, seed, 0, 10))
	// A small output budget on the first dial must not truncate future dials.
	require.Len(t, resolve(a, seed, 4, 1), 1)
	require.ElementsMatch(t, []ma.Multiaddr{tcp, quic}, resolve(a, seed, 4, 10))
	require.Equal(t, []ma.Multiaddr{other}, resolve(b, seed, 4, 10))
	// A suffix selects only matching TXT records, even after a broader lookup.
	nested := ma.StringCast("/dnsaddr/nested.invalid")
	require.Len(t, resolve(a, nested, 4, 10), 2)
	require.Equal(t, []ma.Multiaddr{tcp}, resolve(a, nested.Encapsulate(tcp[1:]), 4, 10))
	require.Equal(t, []ma.Multiaddr{nested}, resolve(a, seed, 1, 10))

	// A name learned from another peer gets the same fast path.
	ps.AddAddr(a, ma.StringCast("/ip4/192.0.2.4/tcp/6150"), peerstore.TempAddrTTL)
	require.Empty(t, resolve(a, ma.StringCast("/dnsaddr/custom.invalid"), 4, 10))
}

func TestDNSResolverCacheLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ps := pstoremem.NewAddrBook()
		defer ps.Close()
		id := test.RandPeerIDFatal(t)
		var calls int
		r := testResolver(t, t.Context(), ps, nil, &testDNS{
			lookup: func(context.Context, string) ([]string, error) {
				calls++
				return []string{"dnsaddr=/ip4/192.0.2.1/tcp/6150"}, nil
			},
			lookupIP: func(context.Context, string) ([]net.IPAddr, error) {
				calls++
				return []net.IPAddr{{IP: net.ParseIP("192.0.2.1")}}, nil
			},
		})
		resolve := func(i int) {
			t.Helper()
			addr := ma.StringCast("/dnsaddr/peer" + strconv.Itoa(i) + ".invalid")
			got, err := r.ResolveDNSAddr(t.Context(), id, addr, 4, 100)
			require.NoError(t, err)
			require.Len(t, got, 1)
			time.Sleep(time.Millisecond)
		}
		for i := range maxDNSLookups {
			resolve(i)
		}
		// An A lookup uses the same capacity as the TXT lookups.
		got, err := r.ResolveDNSComponent(t.Context(), ma.StringCast("/dns4/peer0.invalid/tcp/6150"), 100)
		require.NoError(t, err)
		require.Len(t, got, 1)
		resolve(1)
		require.Equal(t, maxDNSLookups+1, calls, "the second name is still cached")
		resolve(0)
		require.Equal(t, maxDNSLookups+2, calls, "the oldest name needs a fresh lookup")
	})
}
