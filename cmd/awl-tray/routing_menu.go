package main

import (
	"cmp"
	"fmt"
	"slices"
	"time"

	"fyne.io/systray"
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

type routingState struct {
	peers      []routingPeer
	selectedID string
	serving    bool
	info       *routingInfo
}

type routingInfo struct {
	publicIP  string
	connected bool
	ping      time.Duration
	viaRelay  bool
}

// routingMenu owns one submenu (Proxy or VPN Gateway). A desktop panel
// can deliver a click after the list has changed. Never reuse an item's
// native ID for another peer, even if the old peer is no longer listed.
type routingMenu struct {
	root                  *systray.MenuItem
	noneLabel, emptyLabel string
	bindPeer              func(item *systray.MenuItem, peerID string) // empty ID clears the selection
	bindServe             func(item *systray.MenuItem)                // nil when serving is unsupported

	infoIPSubmenu    *systray.MenuItem
	infoPingSubmenu  *systray.MenuItem
	infoRelaySubmenu *systray.MenuItem
	infoSeparator    *systray.MenuItem

	noneSubmenu  *systray.MenuItem
	serveSubmenu *systray.MenuItem
	emptySubmenu *systray.MenuItem

	peerItems map[string]*systray.MenuItem
	visible   map[string]bool
}

func (m *routingMenu) refresh(state routingState) {
	if m.noneSubmenu == nil {
		m.initialBuild()
	}
	setChecked(m.noneSubmenu, state.selectedID == "")
	if m.serveSubmenu != nil {
		setChecked(m.serveSubmenu, state.serving)
	}

	if len(state.peers) == 0 {
		m.emptySubmenu.Show()
	} else {
		m.emptySubmenu.Hide()
	}

	m.refreshPeers(state.peers, state.selectedID)
	m.refreshInfoRows(state.info)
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
			m.bindPeer(item, id)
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

	m.noneSubmenu = m.root.AddSubMenuItemCheckbox(m.noneLabel, "", false)
	m.bindPeer(m.noneSubmenu, "")

	if m.bindServe != nil {
		m.root.AddSubMenuItem("_______________", "").Disable()
		m.serveSubmenu = m.root.AddSubMenuItemCheckbox("Serve as VPN gateway", "", false)
		m.bindServe(m.serveSubmenu)
	}

	m.root.AddSubMenuItem("_______________", "").Disable()
	m.emptySubmenu = m.root.AddSubMenuItem(m.emptyLabel, "")
	m.emptySubmenu.Disable()
}

func (m *routingMenu) refreshInfoRows(info *routingInfo) {
	if info == nil {
		m.infoIPSubmenu.Hide()
		m.infoPingSubmenu.Hide()
		m.infoRelaySubmenu.Hide()
		m.infoSeparator.Hide()
		return
	}
	m.infoIPSubmenu.SetTitle("Public IP: " + cmp.Or(info.publicIP, "unknown"))
	m.infoIPSubmenu.Show()
	ping := "Status: disconnected"
	if info.connected {
		ping = "Ping: —"
		if info.ping > 0 {
			ping = fmt.Sprintf("Ping: %d ms", info.ping.Milliseconds())
		}
	}
	m.infoPingSubmenu.SetTitle(ping)
	m.infoPingSubmenu.Show()
	if !info.connected {
		m.infoRelaySubmenu.Hide()
	} else {
		relay := "Via relay: no"
		if info.viaRelay {
			relay = "Via relay: yes"
		}
		m.infoRelaySubmenu.SetTitle(relay)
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
