package main

import (
	"bytes"
	_ "embed"
	"fmt"
	"image"
	"path/filepath"
	"runtime"
	"slices"
	"sort"

	"fyne.io/systray"
	"github.com/GrigoryKrasnochub/updaterini"
	ico "github.com/Kodeworks/golang-image-ico"
	"github.com/gen2brain/beeep"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/anywherelan/awl"
	"github.com/anywherelan/awl/config"
	"github.com/anywherelan/awl/embeds"
	"github.com/anywherelan/awl/service"
	"github.com/anywherelan/awl/update"
)

// Tray owns the server and menu state for the lifetime of the tray icon.
type Tray struct {
	app *awl.Application

	statusMenu      *systray.MenuItem
	peersCountMenu  *systray.MenuItem
	openBrowserMenu *systray.MenuItem
	peersMenu       *systray.MenuItem
	proxyMenu       *systray.MenuItem
	gatewayMenu     *systray.MenuItem // nil when service.VPNGatewayClientSupported() != nil
	startStopMenu   *systray.MenuItem
	restartMenu     *systray.MenuItem
	updateMenu      *systray.MenuItem

	proxyRouting   *routingMenu
	gatewayRouting *routingMenu // .root is nil when service.VPNGatewayClientSupported() != nil

	peersSubmenus        []*systray.MenuItem
	previousOnlinePeers  []string
	previousOfflinePeers []string
}

const updateMenuLabel = "Check for updates"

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
	go func() {
		for range t.openBrowserMenu.ClickedCh {
			if a := t.app; t.app != nil {
				err := openWebGUI(a)
				if err != nil {
					logger.Errorf("failed to open web ui: %v", err)
				}
			}
		}
	}()
	systray.AddSeparator()

	t.peersMenu = systray.AddMenuItem("Peers", "")
	go func() {
		// On windows systray does not trigger clicked event on menus with submenus
		for range t.peersMenu.ClickedCh {
			t.refreshPeersSubmenus()
		}
	}()
	go func() {
		// Workaround for windows only
		for range systray.TrayOpenedCh {
			if t.app == nil {
				continue
			}
			t.refreshPeersSubmenus()
			t.proxyRouting.refresh()
			t.gatewayRouting.refresh()
		}
	}()

	t.proxyMenu = systray.AddMenuItem("Proxy", "")
	t.proxyRouting = t.newRoutingMenu(t.proxyMenu, routingMenuConfig{
		noneLabel:        "None (no proxy)",
		emptyLabel:       `No proxies available — set "Allow as exit node" on a remote device`,
		listPeers:        t.listProxyPeers,
		currentSelection: t.currentProxySelection,
		selectPeer: func(peerID string) error {
			t.app.SOCKS5.SetProxyPeerID(peerID)
			return nil
		},
		disable: func() {
			t.app.SOCKS5.SetProxyPeerID("")
		},
	})
	go func() {
		// On windows systray does not trigger clicked event on menus with submenus
		for range t.proxyMenu.ClickedCh {
			t.proxyRouting.refresh()
		}
	}()

	if service.VPNGatewayClientSupported() == nil {
		t.gatewayMenu = systray.AddMenuItem("VPN Gateway", "")
		cfg := routingMenuConfig{
			noneLabel:        "None (disabled)",
			emptyLabel:       `No VPN gateways available — set "Allow as exit node" on a remote device`,
			listPeers:        t.listGatewayPeers,
			currentSelection: t.currentGatewaySelection,
			selectPeer: func(peerIDStr string) error {
				gatewayPeerID, err := peer.Decode(peerIDStr)
				if err != nil {
					return err
				}
				return t.app.VPNGateway.EnableClient(gatewayPeerID)
			},
			disable: func() {
				t.app.VPNGateway.DisableClient()
			},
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
			cfg.serveSet = func(b bool) error {
				return t.app.VPNGateway.SetServerEnabled(b)
			}
		}
		t.gatewayRouting = t.newRoutingMenu(t.gatewayMenu, cfg)

		go func() {
			// On windows systray does not trigger clicked event on menus with submenus
			for range t.gatewayMenu.ClickedCh {
				t.gatewayRouting.refresh()
			}
		}()
	} else {
		// Routing menu code expects a non-nil receiver; give it a no-op stub
		// so refresh()/Enable() calls at runtime are safe and cheap.
		t.gatewayRouting = t.newRoutingMenu(nil, routingMenuConfig{})
	}

	t.startStopMenu = systray.AddMenuItem("", "")
	go func() {
		for range t.startStopMenu.ClickedCh {
			if t.app != nil {
				t.StopServer()
			} else {
				err := t.InitServer()
				handleErrorWithDialog(err)
			}
		}
	}()

	t.restartMenu = systray.AddMenuItem("Restart server", "")
	go func() {
		for range t.restartMenu.ClickedCh {
			t.StopServer()
			err := t.InitServer()
			handleErrorWithDialog(err)
		}
	}()

	systray.AddSeparator()
	t.updateMenu = systray.AddMenuItem(updateMenuLabel, "Check for new version of awl tray")
	go func() {
		for range t.updateMenu.ClickedCh {
			err := t.onClickUpdateMenu()
			handleErrorWithDialog(err)
		}
	}()

	advancedMenu := systray.AddMenuItem("Advanced", "")
	editConfigMenu := advancedMenu.AddSubMenuItem("Edit raw config", "Open config file in default editor")
	go func() {
		for range editConfigMenu.ClickedCh {
			t.onClickEditRawConfig()
		}
	}()

	systray.AddSeparator()
	mQuit := systray.AddMenuItem("Quit", "Quit the whole app")
	go func() {
		for range mQuit.ClickedCh {
			systray.Quit()
		}
	}()

	t.refreshMenusOnStoppedServer()
}

func (t *Tray) refreshMenusOnStartedServer() {
	t.statusMenu.SetTitle("Status: running")
	t.setPeersConnectedCounter(0)
	t.openBrowserMenu.Enable()
	t.peersMenu.Enable()
	t.proxyMenu.Enable()
	if t.gatewayMenu != nil {
		t.gatewayMenu.Enable()
	}
	t.startStopMenu.SetTitle("Stop server")
	t.restartMenu.Enable()

	t.refreshPeersSubmenus()
	t.proxyRouting.refresh()
	t.gatewayRouting.refresh()
}

func (t *Tray) refreshMenusOnStoppedServer() {
	t.statusMenu.SetTitle("Status: stopped")
	t.setPeersConnectedCounter(0)
	t.openBrowserMenu.Disable()
	t.peersMenu.Disable()
	t.proxyMenu.Disable()
	if t.gatewayMenu != nil {
		t.gatewayMenu.Disable()
	}
	t.startStopMenu.SetTitle("Start server")
	t.restartMenu.Disable()
}

// listProxyPeers / currentProxySelection adapt the SOCKS5 service to the
// shape expected by routingMenu.
func (t *Tray) listProxyPeers() []routingPeer {
	proxies := t.app.SOCKS5.ListAvailableProxies()
	out := make([]routingPeer, len(proxies))
	for i, p := range proxies {
		out[i] = routingPeer{PeerID: p.PeerID, PeerName: p.PeerName, Connected: p.Connected}
	}
	return out
}

func (t *Tray) currentProxySelection() (string, bool) {
	t.app.Conf.RLock()
	id := t.app.Conf.SOCKS5.UsingPeerID
	t.app.Conf.RUnlock()
	return id, id != ""
}

// listGatewayPeers / currentGatewaySelection adapt the VPN gateway state to
// the shape expected by routingMenu.
func (t *Tray) listGatewayPeers() []routingPeer {
	gateways := t.app.VPNGateway.ListAvailableVPNGateways()
	out := make([]routingPeer, len(gateways))
	for i, g := range gateways {
		out[i] = routingPeer{PeerID: g.PeerID, PeerName: g.PeerName, Connected: g.Connected}
	}
	return out
}

func (t *Tray) currentGatewaySelection() (string, bool) {
	t.app.Conf.RLock()
	defer t.app.Conf.RUnlock()
	return t.app.Conf.VPNGateway.GatewayPeerID, t.app.Conf.VPNGateway.ClientEnabled
}

func (t *Tray) setPeersConnectedCounter(peers int) {
	t.peersCountMenu.SetTitle(fmt.Sprintf("Peers connected: %d", peers))
}

func (t *Tray) refreshPeersCounterOnPeersConnectionChanged(peerID *string) {
	if peerID == nil {
		t.setPeersConnectedCounter(0)
		return
	}
	if _, known := t.app.Conf.GetPeer(*peerID); !known {
		return
	}

	t.app.Conf.RLock()
	defer t.app.Conf.RUnlock()

	connected := 0
	for _, knownPeer := range t.app.Conf.KnownPeers {
		online := t.app.P2p.IsConnected(knownPeer.PeerId())
		if online {
			connected++
		}
	}

	t.setPeersConnectedCounter(connected)
}

// TODO: submenus on linux doesn't work reliably
func (t *Tray) refreshPeersSubmenus() {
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
	if t.app != nil {
		ok := showQuestionDialog("Anywherelan", "Server is currently running.\nYou need to stop the server before editing the config,\notherwise your changes will be overwritten.\n\nStop the server now?", "Stop server")
		if !ok {
			return
		}
		t.StopServer()
	}

	configPath := filepath.Join(config.CalcAppDataDir(), config.AppConfigFilename)
	err := openURL(configPath)
	if err != nil {
		logger.Errorf("failed to open config file %s: %v", configPath, err)
		showErrorDialog("Anywherelan error", fmt.Sprintf("Failed to open config file %s: %v", configPath, err))
	}
}

func (t *Tray) onClickUpdateMenu() error {
	t.updateMenu.SetTitle("Checking...")
	t.updateMenu.Disable()
	defer func() {
		t.updateMenu.SetTitle(updateMenuLabel)
		t.updateMenu.Enable()
	}()
	conf, err := t.getConfig()
	if err != nil {
		return fmt.Errorf("update: read config: %v", err)
	}
	updService, err := update.NewUpdateService(conf, logger, appType)
	if err != nil {
		return fmt.Errorf("update: create update service: %v", err)
	}
	updStatus, err := updService.CheckForUpdates()
	if err != nil {
		return fmt.Errorf("update: check for updates: %v", err)
	}
	if !updStatus {
		showInfoDialog("Anywherelan app is up-to-date", "App is already up-to-date")
		return nil
	}

	if runtime.GOOS == "darwin" {
		dialogMessage := fmt.Sprintf("New version available!\nAvailable version %s: %s.\nCurrent version %s.",
			updService.NewVersion.VersionTag(), updService.NewVersion.VersionName(), config.Version)
		if !showQuestionDialog("Anywherelan new version available", dialogMessage, "Open Download Page") {
			return nil
		}
		return openURL(updService.ReleasePageURL())
	}

	var serverMessage string
	if t.app != nil {
		serverMessage = " Server will be stopped!"
	}
	dialogMessage := fmt.Sprintf("New version available!\nAvailable version %s: %s.\nCurrent version %s.\n\nDo you want to continue?%s",
		updService.NewVersion.VersionTag(), updService.NewVersion.VersionName(), config.Version, serverMessage)
	if !showQuestionDialog("Anywherelan new version available", dialogMessage, "Do Update") {
		return nil
	}
	updResult, err := updService.DoUpdate()
	if err != nil {
		return fmt.Errorf("update: updating process: %v", err)
	}
	t.StopServer()
	return updResult.DeletePreviousVersionFiles(updaterini.DeleteModRerunExec)
}

func (t *Tray) checkForUpdatesWithDesktopNotification() {
	conf, err := t.getConfig()
	if err != nil {
		logger.Errorf("update auto check: load config: %v", err)
		return
	}
	updService, err := update.NewUpdateService(conf, logger, appType)
	if err != nil {
		logger.Errorf("update auto check: creating update service: %v", err)
		return
	}
	updStatus, err := updService.CheckForUpdates()
	if err != nil {
		logger.Errorf("update auto check: check for updates: %v", err)
		return
	}
	if !updStatus {
		return
	}

	notifyErr := beeep.Notify("Anywherelan: new version available!",
		fmt.Sprintf("Version %s: %s available for installation!\nUse tray menu option %q\n",
			updService.NewVersion.VersionTag(), updService.NewVersion.VersionName(), updateMenuLabel), embeds.GetIconPath())
	if notifyErr != nil {
		logger.Errorf("show notification: new version available: %v", notifyErr)
	}
}
