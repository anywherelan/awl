package api

import (
	"context"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	http_pprof "net/http/pprof"
	"runtime/pprof"
	"strings"

	"github.com/go-playground/validator/v10"
	"github.com/ipfs/go-log/v2"
	"github.com/labstack/echo-contrib/echoprometheus"
	"github.com/labstack/echo/v4"
	"github.com/labstack/echo/v4/middleware"
	glog "github.com/labstack/gommon/log"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.uber.org/zap"

	"github.com/anywherelan/awl/config"
	awlmetrics "github.com/anywherelan/awl/metrics"
	"github.com/anywherelan/awl/p2p"
	"github.com/anywherelan/awl/protocol"
	"github.com/anywherelan/awl/ringbuffer"
	"github.com/anywherelan/awl/service"
)

type DNSService interface {
	DNSStatus() (address string, installed bool, inactiveReason string)
}

type Handler struct {
	conf       *config.Config
	logger     *log.ZapEventLogger
	p2p        *p2p.P2p
	authStatus *service.AuthStatus
	tunnel     *service.Tunnel
	socks5     *service.SOCKS5
	dns        DNSService
	logBuffer  *ringbuffer.RingBuffer
	vpnGateway *service.VPNGateway

	echo      *echo.Echo
	echoAdmin *echo.Echo

	ctx       context.Context
	ctxCancel context.CancelFunc
}

func NewHandler(conf *config.Config, p2p *p2p.P2p, authStatus *service.AuthStatus, tunnel *service.Tunnel, socks5 *service.SOCKS5,
	logBuffer *ringbuffer.RingBuffer, dns DNSService, vpnGateway *service.VPNGateway) *Handler {
	ctx, ctxCancel := context.WithCancel(context.Background())
	return &Handler{
		conf:       conf,
		p2p:        p2p,
		authStatus: authStatus,
		tunnel:     tunnel,
		socks5:     socks5,
		dns:        dns,
		logBuffer:  logBuffer,
		vpnGateway: vpnGateway,
		logger:     log.Logger("awl/api"),
		ctx:        ctx,
		ctxCancel:  ctxCancel,
	}
}

func (h *Handler) SetupAPI() error {
	e1, err := h.setupRouter(h.conf.HttpListenAddress)
	if err != nil {
		return err
	}
	h.echo = e1

	if h.conf.HttpListenOnAdminHost {
		echoAdmin, err := h.setupRouter(config.AdminHttpServerListenAddress)
		if err != nil {
			h.logger.Errorf("unable to bind web server on admin host %s: %v", config.AdminHttpServerListenAddress, err)
		} else {
			h.echoAdmin = echoAdmin
		}
	}

	return nil
}

// use global to register metric only once
var metricsMiddleware = echoprometheus.NewMiddlewareWithConfig(
	echoprometheus.MiddlewareConfig{
		Namespace:  "awl",
		Subsystem:  "api",
		Registerer: awlmetrics.Registry,
	},
)

// metricsHandler serves the default registry (libp2p, kad-dht, Go runtime)
// together with the awl metrics. It is built by hand: echoprometheus can take
// several registries, but then it leaves out the promhttp_* metrics of the
// handler itself.
var metricsHandler = echo.WrapHandler(promhttp.InstrumentMetricHandler(
	prometheus.DefaultRegisterer,
	promhttp.HandlerFor(
		prometheus.Gatherers{prometheus.DefaultGatherer, awlmetrics.Registry},
		promhttp.HandlerOpts{DisableCompression: true},
	),
))

func (h *Handler) setupRouter(address string) (*echo.Echo, error) {
	e := echo.New()
	e.HideBanner = true
	e.HidePort = true
	// Route echo's internal logs (panic stacks from Recover, response-write
	// failures) into the awl logger. StdLogger is the net/http Server.ErrorLog
	// ("http: accept error", "http: panic serving"): echo.New built it from
	// the default logger's stdout, and configureServer copies it into the
	// server at startup, so it must be replaced here, not on e.Server.
	e.Logger = newEchoLogger(&h.logger.SugaredLogger)
	stdLogger, err := zap.NewStdLogAt(h.logger.Desugar(), zap.ErrorLevel)
	if err != nil {
		return nil, err
	}
	e.StdLogger = stdLogger

	val := validator.New()
	err = val.RegisterValidation("trimmed_str_not_empty", validateTrimmedStringNotEmpty, false)
	if err != nil {
		return nil, err
	}
	err = val.RegisterValidation("no_control_chars", validateNoControlChars, false)
	if err != nil {
		return nil, err
	}

	e.Validator = &customValidator{validator: val}

	// Middleware
	// First/outermost, so it also sees errors from the middleware below
	// (basic auth 401s, panics recovered to 500s).
	e.Use(errorLogMiddleware(h.logger))
	if !h.conf.DevMode() {
		e.Use(middleware.RecoverWithConfig(middleware.RecoverConfig{
			LogLevel: glog.ERROR,
		}))
	}

	if h.conf.HttpBasicAuth.Password != "" {
		username := h.conf.HttpBasicAuth.Username
		password := h.conf.HttpBasicAuth.Password
		e.Use(middleware.BasicAuth(func(u, p string, _ echo.Context) (bool, error) {
			return u == username && p == password, nil
		}))
	}

	// Routes

	// Metrics
	e.Use(metricsMiddleware)
	e.GET("/metrics", metricsHandler)

	// Peers
	e.GET(GetKnownPeersPath, h.GetKnownPeers)
	e.POST(GetKnownPeerSettingsPath, h.GetKnownPeerSettings)
	e.POST(SendFriendRequestPath, h.SendFriendRequest)
	e.POST(AcceptPeerInvitationPath, h.AcceptFriend)
	e.POST(UpdatePeerSettingsPath, h.UpdatePeerSettings)
	e.POST(RemovePeerSettingsPath, h.RemovePeer)
	e.GET(GetAuthRequestsPath, h.GetAuthRequests)
	e.GET(GetBlockedPeersPath, h.GetBlockedPeers)
	e.POST(UnblockPeerPath, h.UnblockPeer)
	e.POST(CreateInvitePath, h.CreateInvite)
	e.GET(GetInvitesPath, h.GetInvites)
	e.POST(RevokeInvitePath, h.RevokeInvite)

	// Settings
	e.GET(GetMyPeerInfoPath, h.GetMyPeerInfo)
	e.POST(UpdateMyInfoPath, h.UpdateMySettings)
	e.GET(ListAvailableProxiesPath, h.ListAvailableProxies)
	e.POST(UpdateProxySettingsPath, h.UpdateProxySettings)
	e.GET(ExportServerConfigPath, h.ExportServerConfiguration)

	// VPN Gateway. Status comes from /settings/peer_info (PeerInfo.VPNGateway).
	e.POST(EnableVPNGatewayClientPath, h.EnableVPNGatewayClient)
	e.POST(DisableVPNGatewayClientPath, h.DisableVPNGatewayClient)
	e.POST(SetVPNGatewayServerEnabledPath, h.SetVPNGatewayServerEnabled)
	e.GET(ListAvailableVPNGatewaysPath, h.ListAvailableVPNGateways)

	// Debug
	e.GET(GetP2pDebugInfoPath, h.GetP2pDebugInfo)
	e.GET(GetDebugLogPath, h.GetLog)

	e.Any(V0Prefix+"debug/pprof/", echo.WrapHandler(http.HandlerFunc(http_pprof.Index)))
	e.Any(V0Prefix+"debug/pprof/profile", echo.WrapHandler(http.HandlerFunc(http_pprof.Profile)))
	e.Any(V0Prefix+"debug/pprof/trace", echo.WrapHandler(http.HandlerFunc(http_pprof.Trace)))
	e.Any(V0Prefix+"debug/pprof/cmdline", echo.WrapHandler(http.HandlerFunc(http_pprof.Cmdline)))
	e.Any(V0Prefix+"debug/pprof/symbol", echo.WrapHandler(http.HandlerFunc(http_pprof.Symbol)))

	for _, p := range pprof.Profiles() {
		name := p.Name()
		e.Any(V0Prefix+"debug/pprof/"+name, echo.WrapHandler(http_pprof.Handler(name)))
	}

	// Start
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return nil, fmt.Errorf("unable to bind address %s: %v", address, err)
	}
	e.Listener = listener
	h.logger.Infof("starting web server on http://%s", listener.Addr().String())
	go func() {
		if err := e.StartServer(e.Server); err != nil && err != http.ErrServerClosed {
			h.logger.Warnf("shutting down web server %s: %v", address, err)
		}
	}()

	return e, nil
}

func (h *Handler) SetupFrontend(fsys fs.FS) {
	fileServer := http.FileServer(http.FS(fsys))
	h.echo.GET("/*", echo.WrapHandler(fileServer))
	if h.echoAdmin != nil {
		h.echoAdmin.GET("/*", echo.WrapHandler(fileServer))
	}
}

// Shutdown stops the web servers. It can be called after SetupAPI failed.
func (h *Handler) Shutdown(ctx context.Context) error {
	if h.ctxCancel != nil {
		h.ctxCancel()
	}
	if h.echoAdmin != nil {
		err := shutdownServer(ctx, h.echoAdmin)
		if err != nil {
			h.logger.Errorf("error shutting down web server on admin host %s: %v", config.AdminHttpServerListenAddress, err)
		}
	}
	if h.echo == nil {
		return nil
	}

	return shutdownServer(ctx, h.echo)
}

// shutdownServer waits for running requests until ctx is done, then closes
// the connections that are left. http.Server.Shutdown keeps a connection that
// has not sent a request yet open for 5 seconds.
func shutdownServer(ctx context.Context, e *echo.Echo) error {
	err := e.Server.Shutdown(ctx)
	if err != nil {
		_ = e.Server.Close()
	}
	return err
}

func (h *Handler) Address() string {
	address := h.echo.Listener.Addr().String()
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		panic(err)
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return address
	} else if ip.IsUnspecified() {
		return net.JoinHostPort("127.0.0.1", port)
	}

	return net.JoinHostPort(ip.String(), port)
}

type customValidator struct {
	validator *validator.Validate
}

func (cv *customValidator) Validate(i interface{}) error {
	return cv.validator.Struct(i)
}

type Error struct {
	Message string `json:"error"`
	// AuthMessage is an error from Echo framework, particularly from Basic Auth middleware
	AuthMessage string `json:"message"`
}

func (e Error) Error() string {
	if e.Message != "" && e.AuthMessage != "" {
		return fmt.Sprintf("error: %s; message: %s", e.Message, e.AuthMessage)
	}
	return e.Message + e.AuthMessage
}

func ErrorMessage(message string) Error {
	return Error{Message: message}
}

func validateTrimmedStringNotEmpty(fl validator.FieldLevel) bool {
	str := fl.Field().String()
	str = strings.TrimSpace(str)
	return len(str) > 0
}

func validateNoControlChars(fl validator.FieldLevel) bool {
	return !strings.ContainsFunc(fl.Field().String(), protocol.IsUnsafeNameRune)
}
