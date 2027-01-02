package config

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ipfs/go-log/v2"
	"github.com/moby/sys/atomicwriter"
	"github.com/multiformats/go-multiaddr"

	"github.com/libp2p/go-libp2p/p2p/host/eventbus"

	"github.com/anywherelan/awl/awldns"
	"github.com/anywherelan/awl/awlevent"
	"github.com/anywherelan/awl/vpn"
)

const (
	filesPerm = 0600
	dirsPerm  = 0700
)

const goosAndroid = "android"

// TODO: move to Config struct?
var logger = log.Logger("awl/config")

var DefaultBootstrapPeers []multiaddr.Multiaddr

func init() {
	for _, s := range []string{
		"/dnsaddr/rus-2.bootstrap.anywherelan.com/p2p/12D3KooWGRjpNYgFssihdgTDnr5rdhdh9ruMTbeT41h1fXfGmatZ",
		"/dnsaddr/ita-1.bootstrap.anywherelan.com/p2p/12D3KooWRXyTH7ZxerZRu6UtYQx62uCmYeZ244SsLQZbjuxX7RrL",
		"/dnsaddr/cze-1.bootstrap.anywherelan.com/p2p/12D3KooWJDDYCWbLYyCLTH16TFBZoxyDYD1Ypth2rtyznXYpnpza",
		"/dnsaddr/can-1.bootstrap.anywherelan.com/p2p/12D3KooWQeAvoyVnRm6T5XzWpKD8AzM1buzBL6o95iCodCZVQAsV",

		// copy of cze-1 in case dns does not work
		"/ip4/80.211.201.49/tcp/6150/p2p/12D3KooWJDDYCWbLYyCLTH16TFBZoxyDYD1Ypth2rtyznXYpnpza",
		"/ip4/80.211.201.49/udp/6150/quic-v1/p2p/12D3KooWJDDYCWbLYyCLTH16TFBZoxyDYD1Ypth2rtyznXYpnpza",
		// copy of can-1 in case dns does not work
		"/ip4/167.114.152.120/tcp/6150/p2p/12D3KooWQeAvoyVnRm6T5XzWpKD8AzM1buzBL6o95iCodCZVQAsV",
		"/ip4/167.114.152.120/udp/6150/quic-v1/p2p/12D3KooWQeAvoyVnRm6T5XzWpKD8AzM1buzBL6o95iCodCZVQAsV",
		"/ip6/2607:5300:201:3100::6b5f/tcp/7250/p2p/12D3KooWQeAvoyVnRm6T5XzWpKD8AzM1buzBL6o95iCodCZVQAsV",
		"/ip6/2607:5300:201:3100::6b5f/udp/7250/quic-v1/p2p/12D3KooWQeAvoyVnRm6T5XzWpKD8AzM1buzBL6o95iCodCZVQAsV",
		// copy of rus-2 in case dns does not work
		"/ip4/193.124.131.112/tcp/6150/p2p/12D3KooWGRjpNYgFssihdgTDnr5rdhdh9ruMTbeT41h1fXfGmatZ",
		"/ip4/193.124.131.112/udp/6150/quic-v1/p2p/12D3KooWGRjpNYgFssihdgTDnr5rdhdh9ruMTbeT41h1fXfGmatZ",
	} {
		ma, err := multiaddr.NewMultiaddr(s)
		if err != nil {
			logger.DPanicf("parse multiaddr: %v", err)
			continue
		}
		DefaultBootstrapPeers = append(DefaultBootstrapPeers, ma)
	}
}

func CalcAppDataDir() string {
	if envDir := os.Getenv(AppDataDirEnvKey); envDir != "" {
		err := os.MkdirAll(envDir, dirsPerm) //nolint:gosec
		if err != nil {
			logger.Errorf("could not create data directory from env: %v", err)
		}
		ChownFileIfNeeded(envDir)
		return envDir
	}

	var executableDir string
	ex, err := os.Executable()
	if err != nil {
		logger.Errorf("find executable path: %v", err)
	} else {
		executableDir = filepath.Dir(ex)
	}
	if executableDir != "" {
		configPath := filepath.Join(executableDir, AppConfigFilename)
		if _, err := os.Stat(configPath); err == nil {
			return executableDir
		}
	}

	userConfigDir, err := os.UserConfigDir()
	if err != nil {
		logger.Warnf("could not get user config directory: %v", err)
		return ""
	}
	userDataDir := filepath.Join(userConfigDir, AppDataDirectory)
	err = os.MkdirAll(userDataDir, dirsPerm)
	if err != nil {
		logger.Warnf("could not create data directory in user dir: %v", err)
		return ""
	}
	ChownFileIfNeeded(userDataDir)

	return userDataDir
}

// NewConfig returns a config with defaults applied. The caller must call Close.
// Use NewConfigReadOnly when the config is only going to be read.
func NewConfig(appType AppType, bus awlevent.Bus) *Config {
	conf := &Config{appType: appType}
	setDefaults(conf, bus, runtime.GOOS)
	conf.startWriter()
	return conf
}

// NewConfigReadOnly returns a defaults-only config for inspection.
// Save on it is a no-op that DPanics in dev mode.
func NewConfigReadOnly(appType AppType) *Config {
	conf := &Config{appType: appType}
	setDefaults(conf, nil, runtime.GOOS)
	return conf
}

// LoadConfig reads the config from disk. The caller must call Close.
// Use LoadConfigReadOnly when the config is only going to be read.
// A missing file is reported as fs.ErrNotExist, which callers use to tell an
// ordinary first run apart from a real failure.
func LoadConfig(appType AppType, bus awlevent.Bus) (*Config, error) {
	conf, err := loadConfig(appType, bus)
	if err != nil {
		return nil, err
	}
	conf.startWriter()
	if conf.saveAfterLoad {
		conf.Save()
	}
	return conf, nil
}

// LoadConfigReadOnly reads the config from disk for inspection.
// Save on it is a no-op that DPanics in dev mode.
func LoadConfigReadOnly(appType AppType) (*Config, error) {
	return loadConfig(appType, nil)
}

func loadConfig(appType AppType, bus awlevent.Bus) (*Config, error) {
	dataDir := CalcAppDataDir()
	configPath := filepath.Join(dataDir, AppConfigFilename)
	data, err := os.ReadFile(configPath)
	if err != nil {
		// Includes the ordinary first-run case (no config yet). Callers tell
		// it apart from a real failure with errors.Is(err, fs.ErrNotExist).
		return nil, err
	}
	// TODO: config migration
	conf := &Config{appType: appType}
	err = json.Unmarshal(data, conf)
	if err != nil {
		// The file exists but does not parse. Callers fall back to a default
		// config, which will overwrite this file with a new identity, so
		// preserve the bytes first — see backupCorruptedFile.
		backupPath, backupErr := backupCorruptedFile(configPath, data)
		if backupErr != nil {
			logger.Errorf("config '%s' is corrupted and could not be backed up: %v (parse error: %v)",
				configPath, backupErr, err)
		} else {
			logger.Errorf("config '%s' is corrupted, a copy was saved to '%s': %v", configPath, backupPath, err)
		}
		return nil, err
	}
	conf.dataDir = dataDir
	setDefaults(conf, bus, runtime.GOOS)
	return conf, nil
}

// backupCorruptedFile saves data (the unparseable contents just read from
// path) next to it under a timestamped name, and returns that name.
func backupCorruptedFile(path string, data []byte) (string, error) {
	backupPath := fmt.Sprintf("%s.corrupt-%s", path, time.Now().UTC().Format("20060102-150405"))
	if err := writeFileAtomic(backupPath, data); err != nil {
		return "", err
	}
	return backupPath, nil
}

func ImportConfig(data []byte, directory string) error {
	conf := new(Config)
	err := json.Unmarshal(data, conf)
	if err != nil {
		return fmt.Errorf("invalid format: %v", err)
	}
	if settings := conf.VPNConfig.SplitTunneling; settings != nil {
		if err := settings.validate(); err != nil {
			return err
		}
	}

	path := filepath.Join(directory, AppConfigFilename)
	err = writeFileAtomic(path, data)
	if err != nil {
		return fmt.Errorf("save file: %v", err)
	}

	logger.Infof("Imported new config to '%s'", path)
	return nil
}

// setDefaults fills in unset fields and wires up the event emitter. A nil bus
// marks a read-only config, which is left without one; see NewConfigReadOnly.
//
//nolint:gocyclo
func setDefaults(conf *Config, bus awlevent.Bus, goos string) {
	isEmptyConfig := conf.Version == ""

	conf.Version = Version

	// P2pNode
	if conf.P2pNode.ListenAddresses == nil {
		conf.P2pNode.ListenAddresses = make([]string, 0)
	}
	if conf.P2pNode.BootstrapPeers == nil {
		conf.P2pNode.BootstrapPeers = make([]string, 0)
	}
	if conf.P2pNode.DHTMode == "" {
		if goos == goosAndroid {
			conf.P2pNode.DHTMode = DHTModeClient
		} else {
			conf.P2pNode.DHTMode = DHTModeAuto
		}
	}
	if conf.P2pNode.ReconnectionIntervalSec == 0 {
		conf.P2pNode.ReconnectionIntervalSec = 20
	}
	if conf.P2pNode.ParallelSendingStreamsCount == 0 {
		conf.P2pNode.ParallelSendingStreamsCount = 1
	}

	// Other
	if conf.LoggerLevel == "" {
		conf.LoggerLevel = "info"
	}
	if conf.HttpListenAddress == "" {
		conf.HttpListenAddress = "127.0.0.1:" + strconv.Itoa(DefaultHTTPPort)
	}
	if isEmptyConfig && conf.appType == AppTypeAwlTray {
		conf.HttpListenOnAdminHost = true
	}

	if conf.VPNConfig.SplitTunneling == nil {
		conf.VPNConfig.SplitTunneling = &SplitTunnelingConfig{Mode: "off"}
	}
	conf.VPNConfig.SplitTunneling.normalizeApps()
	if conf.VPNConfig.IPNet == "" {
		conf.VPNConfig.IPNet = DefaultVPNNetworkSubnet
	}
	// An invalid vpn.ipNet is kept as is for ValidateForStartup to report.
	conf.migrateLegacyIPNetUnlocked()

	// The IPv6 overlay is opt-in: it stays off until vpn.ipNetV6 is set by hand, see DefaultVPNNetworkSubnet6.
	// TODO: enable IPv6 for isEmptyConfig once Windows, macOS, Android support is landed
	// Without an identity yet, our addresses are derived in SetIdentity.
	conf.deriveOwnAddrsUnlocked()
	// Reserved, so that a peer cannot be given it. Computed once here, fixed
	// for the session, recomputed on every load.
	conf.netstackDNSIP = conf.computeNetstackDNSIP()

	// An invalid vpn.mtu is kept as is for ValidateForStartup to report.
	if conf.VPNConfig.MTU == 0 {
		if isEmptyConfig {
			conf.VPNConfig.MTU = vpn.DefaultInterfaceMTU
		} else {
			// Previous default MTU
			conf.VPNConfig.MTU = vpn.MaxInterfaceMTU
			conf.saveAfterLoad = true
		}
	}
	if conf.VPNConfig.InterfaceName == "" {
		if goos == "darwin" {
			conf.VPNConfig.InterfaceName = "utun"
		} else {
			conf.VPNConfig.InterfaceName = DefaultVPNInterfaceName
		}
	}

	if conf.SOCKS5 == (SOCKS5Config{}) {
		conf.SOCKS5.ListenerEnabled = true
		conf.SOCKS5.ProxyingEnabled = true
		// TODO: generate proxy username/password
		//  we also need to display it in API and in UI, and pass from Android
	}
	if conf.SOCKS5.ListenAddress == "" {
		conf.SOCKS5.ListenAddress = defaultSOCKS5ListenAddress
	}

	if conf.DNS.ListenAddress == "" {
		conf.DNS.ListenAddress = awldns.DefaultDNSAddress
	}
	if conf.DNS.UpstreamDNSAddress == "" {
		conf.DNS.UpstreamDNSAddress = awldns.DefaultUpstreamDNSAddress
	}

	uniqAliases := make(map[string]struct{}, len(conf.KnownPeers))
	if conf.KnownPeers == nil {
		conf.KnownPeers = make(map[string]KnownPeer)
	}

	// A peer without an address gets one on the next status exchange, see
	// KnownPeer.IPAddr.
	for peerID := range conf.KnownPeers {
		peer := conf.KnownPeers[peerID]
		newAlias := conf.genUniqPeerAlias(peer.Name, peer.Alias, uniqAliases)
		if newAlias != peer.Alias {
			logger.Warnf("incorrect config: peer (id: %s) alias %s is not unique, updated automaticaly to %s", peerID, peer.Alias, newAlias)
			peer.Alias = newAlias
		}
		conf.KnownPeers[peerID] = peer
	}
	conf.fixDomainNames()

	if conf.BlockedPeers == nil {
		conf.BlockedPeers = make(map[string]BlockedPeer)
	}

	if conf.Invites == nil {
		conf.Invites = make(map[string]Invite)
	}

	if conf.dataDir == "" {
		conf.dataDir = CalcAppDataDir()
	}

	// Create dirs
	// TODO: currently PeerstoreDataDir is not used
	// peerstoreDir := filepath.Join(conf.dataDir, DhtPeerstoreDataDirectory)
	// err := os.MkdirAll(peerstoreDir, dirsPerm)
	// if err != nil {
	//	logger.Warnf("could not create peerstore directory: %v", err)
	// }
	// ChownFileIfNeeded(peerstoreDir)

	// A nil bus marks a read-only config: nobody can subscribe to it
	if bus != nil {
		emitter, err := bus.Emitter(new(awlevent.KnownPeerChanged), eventbus.Stateful)
		if err != nil {
			panic(err)
		}
		conf.emitter = emitter

		nodeNameEmitter, err := bus.Emitter(new(awlevent.NodeNameChanged), eventbus.Stateful)
		if err != nil {
			panic(err)
		}
		conf.nodeNameEmitter = nodeNameEmitter
	}

	if u := conf.Update.UpdateServerURL; u == "" || u == "http://example/example.json" {
		conf.Update.UpdateServerURL = "https://build.anywherelan.com/repository/releases.json"
	} else {
		if _, err := url.Parse(conf.Update.UpdateServerURL); err != nil {
			logger.Warnf("incorrect update server url. err:%v", err)
		}
	}
	if !conf.Update.TrayAutoCheckEnabled && conf.Update.TrayAutoCheckInterval == "" {
		conf.Update.TrayAutoCheckEnabled = true
	}
	// "24h" and "8h" were the defaults before
	if i := conf.Update.TrayAutoCheckInterval; i == "" || i == "24h" || i == "8h" {
		conf.Update.TrayAutoCheckInterval = "48h"
	}
}

// fixDomainNames gives a domain name to a peer that has none, and fixes one
// that is not normalized or not unique, as an older version or a hand-edited
// config may have left it. Of two peers with one domain name, the one added
// first keeps it.
func (c *Config) fixDomainNames() {
	peers := slices.SortedFunc(maps.Values(c.KnownPeers), func(a, b KnownPeer) int {
		return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), strings.Compare(a.PeerID, b.PeerID))
	})
	taken := c.reservedDomainNamesUnlocked()
	for _, kPeer := range peers {
		taken[strings.ToLower(kPeer.PeerID)] = struct{}{}
	}

	for _, kPeer := range peers {
		name := kPeer.DomainName
		if name == "" {
			name = kPeer.DisplayName()
		}
		domain := genUniqDomainName(name, taken)
		if kPeer.DomainName == domain {
			continue
		}
		if kPeer.DomainName != "" {
			logger.Warnf("incorrect config: peer (id: %s) domain name %q is not valid or not unique, updated automatically to %q",
				kPeer.PeerID, kPeer.DomainName, domain)
		}
		kPeer.DomainName = domain
		c.KnownPeers[kPeer.PeerID] = kPeer
	}
}
func ChownFileIfNeeded(path string) {
	if runtime.GOOS != "linux" || LinuxFilesOwnerUID == 0 {
		return
	}
	err := os.Chown(path, LinuxFilesOwnerUID, LinuxFilesOwnerUID) //nolint:gosec
	if err != nil {
		logger.Errorf("Chown file '%s': %v", path, err)
	}
}

// writeFileAtomic writes data to path so that a reader sees either the
// complete old contents or the complete new contents, never a truncated mix.
// atomicwriter stages the data in a temp file next to the target, fsyncs and
// chmods it, then renames it over the target.
func writeFileAtomic(path string, data []byte) error {
	if err := atomicwriter.WriteFile(path, data, filesPerm); err != nil {
		return err
	}
	ChownFileIfNeeded(path)
	return nil
}

// ValidateForStartup returns config errors that must abort startup;
// recoverable problems are fixed up in setDefaults.
func (c *Config) ValidateForStartup() error {
	c.RLock()
	defer c.RUnlock()

	switch c.P2pNode.DHTMode {
	case "", DHTModeAuto, DHTModeClient:
	default:
		return fmt.Errorf("p2pNode.dhtMode %q: must be auto or client", c.P2pNode.DHTMode)
	}
	if _, err := parseIPNet(c.VPNConfig.IPNet); err != nil {
		return fmt.Errorf("vpn.ipNet %q: %w", c.VPNConfig.IPNet, err)
	}
	if s := c.VPNConfig.IPNetV6; s != "" {
		if _, err := parseIPNetV6(s); err != nil {
			return fmt.Errorf("vpn.ipNetV6 %q: %w", s, err)
		}
	}
	if mtu := c.VPNConfig.MTU; mtu < vpn.MinInterfaceMTU || mtu > vpn.MaxInterfaceMTU {
		return fmt.Errorf("vpn.mtu %d: must be between %d and %d", mtu, vpn.MinInterfaceMTU, vpn.MaxInterfaceMTU)
	}
	if settings := c.VPNConfig.SplitTunneling; c.appType == AppTypeAwlAndroid && settings != nil {
		return settings.validate()
	}

	return nil
}
