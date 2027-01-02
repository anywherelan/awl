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
	info       routingInfo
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

	infoIP, infoPing, infoRelay, infoSeparator menuRow

	noneSubmenu  *systray.MenuItem
	serveSubmenu *systray.MenuItem
	emptySubmenu menuRow

	peerItems map[string]*menuRow
	shown     routingState
}

func (m *routingMenu) refresh(state routingState) {
	first := m.noneSubmenu == nil
	if first {
		m.initialBuild()
	}
	setChecked(m.noneSubmenu, state.selectedID == "")
	if m.serveSubmenu != nil {
		setChecked(m.serveSubmenu, state.serving)
	}

	if first || !state.sameChoices(m.shown) {
		m.emptySubmenu.setVisible(len(state.peers) == 0)
		m.refreshPeers(state.peers, state.selectedID)
	}
	state = state.withPingThreshold(m.shown)
	if first || state.selectedID != m.shown.selectedID || state.info != m.shown.info {
		m.refreshInfoRows(state.selectedID != "", state.info)
	}
	m.shown = state
}

func (m *routingMenu) refreshPeers(peers []routingPeer, selectedID string) {
	visible := make(map[string]bool, len(peers))
	for _, p := range peers {
		id := p.PeerID
		visible[id] = true
		row := m.peerItems[id]
		if row == nil {
			title := p.label()
			item := m.root.AddSubMenuItemCheckbox(title, "", id == selectedID)
			row = &menuRow{item: item, title: title}
			m.peerItems[id] = row
			m.bindPeer(item, id)
		} else {
			row.setTitle(p.label())
		}
		setEnabled(row.item, p.Enabled)
		setChecked(row.item, id == selectedID)
		row.setVisible(true)
	}

	// Hide keeps the original click binding if permission is granted again.
	// Remove closes ClickedCh and can race with a pending native click.
	for _, p := range m.shown.peers {
		if !visible[p.PeerID] {
			row := m.peerItems[p.PeerID]
			setEnabled(row.item, false)
			row.setVisible(false)
		}
	}
}

func (m *routingMenu) initialBuild() {
	m.peerItems = make(map[string]*menuRow)
	infoRow := func(title string) menuRow {
		item := m.root.AddSubMenuItem(title, "")
		item.Disable()
		return menuRow{item: item, title: title}
	}
	m.infoIP = infoRow("")
	m.infoPing = infoRow("")
	m.infoRelay = infoRow("")
	m.infoSeparator = infoRow("_______________")

	m.noneSubmenu = m.root.AddSubMenuItemCheckbox(m.noneLabel, "", false)
	m.bindPeer(m.noneSubmenu, "")

	if m.bindServe != nil {
		m.root.AddSubMenuItem("_______________", "").Disable()
		m.serveSubmenu = m.root.AddSubMenuItemCheckbox("Serve as VPN gateway", "", false)
		m.bindServe(m.serveSubmenu)
	}

	m.root.AddSubMenuItem("_______________", "").Disable()
	m.emptySubmenu = infoRow(m.emptyLabel)
}

func (m *routingMenu) refreshInfoRows(selected bool, info routingInfo) {
	if selected {
		m.infoIP.setTitle("Public IP: " + cmp.Or(info.publicIP, "unknown"))
		m.infoPing.setTitle(info.pingLabel())
		if info.connected {
			relay := "Via relay: no"
			if info.viaRelay {
				relay = "Via relay: yes"
			}
			m.infoRelay.setTitle(relay)
		}
	}
	m.infoIP.setVisible(selected)
	m.infoPing.setVisible(selected)
	m.infoRelay.setVisible(selected && info.connected)
	m.infoSeparator.setVisible(selected)
}

func (s routingState) sameChoices(other routingState) bool {
	return s.selectedID == other.selectedID && slices.Equal(s.peers, other.peers)
}

// Compare with the last displayed ping so small changes can accumulate.
// A new peer or route always gets its own reading.
func (s routingState) withPingThreshold(shown routingState) routingState {
	now, prev := s.info, shown.info
	delta := now.ping.Truncate(time.Millisecond) - prev.ping.Truncate(time.Millisecond)
	if s.selectedID == shown.selectedID && now.connected && prev.connected &&
		now.viaRelay == prev.viaRelay && now.publicIP == prev.publicIP &&
		now.ping > 0 && prev.ping > 0 && delta.Abs() < 20*time.Millisecond {
		s.info.ping = prev.ping
	}
	return s
}

func (info routingInfo) pingLabel() string {
	if !info.connected {
		return "Status: disconnected"
	}
	if info.ping <= 0 {
		return "Ping: —"
	}
	return fmt.Sprintf("Ping: %d ms", info.ping.Milliseconds())
}

func setChecked(m *systray.MenuItem, on bool) {
	if m.Checked() == on {
		return
	}
	if on {
		m.Check()
	} else {
		m.Uncheck()
	}
}
