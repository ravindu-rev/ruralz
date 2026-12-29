// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package websocket

import (
	"errors"
	"net/http"
	"slices"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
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

// readable reports whether a browser would let the page that sent the handshake r,
// which c serves, read an answer with the header section h, as it does for any other
// request of a page: the CORS check of the Fetch standard, which asks more of the
// answer to a request with credentials (filter.Received.Credentials).
func readable(c snapshot.Call, r *http.Request, h http.Header) bool {
	origin, allowed := r.Header[fieldOrigin], h[fieldAllowOrigin]
	if len(origin) != 1 || origin[0] == "" || len(allowed) != 1 {
		return false
	}
	if !c.Exchange().Received().Credentials {
		return allowed[0] == "*" || allowed[0] == origin[0]
	}
	return allowed[0] == origin[0] && slices.Equal(h[fieldAllowCredentials], []string{"true"})
}
