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

	t := &Tray{}
	systray.Run(t.onReady, t.onExit)
}

func (t *Tray) getConfig() (*config.Config, error) {
	if t.app != nil {
		return t.app.Conf, nil
	}
	return config.LoadConfigReadOnly(appType)
}

func (t *Tray) onReady() {
	quitCh := make(chan os.Signal, 1)
	signal.Notify(quitCh, os.Interrupt, syscall.SIGTERM, syscall.SIGQUIT)
	go func() {
		sig := <-quitCh
		logger.Infof("received exit signal '%s'", sig)
		systray.Quit()

		sig = <-quitCh
		logger.Fatalf("duplicate exit signal %s: terminating", sig)
	}()

	t.initTray()

	err := t.InitServer()
	handleErrorWithDialog(err)

	conf, err := t.getConfig()
	if err != nil {
		logger.Errorf("init awl tray: load config %v", err)
		return
	}
	if conf.Update.TrayAutoCheckEnabled {
		go func() {
			if config.IsDevVersion() {
				logger.Info("updates auto check is disabled for dev version")
				return
			}
			interval, err := time.ParseDuration(conf.Update.TrayAutoCheckInterval)
			if err != nil {
				logger.Errorf("update auto check: interval parse: %v", err)
				return
			}
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			t.checkForUpdatesWithDesktopNotification()
			for range ticker.C {
				t.checkForUpdatesWithDesktopNotification()
			}
		}()
	}
}

func (t *Tray) onExit() {
	// Close can hang, for example on the iptables lock. Don't keep the app
	// running forever because of it.
	timer := time.AfterFunc(15*time.Second, func() {
		logger.Fatal("exit timeout reached: terminating")
	})
	t.StopServer()
	timer.Stop()
	_ = embeds.RemoveIconIfNeeded()
}

func (t *Tray) InitServer() (err error) {
	defer func() {
		recovered := recover()
		if recovered != nil {
			err = fmt.Errorf("recovered panic from starting app: %v", recovered)
		}
		if err != nil && t.app != nil {
			t.app.Close()
			t.app = nil
		}
	}()
	t.app = awl.New()
	t.app.SetupLoggerAndConfig(appType)

	err = func() error {
		release, err := embeds.PrepareWintun()
		if err != nil {
			return err
		}
		defer release()
		return t.app.Init(context.Background(), nil)
	}()
	if err != nil {
		return fmt.Errorf("failed to start server: %w", err)
	}
	t.app.Api.SetupFrontend(awl.FrontendStatic())

	// Peers counter updater
	t.app.P2p.SubscribeConnectionEvents(
		func(_ network.Network, conn network.Conn) {
			peerID := conn.RemotePeer().String()
			t.refreshPeersCounterOnPeersConnectionChanged(&peerID)

			if _, known := t.app.Conf.GetPeer(peerID); known {
				t.proxyRouting.refresh()
				t.gatewayRouting.refresh()
			}
		},
		func(_ network.Network, conn network.Conn) {
			peerID := conn.RemotePeer().String()
			t.refreshPeersCounterOnPeersConnectionChanged(&peerID)

			if _, known := t.app.Conf.GetPeer(peerID); known {
				t.proxyRouting.refresh()
				t.gatewayRouting.refresh()
			}
		},
	)

	subscribeToNotifications(t.app)
	t.refreshMenusOnStartedServer()
	t.refreshPeersCounterOnPeersConnectionChanged(nil)

	return nil
}

func (t *Tray) StopServer() {
	defer func() {
		recovered := recover()
		if recovered != nil {
			logger.Errorf("recovered panic from closing app: %v", recovered)
		}
	}()
	defer t.refreshMenusOnStoppedServer()
	if t.app != nil {
		t.app.Close()
	}
	t.app = nil
}

func subscribeToNotifications(app *awl.Application) {
	awlevent.WrapSubscriptionToCallback(app.Ctx(), func(evt interface{}) {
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
	awlevent.WrapSubscriptionToCallback(app.Ctx(), func(evt interface{}) {
		change := evt.(awlevent.VPNGatewayConnectivityChanged)
		peerName := change.PeerID
		if kp, ok := app.Conf.GetPeer(change.PeerID); ok {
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

func openWebGUI(a *awl.Application) error {
	adminURL := "http://" + config.AdminHttpServerDomainName + "." + awldns.LocalDomain
	if checkURL(adminURL) {
		return openURL(adminURL)
	}

	return openURL("http://" + a.Api.Address())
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
