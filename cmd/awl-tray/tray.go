package main

import (
	"bytes"
	"context"
	_ "embed"
	"fmt"
	"image"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"sync"

	"fyne.io/systray"
	ico "github.com/Kodeworks/golang-image-ico"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/anywherelan/awl"
	"github.com/anywherelan/awl/config"
	"github.com/anywherelan/awl/embeds"
	"github.com/anywherelan/awl/service"
)

// Tray owns the server and menu state for the lifetime of the tray icon.
type Tray struct {
	ctx      context.Context
	cancel   context.CancelFunc
	commands chan func()

	// System exit can close the server while the menu loop is busy.
	// Keep all calls to systray outside this lock.
	serverMu    sync.RWMutex
	app         *awl.Application
	unsubscribe context.CancelFunc
	initApp     func(*awl.Application) error
	peerChanged <-chan struct{}

	installing bool

	statusMenu      *systray.MenuItem
	peersCountMenu  *systray.MenuItem
	openBrowserMenu *systray.MenuItem
	peersMenu       *systray.MenuItem
	proxyMenu       *systray.MenuItem
	gatewayMenu     *systray.MenuItem // nil when service.VPNGatewayClientSupported() != nil
	startStopMenu   *systray.MenuItem
	restartMenu     *systray.MenuItem
	updateMenu      *systray.MenuItem
	editConfigMenu  *systray.MenuItem

	proxyRouting   *routingMenu
	gatewayRouting *routingMenu // .root is nil when service.VPNGatewayClientSupported() != nil

	peersSubmenus        []*systray.MenuItem
	previousOnlinePeers  []string
	previousOfflinePeers []string
}

const updateMenuLabel = "Check for updates"

func newTray() *Tray {
	ctx, cancel := context.WithCancel(context.Background())
	return &Tray{
		ctx:      ctx,
		cancel:   cancel,
		commands: make(chan func()),
		initApp:  initServer,
	}
}

// After onReady, run is the only goroutine that changes the menu.
func (t *Tray) run() {
	for t.ctx.Err() == nil {
		select {
		case <-t.ctx.Done():
		case command := <-t.commands:
			if t.ctx.Err() == nil {
				command()
			}
		case <-t.peerChanged:
			t.refresh()
		case <-systray.TrayOpenedCh:
			t.refresh()
		}
	}
}

func (t *Tray) post(command func()) {
	select {
	case t.commands <- command:
	case <-t.ctx.Done():
	}
}

// A confirmation or click for the old server must not stop its replacement.
func (t *Tray) postAction(app *awl.Application, action func()) {
	t.post(func() {
		if t.currentServer() == app {
			action()
		}
	})
}

func (t *Tray) onClick(item *systray.MenuItem, action func()) {
	go func() {
		for {
			select {
			case <-t.ctx.Done():
				return
			case _, ok := <-item.ClickedCh:
				if !ok {
					return
				}
				// Drop repeated clicks during Close or Init instead of queuing
				// another Restart or reversing a Start/Stop.
				if !t.serverMu.TryRLock() {
					continue
				}
				app := t.app
				t.serverMu.RUnlock()
				t.postAction(app, func() {
					if !item.Disabled() {
						action()
					}
				})
			}
		}
	}()
}

func getIcon() []byte {
	switch runtime.GOOS {
	case "linux", "darwin":
		return embeds.GetIcon()
	case "windows":
		srcImg, _, err := image.Decode(bytes.NewReader(embeds.GetIcon()))
		if err != nil {
			logger.Errorf("Failed to decode source image: %v", err)
			return embeds.GetIcon()
		}

		destBuf := new(bytes.Buffer)
		err = ico.Encode(destBuf, srcImg)
		if err != nil {
			logger.Errorf("Failed to encode icon: %v", err)
			return embeds.GetIcon()
		}
		return destBuf.Bytes()
	default:
		return embeds.GetIcon()
	}
}

func (t *Tray) initTray() {
	systray.SetIcon(getIcon())
	systray.SetTitle("Anywherelan")
	systray.SetTooltip("Anywherelan")

	t.statusMenu = systray.AddMenuItem("", "")
	t.statusMenu.Disable()

	t.peersCountMenu = systray.AddMenuItem("", "")
	t.peersCountMenu.Disable()

	t.openBrowserMenu = systray.AddMenuItem("Open Web UI", "")
	t.onClick(t.openBrowserMenu, func() {
		t.serverMu.RLock()
		defer t.serverMu.RUnlock()
		if t.app == nil {
			return
		}
		address := t.app.Api.Address()
		go func() {
			if err := openWebGUI(address); err != nil {
				logger.Errorf("failed to open web ui: %v", err)
			}
		}()
	})
	systray.AddSeparator()

	t.peersMenu = systray.AddMenuItem("Peers", "")
	t.onClick(t.peersMenu, t.refresh)

	t.proxyMenu = systray.AddMenuItem("Proxy", "")
	t.proxyRouting = t.newRoutingMenu(t.proxyMenu, routingMenuConfig{
		noneLabel:  "None (no proxy)",
		emptyLabel: `No proxies available — set "Allow as exit node" on a remote device`,
		listPeers:  t.listProxyPeers,
		selectPeer: t.selectProxy,
	})
	t.onClick(t.proxyMenu, t.proxyRouting.refresh)

	if service.VPNGatewayClientSupported() == nil {
		t.gatewayMenu = systray.AddMenuItem("VPN Gateway", "")
		cfg := routingMenuConfig{
			noneLabel:  "None (disabled)",
			emptyLabel: `No VPN gateways available — set "Allow as exit node" on a remote device`,
			listPeers:  t.listGatewayPeers,
			selectPeer: t.selectGateway,
		}
		// Only expose the "Serve as VPN gateway" toggle on platforms where
		// server mode actually runs. Empty serveLabel makes routingMenu skip
		// the toggle entirely.
		if service.VPNGatewayServerSupported() == nil {
			cfg.serveLabel = "Serve as VPN gateway"
			cfg.serveCurrent = func() bool {
				t.app.Conf.RLock()
				defer t.app.Conf.RUnlock()
				return t.app.Conf.VPNGateway.ServerEnabled
			}
			cfg.serveSet = func(enabled bool) error {
				if err := t.app.VPNGateway.SetServerEnabled(enabled); err != nil {
					return err
				}
				go t.app.AuthStatus.ExchangeStatusInfoWithAllKnownPeers(t.app.Ctx())
				return nil
			}
		}
		t.gatewayRouting = t.newRoutingMenu(t.gatewayMenu, cfg)

		t.onClick(t.gatewayMenu, t.gatewayRouting.refresh)
	} else {
		// Routing menu code expects a non-nil receiver; give it a no-op stub
		// so refresh()/Enable() calls at runtime are safe and cheap.
		t.gatewayRouting = t.newRoutingMenu(nil, routingMenuConfig{})
	}

	t.startStopMenu = systray.AddMenuItem("", "")
	t.onClick(t.startStopMenu, func() {
		t.changeServer(t.currentServer() == nil)
	})

	t.restartMenu = systray.AddMenuItem("Restart server", "")
	t.onClick(t.restartMenu, func() {
		t.changeServer(true)
	})

	systray.AddSeparator()
	t.updateMenu = systray.AddMenuItem(updateMenuLabel, "Check for new version of awl tray")
	t.onClick(t.updateMenu, t.onClickUpdate)

	advancedMenu := systray.AddMenuItem("Advanced", "")
	t.editConfigMenu = advancedMenu.AddSubMenuItem("Edit raw config", "Open config file in default editor")
	t.onClick(t.editConfigMenu, t.onClickEditRawConfig)

	systray.AddSeparator()
	mQuit := systray.AddMenuItem("Quit", "Quit the whole app")
	go func() {
		select {
		case <-mQuit.ClickedCh:
			t.quit()
		case <-t.ctx.Done():
		}
	}()
}

func (t *Tray) disableServerActions() {
	t.startStopMenu.Disable()
	t.restartMenu.Disable()
	t.editConfigMenu.Disable()
	t.updateMenu.Disable()
	t.openBrowserMenu.Disable()
	t.peersMenu.Disable()
	t.proxyMenu.Disable()
	if t.gatewayMenu != nil {
		t.gatewayMenu.Disable()
	}
}

func (t *Tray) showServerStatus() {
	t.editConfigMenu.Enable()
	if t.currentServer() == nil {
		t.statusMenu.SetTitle("Status: stopped")
		t.setPeersConnectedCounter(0)
		t.startStopMenu.SetTitle("Start server")
		t.startStopMenu.Enable()
		return
	}
	t.refresh()
	t.statusMenu.SetTitle("Status: running")
	t.openBrowserMenu.Enable()
	t.peersMenu.Enable()
	t.proxyMenu.Enable()
	if t.gatewayMenu != nil {
		t.gatewayMenu.Enable()
	}
	t.startStopMenu.SetTitle("Stop server")
	t.startStopMenu.Enable()
	t.restartMenu.Enable()
}

func (t *Tray) selectProxy(id string) error {
	return t.app.SOCKS5.SetProxyPeerID(id)
}

func (t *Tray) selectGateway(id string) error {
	if id == "" {
		t.app.VPNGateway.DisableClient()
		return nil
	}
	pid, err := peer.Decode(id)
	if err != nil {
		return err
	}
	return t.app.VPNGateway.EnableClient(pid)
}

func (t *Tray) listProxyPeers() ([]routingPeer, string) {
	proxies := t.app.SOCKS5.ListAvailableProxies()
	out := make([]routingPeer, len(proxies))
	for i, p := range proxies {
		out[i] = newRoutingPeer(p.PeerID, p.PeerName, p.Connected)
	}
	return out, t.app.SOCKS5.GetProxyPeerID()
}

func (t *Tray) listGatewayPeers() ([]routingPeer, string) {
	t.app.Conf.RLock()
	gw := t.app.Conf.VPNGateway
	t.app.Conf.RUnlock()
	selectedID := ""
	if gw.ClientEnabled {
		selectedID = gw.GatewayPeerID
	}

	gateways := t.app.VPNGateway.ListAvailableVPNGateways()
	out := make([]routingPeer, len(gateways), len(gateways)+1)
	selectedListed := false
	for i, g := range gateways {
		out[i] = newRoutingPeer(g.PeerID, g.PeerName, g.Connected)
		if g.PeerID == selectedID {
			selectedListed = true
		}
	}
	if selectedID == "" || selectedListed {
		return out, selectedID
	}

	// Losing permission does not disable the VPN client. Keep the bound
	// gateway checked and let the user turn it off explicitly via None.
	name, reason := selectedID, "unavailable"
	if kp, ok := t.app.Conf.GetPeer(selectedID); ok {
		if kp.DisplayName() != "" {
			name = kp.DisplayName()
		}
		if !kp.AllowedUsingAsExitNode {
			reason = "access revoked"
		} else if !kp.RemoteVPNGatewayServerEnabled {
			reason = "gateway disabled"
		}
	}
	out = append(out, routingPeer{PeerID: selectedID, Name: name, Status: reason})
	return out, selectedID
}

func (t *Tray) setPeersConnectedCounter(peers int) {
	t.peersCountMenu.SetTitle(fmt.Sprintf("Peers connected: %d", peers))
}

// TrayOpenedCh can miss an opening while the loop is busy. Keep all
// three menus up to date on connection changes as well.
func (t *Tray) refresh() {
	t.serverMu.RLock()
	if t.app == nil {
		t.serverMu.RUnlock()
		return
	}
	t.app.Conf.RLock()
	onlinePeers := make([]string, 0)
	offlinePeers := make([]string, 0)
	for _, knownPeer := range t.app.Conf.KnownPeers {
		online := t.app.P2p.IsConnected(knownPeer.PeerId())
		peerName := knownPeer.DisplayName()
		if peerName == "" {
			peerName = knownPeer.PeerID
		}
		if online {
			onlinePeers = append(onlinePeers, peerName)
		} else {
			offlinePeers = append(offlinePeers, peerName)
		}
	}
	t.app.Conf.RUnlock()
	t.serverMu.RUnlock()

	t.setPeersConnectedCounter(len(onlinePeers))
	t.refreshPeersSubmenus(onlinePeers, offlinePeers)
	t.proxyRouting.refresh()
	t.gatewayRouting.refresh()
}

func (t *Tray) refreshPeersSubmenus(onlinePeers, offlinePeers []string) {
	sort.Strings(onlinePeers)
	sort.Strings(offlinePeers)

	if slices.Equal(t.previousOnlinePeers, onlinePeers) && slices.Equal(t.previousOfflinePeers, offlinePeers) {
		return
	}

	t.previousOnlinePeers = onlinePeers
	t.previousOfflinePeers = offlinePeers

	for _, submenu := range t.peersSubmenus {
		submenu.Remove()
	}
	t.peersSubmenus = nil

	onlineSubmenu := t.peersMenu.AddSubMenuItem("Online peers:", "")
	t.peersSubmenus = append(t.peersSubmenus, onlineSubmenu)
	for _, peerName := range onlinePeers {
		submenu := t.peersMenu.AddSubMenuItem(peerName, "")
		submenu.Disable()
		t.peersSubmenus = append(t.peersSubmenus, submenu)
	}
	// Workaround due to lack of separators in submenus.
	// https://github.com/getlantern/systray/issues/150
	// https://github.com/getlantern/systray/issues/170
	// TODO: in fyne fork separators should work on linux
	separatorMenu := t.peersMenu.AddSubMenuItem("_______________", "")
	separatorMenu.Disable()
	t.peersSubmenus = append(t.peersSubmenus, separatorMenu)

	offlineSubmenu := t.peersMenu.AddSubMenuItem("Offline peers:", "")
	t.peersSubmenus = append(t.peersSubmenus, offlineSubmenu)
	for _, peerName := range offlinePeers {
		submenu := t.peersMenu.AddSubMenuItem(peerName, "")
		submenu.Disable()
		t.peersSubmenus = append(t.peersSubmenus, submenu)
	}
}

func (t *Tray) onClickEditRawConfig() {
	app := t.currentServer()
	if app == nil {
		go openConfig()
		return
	}
	t.editConfigMenu.Disable()
	go func() {
		ok := showQuestionDialog("Anywherelan", "Server is currently running.\nYou need to stop the server before editing the config,\notherwise your changes will be overwritten.\n\nStop the server now?", "Stop server")
		t.postAction(app, func() { t.confirmEditConfig(ok) })
	}()
}

func (t *Tray) confirmEditConfig(ok bool) {
	if t.installing {
		return
	}
	if !ok {
		t.editConfigMenu.Enable()
		return
	}
	t.changeServer(false)
	if t.ctx.Err() == nil {
		go openConfig()
	}
}

func openConfig() {
	configPath := filepath.Join(config.CalcAppDataDir(), config.AppConfigFilename)
	err := openURL(configPath)
	if err != nil {
		logger.Errorf("failed to open config file %s: %v", configPath, err)
		showErrorDialog("Anywherelan error", fmt.Sprintf("Failed to open config file %s: %v", configPath, err))
	}
}
