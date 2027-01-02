package main

import (
	"bytes"
	"context"
	"image"
	"runtime"
	"strings"

	"fyne.io/systray"
	ico "github.com/Kodeworks/golang-image-ico"

	"github.com/anywherelan/awl"
	"github.com/anywherelan/awl/embeds"
	"github.com/anywherelan/awl/service"
)

// Tray owns the server and menu state for the lifetime of the tray icon.
type Tray struct {
	ctx      context.Context
	cancel   context.CancelFunc
	commands chan func()

	server      server
	menuChanged <-chan struct{}

	installing bool
	tooltip    string

	statusMenu      *systray.MenuItem
	openBrowserMenu *systray.MenuItem
	startStopMenu   *systray.MenuItem
	restartMenu     *systray.MenuItem
	updateMenu      *systray.MenuItem
	editConfigMenu  *systray.MenuItem

	peers   peersMenu
	proxy   *routingMenu
	gateway *routingMenu // nil when the VPN gateway client is unsupported
}

const updateMenuLabel = "Check for updates"

func newTray() *Tray {
	ctx, cancel := context.WithCancel(context.Background())
	return &Tray{
		ctx:      ctx,
		cancel:   cancel,
		commands: make(chan func()),
		server:   server{initApp: initServer},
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
		case <-t.menuChanged:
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
		if t.server.current() == app {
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
				app, ok := t.server.tryCurrent()
				if !ok {
					continue
				}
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
	t.setTooltip("Anywherelan")

	t.statusMenu = systray.AddMenuItem("", "")
	t.statusMenu.Disable()

	t.openBrowserMenu = systray.AddMenuItem("Open Web UI", "")
	t.onClick(t.openBrowserMenu, t.onClickOpenWebUI)
	systray.AddSeparator()

	t.peers = newPeersMenu()
	t.onClick(t.peers.root.item, t.refresh)
	t.onClick(t.peers.openWebUI.item, t.onClickOpenWebUI)

	t.proxy = &routingMenu{
		root:     newMenuRoot(proxyTitle),
		bindPeer: t.bindProxy,
	}
	t.onClick(t.proxy.root.item, t.refresh)

	if service.VPNGatewayClientSupported() == nil {
		t.gateway = &routingMenu{
			root:      newMenuRoot(gatewayTitle),
			isGateway: true,
			bindPeer:  t.bindGateway,
		}
		if service.VPNGatewayServerSupported() == nil {
			t.gateway.bindServe = t.bindServe
		}
		t.onClick(t.gateway.root.item, t.refresh)
	}
	systray.AddSeparator()

	t.startStopMenu = systray.AddMenuItem("", "")
	t.onClick(t.startStopMenu, func() {
		t.changeServer(t.server.current() == nil)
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

func (t *Tray) changeServer(start bool) {
	// An outstanding update check owns its menu item until it finishes.
	checking := t.updateMenu.Disabled()
	t.disableServerActions()
	changed, err := t.server.replace(t.ctx, start)
	t.menuChanged = changed
	if t.ctx.Err() != nil {
		return
	}
	if !checking {
		t.updateMenu.Enable()
	}
	t.showServerStatus()
	if err != nil {
		go handleErrorWithDialog(err)
	}
}

func (t *Tray) disableServerActions() {
	t.startStopMenu.Disable()
	t.restartMenu.Disable()
	t.editConfigMenu.Disable()
	t.updateMenu.Disable()
	t.openBrowserMenu.Disable()
	t.peers.root.item.Disable()
	t.proxy.root.item.Disable()
	if t.gateway != nil {
		t.gateway.root.item.Disable()
	}
}

func (t *Tray) showServerStatus() {
	t.editConfigMenu.Enable()
	if t.server.current() == nil {
		t.statusMenu.SetTitle("Server stopped")
		t.setTooltip("Anywherelan • Server stopped")
		t.peers.root.setTitle("Peers")
		t.proxy.root.setTitle(proxyTitle)
		if t.gateway != nil {
			t.gateway.root.setTitle(gatewayTitle)
		}
		t.startStopMenu.SetTitle("Start server")
		t.startStopMenu.Enable()
		return
	}
	t.refresh()
	t.statusMenu.SetTitle("Server running")
	t.openBrowserMenu.Enable()
	t.peers.root.item.Enable()
	t.proxy.root.item.Enable()
	if t.gateway != nil {
		t.gateway.root.item.Enable()
	}
	t.startStopMenu.SetTitle("Stop server")
	t.startStopMenu.Enable()
	t.restartMenu.Enable()
}

// TrayOpenedCh can miss an opening while the loop is busy. Keep all
// three menus up to date on connection changes as well.
func (t *Tray) refresh() {
	state, ok := t.server.snapshot()
	if !ok {
		return
	}
	t.peers.refresh(state.online, state.offline)
	t.proxy.refresh(state.proxy)
	tooltip := "Anywherelan • Server running"
	if t.gateway != nil {
		t.gateway.refresh(state.gateway)
		if state.gateway.selectedID != "" {
			tooltip += "\n" + t.gateway.root.title
		}
	}
	t.setTooltip(tooltip)
}

func (t *Tray) setTooltip(title string) {
	if t.tooltip != title {
		systray.SetTooltip(title)
		t.tooltip = title
	}
}

func (t *Tray) bindProxy(item *systray.MenuItem, id string) {
	t.onClick(item, func() {
		t.handleRoutingResult(t.server.selectProxy(id))
	})
}

func (t *Tray) bindGateway(item *systray.MenuItem, id string) {
	t.onClick(item, func() {
		t.handleRoutingResult(t.server.selectGateway(id))
	})
}

func (t *Tray) bindServe(item *systray.MenuItem) {
	t.onClick(item, func() {
		t.handleRoutingResult(t.server.setServing(!item.Checked()))
	})
}

// Successful changes reach the menu through RoutingChanged. A failed
// selection can mean the displayed peer has already lost permission.
func (t *Tray) handleRoutingResult(err error) {
	if err != nil {
		go handleErrorWithDialog(err)
		t.refresh()
	}
}

// systray exposes Checked and Disabled, but has no getters for title or
// visibility. Remember those two properties to avoid redundant native writes.
type menuRow struct {
	item   *systray.MenuItem
	title  string
	hidden bool
}

func newMenuRoot(title string) menuRow {
	return menuRow{item: systray.AddMenuItem(title, ""), title: title}
}

func addInfoRow(parent *systray.MenuItem, title string) menuRow {
	item := parent.AddSubMenuItem(menuTitle(title), "")
	item.Disable()
	return menuRow{item: item, title: title}
}

// Windows interprets a single ampersand as a keyboard mnemonic.
func menuTitle(title string) string {
	if runtime.GOOS == "windows" {
		return strings.ReplaceAll(title, "&", "&&")
	}
	return title
}

func (r *menuRow) setTitle(title string) {
	if r.title != title {
		r.item.SetTitle(menuTitle(title))
		r.title = title
	}
}

func (r *menuRow) setVisible(visible bool) {
	if visible && r.hidden {
		r.item.Show()
	} else if !visible && !r.hidden {
		r.item.Hide()
	}
	r.hidden = !visible
}

func setEnabled(item *systray.MenuItem, enabled bool) {
	if enabled && item.Disabled() {
		item.Enable()
	} else if !enabled && !item.Disabled() {
		item.Disable()
	}
}
