// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"crypto/tls"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/pprof"
	runtimepprof "runtime/pprof"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/adminapi"
	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/console"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/goroutine/faultlog"
	"github.com/ravindu-rev/ruralz/internal/portlimit"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/tlsconf"
)

// Readiness reasons of a replica's /readyz beside adminapi's
// listeners_unbound and draining.
const (
	// reasonLoading: the Control Store has not restored its snapshot and
	// applied the committed entries after it yet, or no replica gave a relay the
	// state of its Clusters, for which a detail says what it waits for, such as a
	// database.
	reasonLoading = "control_store_loading"
	// reasonHalted: the replica halted under the upgrade rules.
	reasonHalted = "halted"
)

// HTTP server bounds of the three servers: the admin server's of
// ruralzd, without read or write timeouts so profiles can stream. What
// internal/portlimit adds bounds a body and an answer that nobody takes.
const (
	readHeaderTimeout = 10 * time.Second
	idleTimeout       = 120 * time.Second
	maxHeaderBytes    = 256 << 10
)

// grpcUnimplemented is the gRPC status code UNIMPLEMENTED.
const grpcUnimplemented = "12"

// errNotLoaded ends the handshakes of 8091 before the replica serves from its
// Control Store, which holds what it knows of the Nodes.
var errNotLoaded = errors.New("the Control Store of this replica is not loaded yet")

// serveHTTP serves 8090, which a relay has not, 8091 and 9902 on their bound
// listeners.
func (r *replica) serveHTTP() error {
	if !r.isRelay() {
		if err := r.newAPI(); err != nil {
			return err
		}
	}
	r.newStream()
	r.admin = r.newServer(portlimit.Unread(r.clk, r.auth.Middleware(r.adminMux())), componentAdmin)
	r.admin.HTTP2 = portlimit.HTTP2()
	if dir := r.s.admin.TLSDir; dir != "" {
		var err error
		if r.adminTLS, err = tlsconf.Admin(dir); err != nil {
			return refuse("RURALZ_ADMIN_TLS_DIR: %w", err)
		}
	}
	if r.api != nil {
		r.serveOn(componentAPI, r.api, r.lns[PortAPI], true)
	}
	r.serveOn(componentStream, r.stream, r.lns[PortStream], true)
	if r.adminTLS != nil {
		// Serving completes the server's configuration, so it gets its own.
		r.admin.TLSConfig = r.adminTLS.Clone()
	}
	r.serveOn(componentAdmin, r.admin, r.lns[PortAdmin], r.adminTLS != nil)
	r.bound.Store(true)
	return nil
}

// newServer returns the server of component, which serves h within the bounds that
// all three have. A panic of h ends its request alone.
func (r *replica) newServer(h http.Handler, component string) *http.Server {
	return &http.Server{
		Handler: faultlog.Handler(r.rt.Logger(component), h), ReadHeaderTimeout: readHeaderTimeout, IdleTimeout: idleTimeout, MaxHeaderBytes: maxHeaderBytes,
		ErrorLog: slog.NewLogLogger(r.rt.ErrorLog(component), slog.LevelDebug),
	}
}

// newAPI makes the server of 8090: the REST API and Ruralz Console over TLS 1.3
// (TB-6) with the server CA's certificate or the operator's.
func (r *replica) newAPI() error {
	api, err := withConsole(r.clk, r.rest)
	if err != nil {
		return err
	}
	r.api = r.newServer(api, componentAPI)
	r.api.HTTP2 = apiHTTP2()
	r.api.TLSConfig = &tls.Config{
		MinVersion:     tls.VersionTLS13,
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return r.creds.api.get() },
	}
	return nil
}

// newStream makes the server of 8091: the services' paths over TLS 1.3 with the
// server CA's certificate and the Node CA verifying a client certificate when one
// is given, which a connection must not outlast; any other call is UNIMPLEMENTED.
// Without the Control Store there is no connection, so a Node goes to another
// replica. A relay, which may be the only address that a Node has, takes the
// connection then, asks for no certificate, as it cannot judge one, and says so
// (beforeItsState).
func (r *replica) newStream() {
	h := controlstream.RequireUnexpired(r.clk.Now, r.o.stream(r.streamMux()))
	if r.isRelay() {
		h = beforeItsState(h)
	}
	r.stream = r.newServer(limitCalls(r.clk, h), componentStream)
	r.stream.ConnContext = markable
	protos := new(http.Protocols)
	protos.SetHTTP2(true)
	r.stream.Protocols, r.stream.HTTP2 = protos, controlstream.HTTP2()
	r.stream.TLSConfig = &tls.Config{
		MinVersion: tls.VersionTLS13,
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			c := &tls.Config{
				MinVersion: tls.VersionTLS13, NextProtos: []string{tlsconf.ProtoH2}, Time: r.clk.Now,
				GetCertificate:   func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return r.creds.server.get() },
				VerifyConnection: func(cs tls.ConnectionState) error { return countNode(hello.Conn, cs) },
			}
			switch {
			case r.up.Load():
				c.ClientAuth, c.ClientCAs = tls.VerifyClientCertIfGiven, r.nodeCAs()
			case r.isRelay():
				markEarly(hello.Context())
			default:
				return nil, errNotLoaded
			}
			return c, nil
		},
	}
}

// serveOn serves srv, that of component, on ln, over TLS with tlsOn, until its
// Shutdown. The replica fails with a server that ends before.
func (r *replica) serveOn(component string, srv *http.Server, ln net.Listener, tlsOn bool) {
	r.run(component, func() {
		var err error
		if tlsOn {
			err = srv.ServeTLS(ln, "", "")
		} else {
			err = srv.Serve(ln)
		}
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			r.failWith(err)
		}
	})
}

// withConsole serves Ruralz Console's files under /console, which anyone
// may read, and api, which authorizes every request and limits its time, on
// every other path.
func withConsole(clk clock.Clock, api http.Handler) (http.Handler, error) {
	pages, err := console.New()
	if err != nil {
		return nil, err
	}
	files := portlimit.Unread(clk, pages)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if console.Serves(r.URL.Path) {
			files.ServeHTTP(w, r)
			return
		}
		api.ServeHTTP(w, r)
	}), nil
}

// unimplemented answers every gRPC call with UNIMPLEMENTED, trailers
// only.
func unimplemented(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/grpc")
	w.Header().Set("Grpc-Status", grpcUnimplemented)
	w.Header().Set("Grpc-Message", "unknown service")
	w.WriteHeader(http.StatusOK)
}

// adminMux is 9902 (docs/architecture/04-control-plane-and-gitops.md
// "Readiness on port 9902"): /healthz while the process responds,
// /readyz, /metrics, and the Go profiles under /debug/pprof/, with the
// authorization of 9901, for GET and HEAD alone, so none reads a body.
func (r *replica) adminMux() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("GET /readyz", r.readyz)
	mux.Handle("GET /metrics", r.rt.MetricsHandler())
	mux.HandleFunc("GET /debug/pprof/", profile)
	return mux
}

// readiness is the replica's /readyz state: ready once the Control Store
// loaded and the replica serves from it, its ports are bound and have their
// certificates, and the replica neither drains nor halted; never not ready
// because of a lost quorum or staleness, or because a database that held the
// Control Store when it loaded went away, or the home Region of a relay. A
// certificate that the leader issued once is in the data directory, so a later
// start waits for no leader. A relay that may serve none of its Clusters any more
// is as one that has no state of them.
func (r *replica) readiness() adminapi.Readyz {
	var reasons []adminapi.ReadyReason
	if waits := r.store.Waiting(); waits != "" || !r.up.Load() || !isClosed(r.store.Ready()) {
		reasons = append(reasons, adminapi.ReadyReason{Reason: reasonLoading, Detail: waits})
	}
	if err := r.store.Halted(); err != nil {
		reasons = append(reasons, adminapi.ReadyReason{Reason: reasonHalted, Detail: err.Error()})
	}
	if !r.bound.Load() {
		unbound := adminapi.ReadyReason{Reason: adminapi.ReasonListenersUnbound}
		if r.retirement.over.Load() {
			unbound.Detail = detailRetired
		}
		reasons = append(reasons, unbound)
	} else if waits := r.creds.unissued(); waits != "" && r.up.Load() {
		reasons = append(reasons, adminapi.ReadyReason{Reason: adminapi.ReasonListenersUnbound, Detail: waits})
	}
	if r.draining.Load() {
		reasons = append(reasons, adminapi.ReadyReason{Reason: adminapi.ReasonDraining})
	}
	if len(reasons) > 0 {
		return adminapi.Readyz{Status: "not_ready", Reasons: reasons}
	}
	return adminapi.Readyz{Status: "ready"}
}

// isClosed reports whether ch is closed.
func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// readyz answers the readiness, 200 when ready and 503 when not.
func (r *replica) readyz(w http.ResponseWriter, req *http.Request) {
	body, code := r.readiness(), http.StatusOK
	if len(body.Reasons) > 0 {
		code = http.StatusServiceUnavailable
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	if err := json.NewEncoder(w).Encode(body); err != nil {
		r.log.DebugContext(req.Context(), "readyz", slog.String(catalog.KeyError, err.Error()))
	}
}

// profile serves the net/http/pprof handlers and every runtime/pprof
// profile; any other name is 404.
func profile(w http.ResponseWriter, req *http.Request) {
	name := strings.TrimPrefix(req.URL.Path, "/debug/pprof/")
	switch name {
	case "":
		pprof.Index(w, req)
	case "cmdline":
		pprof.Cmdline(w, req)
	case "profile":
		pprof.Profile(w, req)
	case "symbol":
		pprof.Symbol(w, req)
	case "trace":
		pprof.Trace(w, req)
	default:
		if runtimepprof.Lookup(name) == nil {
			http.NotFound(w, req)
			return
		}
		pprof.Handler(name).ServeHTTP(w, req)
	}
}
