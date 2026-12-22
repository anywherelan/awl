//go:build linux && android

package anywherelan

import (
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"os"
	"strings"

	"github.com/ipfs/go-log/v2"
	"golang.zx2c4.com/wireguard/tun"

	"github.com/anywherelan/awl"
	"github.com/anywherelan/awl/api"
	"github.com/anywherelan/awl/config"
	"github.com/anywherelan/awl/protocol"
	"github.com/anywherelan/awl/vpn"
	"github.com/anywherelan/awl/vpn/netstate"
)

const appType = config.AppTypeAwlAndroid

var logger = log.Logger("awl/gomobile")

var (
	globalApp     *awl.Application
	globalDataDir string
	// globalSwapTUN is the swappable TUN wrapper handed to the Application when
	// a VPN interface is active. UpdateTunDevice swaps a fresh fd into it after
	// the host app re-establishes VpnService with different routes.
	globalSwapTUN *vpn.SwappableTUN
)

// All public functions are part of the library

func Setup(dataDir string) {
	globalDataDir = dataDir
	_ = os.Setenv(config.AppDataDirEnvKey, dataDir)
}

// Log writes a message to the running backend at level debug, info, warn or error.
func Log(level, message string) {
	if globalApp == nil {
		return
	}
	switch level {
	case "debug":
		logger.Debug(message)
	case "info":
		logger.Info(message)
	case "warn":
		logger.Warn(message)
	case "error":
		logger.Error(message)
	default:
		logger.Warnf("Unknown log level %q: %s", level, message)
	}
}

// GetConfig returns the config as JSON. While the server runs, it is the
// running app's config: the file on disk is written asynchronously and may
// still hold the previous state when the host reads the VPN gateway mode
// right after changing it (the reconfigure_vpn flow).
func GetConfig() string {
	if globalApp != nil && globalApp.Conf != nil {
		return string(globalApp.Conf.Export())
	}

	if globalDataDir == "" {
		panic("call to GetConfig before Setup")
	}

	conf, loadConfigErr := config.LoadConfigReadOnly(appType)
	if loadConfigErr != nil {
		conf = config.NewConfigReadOnly(appType)
	}

	data := conf.Export()
	return string(data)
}

// SetSplitTunneling updates the running config with the mode and Android package
// names from settingsJSON. The host applies the filter when it builds the TUN.
func SetSplitTunneling(settingsJSON string) error {
	if globalApp == nil || globalApp.Conf == nil {
		return fmt.Errorf("server is not running")
	}
	var settings config.SplitTunnelingConfig
	if err := json.Unmarshal([]byte(settingsJSON), &settings); err != nil {
		return fmt.Errorf("invalid split tunneling settings: %w", err)
	}
	return globalApp.Conf.SetSplitTunneling(settings)
}

// SocketProtector is the interface that the Android host app must implement
// when it wants AWL to mark libp2p sockets so they bypass the VPN. The
// implementation should call android.net.VpnService.protect() under the hood.
//
// The method is named ProtectSocket (rather than Protect) so that the
// generated Java binding does not collide with VpnService.protect — gomobile
// lower-cases the first letter, which would otherwise produce a duplicate
// signature in subclasses.
type SocketProtector interface {
	// ProtectSocket marks the given file descriptor so its traffic bypasses
	// the VPN. Returns true on success.
	ProtectSocket(fd int32) bool
}

// StartServer starts the server with the comma-separated DNS server IPs of
// Android's physical network. Pass an empty string when the list is unavailable.
// The socket protector lets libp2p sockets bypass the VPN and is held until StopServer.
//
// When VPN gateway client mode is enabled in the saved config, the host app
// MUST pass a non-nil protector here, otherwise libp2p traffic would loop
// through the TUN once the host's VpnService.Builder adds 0.0.0.0/0 routes.
func StartServer(tunFD int32, protector SocketProtector, dnsServers string) (err error) {
	defer func() {
		recovered := recover()
		if recovered != nil {
			err = fmt.Errorf("recovered panic from InitServer: %v", recovered)
		}
	}()

	globalApp = awl.New()
	globalApp.SetupLoggerAndConfig(appType)
	globalApp.NetManager = netstate.NewAndroidManager(protectorToFunc(protector))
	globalApp.InitialAndroidSystemDNS = parseSystemDNS(dnsServers)
	logger.Infof("Starting server: TUN fd %d, socket protector: %v, VPN gateway client: %v",
		tunFD, protector != nil, gatewayClientEnabled())

	// A tunFD of 0 means the host did not establish a VPN interface (VPN
	// disabled in config); Init then skips the VPN device entirely. Otherwise
	// wrap the fd in a SwappableTUN so the interface can be replaced at runtime
	// via UpdateTunDevice without restarting P2P.
	var tunDevice tun.Device
	if tunFD > 0 {
		inner, tunErr := vpn.NewAndroidTUNFromFD(int(tunFD))
		if tunErr != nil {
			globalApp = nil
			return tunErr
		}
		globalSwapTUN = vpn.NewSwappableTUN(inner)
		tunDevice = globalSwapTUN
	}

	err = globalApp.Init(context.Background(), tunDevice)
	if err != nil {
		globalApp.Close()
		globalApp = nil
		if globalSwapTUN != nil {
			_ = globalSwapTUN.Close()
			globalSwapTUN = nil
		}
		return err
	}

	return nil
}

// UpdateTunDevice swaps the live TUN interface for the one backed by tunFD,
// which the host app obtained from a fresh VpnService.establish() (e.g. after
// changing routes to toggle VPN gateway mode). P2P connections are unaffected:
// they run on sockets already protected via VpnService.protect, which bypass
// the VPN regardless of the interface, and the swap replaces only the tun fd
// inside the running Application. The previous fd is owned and closed by Go.
func UpdateTunDevice(tunFD int32) error {
	if globalApp == nil {
		return fmt.Errorf("server is not running")
	}
	if globalSwapTUN == nil {
		return fmt.Errorf("vpn interface is not active")
	}

	inner, err := vpn.NewAndroidTUNFromFD(int(tunFD))
	if err != nil {
		logger.Errorf("Swap TUN device to fd %d: %v", tunFD, err)
		return err
	}
	if err := globalSwapTUN.Swap(inner); err != nil {
		logger.Errorf("Swap TUN device to fd %d: %v", tunFD, err)
		return err
	}
	if globalApp.Dns != nil {
		globalApp.Dns.NotifyNetworkChanged()
	}
	logger.Infof("Swapped TUN device to fd %d, VPN gateway client: %v", tunFD, gatewayClientEnabled())
	return nil
}

func gatewayClientEnabled() bool {
	conf := globalApp.Conf
	conf.RLock()
	defer conf.RUnlock()
	return conf.VPNGateway.ClientEnabled
}

func protectorToFunc(p SocketProtector) netstate.ProtectFunc {
	if p == nil {
		return nil
	}
	return func(fd int) bool {
		return p.ProtectSocket(int32(fd))
	}
}

func StopServer() {
	if globalApp != nil {
		// Application.Close closes the VPN device, which closes globalSwapTUN.
		globalApp.Close()
		globalApp = nil
	}
	globalSwapTUN = nil
}

// ImportConfig returns an error while the server runs: the host may have
// started it again (e.g. Always-on VPN) between stopping it and the import.
func ImportConfig(data string) error {
	if globalDataDir == "" {
		panic("call to ImportConfig before Setup")
	}
	if globalApp != nil {
		return fmt.Errorf("the server is running, stop it before importing")
	}

	return config.ImportConfig([]byte(data), globalDataDir)
}

func GetApiAddress() string {
	if globalApp != nil && globalApp.Api != nil {
		return globalApp.Api.Address()
	}
	return ""
}

// TunnelStats is the traffic of the VPN tunnel with peers. SOCKS5 and
// control traffic are not included.
type TunnelStats struct {
	TotalIn, TotalOut     int64   // bytes
	RateIn, RateOut       float64 // bytes per second
	RateInIEC, RateOutIEC string  // e.g. "1.2 MiB/s"
}

// GetTunnelStats returns nil when the server or its VPN interface is not
// running.
func GetTunnelStats() *TunnelStats {
	if globalApp == nil || globalApp.P2p == nil || globalSwapTUN == nil {
		return nil
	}
	stats := globalApp.P2p.NetworkStatsForProtocol(protocol.TunnelPacketMethod)
	units := api.StatsInIECUnits(stats)
	return &TunnelStats{
		TotalIn:    stats.TotalIn,
		TotalOut:   stats.TotalOut,
		RateIn:     stats.RateIn,
		RateOut:    stats.RateOut,
		RateInIEC:  units.RateIn,
		RateOutIEC: units.RateOut,
	}
}

// DnsServerIP returns the in-tunnel IP the host app must pass to
// VpnService.Builder.addDnsServer when DNS is enabled in the config. Call
// after Setup; normally before StartServer (establishTun runs first), in
// which case the address is computed from the saved config. When the server
// is already running (the reconfigure_vpn flow), the address of the active
// interceptor is returned instead, so the host cannot diverge from the core.
// An empty string means DNS must not be configured: no free IP in the VPN
// subnet, or the running server has no active interceptor.
func DnsServerIP() string {
	if globalApp != nil && globalApp.Dns != nil {
		ip := globalApp.NetstackDNSServerIP()
		if ip == nil {
			return ""
		}
		return ip.String()
	}

	if globalDataDir == "" {
		panic("call to DnsServerIP before Setup")
	}

	conf, loadConfigErr := config.LoadConfigReadOnly(appType)
	if loadConfigErr != nil {
		conf = config.NewConfigReadOnly(appType)
	}
	ip := conf.NetstackDNSIP()
	if ip == nil {
		return ""
	}
	return ip.String()
}

// SetPrivateDNSStrict reports whether Android is using a Private DNS hostname.
// Call after starting the server or replacing the VPN interface.
func SetPrivateDNSStrict(strict bool) {
	if globalApp != nil && globalApp.Dns != nil {
		globalApp.Dns.SetPrivateDNSStrict(strict)
	}
}

// NotifyNetworkChanged drops old DNS connections and retries known and
// bootstrap peers after Android switches networks or regains connectivity.
func NotifyNetworkChanged() {
	if globalApp == nil {
		return
	}
	if globalApp.Dns != nil {
		globalApp.Dns.NotifyNetworkChanged()
	}
	if globalApp.P2p != nil {
		globalApp.P2p.NotifyNetworkChanged()
	}
}

// SetSystemDNS reports the comma-separated DNS server IPs of Android's physical
// network. Pass an empty string when the list is unavailable.
func SetSystemDNS(dnsServers string) {
	if globalApp != nil && globalApp.Dns != nil {
		globalApp.Dns.SetAndroidSystemDNS(parseSystemDNS(dnsServers))
	}
}

func parseSystemDNS(servers string) []netip.Addr {
	var result []netip.Addr
	for server := range strings.SplitSeq(servers, ",") {
		ip, err := netip.ParseAddr(strings.TrimSpace(server))
		if err == nil {
			result = append(result, ip)
		}
	}
	return result
}
