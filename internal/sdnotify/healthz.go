// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package sdnotify

import (
	"context"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
)

// pathHealthz is the liveness path of the admin ports 9901 and 9902.
const pathHealthz = "/healthz"

// errAdminUnbound is the admin server probe's error before the admin port
// binds.
var errAdminUnbound = errors.New("the admin port is not bound")

// HealthzProbe returns the admin server's watchdog probe: one GET /healthz
// to the address addr returns, nil before the admin port binds, on a
// connection of its own. It succeeds only while the socket's accept loop,
// the server and its handler all run
// (docs/operations/02-zero-downtime-upgrades-and-hot-reload.md "Handover
// under systemd"). A socket bound to every interface is reached on
// loopback. adminTLS is the admin server's configuration, nil for
// cleartext: the probe pins its certificate, since the address it dials
// need not be one the certificate names. It presents no credential.
func HealthzProbe(addr func() net.Addr, adminTLS *tls.Config) Probe {
	var pinned []byte
	if adminTLS != nil && len(adminTLS.Certificates) > 0 && len(adminTLS.Certificates[0].Certificate) > 0 {
		pinned = adminTLS.Certificates[0].Certificate[0]
	}
	tlsOn := adminTLS != nil
	return func(ctx context.Context) error {
		a := addr()
		if a == nil {
			return errAdminUnbound
		}
		return probeHealthz(ctx, probeAddr(a), tlsOn, pinned)
	}
}

// probeAddr returns the address a probe dials for the bound address a:
// loopback for a socket on every interface.
func probeAddr(a net.Addr) string {
	ap, err := netip.ParseAddrPort(a.String())
	if err != nil {
		return a.String()
	}
	if ap.Addr().IsUnspecified() {
		ap = netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), ap.Port())
	}
	return ap.String()
}

// probeHealthz sends GET /healthz to addr and wants 200. With tlsOn the
// connection must present the certificate pinned.
func probeHealthz(ctx context.Context, addr string, tlsOn bool, pinned []byte) error {
	tr := &http.Transport{DisableKeepAlives: true, Proxy: nil}
	defer tr.CloseIdleConnections()
	scheme := "http"
	if tlsOn {
		scheme = "https"
		tr.TLSClientConfig = &tls.Config{
			MinVersion: tls.VersionTLS12,
			// The admin server's own certificate is pinned instead.
			InsecureSkipVerify: true, //nolint:gosec // G402: VerifyConnection pins the admin server's own certificate.
			VerifyConnection: func(cs tls.ConnectionState) error {
				return checkPinned(cs.PeerCertificates, pinned)
			},
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, scheme+"://"+addr+pathHealthz, nil)
	if err != nil {
		return fmt.Errorf("admin probe: %w", err)
	}
	resp, err := (&http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}).Do(req)
	if err != nil {
		return fmt.Errorf("admin probe: %w", err)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<10))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("admin probe: /healthz answered %d", resp.StatusCode)
	}
	return nil
}

// errNotPinned is a TLS peer that does not present the pinned
// certificate.
var errNotPinned = errors.New("admin probe: the peer does not present the admin server's certificate")

// checkPinned accepts a chain whose leaf is the pinned certificate.
func checkPinned(chain []*x509.Certificate, pinned []byte) error {
	if len(chain) == 0 || len(pinned) == 0 || subtle.ConstantTimeCompare(chain[0].Raw, pinned) != 1 {
		return errNotPinned
	}
	return nil
}
