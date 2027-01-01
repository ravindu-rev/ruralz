// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package pluginhost

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"unicode/utf8"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/redact"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// guestLog writes one guest log line at level (docs/architecture/05-wasm-
// plugin-system.md "Default limits", Guest logs): a message is truncated
// at 4 KiB, a call drops what passes 16 KiB, and a Policy drops what passes
// 1 MiB per second, a line counting for at least 256 bytes of both; each is
// counted by what became of it, and known credentials are redacted. msg holds
// logMessageBytes at most, and truncated tells that the message is longer. ctx is
// that of the call.
func (c *call) guestLog(ctx context.Context, level int32, msg []byte, truncated bool) {
	size := max(len(msg), logLineBytes)
	if c.logBytes+size > logCallBytes || !c.b.logs.admit(size) {
		c.b.tel.guestLog(c.stripe(), emit.GuestLogDropped)
		return
	}
	c.logBytes += size
	if truncated {
		c.b.tel.guestLog(c.stripe(), emit.GuestLogTruncated)
	} else {
		c.b.tel.guestLog(c.stripe(), emit.GuestLogWritten)
	}
	text := c.redact(validUTF8(msg))
	attrs := []slog.Attr{
		slog.String(catalog.KeyPolicy, c.b.policy),
		slog.String(catalog.KeyPlugin, c.b.plugin),
		slog.Bool(catalog.KeyTruncated, truncated),
	}
	if c.inPhase() {
		attrs = append(attrs, slog.String(catalog.KeyPhase, c.ph.String()))
		if c.x != nil {
			attrs = append(attrs, slog.String(catalog.KeyTraceID, c.x.RequestID()))
		}
	}
	attrs = append(attrs, slog.String(catalog.KeyGuestText, text))
	c.b.logger.LogAttrs(c.logContext(ctx), slogLevel(level), "plugin log", attrs...)
}

// logFull reports whether the log takes no line more from this call.
func (c *call) logFull() bool { return c.logBytes+logLineBytes > logCallBytes }

// slogLevel maps a guest level to a slog level.
func slogLevel(level int32) slog.Level {
	switch level {
	case levelDebug:
		return slog.LevelDebug
	case levelWarn:
		return slog.LevelWarn
	case levelError:
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

// validUTF8 returns msg with invalid UTF-8 replaced.
func validUTF8(msg []byte) string {
	if utf8.Valid(msg) {
		return string(msg)
	}
	return strings.ToValidUTF8(string(msg), "�")
}

// redact replaces the request's credential header values the call may not
// read, and the Policy's resolved secrets, in a guest log line. A filter that
// acts on another context than that of the call knows both requests, whichever
// the line is for.
func (c *call) redact(s string) string {
	var known [][]byte
	if p := c.inst; p != nil && p.p != nil {
		known = append(known, p.p.secrets...)
	}
	known = c.b.credentials(known, c.x)
	if c.pw != nil && c.pw.on != c.pw.own && c.pw.own != nil {
		known = c.pw.own.b.credentials(known, c.pw.x)
	}
	if len(known) == 0 {
		return s
	}
	b := []byte(s)
	for _, k := range known {
		if len(k) < 4 {
			// Short values would redact ordinary text; credentials and
			// secrets are longer.
			continue
		}
		b = bytes.ReplaceAll(b, k, []byte(redact.Marker))
	}
	return string(b)
}

// credentials appends the values of x's credential headers to known; x is nil
// without a request.
func (b *binding) credentials(known [][]byte, x filter.Exchange) [][]byte {
	if x == nil {
		return known
	}
	for k, vs := range x.Header() {
		if !b.creds.Credential(k) {
			continue
		}
		for _, v := range vs {
			known = append(known, []byte(v))
		}
	}
	return known
}

// logContext returns the context that what a guest writes now has in the log, in a
// call whose context is ctx: by that a line has the trace of its request, and one that
// a filter writes for another context has none.
func (c *call) logContext(ctx context.Context) context.Context {
	if c.pw != nil && c.pw.on != c.pw.own {
		return withoutRequest(ctx)
	}
	return ctx
}
