package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"time"

	"github.com/anywherelan/awl/awldns"
	"github.com/anywherelan/awl/config"
)

func (t *Tray) onClickOpenWebUI() {
	address := t.server.webAddress()
	if address == "" {
		return
	}
	go func() {
		if err := openWebGUI(address); err != nil {
			logger.Errorf("failed to open web ui: %v", err)
			showErrorDialog("Anywherelan", fmt.Sprintf("Could not open the web UI: %v\n\nOpen http://%s in your browser.", err, address))
		}
	}()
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

func (t *Tray) onClickEditRawConfig() {
	app := t.server.current()
	if app == nil {
		go openConfig()
		return
	}
	t.editConfigMenu.Disable()
	go func() {
		ok := showQuestionDialog("Anywherelan", "Stop the server before editing the config so it won't overwrite your changes.\n\nAfter saving, choose Start server in the tray menu.\n\nStop the server now?", "Stop server")
		t.postAction(app, func() { t.confirmEditConfig(ok) })
	}()
}

func (t *Tray) confirmEditConfig(ok bool) {
	if t.installing {
		return
	}
	if !ok {
		t.editConfigMenu.Enable()
		return
	}
	t.changeServer(false)
	if t.ctx.Err() == nil {
		go openConfig()
	}
}

func openConfig() {
	configPath := filepath.Join(config.CalcAppDataDir(), config.AppConfigFilename)
	err := openURL(configPath)
	if err != nil {
		logger.Errorf("failed to open config file %s: %v", configPath, err)
		showErrorDialog("Anywherelan error", fmt.Sprintf("Failed to open config file %s: %v", configPath, err))
	}
}
