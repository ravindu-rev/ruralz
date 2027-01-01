// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package device

import (
	"context"
	"log/slog"

	"github.com/ravindu-rev/ruralz/internal/gateway/mqtt"
	"github.com/ravindu-rev/ruralz/internal/gateway/mqtt/packet"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/faultlog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// version returns the index of the label of v.
func version(v packet.Version) int {
	if v == packet.V5 {
		return emit.MQTT5
	}
	return emit.MQTT311
}

// opened counts a device that is signed in.
func (l *link) opened(v packet.Version) {
	l.m.Connects[version(v)][emit.ConnectAccepted].Add(l.rec.Stripe(), 1)
	l.m.Connections[version(v)].Add(l.rec.Stripe(), 1)
}

// closed counts the end of the connection of a device that was signed in.
func (l *link) closed(v packet.Version, e mqtt.End) {
	l.m.Connections[version(v)].Add(l.rec.Stripe(), -1)
	l.m.Disconnects[l.reason(&e)].Add(l.rec.Stripe(), 1)
	l.violated(&e)
}

// failed counts a CONNECT of a device that did not get in. A connection that never named a version which the
// Node speaks is among those of the listener alone.
func (l *link) failed(v packet.Version, e mqtt.End) {
	if v != 0 {
		l.m.Connects[version(v)][result(&e)].Add(l.rec.Stripe(), 1)
	}
	l.violated(&e)
}

// reason returns the label of how the connection of a signed-in device ended
// (docs/architecture/10-observability.md "Ruralz Gateway metrics").
func (l *link) reason(e *mqtt.End) int {
	switch e.Cause {
	case mqtt.Disconnected:
		return emit.DisconnectByDevice
	case mqtt.Lost, mqtt.KeepAlive, mqtt.Stalled, mqtt.Unread:
		return emit.DisconnectLost
	case mqtt.Violated:
		return emit.DisconnectInvalid
	case mqtt.TakenOver:
		return emit.DisconnectTakenOver
	case mqtt.Faulted:
		return emit.DisconnectFault
	default:
	}
	code := e.Code
	if leaving := packet.ReasonCode(l.leaving.Load()); code == packet.UnspecifiedError && leaving != 0 { //nolint:gosec // G115: link.drain put a ReasonCode there.
		if leaving == code {
			// So link.revised ends a connection.
			return emit.DisconnectFault
		}
		// A message of MQTT 3.1.1 that has to come again closed a connection that was to end anyway.
		code = leaving
	}
	switch code {
	case packet.NotAuthorized:
		if l.withdrawn.Load() {
			return emit.DisconnectWithdrawn
		}
		return emit.DisconnectRevoked
	case packet.MaximumConnectTime:
		return emit.DisconnectExpired
	case packet.AdministrativeAction:
		return emit.DisconnectSuperseded
	case packet.PacketTooLarge:
		// The device takes no answer of that size.
		return emit.DisconnectInvalid
	default:
	}
	if e.Cause == mqtt.Denied && code != packet.ServerShuttingDown {
		return emit.DisconnectResend
	}
	return emit.DisconnectShutdown
}

// result returns the label of what came of a CONNECT that did not open its connection
// (docs/architecture/10-observability.md "Ruralz Gateway metrics").
func result(e *mqtt.End) int {
	switch e.Cause {
	case mqtt.Violated:
		return emit.ConnectInvalid
	case mqtt.Denied:
		switch e.Code {
		case packet.BadUserNameOrPassword, packet.NotAuthorized:
			return emit.ConnectDenied
		case packet.BadAuthenticationMethod, packet.QoSNotSupported, packet.RetainNotSupported,
			packet.ClientIdentifierNotValid, packet.PacketTooLarge:
			return emit.ConnectInvalid
		default:
			return emit.ConnectUnavailable
		}
	case mqtt.Shutdown, mqtt.Canceled, mqtt.Faulted:
		return emit.ConnectUnavailable
	default:
		return emit.ConnectLost
	}
}

// ran counts a message by what became of it.
func (l *link) ran(_ packet.Version, o mqtt.Outcome, _ packet.ReasonCode) {
	i := emit.IngressRefused
	switch o {
	case mqtt.Accepted:
		i = emit.IngressAccepted
	case mqtt.Dropped:
		i = emit.IngressDropped
	default:
	}
	l.m.Messages[i].Add(l.rec.Stripe(), 1)
}

// violated logs at debug level what a device sent that it may not send, for whoever writes its program: one
// of MQTT 3.1.1 does not hear of it. The error has nothing of what the device sent.
func (l *link) violated(e *mqtt.End) {
	if e.Cause == mqtt.Violated {
		l.s.o.Logger.LogAttrs(context.Background(), slog.LevelDebug, "device broke the protocol",
			slog.String(catalog.KeyListener, l.rec.Listener()), slog.Any(catalog.KeyError, e.Err))
	}
}

// panicked is the hook of the MQTT server for a fault in the service of a device.
func (l *link) panicked(value any, stack []byte) {
	l.fault(context.Background(), goroutine.Fault{Value: value, Stack: stack})
}

// fault logs a fault in the service of a device, without the value, since that could hold what the device
// sent (docs/architecture/03-data-plane.md "Faults").
func (l *link) fault(ctx context.Context, f goroutine.Fault) {
	l.s.o.Logger.ErrorContext(ctx, "device handling panic recovered",
		append([]any{catalog.KeyListener, l.rec.Listener()}, faultlog.Attrs(f)...)...)
}
