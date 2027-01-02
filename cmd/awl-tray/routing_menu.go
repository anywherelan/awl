package main

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"fyne.io/systray"
)

const (
	proxyTitle   = "SOCKS5 proxy"
	gatewayTitle = "VPN Gateway"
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
	peers         []routingPeer
	selectedID    string
	listenAddress string // SOCKS5 only
	serving       bool   // VPN gateway only
	vpnDisabled   bool
	info          routingInfo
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
	root      menuRow
	isGateway bool
	bindPeer  func(item *systray.MenuItem, peerID string) // empty ID clears the selection
	bindServe func(item *systray.MenuItem)                // nil when serving is unsupported

	serveSubmenu               *systray.MenuItem
	listener, infoIP, infoPing menuRow
	noneSubmenu, emptySubmenu  menuRow

	peerItems map[string]*menuRow
	shown     routingState
}

func (m *routingMenu) title(state routingState) string {
	if m.isGateway {
		return gatewayTitle + " • " + state.selectionLabel("Off")
	}
	if state.listenAddress == "" {
		return proxyTitle + " • Stopped"
	}
	return proxyTitle + " • " + state.selectionLabel("None")
}

func (s routingState) selectionLabel(none string) string {
	if s.selectedID == "" {
		return none
	}
	selected := routingPeer{Name: s.selectedID, Status: "unavailable"}
	for _, p := range s.peers {
		if p.PeerID == s.selectedID {
			selected = p
			break
		}
	}
	// Shorten only the name in the parent menu. Keep the status intact.
	if name := []rune(selected.Name); len(name) > 15 {
		selected.Name = strings.TrimSpace(string(name[:14])) + "…"
	}
	return selected.label()
}

func (m *routingMenu) refresh(state routingState) {
	first := m.noneSubmenu.item == nil
	if first {
		m.initialBuild()
	}
	m.root.setTitle(m.title(state))
	if m.serveSubmenu != nil {
		setChecked(m.serveSubmenu, state.serving)
		setEnabled(m.serveSubmenu, !state.vpnDisabled || state.serving)
	}
	if first || !state.sameChoices(m.shown) {
		empty := len(state.peers) == 0 && state.selectedID == ""
		m.emptySubmenu.setVisible(empty)
		setChecked(m.noneSubmenu.item, state.selectedID == "")
		setEnabled(m.noneSubmenu.item, !empty && (!state.vpnDisabled || state.selectedID != ""))
		m.noneSubmenu.setVisible(!empty)
		m.refreshPeers(state)
	}
	state = state.withPingThreshold(m.shown)
	m.refreshInfoRows(state)
	m.shown = state
}

func (m *routingMenu) refreshPeers(state routingState) {
	visible := make(map[string]bool, len(state.peers))
	for _, p := range state.peers {
		id := p.PeerID
		visible[id] = true
		row := m.peerItems[id]
		if row == nil {
			title := p.label()
			item := m.root.item.AddSubMenuItemCheckbox(menuTitle(title), "", id == state.selectedID)
			row = &menuRow{item: item, title: title}
			m.peerItems[id] = row
			m.bindPeer(item, id)
		} else {
			row.setTitle(p.label())
		}
		setEnabled(row.item, p.Enabled && !state.vpnDisabled)
		setChecked(row.item, id == state.selectedID)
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
	root := m.root.item
	if m.bindServe != nil {
		m.serveSubmenu = root.AddSubMenuItemCheckbox("Serve as VPN gateway", "", false)
		m.bindServe(m.serveSubmenu)
		root.AddSeparator()
	}
	if !m.isGateway {
		m.listener = addInfoRow(root, "")
	}
	m.infoIP = addInfoRow(root, "")
	m.infoPing = addInfoRow(root, "")
	root.AddSeparator()

	none, empty := "None", "No proxies available"
	if m.isGateway {
		none, empty = "No gateway", "No VPN gateways available"
	}
	m.noneSubmenu.item = root.AddSubMenuItemCheckbox(none, "", false)
	m.bindPeer(m.noneSubmenu.item, "")
	m.emptySubmenu = addInfoRow(root, empty)
}

func (m *routingMenu) refreshInfoRows(state routingState) {
	if !m.isGateway {
		title := "SOCKS5 listener stopped"
		if state.listenAddress != "" {
			title = "Listening: " + state.listenAddress
		}
		m.listener.setTitle(title)
	}

	// Native separators cannot be hidden. Keep the gateway information
	// section populated even when no peer is selected.
	selected := state.selectedID != ""
	switch {
	case state.vpnDisabled:
		m.infoIP.setTitle("VPN interface disabled")
	case selected:
		m.infoIP.setTitle("Public IP: " + cmp.Or(state.info.publicIP, "unknown"))
	case m.isGateway:
		m.infoIP.setTitle("Route internet traffic through…")
	}
	m.infoIP.setVisible(m.isGateway || selected)
	ping := state.info.pingLabel()
	if selected && !state.vpnDisabled && ping != "" {
		m.infoPing.setTitle(ping)
		m.infoPing.setVisible(true)
	} else {
		m.infoPing.setVisible(false)
	}
}

func (s routingState) sameChoices(other routingState) bool {
	return s.selectedID == other.selectedID && s.vpnDisabled == other.vpnDisabled && slices.Equal(s.peers, other.peers)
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
		return ""
	}
	path := "direct"
	if info.viaRelay {
		path = "via relay"
	}
	if info.ping <= 0 {
		return "Ping: — • " + path
	}
	return fmt.Sprintf("Ping: %d ms • %s", info.ping.Milliseconds(), path)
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
