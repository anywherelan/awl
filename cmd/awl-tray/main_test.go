package main

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"fyne.io/systray"

	"github.com/anywherelan/awl"
	"github.com/anywherelan/awl/config"
)

func TestStartServerFailure(t *testing.T) {
	for _, tc := range []struct {
		name string
		fail func() error
	}{
		{"init error", func() error { return errors.New("init failed") }},
		{"init panic", func() error { panic("init failed") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv(config.AppDataDirEnvKey, dir)
			app, err := startServer(func(a *awl.Application) error {
				a.Conf = config.NewConfig(appType, nil)
				t.Cleanup(a.Conf.Close)
				return tc.fail()
			})
			if err == nil || app != nil {
				t.Fatalf("startServer returned app %p, error %v", app, err)
			}
			// Close flushes even a config that was never explicitly saved.
			if _, err := os.Stat(filepath.Join(dir, config.AppConfigFilename)); err != nil {
				t.Fatalf("failed startup did not flush the config: %v", err)
			}
		})
	}
}

func TestQuitDuringServerChange(t *testing.T) {
	for _, phase := range []string{"startup", "restart"} {
		t.Run(phase, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv(config.AppDataDirEnvKey, dir)
			conf := config.NewConfig(appType, nil)
			t.Cleanup(conf.Close)
			tray := newTray()
			started := make(chan struct{})
			var resume func()

			if phase == "startup" {
				release := make(chan struct{})
				resume = func() { close(release) }
				tray.server.initApp = func(app *awl.Application) error {
					if tray.server.app != nil {
						t.Error("published an uninitialized server")
					}
					app.Conf = conf
					close(started)
					<-release
					return nil
				}
			} else {
				// Block the old server's final config flush until Quit.
				tray.server.app = &awl.Application{Conf: conf}
				tray.server.unsubscribe = func() { close(started) }
				conf.Lock()
				resume = conf.Unlock
				tray.server.initApp = func(*awl.Application) error {
					return errors.New("started a replacement server after Quit")
				}
			}
			resume = sync.OnceFunc(resume)
			defer resume()

			result := make(chan error, 1)
			go func() {
				_, err := tray.server.replace(tray.ctx, true)
				result <- err
			}()
			waitFor(t, started)
			done := shutdownAsync(tray)
			waitFor(t, tray.ctx.Done())
			resume()
			waitFor(t, done)
			if err := <-result; err != nil {
				t.Fatal(err)
			}
			if tray.server.current() != nil {
				t.Fatal("server still running after Quit")
			}
			if _, err := os.Stat(filepath.Join(dir, config.AppConfigFilename)); err != nil {
				t.Fatalf("Quit returned before the config was flushed: %v", err)
			}
		})
	}
}

func TestShutdownWhileMenuIsBlocked(t *testing.T) {
	t.Setenv(config.AppDataDirEnvKey, t.TempDir())
	tray := newTray()
	tray.server.app = &awl.Application{Conf: config.NewConfig(appType, nil)}
	t.Cleanup(tray.server.app.Conf.Close)
	go tray.run()

	// A native menu setter can wait for the same thread that calls onExit.
	blocked, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	tray.post(func() {
		close(blocked)
		<-release
	})
	waitFor(t, blocked)
	waitFor(t, shutdownAsync(tray))
	if tray.server.current() != nil {
		t.Fatal("server still running after shutdown")
	}
}

func TestClickDuringRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tray := newTray()
		defer tray.cancel()
		item := &systray.MenuItem{ClickedCh: make(chan struct{})}
		started, release := make(chan struct{}), make(chan struct{})
		starts := 0
		tray.server.initApp = func(*awl.Application) error {
			starts++
			if starts == 1 {
				close(started)
				<-release
			}
			return errors.New("test startup failure")
		}
		go tray.run()
		tray.onClick(item, func() { _, _ = tray.server.replace(tray.ctx, true) })
		item.ClickedCh <- struct{}{}
		<-started
		item.ClickedCh <- struct{}{}
		// Let the click handler process the repeat while Init is blocked.
		synctest.Wait()
		close(release)
		tray.post(func() {})
		if starts != 1 {
			t.Fatalf("got %d starts, want one", starts)
		}
	})
}

func shutdownAsync(tray *Tray) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		tray.shutdown()
		close(done)
	}()
	return done
}

func waitFor(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for tray")
	}
}
