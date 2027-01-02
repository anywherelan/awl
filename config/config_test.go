package config

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/p2p/host/eventbus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anywherelan/awl/vpn"
)

func TestConfig_GetBootstrapPeers(t *testing.T) {
	cfg := &Config{}
	bootstrapPeers := cfg.GetBootstrapPeers()
	if len(bootstrapPeers) != 4 {
		t.Fatal()
	}
}

func TestConfigSave(t *testing.T) {
	conf, path := newTestConfig(t)

	conf.Lock()
	conf.P2pNode.Name = "first"
	conf.Unlock()
	conf.Save()

	requireSaved(t, path, func(c *Config) bool {
		return c.P2pNode.Name == "first"
	})

	conf.Lock()
	conf.P2pNode.Name = "b"
	conf.Unlock()
	conf.Save()

	requireSaved(t, path, func(c *Config) bool {
		return c.P2pNode.Name == "b"
	})

	// make sure the staging file the atomic write goes through does not survive into the data dir.
	entries, err := os.ReadDir(conf.dataDir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.Equal(t, AppConfigFilename, entries[0].Name())

	// check permission. Windows has no unix modes: os.Stat reports 0666 for any
	// writable file and 0444 for a read-only one, and Chmod only toggles the
	// read-only attribute, so there is nothing to assert there.
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(filesPerm), info.Mode().Perm())
	}
}

func TestConfigSaveThenLoad(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(AppDataDirEnvKey, dir)

	conf := &Config{dataDir: dir}
	setDefaults(conf, eventbus.NewBus(), runtime.GOOS)
	conf.startWriter()
	conf.P2pNode.Name = "saved-node"
	conf.KnownPeers["peer-1"] = KnownPeer{PeerID: "peer-1", Alias: "alias-1"}
	conf.Save()
	conf.Close()

	loaded, err := LoadConfigReadOnly(AppTypeAwl)
	require.NoError(t, err)
	assert.Equal(t, "saved-node", loaded.P2pNode.Name)
	assert.Equal(t, "alias-1", loaded.KnownPeers["peer-1"].Alias)
}

// TestConfigSaveCoalesces checks the property the capacity-one trigger buys:
// a burst of saves neither blocks the caller nor turns into a write each, and
// what lands on disk is the newest state rather than whichever snapshot won.
func TestConfigSaveCoalesces(t *testing.T) {
	conf, path := newTestConfig(t)

	started := time.Now()
	for i := range 200 {
		conf.Lock()
		conf.P2pNode.Name = fmt.Sprintf("node-%d", i)
		conf.Unlock()
		conf.Save()
	}
	elapsed := time.Since(started)

	// A synchronous write is ~7ms, so 200 of them could not fit in this budget.
	assert.Less(t, elapsed, 500*time.Millisecond, "Save appears to block on the write")

	conf.RLock()
	finalName := conf.P2pNode.Name
	conf.RUnlock()
	requireSaved(t, path, func(c *Config) bool { return c.P2pNode.Name == finalName })
}

func TestConfigCloseFlushesPendingSave(t *testing.T) {
	dir := t.TempDir()
	conf := &Config{dataDir: dir}
	setDefaults(conf, eventbus.NewBus(), runtime.GOOS)
	conf.startWriter()

	conf.Lock()
	conf.P2pNode.Name = "written-on-close"
	conf.Unlock()

	conf.Close()

	// No Eventually: Close must not return before the flush is on disk.
	data, err := os.ReadFile(filepath.Join(dir, AppConfigFilename))
	require.NoError(t, err)
	parsed := &Config{}
	require.NoError(t, json.Unmarshal(data, parsed))
	assert.Equal(t, "written-on-close", parsed.P2pNode.Name)

	// check idempotent
	assert.NotPanics(t, conf.Close, "Close must tolerate being called twice")
}

// TestConfigReadOnlyDoesNotWrite pins the point of the read-only constructors:
// no writer goroutine, so nothing reaches disk and there is nothing to close.
func TestConfigReadOnlyDoesNotWrite(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(AppDataDirEnvKey, dir)

	conf := NewConfigReadOnly(AppTypeAwl)
	require.Nil(t, conf.saveTrigger)
	require.Nil(t, conf.emitter, "a read-only config must not hold an emitter")
	require.Nil(t, conf.nodeNameEmitter, "a read-only config must not hold an emitter")
	assert.NotPanics(t, func() { conf.SetNodeName("renamed") })

	// Save is a no-op rather than a panic: it DPanics, which aborts in dev mode
	// to surface the misuse but only logs otherwise.
	assert.NotPanics(t, conf.Save)
	assert.NotPanics(t, conf.Close, "Close on a read-only config must be a no-op")

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Empty(t, entries)
}

// TestLoadConfigCorrupted covers the fallback path: callers replace an
// unloadable config with a fresh one and overwrite the file, so the original
// bytes must be preserved first or the node's identity is lost for good.
func TestLoadConfigCorrupted(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(AppDataDirEnvKey, dir)
	configPath := filepath.Join(dir, AppConfigFilename)

	// Truncated JSON, the shape an interrupted non-atomic write produces.
	corrupted := []byte(`{"p2pNode": {"name": "my-node", "identi`)
	require.NoError(t, os.WriteFile(configPath, corrupted, filesPerm))

	_, err := LoadConfigReadOnly(AppTypeAwl)
	require.Error(t, err)

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)

	var backups []string
	for _, entry := range entries {
		if entry.Name() != AppConfigFilename {
			backups = append(backups, entry.Name())
		}
	}
	require.Len(t, backups, 1, "expected exactly one backup, got %v", entries)

	data, err := os.ReadFile(filepath.Join(dir, backups[0]))
	require.NoError(t, err)
	assert.Equal(t, corrupted, data)
}

func TestLoadConfigMissing(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(AppDataDirEnvKey, dir)

	_, err := LoadConfigReadOnly(AppTypeAwl)
	require.ErrorIs(t, err, os.ErrNotExist)

	// A first run is not corruption: nothing should be backed up.
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Empty(t, entries)
}

func TestKnownPeer_ReconnectEagerly(t *testing.T) {
	now := time.Now()
	recently := now.Add(-time.Hour)
	tests := []struct {
		name string
		peer KnownPeer
		want bool
	}{
		{name: "added recently, has not confirmed us", peer: KnownPeer{CreatedAt: recently}, want: true},
		{name: "confirmed", peer: KnownPeer{CreatedAt: recently, Confirmed: true}, want: false},
		{name: "declined", peer: KnownPeer{CreatedAt: recently, Declined: true}, want: false},
		{name: "added long ago", peer: KnownPeer{CreatedAt: now.Add(-eagerRetryWindow - time.Minute)}, want: false},
		{name: "from a config that had no CreatedAt yet", peer: KnownPeer{}, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.peer.ReconnectEagerly(now))
		})
	}
}

func TestDNSNamesMapping(t *testing.T) {
	conf := &Config{
		KnownPeers: map[string]KnownPeer{
			testPeerID:  {PeerID: testPeerID, DomainName: "one", IPAddr: "10.66.0.2"},
			testPeerID2: {PeerID: testPeerID2, IPAddr: "10.66.0.3"},
			testPeerID3: {PeerID: testPeerID3, DomainName: "invalid", IPAddr: "fd00:66::4"},
		},
	}

	assert.Equal(t, map[string]netip.Addr{
		AdminHttpServerDomainName: netip.MustParseAddr(AdminHttpServerIP),
		testPeerID:                netip.MustParseAddr("10.66.0.2"),
		"one":                     netip.MustParseAddr("10.66.0.2"),
		testPeerID2:               netip.MustParseAddr("10.66.0.3"),
	}, conf.DNSNamesMapping(), "a peer without a valid IPv4 address is left out")
}

func TestDNSNamesMappingV6(t *testing.T) {
	conf := &Config{
		VPNConfig: VPNConfig{IPNetV6: "fd00:66::1/48"},
		KnownPeers: map[string]KnownPeer{
			testPeerID:  {PeerID: testPeerID, DomainName: "one", RemoteIPv6Enabled: true, IPAddrV6: "FD00:66::5"},
			testPeerID2: {PeerID: testPeerID2, DomainName: "two", RemoteIPv6Enabled: false, IPAddrV6: "fd00:66::6"},
		},
	}

	assert.Equal(t, map[string]netip.Addr{
		testPeerID: netip.MustParseAddr("fd00:66::5"),
		"one":      netip.MustParseAddr("fd00:66::5"),
	}, conf.DNSNamesMappingV6())
}

// TestDNSNamesMappingOwnNames: our own address is served by our peer ID and
// our normalized name. A reserved name is skipped, and a peer with the same
// domain name keeps it, also where it has no address.
func TestDNSNamesMappingOwnNames(t *testing.T) {
	ownIP := netip.MustParseAddr("10.66.0.1")
	ownIPv6 := netip.MustParseAddr("fd00:66::1")
	newConf := func(name string, peers ...KnownPeer) *Config {
		conf := &Config{
			P2pNode:    P2pNodeConfig{PeerID: testPeerID, Name: name},
			VPNConfig:  VPNConfig{IPNet: "10.66.0.1/16", IPNetV6: "fd00:66::1/48"},
			KnownPeers: make(map[string]KnownPeer),
		}
		for _, kPeer := range peers {
			conf.KnownPeers[kPeer.PeerID] = kPeer
		}
		return conf
	}

	conf := newConf("My Laptop", KnownPeer{PeerID: testPeerID2, DomainName: "nas", IPAddr: "10.66.0.3"})
	assert.Equal(t, map[string]netip.Addr{
		AdminHttpServerDomainName: netip.MustParseAddr(AdminHttpServerIP),
		testPeerID:                ownIP,
		"my_laptop":               ownIP,
		testPeerID2:               netip.MustParseAddr("10.66.0.3"),
		"nas":                     netip.MustParseAddr("10.66.0.3"),
	}, conf.DNSNamesMapping())
	assert.Equal(t, map[string]netip.Addr{
		testPeerID:  ownIPv6,
		"my_laptop": ownIPv6,
	}, conf.DNSNamesMappingV6())

	conf = newConf("NAS", KnownPeer{PeerID: testPeerID2, DomainName: "nas", IPAddr: "10.66.0.3"})
	assert.Equal(t, netip.MustParseAddr("10.66.0.3"), conf.DNSNamesMapping()["nas"], "a peer keeps its domain name")
	assert.NotContains(t, conf.DNSNamesMappingV6(), "nas", "a peer without IPv6 keeps its domain name too")
	assert.Equal(t, ownIPv6, conf.DNSNamesMappingV6()[testPeerID])

	conf = newConf("Admin")
	assert.Equal(t, netip.MustParseAddr(AdminHttpServerIP), conf.DNSNamesMapping()[AdminHttpServerDomainName])
	assert.NotContains(t, conf.DNSNamesMappingV6(), AdminHttpServerDomainName, "a reserved name is not ours")

	conf = newConf(" ")
	assert.Equal(t, map[string]netip.Addr{testPeerID: ownIPv6}, conf.DNSNamesMappingV6(), "no name, only the peer ID")

	conf = newConf("laptop")
	conf.VPNConfig.IPNetV6 = ""
	assert.Equal(t, ownIP, conf.DNSNamesMapping()["laptop"])
	assert.Empty(t, conf.DNSNamesMappingV6(), "IPv6 is off")
}

// TestSetDefaultsFixesDomainNames: loading a config gives every peer a
// normalized domain name that no other peer has as a domain name or a peer ID,
// and that is not reserved, as our own peer ID is. Of two peers with one name,
// the one added first keeps it.
func TestSetDefaultsFixesDomainNames(t *testing.T) {
	added := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	peers := []KnownPeer{
		{PeerID: "peer-nas", DomainName: "nas", CreatedAt: added},
		{PeerID: "peer-nas-upper", DomainName: "NAS", CreatedAt: added.Add(time.Hour)},
		{PeerID: "peer-no-domain", Name: "Ноутбук", CreatedAt: added},
		{PeerID: "peer-admin", DomainName: "admin", CreatedAt: added},
		{PeerID: "peer-invalid", DomainName: "laptop!", CreatedAt: added},
		{PeerID: "peer-compound", DomainName: "laptop.home", CreatedAt: added},
		{PeerID: "peer-compound-dup", DomainName: "Laptop.Home", CreatedAt: added.Add(time.Hour)},
		{PeerID: "peer-other-id", DomainName: "peer-nas", CreatedAt: added},
		{PeerID: "peer-own-id", DomainName: "own-id", CreatedAt: added},
	}
	conf := &Config{
		dataDir:    t.TempDir(),
		P2pNode:    P2pNodeConfig{PeerID: "Own-ID"},
		KnownPeers: make(map[string]KnownPeer),
	}
	for _, kPeer := range peers {
		conf.KnownPeers[kPeer.PeerID] = kPeer
	}
	setDefaults(conf, nil, runtime.GOOS)

	got := make(map[string]string, len(peers))
	for id, kPeer := range conf.KnownPeers {
		got[id] = kPeer.DomainName
	}
	assert.Equal(t, map[string]string{
		"peer-nas":          "nas",
		"peer-nas-upper":    "nas_0",
		"peer-no-domain":    "ноутбук",
		"peer-admin":        "admin_0",
		"peer-invalid":      "laptop",
		"peer-compound":     "laptop.home",
		"peer-compound-dup": "laptop_0.home",
		"peer-other-id":     "peer-nas_0",
		"peer-own-id":       "own-id_0",
	}, got)
}

func TestSetDefaultsUpdateCheckInterval(t *testing.T) {
	for _, tc := range []struct {
		saved, want string
	}{
		{saved: "", want: "48h"},
		{saved: "24h", want: "48h"},
		{saved: "8h", want: "48h"},
		{saved: "12h", want: "12h"},
	} {
		conf := &Config{dataDir: t.TempDir()}
		conf.Update.TrayAutoCheckInterval = tc.saved
		setDefaults(conf, nil, runtime.GOOS)
		assert.Equal(t, tc.want, conf.Update.TrayAutoCheckInterval, "saved %q", tc.saved)
	}
}

func TestUniqDomainName(t *testing.T) {
	conf := &Config{
		P2pNode: P2pNodeConfig{PeerID: "Own-ID"},
		KnownPeers: map[string]KnownPeer{
			"peer-nas":      {PeerID: "peer-nas", DomainName: "nas"},
			"peer-laptop":   {PeerID: "peer-laptop", DomainName: "laptop.home"},
			"Peer-Upper-ID": {PeerID: "Peer-Upper-ID", DomainName: "upper"},
		},
	}

	assert.True(t, conf.IsUniqDomainNameUnlocked("peer-nas", "nas"), "its own name")
	assert.True(t, conf.IsUniqDomainNameUnlocked("peer-new", "laptop"))
	assert.False(t, conf.IsUniqDomainNameUnlocked("peer-new", "nas"))
	assert.False(t, conf.IsUniqDomainNameUnlocked("peer-new", "laptop.home"))
	assert.False(t, conf.IsUniqDomainNameUnlocked("peer-new", "peer-upper-id"), "a peer ID, served as a name")
	assert.False(t, conf.IsUniqDomainNameUnlocked("peer-new", "own-id"), "our own peer ID")
	assert.False(t, conf.IsUniqDomainNameUnlocked("peer-new", AdminHttpServerDomainName))

	assert.Equal(t, "nas_0", conf.GenUniqDomainNameUnlocked("peer-new", "NAS"))
	assert.Equal(t, "laptop_0.home", conf.GenUniqDomainNameUnlocked("peer-new", "Laptop.Home"))
	assert.Equal(t, "peer-upper-id_0", conf.GenUniqDomainNameUnlocked("peer-new", "Peer-Upper-ID"))
	assert.Equal(t, "own-id_0", conf.GenUniqDomainNameUnlocked("peer-new", "Own-ID"))
	assert.Equal(t, "admin_0", conf.GenUniqDomainNameUnlocked("peer-new", "Admin"))
	assert.Equal(t, "ноутбук", conf.GenUniqDomainNameUnlocked("peer-new", "Ноутбук"))
}

func newTestConfig(t *testing.T) (*Config, string) {
	t.Helper()

	dir := t.TempDir()
	conf := &Config{dataDir: dir}
	setDefaults(conf, eventbus.NewBus(), runtime.GOOS)
	conf.startWriter()
	t.Cleanup(conf.Close)

	return conf, filepath.Join(dir, AppConfigFilename)
}

// requireSaved waits for the writer goroutine to put a config on disk that
// satisfies check. Saving is asynchronous, so tests cannot read the file
// straight after Save.
func requireSaved(t *testing.T, path string, check func(*Config) bool) {
	t.Helper()

	var last []byte
	require.Eventually(t, func() bool {
		data, err := os.ReadFile(path)
		if err != nil {
			return false
		}
		last = data
		parsed := &Config{}
		if err := json.Unmarshal(data, parsed); err != nil {
			return false
		}
		return check(parsed)
	}, 3*time.Second, 10*time.Millisecond, "config on disk never matched; last read: %s", last)
}

func TestSetDefaultsDHTMode(t *testing.T) {
	for _, tc := range []struct {
		name     string
		goos     string
		version  string
		saved    string
		want     string
		validErr bool
	}{
		{name: "new Android config", goos: "android", want: "client"},
		{name: "old Android config", goos: "android", version: "v0.20.0", want: "client"},
		{name: "new desktop config", goos: "linux", want: "auto"},
		{name: "old desktop config", goos: "linux", version: "v0.20.0", want: "auto"},
		{name: "explicit auto on Android", goos: "android", version: "v0.20.0", saved: "auto", want: "auto"},
		{name: "explicit client on desktop", goos: "linux", version: "v0.20.0", saved: "client", want: "client"},
		{name: "unknown mode", goos: "linux", version: "v0.20.0", saved: "unknown", want: "unknown", validErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conf := &Config{dataDir: t.TempDir(), Version: tc.version}
			conf.P2pNode.DHTMode = tc.saved
			setDefaults(conf, nil, tc.goos)
			assert.Equal(t, tc.want, conf.P2pNode.DHTMode)
			if tc.validErr {
				assert.ErrorContains(t, conf.ValidateForStartup(), "p2pNode.dhtMode")
			} else {
				assert.NoError(t, conf.ValidateForStartup())
			}
		})
	}
}

func TestSetDefaultsVPNMTU(t *testing.T) {
	for _, tc := range []struct {
		name string
		// version of the loaded config, empty for a new one
		version  string
		saved    int
		want     int
		validErr bool
	}{
		{name: "new config uses default", saved: 0, want: vpn.DefaultInterfaceMTU},
		{name: "loaded config without the field keeps the old MTU", version: "v0.20.0", saved: 0, want: vpn.MaxInterfaceMTU},
		{name: "min", version: "v0.20.0", saved: vpn.MinInterfaceMTU, want: vpn.MinInterfaceMTU},
		{name: "typical ethernet", version: "v0.20.0", saved: 1500, want: 1500},
		{name: "max", version: "v0.20.0", saved: vpn.MaxInterfaceMTU, want: vpn.MaxInterfaceMTU},
		{name: "below min", version: "v0.20.0", saved: vpn.MinInterfaceMTU - 1, want: vpn.MinInterfaceMTU - 1, validErr: true},
		{name: "negative", version: "v0.20.0", saved: -1, want: -1, validErr: true},
		{name: "above max", version: "v0.20.0", saved: vpn.MaxInterfaceMTU + 1, want: vpn.MaxInterfaceMTU + 1, validErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conf := &Config{dataDir: t.TempDir(), Version: tc.version}
			conf.VPNConfig.MTU = tc.saved
			setDefaults(conf, nil, runtime.GOOS)
			assert.Equal(t, tc.want, conf.VPNConfig.MTU)
			if tc.validErr {
				assert.ErrorContains(t, conf.ValidateForStartup(), "vpn.mtu")
			} else {
				assert.NoError(t, conf.ValidateForStartup())
			}
		})
	}
}
