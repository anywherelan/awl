package main

import (
	"context"
	"fmt"
	"sync"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/anywherelan/awl"
	"github.com/anywherelan/awl/awlevent"
	"github.com/anywherelan/awl/config"
	"github.com/anywherelan/awl/embeds"
)

// System exit can close the server while the menu loop is busy. Keep
// systray calls outside mu and hold it while using the app's services.
type server struct {
	mu          sync.RWMutex
	app         *awl.Application
	unsubscribe context.CancelFunc
	initApp     func(*awl.Application) error
}

// Callers use the pointer to check which server a command belongs to.
func (s *server) current() *awl.Application {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.app
}

// Drop repeated clicks during Close or Init instead of queuing another
// Restart or reversing a Start/Stop. A stopped server returns (nil, true).
func (s *server) tryCurrent() (*awl.Application, bool) {
	if !s.mu.TryRLock() {
		return nil, false
	}
	defer s.mu.RUnlock()
	return s.app, true
}

//nolint:nilnil // A nil channel disables the refresh case in Tray.run while stopped.
func (s *server) replace(ctx context.Context, start bool) (<-chan struct{}, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.stopLocked()
	if !start || ctx.Err() != nil {
		return nil, nil
	}
	app, err := startServer(s.initApp)
	if err != nil {
		return nil, err
	}
	if ctx.Err() != nil {
		closeServer(app)
		return nil, nil
	}

	subCtx, cancel := context.WithCancel(app.Ctx())
	s.unsubscribe = cancel
	changed := subscribeToChanges(subCtx, app)
	subscribeToNotifications(subCtx, app)
	s.app = app
	return changed, nil
}

func (s *server) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopLocked()
}

func (s *server) stopLocked() {
	if s.unsubscribe != nil {
		s.unsubscribe()
		s.unsubscribe = nil
	}
	old := s.app
	s.app = nil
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
func subscribeToChanges(ctx context.Context, app *awl.Application) <-chan struct{} {
	changed := make(chan struct{}, 1)
	notify := func() {
		select {
		case changed <- struct{}{}:
		default:
		}
	}
	onConnection := func(_ network.Network, conn network.Conn) {
		if ctx.Err() != nil {
			return
		}
		if _, known := app.Conf.GetPeer(conn.RemotePeer().String()); known {
			notify()
		}
	}
	app.P2p.SubscribeConnectionEvents(onConnection, onConnection)
	awlevent.WrapSubscriptionToCallback(ctx, func(any) { notify() }, app.Eventbus,
		[]any{new(awlevent.KnownPeerChanged), new(awlevent.RoutingChanged)})
	return changed
}

// The config has its own lock and can outlive the server.
func (s *server) config() (*config.Config, error) {
	if app := s.current(); app != nil {
		return app.Conf, nil
	}
	return config.LoadConfigReadOnly(appType)
}

func (s *server) webAddress() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.app == nil {
		return ""
	}
	return s.app.Api.Address()
}

func (s *server) snapshot() (traySnapshot, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.app == nil {
		return traySnapshot{}, false
	}
	state := buildTraySnapshot(s.app.Conf, s.app.P2p)
	state.proxy.listenAddress = s.app.SOCKS5.ListenAddress()
	state.gateway.vpnDisabled = s.app.Tunnel == nil
	return state, true
}

func (s *server) selectProxy(id string) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.app == nil {
		return nil
	}
	return s.app.SOCKS5.SetProxyPeerID(id)
}

func (s *server) selectGateway(id string) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.app == nil {
		return nil
	}
	if id == "" {
		s.app.VPNGateway.DisableClient()
		return nil
	}
	pid, err := peer.Decode(id)
	if err != nil {
		return err
	}
	return s.app.VPNGateway.EnableClient(pid)
}

func (s *server) setServing(enabled bool) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.app == nil {
		return nil
	}
	// The API may already have made the change shown by this click.
	s.app.Conf.RLock()
	current := s.app.Conf.VPNGateway.ServerEnabled
	s.app.Conf.RUnlock()
	if current == enabled {
		return nil
	}
	if err := s.app.VPNGateway.SetServerEnabled(enabled); err != nil {
		return err
	}
	go s.app.AuthStatus.ExchangeStatusInfoWithAllKnownPeers(s.app.Ctx())
	return nil
}
