package main

import (
	"fmt"
	"slices"

	"fyne.io/systray"
)

type peersMenu struct {
	root            *systray.MenuItem
	count           *systray.MenuItem
	items           []*systray.MenuItem
	online, offline []string
}

func (m *peersMenu) setCount(n int) {
	m.count.SetTitle(fmt.Sprintf("Peers connected: %d", n))
}

func (m *peersMenu) refresh(online, offline []string) {
	m.setCount(len(online))
	slices.Sort(online)
	slices.Sort(offline)
	if slices.Equal(m.online, online) && slices.Equal(m.offline, offline) {
		return
	}
	m.online, m.offline = online, offline

	for _, item := range m.items {
		item.Remove()
	}
	m.items = nil

	m.addGroup("Online peers:", online)
	// Workaround due to lack of separators in submenus.
	// https://github.com/getlantern/systray/issues/150
	// https://github.com/getlantern/systray/issues/170
	// TODO: in fyne fork separators should work on linux
	separator := m.root.AddSubMenuItem("_______________", "")
	separator.Disable()
	m.items = append(m.items, separator)
	m.addGroup("Offline peers:", offline)
}

func (m *peersMenu) addGroup(label string, peers []string) {
	m.items = append(m.items, m.root.AddSubMenuItem(label, ""))
	for _, name := range peers {
		item := m.root.AddSubMenuItem(name, "")
		item.Disable()
		m.items = append(m.items, item)
	}
}
