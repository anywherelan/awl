package main

import (
	"os"
	"os/signal"
	"syscall"
	"time"

	"fyne.io/systray"
	"github.com/ipfs/go-log/v2"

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
	t.server.close()
}
