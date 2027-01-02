package main

import (
	"fmt"

	"fyne.io/systray"
)

type peersMenu struct {
	root  *systray.MenuItem
	count menuRow
	items []menuRow
}

func (m *peersMenu) setCount(n int) {
	m.count.setTitle(fmt.Sprintf("Peers connected: %d", n))
}

// These rows have no actions, so they can be reused by position.
func (m *peersMenu) refresh(online, offline []string) {
	m.setCount(len(online))
	i := 0
	add := func(title string, enabled bool) {
		if i == len(m.items) {
			m.items = append(m.items, menuRow{item: m.root.AddSubMenuItem(title, ""), title: title})
		}
		row := &m.items[i]
		row.setTitle(title)
		setEnabled(row.item, enabled)
		row.setVisible(true)
		i++
	}
	add("Online peers:", true)
	for _, name := range online {
		add(name, false)
	}
	add("_______________", false)
	add("Offline peers:", true)
	for _, name := range offline {
		add(name, false)
	}
	for j := i; j < len(m.items); j++ {
		m.items[j].setVisible(false)
	}
}
