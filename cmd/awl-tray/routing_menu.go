package main

import (
	"cmp"
	"fmt"
	"slices"

	"fyne.io/systray"
	"github.com/libp2p/go-libp2p/core/peer"
)

type routingPeer struct {
	PeerID  string
	Name    string
	Status  string
	Enabled bool
}

func newRoutingPeer(id, name string, connected bool) routingPeer {
	// Offline peers are still selectable.
	p := routingPeer{PeerID: id, Name: cmp.Or(name, id), Enabled: true}
	if !connected {
		p.Status = "offline"
	}
	return p
}

func (p routingPeer) label() string {
	if p.Status != "" {
		return p.Name + " (" + p.Status + ")"
	}
	return p.Name
}

type routingMenuConfig struct {
	noneLabel  string
	emptyLabel string
	serveLabel string

	listPeers    func() (peers []routingPeer, selectedID string)
	selectPeer   func(peerID string) error // empty ID clears the selection
	serveCurrent func() bool
	serveSet     func(bool) error
}

// routingMenu owns one submenu (Proxy or VPN Gateway). A desktop panel
// can deliver a click after the list has changed. Never reuse an item's
// native ID for another peer, even if the old peer is no longer listed.
type routingMenu struct {
	tray *Tray
	root *systray.MenuItem
	cfg  routingMenuConfig

	infoIPSubmenu    *systray.MenuItem
	infoPingSubmenu  *systray.MenuItem
	infoRelaySubmenu *systray.MenuItem
	infoSeparator    *systray.MenuItem

	// noneSubmenu doubles as the "initialBuild has run" sentinel — until
	// the first refresh() it is nil; after that it (and every other static
	// field above and below) is non-nil for the rest of the menu's life.
	noneSubmenu    *systray.MenuItem
	serveSeparator *systray.MenuItem // nil if cfg.serveLabel == ""
	serveSubmenu   *systray.MenuItem // nil if cfg.serveLabel == ""
	peersSeparator *systray.MenuItem
	emptySubmenu   *systray.MenuItem

	peerItems map[string]*systray.MenuItem
	visible   map[string]bool
}

func (t *Tray) newRoutingMenu(root *systray.MenuItem, cfg routingMenuConfig) *routingMenu {
	return &routingMenu{tray: t, root: root, cfg: cfg}
}

func (m *routingMenu) refresh() {
	if m == nil || m.root == nil {
		return
	}
	m.tray.serverMu.RLock()
	if m.tray.app == nil {
		m.tray.serverMu.RUnlock()
		return
	}
	peers, selectedPeerID := m.cfg.listPeers()
	serving := m.cfg.serveCurrent != nil && m.cfg.serveCurrent()
	info := m.readInfo(selectedPeerID)
	m.tray.serverMu.RUnlock()

	if m.noneSubmenu == nil {
		m.initialBuild()
	}
	setChecked(m.noneSubmenu, selectedPeerID == "")
	if m.serveSubmenu != nil {
		setChecked(m.serveSubmenu, serving)
	}

	if len(peers) == 0 {
		m.emptySubmenu.Show()
	} else {
		m.emptySubmenu.Hide()
	}

	m.refreshPeers(peers, selectedPeerID)
	m.refreshInfoRows(info)
}

func (m *routingMenu) refreshPeers(peers []routingPeer, selectedID string) {
	// Sort the first batch by name regardless of connectivity. Later
	// arrivals append without moving any existing action under the cursor.
	if len(m.peerItems) == 0 {
		slices.SortFunc(peers, func(a, b routingPeer) int {
			return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.PeerID, b.PeerID))
		})
	}

	visible := make(map[string]bool, len(peers))
	for _, p := range peers {
		id := p.PeerID
		visible[id] = true
		item := m.peerItems[id]
		if item == nil {
			item = m.root.AddSubMenuItemCheckbox(p.label(), "", false)
			m.peerItems[id] = item
			m.onClick(item, func() error { return m.cfg.selectPeer(id) })
		} else {
			item.SetTitle(p.label())
		}
		if p.Enabled {
			item.Enable()
		} else {
			item.Disable()
		}
		setChecked(item, id == selectedID)
		if !m.visible[id] {
			item.Show()
		}
	}

	// Hide keeps the original click binding if permission is granted again.
	// Remove closes ClickedCh and can race with a pending native click.
	for id := range m.visible {
		if !visible[id] {
			item := m.peerItems[id]
			item.Disable()
			item.Hide()
		}
	}
	m.visible = visible
}

func (m *routingMenu) initialBuild() {
	m.peerItems = make(map[string]*systray.MenuItem)
	m.infoIPSubmenu = m.root.AddSubMenuItem("", "")
	m.infoIPSubmenu.Disable()
	m.infoPingSubmenu = m.root.AddSubMenuItem("", "")
	m.infoPingSubmenu.Disable()
	m.infoRelaySubmenu = m.root.AddSubMenuItem("", "")
	m.infoRelaySubmenu.Disable()
	m.infoSeparator = m.root.AddSubMenuItem("_______________", "")
	m.infoSeparator.Disable()

	m.noneSubmenu = m.root.AddSubMenuItemCheckbox(m.cfg.noneLabel, "", false)
	m.onClick(m.noneSubmenu, func() error { return m.cfg.selectPeer("") })

	if m.cfg.serveLabel != "" {
		m.serveSeparator = m.root.AddSubMenuItem("_______________", "")
		m.serveSeparator.Disable()
		m.serveSubmenu = m.root.AddSubMenuItemCheckbox(m.cfg.serveLabel, "", false)
		m.onClick(m.serveSubmenu, func() error {
			// The API may already have made the change shown by this click.
			shown := m.serveSubmenu.Checked()
			if shown != m.cfg.serveCurrent() {
				return nil
			}
			return m.cfg.serveSet(!shown)
		})
	}

	m.peersSeparator = m.root.AddSubMenuItem("_______________", "")
	m.peersSeparator.Disable()

	m.emptySubmenu = m.root.AddSubMenuItem(m.cfg.emptyLabel, "")
	m.emptySubmenu.Disable()
}

func (m *routingMenu) onClick(item *systray.MenuItem, action func() error) {
	m.tray.onClick(item, func() {
		m.tray.serverMu.RLock()
		if m.tray.app == nil {
			m.tray.serverMu.RUnlock()
			return
		}
		err := action()
		m.tray.serverMu.RUnlock()
		if err != nil {
			go handleErrorWithDialog(err)
		}
		m.refresh()
	})
}

type routingInfo struct {
	publicIP, ping, relay string
}

func (m *routingMenu) readInfo(selectedPeerID string) routingInfo {
	if selectedPeerID == "" {
		return routingInfo{}
	}
	pid, err := peer.Decode(selectedPeerID)
	if err != nil {
		return routingInfo{}
	}

	p2p := m.tray.app.P2p
	info := routingInfo{publicIP: p2p.PeerPublicIP(pid)}
	if info.publicIP == "" {
		info.publicIP = "unknown"
	}
	if !p2p.IsConnected(pid) {
		info.ping = "Status: disconnected"
		return info
	}
	info.ping = "Ping: —"
	if ping := p2p.GetPeerLatency(pid); ping > 0 {
		info.ping = fmt.Sprintf("Ping: %d ms", ping.Milliseconds())
	}
	info.relay = "Via relay: no"
	if !p2p.HasDirectConnection(pid) {
		info.relay = "Via relay: yes"
	}
	return info
}

func (m *routingMenu) refreshInfoRows(info routingInfo) {
	if info.publicIP == "" {
		m.infoIPSubmenu.Hide()
		m.infoPingSubmenu.Hide()
		m.infoRelaySubmenu.Hide()
		m.infoSeparator.Hide()
		return
	}
	m.infoIPSubmenu.SetTitle("Public IP: " + info.publicIP)
	m.infoIPSubmenu.Show()
	m.infoPingSubmenu.SetTitle(info.ping)
	m.infoPingSubmenu.Show()
	if info.relay == "" {
		m.infoRelaySubmenu.Hide()
	} else {
		m.infoRelaySubmenu.SetTitle(info.relay)
		m.infoRelaySubmenu.Show()
	}
	m.infoSeparator.Show()
}

func setChecked(m *systray.MenuItem, on bool) {
	if on {
		m.Check()
	} else {
		m.Uncheck()
	}
}
