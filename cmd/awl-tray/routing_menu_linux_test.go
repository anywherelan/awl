//go:build linux && !android

package main

import (
	"testing"

	"fyne.io/systray"
)

func TestRoutingMenuKeepsPeerBinding(t *testing.T) {
	// On Linux systray can build the menu in memory without Run or a D-Bus session.
	bound := make(map[string]*systray.MenuItem)
	menu := routingMenu{
		root: newMenuRoot(proxyTitle),
		bindPeer: func(item *systray.MenuItem, id string) {
			if _, exists := bound[id]; exists {
				t.Fatalf("bound peer %q more than once", id)
			}
			bound[id] = item
		},
	}
	t.Cleanup(menu.root.item.Remove)

	b := newRoutingPeer("b", "B", false)
	menu.refresh(routingState{peers: []routingPeer{b}})
	itemB := bound[b.PeerID]
	if itemB == nil || itemB.Disabled() || itemB.Checked() {
		t.Fatal("offline B should be selectable and unchecked")
	}

	// A pending click on B must still target B when Alpha appears ahead of it.
	alpha := newRoutingPeer("a", "Alpha", true)
	menu.refresh(routingState{peers: []routingPeer{alpha, b}, selectedID: b.PeerID})
	itemAlpha := bound[alpha.PeerID]
	if itemAlpha == nil || itemAlpha.Checked() || !itemB.Checked() {
		t.Fatal("expected the original B item to be checked after adding Alpha")
	}

	b.Name = "Renamed"
	menu.refresh(routingState{peers: []routingPeer{alpha, b}, selectedID: alpha.PeerID})
	if itemB.Disabled() || itemB.Checked() || !itemAlpha.Checked() {
		t.Fatal("expected only Alpha to be checked after renaming B and selecting Alpha")
	}

	menu.refresh(routingState{peers: []routingPeer{alpha}, selectedID: alpha.PeerID})
	if !itemB.Disabled() {
		t.Fatal("B remained selectable after losing permission")
	}
	menu.refresh(routingState{peers: []routingPeer{alpha, b}, selectedID: b.PeerID})
	if itemB.Disabled() || !itemB.Checked() || itemAlpha.Checked() {
		t.Fatal("expected the original B item to be enabled and checked after regaining permission")
	}
}

func TestPeersMenuGroups(t *testing.T) {
	menu := newPeersMenu()
	t.Cleanup(menu.root.item.Remove)
	menu.refresh(nil, nil)
	if menu.root.title != "Peers (0)" || menu.empty.hidden || menu.openWebUI.item.Disabled() {
		t.Fatal("an empty list should offer Open Web UI")
	}
	menu.refresh([]string{"Office"}, []string{"Home"})
	if menu.root.title != "Peers (1/2 online)" || !menu.empty.hidden || !menu.openWebUI.hidden {
		t.Fatal("expected the count and peer groups instead of the empty state")
	}
	for i, title := range []string{"Online (1)", "    Office", "Offline (1)", "    Home"} {
		row := menu.items[i]
		if row.title != title || row.hidden || !row.item.Disabled() {
			t.Fatalf("expected informational row %q, got %+v", title, row)
		}
	}
	menu.refresh(nil, []string{"Home"})
	if menu.items[0].title != "Offline (1)" || !menu.items[2].hidden || !menu.items[3].hidden {
		t.Fatal("the empty online group should disappear")
	}
	menu.refresh(nil, nil)
	if menu.empty.hidden || menu.openWebUI.hidden || menu.openWebUI.item.Disabled() || !menu.items[0].hidden {
		t.Fatal("removing the last peer should restore the empty state")
	}
}
