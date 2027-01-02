package main

import (
	"fmt"

	"fyne.io/systray"
	"github.com/libp2p/go-libp2p/core/peer"
)

// routingPeer is a small adapter type so the unified menu can consume
// entity.AvailableProxy and entity.AvailableVPNGateway with one shape.
type routingPeer struct {
	PeerID    string
	PeerName  string
	Connected bool
}

// routingMenuConfig parameterises routingMenu so the same submenu structure
// powers both the SOCKS5 Proxy and the VPN Gateway entries.
//
// Field semantics:
//   - listPeers — current set of valid candidates (offline peers included; the
//     menu shows them disabled). Order is honored by the UI.
//   - currentSelection — peerID + whether routing through that peer is
//     currently active. For SOCKS5: enabled = (peerID != ""). For VPN Gateway:
//     enabled = Conf.VPNGateway.ClientEnabled.
//   - selectPeer / disable — actions invoked from menu clicks. Errors are
//     surfaced via handleErrorWithDialog; the menu reconciles to the new
//     state on the subsequent refresh().
//   - serveLabel / serveCurrent / serveSet — present only for the VPN gateway
//     menu's "Serve as VPN gateway" toggle. serveLabel == "" disables the
//     toggle entirely (proxy menu has no analogue).
type routingMenuConfig struct {
	noneLabel  string
	emptyLabel string
	serveLabel string

	listPeers        func() []routingPeer
	currentSelection func() (peerID string, enabled bool)
	selectPeer       func(peerID string) error
	disable          func()
	serveCurrent     func() bool
	serveSet         func(bool) error
}

// routingMenu owns one top-level submenu (Proxy or VPN Gateway) and reconciles
// its contents with Application state on each refresh.
//
// Architecture note — fyne/systray on Linux (libdbusmenu/AppIndicator) does not
// survive dynamic Remove(): after Remove() the desktop side keeps rendering the
// old item, clicks on it arrive with an ID that no longer exists, and the click
// is dropped with "systray error: no menu item with ID N" (see fyne-io/systray
// PR #102 / issue #72). To stay clear of it, after the initial build we never
// Remove() anything: static items (info rows, None, serve) are created once,
// and the peer area is an append-only pool of slots. Each click looks up the
// current peer for its slot.
//
// Layout (top-to-bottom inside the submenu):
//
//	Public IP: …          ← info row 1 (Hide() when nothing selected)
//	Ping: …               ← info row 2
//	Via relay: …          ← info row 3
//	_______________
//	None (no proxy / disabled)
//	_______________       ← gateway only
//	Serve as exit node    ← gateway only
//	_______________
//	No proxies available  ← empty-state, Show() iff len(peers)==0
//	peer A                ← peer slots, append-only
//	peer B
//	…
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
	// emptySubmenu is shown only when len(peers)==0. Note that hidden peer
	// slots (left over from a previous larger peer set) coexist with it
	// without conflict — they're Hide()d, so the user only sees the
	// "No proxies available" row.
	emptySubmenu *systray.MenuItem

	peerSlots []*systray.MenuItem
	slotPeers []routingPeer // parallel to peerSlots; zero value == slot is hidden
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
	peers := m.cfg.listPeers()
	selectedPeerID, enabled := m.cfg.currentSelection()
	serving := m.cfg.serveCurrent != nil && m.cfg.serveCurrent()
	info := m.readInfo(enabled, selectedPeerID)
	m.tray.serverMu.RUnlock()

	if m.noneSubmenu == nil {
		m.initialBuild()
	}
	setChecked(m.noneSubmenu, !enabled)
	if m.serveSubmenu != nil {
		setChecked(m.serveSubmenu, serving)
	}

	if len(peers) == 0 {
		m.emptySubmenu.Show()
	} else {
		m.emptySubmenu.Hide()
	}

	// Grow the slot pool to cover len(peers). Slots are created once and never
	// removed; spare slots beyond len(peers) are hidden below.
	for len(m.peerSlots) < len(peers) {
		idx := len(m.peerSlots)
		slot := m.root.AddSubMenuItemCheckbox("", "", false)
		m.peerSlots = append(m.peerSlots, slot)
		m.slotPeers = append(m.slotPeers, routingPeer{})
		m.onClick(slot, func() error {
			if id := m.slotPeers[idx].PeerID; id != "" {
				return m.cfg.selectPeer(id)
			}
			return nil
		})
	}

	for i, slot := range m.peerSlots {
		if i >= len(peers) {
			m.slotPeers[i] = routingPeer{}
			slot.Hide()
			continue
		}
		p := peers[i]
		m.slotPeers[i] = p
		label := p.PeerName
		if !p.Connected {
			label += " (offline)"
		}
		slot.SetTitle(label)
		if p.Connected {
			slot.Enable()
		} else {
			slot.Disable()
		}
		setChecked(slot, enabled && p.PeerID == selectedPeerID)
		slot.Show()
	}

	m.refreshInfoRows(info)
}

// initialBuild lays out the static items (info rows, separator, None, optional
// serve, empty-state) exactly once. Peer slots are created lazily on demand
// in refresh() — they always live at the bottom of the submenu because the
// systray API has no insert-at-index, only append.
func (m *routingMenu) initialBuild() {
	m.infoIPSubmenu = m.root.AddSubMenuItem("", "")
	m.infoIPSubmenu.Disable()
	m.infoPingSubmenu = m.root.AddSubMenuItem("", "")
	m.infoPingSubmenu.Disable()
	m.infoRelaySubmenu = m.root.AddSubMenuItem("", "")
	m.infoRelaySubmenu.Disable()
	m.infoSeparator = m.root.AddSubMenuItem("_______________", "")
	m.infoSeparator.Disable()

	m.noneSubmenu = m.root.AddSubMenuItemCheckbox(m.cfg.noneLabel, "", false)
	m.onClick(m.noneSubmenu, func() error {
		m.cfg.disable()
		return nil
	})

	if m.cfg.serveLabel != "" {
		m.serveSeparator = m.root.AddSubMenuItem("_______________", "")
		m.serveSeparator.Disable()
		m.serveSubmenu = m.root.AddSubMenuItemCheckbox(m.cfg.serveLabel, "", false)
		m.onClick(m.serveSubmenu, func() error {
			return m.cfg.serveSet(!m.cfg.serveCurrent())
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

func (m *routingMenu) readInfo(enabled bool, selectedPeerID string) routingInfo {
	if !enabled || selectedPeerID == "" {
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
