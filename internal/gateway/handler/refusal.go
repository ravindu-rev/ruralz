// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"maps"
	"net/http"

	"github.com/ravindu-rev/ruralz/internal/gateway/grpc/protocol"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// callOf returns the gRPC, gRPC-Web or Connect call that the request is, whose
// client the Node answers in its protocol where no Server does. A request of a
// Route for calls is one by less than any other: on a Route for HTTP exchanges it
// is none, and before the match it has to say so
// (docs/architecture/03-data-plane.md "Error response format"). A message is none,
// whatever its content type says.
func (st *state) callOf() (protocol.Call, bool) {
	switch {
	case st.msg != nil:
		return protocol.Call{}, false
	case st.route == nil:
		return protocol.Sure(st.r)
	case st.route.Calls != nil:
		return protocol.Of(st.r)
	default:
		return protocol.Call{}, false
	}
}

// callHead is problemHead for a call: it fills hdr with the answer to c that tells
// of code, in the words of c's protocol, writes the header section, and leaves the
// body in st.scratch. The request counts under status, whatever HTTP status the
// protocol has for the answer, and its records have the gRPC status.
func (st *state) callHead(hdr http.Header, c protocol.Call, code string, status int) {
	st.proto = emit.ProtoGRPC
	st.codeHead(hdr, code, status)
	end := protocol.Refused(status, code, "")
	st.endStatus, st.endSet = int(end.Code), true
	a := st.h.calls.Answer(c, &end, nil)
	maps.Copy(hdr, a.Header)
	hdr[headerCacheControl] = []string{noStore}
	st.scratch = append(st.scratch[:0], a.Body...)
	st.w.WriteHeader(a.Status)
	// net/http takes the values of the announced fields once the handler is done.
	maps.Copy(hdr, a.Trailer)
}

// writeBareCall is writeBareProblem for the call c.
func (h *Handler) writeBareCall(w http.ResponseWriter, r *http.Request, c protocol.Call, code string) {
	end := protocol.Refused(h.statusOf(code), code, "")
	a := h.calls.Answer(c, &end, nil)
	hdr := w.Header()
	maps.Copy(hdr, a.Header)
	hdr[headerCacheControl] = []string{noStore}
	hdr[headerDate] = h.date.get(h.clk.Now())
	h.altSvcBare(hdr, r)
	w.WriteHeader(a.Status)
	_, _ = w.Write(a.Body)
	maps.Copy(hdr, a.Trailer)
}
