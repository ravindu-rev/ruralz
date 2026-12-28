// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package listener

import (
	"crypto/tls"
	"net"
	"net/http"
	"net/netip"
	"syscall"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/sockbuf"
)

// socketOption returns the value of an option of the socket below c.
func socketOption(t *testing.T, c net.Conn, level, name int) int {
	t.Helper()
	for {
		w, ok := c.(interface{ NetConn() net.Conn })
		if !ok {
			break
		}
		c = w.NetConn()
	}
	rc, err := c.(*net.TCPConn).SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var v int
	var serr error
	if err := rc.Control(func(fd uintptr) { v, serr = syscall.GetsockoptInt(int(fd), level, name) }); err != nil || serr != nil {
		t.Fatal(err, serr)
	}
	return v
}

// TestClientBuffers: for each connection of a client, whatever the listener, and
// for each of the admin port, the kernel holds at most 128 KiB that the Node wrote
// and it has not sent, and about 256 KiB that came and nobody has read
// (docs/architecture/03-data-plane.md "Bounded resources").
func TestClientBuffers(t *testing.T) {
	// notSentLowat is TCP_NOTSENT_LOWAT, which package syscall does not name.
	const notSentLowat = 0x19
	served := make(chan net.Conn, 1)
	h := newHarness(t, func(o *Options) {
		o.Handler = http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { served <- ConnFrom(r.Context()) })
	})
	p := newTestPKI(t)
	proxied := httpListener("proxied", 0)
	proxied.ProxyProtocol = true
	h.activate(t, snap(httpListener("web", 0), httpsListener("secure", false, p.cert(t, "shop", "127.0.0.1")), proxied), p.secrets)
	admin := bindAdmin(t, 0, false)
	ln, err := admin.Listen()
	if err != nil {
		t.Fatal(err)
	}
	request := func(c *rawConn) net.Conn {
		if r := c.mustRoundTrip(t); r.status != http.StatusOK {
			t.Fatalf("the listener answers %d", r.status)
		}
		return recv(t, "the request", served)
	}
	header := proxyV2(netip.MustParseAddrPort("192.0.2.1:4711"), netip.MustParseAddrPort("192.0.2.2:80"))
	for _, tt := range []struct {
		name string
		open func() net.Conn
	}{
		{"http", func() net.Conn { return request(dialRaw(t, h.addr(t, "web"), nil)) }},
		{"https", func() net.Conn {
			return request(dialTLS(t, h.addr(t, "secure"), &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: p.roots()}))
		}},
		{"proxyProtocol", func() net.Conn { return request(dialRaw(t, h.addr(t, "proxied"), header)) }},
		{"admin", func() net.Conn {
			dialRaw(t, admin.Addr().String(), nil)
			c, err := ln.Accept()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = c.Close() })
			return c
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := tt.open()
			if v := socketOption(t, c, syscall.IPPROTO_TCP, notSentLowat); v != 128<<10 {
				t.Errorf("the kernel holds %d bytes unsent, want 128 KiB", v)
			}
			// The same bound on another connection tells what the kernel makes of it.
			like := dialRaw(t, h.addr(t, "web"), nil).Conn
			sockbuf.LimitUnread(like, 256<<10)
			if v, want := socketOption(t, c, syscall.SOL_SOCKET, syscall.SO_RCVBUF), socketOption(t, like, syscall.SOL_SOCKET, syscall.SO_RCVBUF); v != want {
				t.Errorf("the kernel takes %d bytes for what nobody has read, want the %d of a bound of 256 KiB", v, want)
			}
		})
	}
}
