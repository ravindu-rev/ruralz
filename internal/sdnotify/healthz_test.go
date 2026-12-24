// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package sdnotify

import (
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
)

// TestProbeAddr: a socket on every interface is probed on loopback.
func TestProbeAddr(t *testing.T) {
	tests := []struct{ in, want string }{
		{"0.0.0.0:9901", "127.0.0.1:9901"},
		{"[::]:9901", "127.0.0.1:9901"},
		{"127.0.0.1:9901", "127.0.0.1:9901"},
		{"[::1]:9901", "[::1]:9901"},
		{"10.0.0.7:80", "10.0.0.7:80"},
	}
	for _, tt := range tests {
		a, err := net.ResolveTCPAddr("tcp", tt.in)
		if err != nil {
			t.Fatal(err)
		}
		if got := probeAddr(a); got != tt.want {
			t.Errorf("probeAddr(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

// TestProbeHealthz: only a 200 from a server that presents the pinned
// certificate, when there is one, counts.
func TestProbeHealthz(t *testing.T) {
	healthz := func(code int) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/healthz" || r.Header.Get("Authorization") != "" {
				w.WriteHeader(http.StatusTeapot)
				return
			}
			w.WriteHeader(code)
		})
	}
	plain := httptest.NewServer(healthz(http.StatusOK))
	defer plain.Close()
	failing := httptest.NewServer(healthz(http.StatusServiceUnavailable))
	defer failing.Close()
	secure := httptest.NewTLSServer(healthz(http.StatusOK))
	defer secure.Close()
	// httptest's servers share one certificate: the other server presents
	// one of its own.
	ca, err := pki.NewCA(pki.CAOptions{})
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := ca.Server("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	other := httptest.NewUnstartedServer(healthz(http.StatusOK))
	if other.TLS, err = leaf.ServerTLS(nil); err != nil {
		t.Fatal(err)
	}
	other.StartTLS()
	defer other.Close()
	pinned := secure.Certificate().Raw
	tests := []struct {
		name    string
		addr    string
		tls     bool
		pinned  []byte
		wantErr error
		errText string
	}{
		{"plain admin server", plain.Listener.Addr().String(), false, nil, nil, ""},
		{"unhealthy answer", failing.Listener.Addr().String(), false, nil, nil, "answered 503"},
		{"pinned certificate", secure.Listener.Addr().String(), true, pinned, nil, ""},
		{"other certificate", other.Listener.Addr().String(), true, pinned, errNotPinned, ""},
		{"no pinned certificate", secure.Listener.Addr().String(), true, nil, errNotPinned, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := probeHealthz(t.Context(), tt.addr, tt.tls, tt.pinned)
			switch {
			case tt.wantErr != nil:
				if !errors.Is(err, tt.wantErr) {
					t.Errorf("probeHealthz() = %v, want %v", err, tt.wantErr)
				}
			case tt.errText != "":
				if err == nil || !strings.Contains(err.Error(), tt.errText) {
					t.Errorf("probeHealthz() = %v, want %q", err, tt.errText)
				}
			case err != nil:
				t.Errorf("probeHealthz() = %v", err)
			}
		})
	}
}

// TestHealthzProbe: the probe dials the address bound when it runs, fails
// before there is one, and pins the certificate the admin server serves
// with.
func TestHealthzProbe(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	plain := httptest.NewServer(ok)
	defer plain.Close()
	secure := httptest.NewTLSServer(ok)
	defer secure.Close()
	var bound net.Addr
	addr := func() net.Addr { return bound }
	probe := HealthzProbe(addr, nil)
	if err := probe(t.Context()); !errors.Is(err, errAdminUnbound) {
		t.Errorf("before the port binds the probe = %v, want errAdminUnbound", err)
	}
	bound = plain.Listener.Addr()
	if err := probe(t.Context()); err != nil {
		t.Errorf("over cleartext the probe = %v", err)
	}
	bound = secure.Listener.Addr()
	if err := HealthzProbe(addr, secure.TLS)(t.Context()); err != nil {
		t.Errorf("over TLS the probe = %v", err)
	}
	if err := HealthzProbe(addr, &tls.Config{MinVersion: tls.VersionTLS12})(t.Context()); !errors.Is(err, errNotPinned) {
		t.Errorf("without a certificate to pin the probe = %v, want errNotPinned", err)
	}
}
