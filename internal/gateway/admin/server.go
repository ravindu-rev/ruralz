// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package admin

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/ravindu-rev/ruralz/internal/adminapi"
	"github.com/ravindu-rev/ruralz/internal/adminauth"
	"github.com/ravindu-rev/ruralz/internal/buildinfo"
	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/gateway/admission"
	"github.com/ravindu-rev/ruralz/internal/gateway/readiness"
	"github.com/ravindu-rev/ruralz/internal/gateway/tap"
	"github.com/ravindu-rev/ruralz/internal/goroutine/faultlog"
	"github.com/ravindu-rev/ruralz/internal/portlimit"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// DefaultPort is the admin port before any Revision names one
// (Gateway.spec.admin.port's default).
const DefaultPort = 9901

// http.Server bounds (target values of docs/architecture/03-data-plane.md
// "Bounded resources").
const (
	readHeaderTimeout = 10 * time.Second
	idleTimeout       = 120 * time.Second
	maxHeaderBytes    = 256 << 10
)

// Configuration errors; New refuses to build a server on any of them.
var (
	// ErrNoAuthenticator: Config.Auth is nil.
	ErrNoAuthenticator = errors.New("admin: no authenticator")
	// ErrNoAudit: the authenticator has no logger, so /tap and
	// /config/dump uses would go unlogged.
	ErrNoAudit = errors.New("admin: the authenticator does not log /tap and /config/dump uses")
	// ErrNoReadiness: Config.Readiness is nil.
	ErrNoReadiness = errors.New("admin: no readiness tracker")
	// ErrNoRequestID: Config.RequestID is nil, so problem documents would
	// carry no requestId.
	ErrNoRequestID = errors.New("admin: no requestId function")
	// ErrTLSMismatch: Config.TLS is set without RURALZ_ADMIN_TLS_DIR, or
	// missing with it.
	ErrTLSMismatch = errors.New("admin: TLS configuration does not match " + adminauth.EnvTLSDir)
)

// Config holds the dependencies of a Server.
type Config struct {
	// Auth authenticates every request; required, with its Logger set.
	Auth *adminauth.Authenticator
	// TLS is the admin TLS configuration, tlsconf.Admin of
	// RURALZ_ADMIN_TLS_DIR. It is set exactly when Auth's settings name a
	// TLS directory; nil serves cleartext.
	TLS *tls.Config
	// Readiness answers /readyz; required.
	Readiness *readiness.Tracker
	// Tap serves /tap; nil leaves /tap unserved.
	Tap *tap.Hub
	// Metrics serves /metrics (telemetry.Runtime.MetricsHandler).
	Metrics http.Handler
	// ConfigDump serves /config/dump.
	ConfigDump http.Handler
	// Upstreams serves /debug/upstreams.
	Upstreams http.Handler
	// TestMessages serves POST /test/messages (testmessage.Desk), the one
	// endpoint that reads a body. Only a Node with RURALZ_TEST_MESSAGES has
	// it.
	TestMessages http.Handler
	// Snapshots returns the /debug/snapshots body: retire.Holder.View with
	// the loader's pending digest and the Last-Known-Good digest.
	Snapshots func() adminapi.Snapshots
	// EventSources returns the /debug/event-sources body
	// (eventsource.Engine.View).
	EventSources func() adminapi.EventSources
	// RequestID returns the requestId of the server's problem documents:
	// RequestID(tracer), the function the Authenticator and the Hub take
	// too; required.
	RequestID func(*http.Request) string
	// Status reports the admin hop of ruralz_security_cleartext_hops; nil
	// reports nothing.
	Status emit.NodeStatus
	// ErrorLog receives net/http's own errors and a panic of an endpoint
	// (telemetry.Runtime.ErrorLog); nil discards them.
	ErrorLog slog.Handler
	// Version is the Node's build version, which every response to an
	// authenticated request carries as ruralz-version (HeaderVersion);
	// empty means buildinfo.Get().Version.
	Version string
	// Clock times the bodies of requests and the clients that take nothing
	// of their answers (internal/portlimit); nil means clock.Real().
	Clock clock.Clock
}

// HeaderVersion is the response field that carries the Node's build
// version on every response to an authenticated request, from which the
// CLI warns about version skew (docs/architecture/03-data-plane.md "Admin
// endpoints"; docs/reference/01-cli-and-api-surface.md "Admin API
// conventions"). Open paths and refused requests do not carry it, so the
// version reaches no unauthenticated client.
const HeaderVersion = "Ruralz-Version"

// Server is the admin server. It is safe for concurrent use.
type Server struct {
	srv       *http.Server
	handler   http.Handler
	limiter   *admission.ConnLimiter
	clk       clock.Clock
	tls       bool
	status    emit.NodeStatus
	requestID func(*http.Request) string
	// version is the ruralz-version value, one header value shared by
	// every authenticated response.
	version []string
	// endpoints maps each served exact path to its handler.
	endpoints map[string]http.Handler
	// mutex and block are the profiling windows of /debug/pprof/.
	mutex, block *profileWindow
	// stop cancels the base context of every request.
	stop context.CancelFunc
}

// New builds the server and reports the admin hop: cleartext without
// Config.TLS. It starts nothing; Serve does.
func New(cfg Config) (*Server, error) {
	switch {
	case cfg.Auth == nil:
		return nil, ErrNoAuthenticator
	case !cfg.Auth.AuditEnabled():
		return nil, ErrNoAudit
	case cfg.Readiness == nil:
		return nil, ErrNoReadiness
	case cfg.RequestID == nil:
		return nil, ErrNoRequestID
	case (cfg.TLS != nil) != cfg.Auth.Settings().TLS():
		return nil, ErrTLSMismatch
	}
	version := cfg.Version
	if version == "" {
		version = buildinfo.Get().Version
	}
	clk := cfg.Clock
	if clk == nil {
		clk = clock.Real()
	}
	base, stop := context.WithCancel(context.Background())
	s := &Server{
		limiter:   admission.NewConnLimiter(admission.AdminConnections),
		clk:       clk,
		tls:       cfg.TLS != nil,
		status:    cfg.Status,
		requestID: cfg.RequestID,
		version:   []string{version},
		mutex:     newProfileWindow(setMutexProfileFraction, MutexProfileFraction),
		block:     newProfileWindow(setBlockProfileRate, BlockProfileRate),
		stop:      stop,
	}
	s.endpoints = s.buildEndpoints(cfg)
	errorLog := cfg.ErrorLog
	if errorLog == nil {
		errorLog = slog.DiscardHandler
	}
	s.handler = faultlog.Handler(slog.New(errorLog), limited(clk, cfg.TestMessages != nil, cfg.Auth.Middleware(http.HandlerFunc(s.route))))
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	protocols.SetHTTP2(true)
	s.srv = &http.Server{
		Handler:           s.handler,
		TLSConfig:         cfg.TLS,
		ReadHeaderTimeout: readHeaderTimeout,
		IdleTimeout:       idleTimeout,
		MaxHeaderBytes:    maxHeaderBytes,
		Protocols:         &protocols,
		HTTP2:             portlimit.HTTP2(),
		// "OPTIONS *" reaches the handler, so it is authenticated and
		// answered like every other unknown path.
		DisableGeneralOptionsHandler: true,
		ErrorLog:                     slog.NewLogLogger(errorLog, slog.LevelWarn),
		BaseContext:                  func(net.Listener) context.Context { return base },
	}
	s.reportHop(!s.tls)
	return s, nil
}

// limited returns next with the limits of the port on a request
// (internal/portlimit). Its body is read past before next runs, but for one
// to /test/messages where that is served, which arrives as next reads it.
func limited(clk clock.Clock, tests bool, next http.Handler) http.Handler {
	unread, read := portlimit.Unread(clk, next), portlimit.Limit(clk, next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if tests && r.URL.Path == PathTestMessages {
			read.ServeHTTP(w, r)
			return
		}
		unread.ServeHTTP(w, r)
	})
}

// Handler returns the server's handler: the limits on a request, then
// authentication, then routing.
func (s *Server) Handler() http.Handler { return s.handler }

// Serve accepts admin connections on ln, the raw TCP listener. It returns
// an error matching http.ErrServerClosed once Shutdown runs, or the accept
// error when ln fails or is closed. ln's connections count against the
// admin ceiling shared by every listener the server serves, one whose
// client takes nothing of an answer closes, and TLS wraps them when
// configured. Serve may run on several listeners at once, as when a Hot
// Reload moves the port: the wiring serves the new listener, then closes
// the old one.
func (s *Server) Serve(ln net.Listener) error {
	lim := portlimit.Listen(s.limiter.Wrap(ln), portlimit.Options{Clock: s.clk})
	var err error
	if s.tls {
		// The certificate is in TLSConfig; ServeTLS adds ALPN h2.
		err = s.srv.ServeTLS(lim, "", "")
	} else {
		err = s.srv.Serve(lim)
	}
	return fmt.Errorf("admin: serve %s: %w", ln.Addr(), err)
}

// DisableKeepAlives closes idle admin connections and answers every later
// HTTP/1.1 request with Connection: close. During a handover's linger it
// moves keep-alive health checkers to the new process, so no balancer
// sees the Drain's 503 (docs/operations/02-zero-downtime-upgrades-and-hot-reload.md
// "In-place handover", step 6).
func (s *Server) DisableKeepAlives() { s.srv.SetKeepAlivesEnabled(false) }

// EnableKeepAlives keeps admin connections alive again after
// DisableKeepAlives: a holder whose handover successor is lost during the
// linger re-pins its sockets and keeps serving, health checkers included
// (docs/operations/02-zero-downtime-upgrades-and-hot-reload.md "In-place
// handover", step 5).
func (s *Server) EnableKeepAlives() { s.srv.SetKeepAlivesEnabled(true) }

// Shutdown ends every /tap stream and profile window at once, stops
// accepting, waits within ctx for the remaining requests and closes the
// connections still open when ctx ends. The admin hop stops counting.
func (s *Server) Shutdown(ctx context.Context) error {
	s.stop()
	err := s.srv.Shutdown(ctx)
	if err != nil {
		err = errors.Join(err, s.srv.Close())
	}
	s.reportHop(false)
	if err != nil {
		return fmt.Errorf("admin: shutdown: %w", err)
	}
	return nil
}

// reportHop sets the admin cleartext hop count.
func (s *Server) reportHop(cleartext bool) {
	if s.status == nil {
		return
	}
	n := 0
	if cleartext {
		n = 1
	}
	s.status.SetCleartextHops(catalog.HopAdmin, n)
}
