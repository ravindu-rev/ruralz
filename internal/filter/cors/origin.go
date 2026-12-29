// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package cors

import (
	"net/http"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/clientaddr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/httpfield"
)

// Foreign reports whether the WebSocket handshake x, which came with the header
// section h, is that of a page of another origin than the one it was sent to
// (docs/architecture/07-multi-protocol.md "Pages of other origins"). Every browser says
// where the page is from, and a client that is none has no need to. What a client
// behind a trusted proxy sent it to is what that proxy reports.
func Foreign(x filter.Exchange, h http.Header) bool {
	origin := h[fieldOrigin]
	if len(origin) == 0 {
		return false
	}
	scheme, host := x.Scheme(), x.Received().Authority
	if src := x.Source(); src.PeerTrusted {
		scheme, host = clientaddr.Target(src.IP, h, scheme, host)
	}
	of, at, ok := strings.Cut(origin[0], "://")
	return len(origin) > 1 || !ok || !strings.EqualFold(of, scheme) || !httpfield.SameAuthority(at, host, scheme)
}
