// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package websocket

import (
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/clientaddr"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/httpfield"
)

// codeOrigin is 403: the page that asks for a session may not have one.
const codeOrigin = "RZ-RT-008"

// errOrigin is a session that the page of another origin asked for and may not have.
var errOrigin = errcode.Wrap(codeOrigin, errors.New("websocket: the page of another origin may not open the session"))

// Fields with which a browser and a server settle what a page may read, in the CORS
// protocol of the Fetch standard.
const (
	fieldOrigin           = "Origin"
	fieldAllowOrigin      = "Access-Control-Allow-Origin"
	fieldAllowCredentials = "Access-Control-Allow-Credentials"
)

// Fields that hold credentials of a user, which a browser sends whatever page asks.
const (
	fieldCookie        = "Cookie"
	fieldAuthorization = "Authorization"
)

// foreign reports whether the handshake r, which c serves, comes from a page of another
// origin than the one it was sent to (docs/architecture/07-multi-protocol.md "Pages of
// other origins"). Every browser says where the page is from, and a client that is none
// has no need to.
func foreign(c snapshot.Call, r *http.Request) bool {
	origin := r.Header[fieldOrigin]
	if len(origin) == 0 {
		return false
	}
	x := c.Exchange()
	scheme, host := x.Scheme(), r.Host
	if src := x.Source(); src.PeerTrusted {
		scheme, host = clientaddr.Target(src.IP, r.Header, scheme, host)
	}
	of, at, ok := strings.Cut(origin[0], "://")
	return len(origin) > 1 || !ok || !strings.EqualFold(of, scheme) || !httpfield.SameAuthority(at, host, scheme)
}

// readable reports whether a browser would let the page that sent the handshake r,
// which c serves, read an answer with the header section h, as it does for any other
// request of a page: the CORS check of the Fetch standard.
func readable(c snapshot.Call, r *http.Request, h http.Header) bool {
	origin, allowed := r.Header[fieldOrigin], h[fieldAllowOrigin]
	if len(origin) != 1 || origin[0] == "" || len(allowed) != 1 {
		return false
	}
	if len(r.Header[fieldCookie]) == 0 && len(r.Header[fieldAuthorization]) == 0 && len(c.Exchange().TLS().PeerCertificates()) == 0 {
		return allowed[0] == "*" || allowed[0] == origin[0]
	}
	return allowed[0] == origin[0] && slices.Equal(h[fieldAllowCredentials], []string{"true"})
}
