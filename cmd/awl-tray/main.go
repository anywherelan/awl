package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"fyne.io/systray"
	"github.com/gen2brain/beeep"
	"github.com/ipfs/go-log/v2"
	"github.com/libp2p/go-libp2p/core/network"

	"github.com/anywherelan/awl"
	"github.com/anywherelan/awl/awldns"
	"github.com/anywherelan/awl/awlevent"
	"github.com/anywherelan/awl/cli"
	"github.com/anywherelan/awl/config"
	"github.com/anywherelan/awl/embeds"
)

const appType = config.AppTypeAwlTray

var logger = log.Logger("awl/tray")

func main() {
	cli.New(appType).Run()

	initOSSpecificHacks()

	t := newTray()
	systray.Run(t.onReady, t.onExit)
}

func (t *Tray) onReady() {
	quitCh := make(chan os.Signal, 1)
	signal.Notify(quitCh, os.Interrupt, syscall.SIGTERM, syscall.SIGQUIT)
	go func() {
		sig := <-quitCh
		logger.Infof("received exit signal '%s'", sig)
		go t.quit()

		sig = <-quitCh
		logger.Fatalf("duplicate exit signal %s: terminating", sig)
	}()

	// Linux waits for onReady to return before serving GetLayout.
	t.initTray()
	t.changeServer(true)
	if t.ctx.Err() != nil {
		return
	}
	go t.autoCheckUpdates()
	go t.run()
}

func (t *Tray) quit() {
	t.shutdown()
	systray.Quit()
}

func (t *Tray) onExit() {
	t.shutdown()
	_ = embeds.RemoveIconIfNeeded()
}

func (t *Tray) shutdown() {
	t.cancel()
	// Close can hang, for example on the iptables lock.
	timer := time.AfterFunc(15*time.Second, func() {
		logger.Fatal("exit timeout reached: terminating")
	})
	defer timer.Stop()

	// On macOS onExit runs on the main thread. A menu setter may be
	// waiting for that thread, so wait only for work using the server.
	t.serverMu.Lock()
	defer t.serverMu.Unlock()
	t.stopServer()
}

// The pointer identifies the server a command belongs to. Hold serverMu
// while using its services. The config has its own lock.
func (t *Tray) currentServer() *awl.Application {
	t.serverMu.RLock()
	defer t.serverMu.RUnlock()
	return t.app
}

func (t *Tray) changeServer(start bool) {
	// An outstanding update check owns its menu item until it finishes.
	checking := t.updateMenu.Disabled()
	t.disableServerActions()
	err := t.replaceServer(start)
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

// Only the menu loop starts servers. System exit can stop one directly,
// so never call systray while holding serverMu.
func (t *Tray) replaceServer(start bool) error {
	t.serverMu.Lock()
	defer t.serverMu.Unlock()

	t.peerChanged = nil
	t.stopServer()
	if !start || t.ctx.Err() != nil {
		return nil
	}
	app, err := startServer(t.initApp)
	if err != nil {
		return err
	}
	if t.ctx.Err() != nil {
		closeServer(app)
		return nil
	}

	ctx, cancel := context.WithCancel(app.Ctx())
	t.unsubscribe = cancel
	t.peerChanged = subscribeToConnections(ctx, app)
	subscribeToNotifications(ctx, app)
	t.app = app
	return nil
}

// Caller holds serverMu.
func (t *Tray) stopServer() {
	if t.unsubscribe != nil {
		t.unsubscribe()
		t.unsubscribe = nil
	}
	old := t.app
	t.app = nil
	closeServer(old)
}

func startServer(init func(*awl.Application) error) (_ *awl.Application, err error) {
	app := awl.New()
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("recovered panic from starting app: %v", recovered)
		}
		if err != nil {
			closeServer(app)
		}
	}()
	if err := init(app); err != nil {
		return nil, err
	}
	return app, nil
}

func initServer(app *awl.Application) error {
	app.SetupLoggerAndConfig(appType)
	err := func() error {
		release, err := embeds.PrepareWintun()
		if err != nil {
			return err
		}
		defer release()
		return app.Init(context.Background(), nil)
	}()
	if err != nil {
		return fmt.Errorf("failed to start server: %w", err)
	}
	app.Api.SetupFrontend(awl.FrontendStatic())
	return nil
}

func closeServer(app *awl.Application) {
	if app == nil || app.Conf == nil {
		return
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			logger.Errorf("recovered panic from closing app: %v", recovered)
		}
	}()
	app.Close()
}

// Each server has its own channel. Close can synchronously notify libp2p
// subscribers, so callbacks must never wait for the menu or shutdown.
func subscribeToConnections(ctx context.Context, app *awl.Application) <-chan struct{} {
	changed := make(chan struct{}, 1)
	conf := app.Conf
	notify := func(_ network.Network, conn network.Conn) {
		if ctx.Err() != nil {
			return
		}
		if _, known := conf.GetPeer(conn.RemotePeer().String()); !known {
			return
		}
		select {
		case changed <- struct{}{}:
		default:
		}
	}
	app.P2p.SubscribeConnectionEvents(notify, notify)
	return changed
}

func subscribeToNotifications(ctx context.Context, app *awl.Application) {
	awlevent.WrapSubscriptionToCallback(ctx, func(evt interface{}) {
		authRequest := evt.(awlevent.ReceivedAuthRequest)
		title := "Anywherelan: incoming friend request"
		if authRequest.Name != "" {
			title = fmt.Sprintf("Anywherelan: friend request from %s", authRequest.Name)
		}
		notifyErr := beeep.Notify(title, "PeerID: \n"+authRequest.PeerID, embeds.GetIconPath())
		if notifyErr != nil {
			logger.Errorf("show notification: incoming friend request: %v", notifyErr)
		}
	}, app.Eventbus, new(awlevent.ReceivedAuthRequest))

	// VPN gateway reachability: notify the user when the connection to their
	// selected VPN gateway peer goes up or down.
	conf := app.Conf
	awlevent.WrapSubscriptionToCallback(ctx, func(evt interface{}) {
		change := evt.(awlevent.VPNGatewayConnectivityChanged)
		peerName := change.PeerID
		if kp, ok := conf.GetPeer(change.PeerID); ok {
			peerName = kp.DisplayName()
		}
		var title, body string
		if change.Connected {
			title = "Anywherelan: VPN gateway connected"
			body = fmt.Sprintf("Connected to: %s", peerName)
		} else {
			title = "Anywherelan: VPN gateway disconnected"
			body = fmt.Sprintf("Lost connection to: %s", peerName)
		}
		notifyErr := beeep.Notify(title, body, embeds.GetIconPath())
		if notifyErr != nil {
			logger.Errorf("show notification: vpn gateway connectivity: %v", notifyErr)
		}
	}, app.Eventbus, new(awlevent.VPNGatewayConnectivityChanged))
}

func openWebGUI(address string) error {
	adminURL := "http://" + config.AdminHttpServerDomainName + "." + awldns.LocalDomain
	if checkURL(adminURL) {
		return openURL(adminURL)
	}

	return openURL("http://" + address)
}

func checkURL(url string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return false
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		return false
	}

	buf := make([]byte, 8192)
	_, _ = io.ReadFull(resp.Body, buf)
	return bytes.Contains(buf, []byte("Anywherelan"))
}
