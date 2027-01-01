// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"errors"
	"net"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/egress"
	"github.com/ravindu-rev/ruralz/internal/gateway/setting"
	"github.com/ravindu-rev/ruralz/internal/signing"
)

// listen returns a loopback listener closed when t ends.
func listen(t *testing.T) net.Listener {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	return ln
}

// TestRegistryDialer checks the egress rule of OCI pulls
// (docs/architecture/08-security-and-identity.md "Signed Revisions and
// Plugin artifacts"): the registry RURALZ_CONFIG names is reached whatever
// its address, here loopback, which the guard denies; any other
// connection, such as a redirect to a blob store on loopback, goes through
// the guard; a registry named without a port is its port 443 only.
func TestRegistryDialer(t *testing.T) {
	guard, err := egress.ParseAllow("")
	if err != nil {
		t.Fatal(err)
	}
	named, other := listen(t), listen(t)
	dial := registryDialer(named.Addr().String(), guard)
	conn, err := dial(t.Context(), "tcp", named.Addr().String())
	if err != nil {
		t.Fatalf("dial the named registry: %v", err)
	}
	_ = conn.Close()
	if _, err := dial(t.Context(), "tcp", other.Addr().String()); !errors.Is(err, egress.ErrDenied) {
		t.Fatalf("dial another loopback address: %v, want egress.ErrDenied", err)
	}
	host, _, err := net.SplitHostPort(named.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := registryDialer(host, guard)(t.Context(), "tcp", named.Addr().String()); !errors.Is(err, egress.ErrDenied) {
		t.Fatalf("a registry named without a port reached another port: %v, want egress.ErrDenied", err)
	}
	// RURALZ_FETCH_ALLOW admits the other address.
	allowed, err := egress.ParseAllow("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	conn, err = registryDialer(named.Addr().String(), allowed)(t.Context(), "tcp", other.Addr().String())
	if err != nil {
		t.Fatalf("dial an allowed address: %v", err)
	}
	_ = conn.Close()
}

func TestSourceName(t *testing.T) {
	ref, err := signing.ParseReference("registry.example/acme/config:prod")
	if err != nil {
		t.Fatal(err)
	}
	if got := sourceName(setting.Settings{Mode: setting.ModeOCI, OCI: ref}); got != "oci://registry.example/acme/config:prod" {
		t.Errorf("sourceName(OCI) = %q", got)
	}
	if got := sourceName(setting.Settings{Mode: setting.ModeFile, Config: "/srv/bundle"}); got != "/srv/bundle" {
		t.Errorf("sourceName(file) = %q", got)
	}
	for want, addresses := range map[string][]string{
		"ruralz-control://control.example:8091":                    {"control.example:8091"},
		"ruralz-control://relay.example:8091,control.example:8091": {"relay.example:8091", "control.example:8091"},
	} {
		if got := sourceName(setting.Settings{Mode: setting.ModeControl, ControlAddresses: addresses}); got != want {
			t.Errorf("sourceName(control) = %q, want %q", got, want)
		}
	}
}
