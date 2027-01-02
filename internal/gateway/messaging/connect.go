// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package messaging

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"

	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
)

// errHandshakeTimeout is the cause of a TLS handshake that ran past
// Connection.HandshakeTimeout.
var errHandshakeTimeout = errors.New("TLS handshake timeout")

// Connect opens a connection to address, over TLS where the Upstream has it. It
// is for a protocol in which TLS begins with the first byte, as in Kafka and
// MQTT. The error is an *Error of kind connect or tls, or the cause of ctx.
func (c *Connection) Connect(ctx context.Context, address string) (net.Conn, error) {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return nil, &Error{Kind: resilience.KindConnect, Err: err}
	}
	conn, err := c.Dial(ctx, "tcp", address)
	if err != nil {
		return nil, Failed(ctx, err, resilience.StageDial)
	}
	if c.TLS == nil {
		return conn, nil
	}
	return c.Secure(ctx, conn, host)
}

// Secure starts TLS on conn, a connection to host, which is an address without
// its port. It is for a protocol whose server speaks before TLS begins, as in
// NATS, and for an Upstream that has TLS. A handshake that fails closes conn.
// The error is an *Error of kind tls, or the cause of ctx.
func (c *Connection) Secure(ctx context.Context, conn net.Conn, host string) (net.Conn, error) {
	done := false
	defer func() {
		if !done { // Also after a panic.
			_ = conn.Close()
		}
	}()
	secured := tls.Client(conn, c.TLS(host))
	if err := c.handshake(ctx, secured); err != nil {
		return nil, Failed(ctx, err, resilience.StageTLS)
	}
	done = true
	return secured, nil
}

func (c *Connection) handshake(ctx context.Context, conn *tls.Conn) error {
	hctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	t := c.Clock.AfterFunc(c.HandshakeTimeout, func() { cancel(errHandshakeTimeout) })
	defer t.Stop()
	err := conn.HandshakeContext(hctx)
	if err != nil && errors.Is(context.Cause(hctx), errHandshakeTimeout) {
		return fmt.Errorf("%w: %w", errHandshakeTimeout, err)
	}
	return err
}
