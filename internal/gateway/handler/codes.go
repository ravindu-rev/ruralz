// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/gateway/admission"
	"github.com/ravindu-rev/ruralz/internal/gateway/executor"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// RZ codes the handler answers (docs/architecture/03-data-plane.md "RZ-RT
// registry").
const (
	// codeNoRoute is 404: no Route matched, CONNECT and OPTIONS * included.
	codeNoRoute = "RZ-RT-001"
	// codeHeaderTooLarge is 431: the request target and headers pass
	// limits.maxRequestHeaderBytes or MaxFieldLines.
	codeHeaderTooLarge = "RZ-RT-002"
	// codeBodyTooLarge is 413: the request body passed
	// limits.maxRequestBodyBytes.
	codeBodyTooLarge = "RZ-RT-003"
	// codeBudget is 503: a stream finds no room in the buffer budget.
	codeBudget = stream.CodeBudget
	// codeFull is 503: the in-flight ceiling, or the share of long-lived
	// operations in it, is full.
	codeFull = admission.CodeFull
	// codeWhen is 500: a match.when runtime error.
	codeWhen = "RZ-RT-006"
	// codeRouteTimeout is 504: the time of the request was over before an Upstream
	// got it.
	codeRouteTimeout = "RZ-RT-007"
	// codeGrace and codeDrain end a pinned request: 503 before commit.
	codeGrace = "RZ-RT-014"
	codeDrain = "RZ-RT-016"
	// codeRejected is 400: request hardening refused the target or framing.
	codeRejected = "RZ-RT-017"
	// codeWebSocket is 400: a WebSocket upgrade on a Route that serves no
	// session, such as one whose Upstream protocol is http.
	codeWebSocket = "RZ-RT-023"
	// codeUpgradeRequired is 426: a plain request on a Route whose Upstream
	// protocol is websocket.
	codeUpgradeRequired = "RZ-RT-030"
	// codePrefixLate is 408: the beginning of a body that a Route depends on did
	// not come within PrefixWindow.
	codePrefixLate = "RZ-RT-031"
	// codeFault is 500: an internal fault outside the Filter Chain.
	codeFault = "RZ-RT-025"
	// codeRedirectLocation is 500: a redirect whose locationExpression
	// failed or built no valid Location.
	codeRedirectLocation = "RZ-RT-027"
	// codeStreamTimeout is 504: an event stream a response gate read did not
	// end within the Route timeout.
	codeStreamTimeout = executor.CodeStreamTimeout
	// codeUpstreamTimeout and codeUpstreamReset are a response body that
	// failed while the response gate read it: a deadline ended it, or
	// anything else did.
	codeUpstreamTimeout = "RZ-UP-003"
	codeUpstreamReset   = "RZ-UP-004"
	// codeUnserved is 403: a request of an MCP Server that its ai.mcp Policy
	// did not run on, because of the Policy's when
	// (docs/architecture/06-ai-llm-gateway.md "MCP Server").
	codeUnserved = "RZ-AI-002"
	// codeAfterCommit records an Upstream body that failed after commit;
	// the stream ends with an error and has no status.
	codeAfterCommit = "RZ-UP-009"
)

// unmatchedRoute is the route label and access-record route of a request no
// Route matched (docs/architecture/10-observability.md "Naming and label
// rules").
const unmatchedRoute = "_unmatched"

// Protocol label values (docs/architecture/10-observability.md "Naming and
// label rules").
const (
	protoHTTP1     = "http1"
	protoHTTP2     = "http2"
	protoHTTP3     = "http3"
	protoSSE       = "sse"
	protoWebSocket = "websocket"
	protoGRPC      = "grpc"
	protoGraphQL   = "graphql"
)

// beforeCommit follows the status in the registered note of a code whose
// status holds only before commit, as in "503 before commit; stream ended
// after".
const beforeCommit = " before commit"

// statusTable returns the status of a Node-generated response with each
// registered code: its registered one, the one its row names before commit, or
// 502 for a code without either, such as RZ-UP-009, which only says that an
// Upstream's response did not pass. The Handler builds it once: errcode.Status
// builds the registry on every call, which the request path must not pay.
func statusTable() map[string]int {
	all := errcode.All()
	m := make(map[string]int, len(all))
	for _, c := range all {
		m[c.ID] = http.StatusBadGateway
		if c.Status != 0 {
			m[c.ID] = c.Status
		} else if note, _, ok := strings.Cut(c.StatusNote, beforeCommit); ok {
			if s, err := strconv.Atoi(note); err == nil {
				m[c.ID] = s
			}
		}
	}
	return m
}

// statusOf returns the status a Node-generated response with code carries
// (statusTable), and 500 for a code that is not registered.
func (h *Handler) statusOf(code string) int {
	if s, ok := h.statuses[code]; ok {
		return s
	}
	return http.StatusInternalServerError
}

// protoIndex returns the protocol label index of the HTTP version r came
// over.
func protoIndex(r *http.Request) int {
	switch r.ProtoMajor {
	case 3:
		return emit.ProtoHTTP3
	case 2:
		return emit.ProtoHTTP2
	default:
		return emit.ProtoHTTP1
	}
}

// protoLabel returns the protocol label value of the label index i.
func protoLabel(i int) string {
	switch i {
	case emit.ProtoHTTP2:
		return protoHTTP2
	case emit.ProtoHTTP3:
		return protoHTTP3
	case emit.ProtoSSE:
		return protoSSE
	case emit.ProtoWebSocket:
		return protoWebSocket
	case emit.ProtoGRPC:
		return protoGRPC
	case emit.ProtoGraphQL:
		return protoGraphQL
	default:
		return protoHTTP1
	}
}

// viaEntry returns the Via entry of r's client hop: its protocol version
// and the pseudonym ruralz (docs/architecture/07-multi-protocol.md "HTTP
// intermediary behavior").
func viaEntry(r *http.Request) string {
	switch {
	case r.ProtoMajor == 3:
		return "3 ruralz"
	case r.ProtoMajor == 2:
		return "2 ruralz"
	case r.ProtoMinor == 0:
		return "1.0 ruralz"
	default:
		return "1.1 ruralz"
	}
}
