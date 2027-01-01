// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package listener

import (
	"context"
	"crypto/tls"
	"net"
	"sync/atomic"

	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/faultlog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// Devices serves the connections of the mqtt and mqtts listeners
// (docs/architecture/07-multi-protocol.md "MQTT listeners"), as Options.Handler
// serves the requests of the others: internal/gateway/device.
type Devices interface {
	// Serve serves the connection of one device and closes it. conn is rec, or the
	// TLS connection over it, whose handshake Serve runs, within the time that the
	// device has to say who it is. On a listener with proxyProtocol, rec has the
	// address of the device once the first bytes of it were read. Serve returns once
	// nothing of the connection is left, and soon after ctx ended.
	Serve(ctx context.Context, rec *Conn, conn net.Conn)
	// Shutdown ends every connection in the words of the protocol, and every one
	// that Serve gets from then on, and waits until they have ended. When ctx ends
	// first it returns the error of that, and the Set ends the context of Serve.
	Shutdown(ctx context.Context) error
}

// places counts the open connections of a listener for devices, over all of its
// sockets.
type places struct{ taken atomic.Int64 }

// take takes one of most places, and reports false when none is free.
func (p *places) take(most int) bool {
	for {
		n := p.taken.Load()
		if n >= int64(most) {
			return false
		}
		if p.taken.CompareAndSwap(n, n+1) {
			return true
		}
	}
}

// give gives a place back.
func (p *places) give() { p.taken.Add(-1) }

// serveDevice serves rec, the connection of a device, on a goroutine of its own,
// which Set.running counts. One beyond the mqtt.maxConnections of the listener is
// closed before its TLS handshake, and counts as refused: unlike a client of the
// other listeners, a device stays connected, so waiting for a place could take
// days.
func (ep *endpoint) serveDevice(rec *Conn) {
	s := ep.s
	if !ep.places.take(rec.mqtt.MaxConnections) {
		rec.count(emit.ConnRefused, rec.first)
		_ = rec.Close()
		return
	}
	rec.place = &ep.places
	var nc net.Conn = rec
	if ep.overTLS {
		nc = tls.Server(rec, ep.tlsCfg)
		ep.observe(nc)
	}
	s.running.Go(func() { s.runDevice(rec, nc) })
}

// runDevice serves the connection nc of a device, whose record is rec. A panic ends
// that alone.
func (s *Set) runDevice(rec *Conn, nc net.Conn) {
	defer goroutine.Catch(func(f goroutine.Fault) {
		s.log.Error("listener device connection panicked", append([]any{catalog.KeyListener, rec.listener}, faultlog.Attrs(f)...)...)
	})
	defer func() { _ = rec.Close() }()
	s.serveDevice(rec, nc)
}
