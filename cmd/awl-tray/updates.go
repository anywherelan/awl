package main

import (
	"fmt"
	"runtime"
	"time"

	"github.com/GrigoryKrasnochub/updaterini"
	"github.com/gen2brain/beeep"

	"github.com/anywherelan/awl/config"
	"github.com/anywherelan/awl/embeds"
	"github.com/anywherelan/awl/update"
)

func (t *Tray) getConfig() (*config.Config, error) {
	if app := t.currentServer(); app != nil {
		return app.Conf, nil
	}
	return config.LoadConfigReadOnly(appType)
}

// Run one check at a time. A slow request cannot overlap the next tick.
func (t *Tray) autoCheckUpdates() {
	conf, err := t.getConfig()
	if err != nil {
		logger.Errorf("init awl tray: load config %v", err)
		return
	}
	conf.RLock()
	settings := conf.Update
	conf.RUnlock()
	if !settings.TrayAutoCheckEnabled {
		return
	}
	if config.IsDevVersion() {
		logger.Info("updates auto check is disabled for dev version")
		return
	}
	interval, err := time.ParseDuration(settings.TrayAutoCheckInterval)
	if err != nil {
		logger.Errorf("update auto check: interval parse: %v", err)
		return
	}

	ticks := time.Tick(interval)
	for t.ctx.Err() == nil {
		service, err := t.checkForUpdates()
		if err != nil {
			logger.Errorf("update auto check: %v", err)
		} else if service.NewVersion != nil && t.ctx.Err() == nil {
			notifyUpdate(service)
		}
		select {
		case <-ticks:
		case <-t.ctx.Done():
			return
		}
	}
}

func (t *Tray) checkForUpdates() (update.UpdateService, error) {
	conf, err := t.getConfig()
	if err != nil {
		return update.UpdateService{}, fmt.Errorf("update: read config: %w", err)
	}
	// Copy the settings before making the HTTP request.
	conf.RLock()
	service, err := update.NewUpdateService(conf, logger, appType)
	conf.RUnlock()
	if err != nil {
		return update.UpdateService{}, err
	}
	if _, err := service.CheckForUpdates(); err != nil {
		return update.UpdateService{}, fmt.Errorf("update: check for updates: %w", err)
	}
	return service, nil
}

func (t *Tray) onClickUpdate() {
	app := t.currentServer()
	t.updateMenu.SetTitle("Checking...")
	t.updateMenu.Disable()
	go func() {
		service, err := t.checkForUpdates()
		t.post(func() {
			switch {
			case t.currentServer() != app:
				t.finishUpdate(nil)
			case err != nil:
				t.finishUpdate(err)
			case service.NewVersion == nil:
				t.finishUpdate(nil)
				go showInfoDialog("Anywherelan app is up-to-date", "App is already up-to-date")
			default:
				t.confirmUpdate(service)
			}
		})
	}()
}

func notifyUpdate(service update.UpdateService) {
	err := beeep.Notify("Anywherelan: new version available!",
		fmt.Sprintf("Version %s: %s available for installation!\nUse tray menu option %q\n",
			service.NewVersion.VersionTag(), service.NewVersion.VersionName(), updateMenuLabel), embeds.GetIconPath())
	if err != nil {
		logger.Errorf("show notification: new version available: %v", err)
	}
}

func (t *Tray) finishUpdate(err error) {
	t.updateMenu.SetTitle(updateMenuLabel)
	t.updateMenu.Enable()
	if err != nil {
		go handleErrorWithDialog(err)
	}
}

func (t *Tray) confirmUpdate(service update.UpdateService) {
	app := t.currentServer()
	message := fmt.Sprintf("New version available!\nAvailable version %s: %s.\nCurrent version %s.",
		service.NewVersion.VersionTag(), service.NewVersion.VersionName(), config.Version)
	label := "Open Download Page"
	downloadOnly := runtime.GOOS == "darwin"
	if !downloadOnly {
		label = "Do Update"
		message += "\n\nDo you want to continue?"
		if app != nil {
			message += " Server will be stopped!"
		}
	}
	go func() {
		ok := showQuestionDialog("Anywherelan new version available", message, label)
		t.post(func() {
			if !ok || t.currentServer() != app {
				t.finishUpdate(nil)
				return
			}
			if downloadOnly {
				t.finishUpdate(nil)
				go func() { handleErrorWithDialog(openURL(service.ReleasePageURL())) }()
				return
			}
			t.installUpdate(service)
		})
	}()
}

func (t *Tray) installUpdate(service update.UpdateService) {
	t.installing = true
	t.editConfigMenu.Disable()
	t.startStopMenu.Disable()
	t.restartMenu.Disable()
	go func() {
		result, err := service.DoUpdate()
		t.post(func() {
			t.installing = false
			if err != nil {
				t.editConfigMenu.Enable()
				t.startStopMenu.Enable()
				if t.currentServer() != nil {
					t.restartMenu.Enable()
				}
				t.finishUpdate(fmt.Errorf("update: updating process: %w", err))
				return
			}
			t.changeServer(false)
			if t.ctx.Err() == nil {
				t.finishUpdate(result.DeletePreviousVersionFiles(updaterini.DeleteModRerunExec))
			}
		})
	}()
}
