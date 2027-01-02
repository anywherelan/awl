package main

import "fmt"

type peersMenu struct {
	root, empty, openWebUI menuRow
	items                  []menuRow
}

func newPeersMenu() peersMenu {
	root := newMenuRoot("Peers")
	return peersMenu{
		root:      root,
		empty:     addInfoRow(root.item, "No peers yet"),
		openWebUI: menuRow{item: root.item.AddSubMenuItem("Open Web UI", "")},
	}
}

func peersTitle(online, total int) string {
	if total == 0 {
		return "Peers (0)"
	}
	return fmt.Sprintf("Peers (%d/%d online)", online, total)
}

func (m *peersMenu) refresh(online, offline []string) {
	total := len(online) + len(offline)
	m.root.setTitle(peersTitle(len(online), total))
	m.empty.setVisible(total == 0)
	setEnabled(m.openWebUI.item, total == 0)
	m.openWebUI.setVisible(total == 0)

	// Only the informational rows are reused by position.
	i := 0
	add := func(title string) {
		if i == len(m.items) {
			m.items = append(m.items, addInfoRow(m.root.item, title))
		}
		m.items[i].setTitle(title)
		m.items[i].setVisible(true)
		i++
	}
	group := func(label string, names []string) {
		if len(names) == 0 {
			return
		}
		add(fmt.Sprintf("%s (%d)", label, len(names)))
		for _, name := range names {
			add("    " + name)
		}
	}
	group("Online", online)
	group("Offline", offline)
	for j := i; j < len(m.items); j++ {
		m.items[j].setVisible(false)
	}
}
