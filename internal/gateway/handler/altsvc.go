// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"net/http"

	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// headerAltSvc is the field that names the alternative services of an origin
// (RFC 7838).
const headerAltSvc = "Alt-Svc"

// altSvcField puts the Alt-Svc field of l in hdr, the header section of a
// response over proto, the label of its HTTP version (protoIndex) whatever
// protocol the request counts under, so that clients of HTTP/1.1 and HTTP/2
// find HTTP/3 (docs/architecture/03-data-plane.md "Listeners and protocols").
// A response over HTTP/3 never carries it. The field speaks of the origin the
// client asked, so on a listener with http3 an Upstream's own, which speaks of
// the Upstream, never passes; a listener without http3 leaves it as it came.
func altSvcField(hdr http.Header, l *snapshot.Listener, proto int) {
	switch {
	case l == nil || len(l.AltSvc) == 0:
	case proto == emit.ProtoHTTP3:
		delete(hdr, headerAltSvc)
	default:
		hdr[headerAltSvc] = l.AltSvc
	}
}

// altSvcBare is altSvcField for a response to r written without a pinned
// snapshot, by the listener of the active one.
func (h *Handler) altSvcBare(hdr http.Header, r *http.Request) {
	snap, conn := h.snaps.Active(), h.connOf(r.Context())
	if snap != nil && conn != nil {
		altSvcField(hdr, listenerOf(snap, conn.Listener()), protoIndex(r))
	}
}
