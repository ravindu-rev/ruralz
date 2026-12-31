// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"log/slog"
	"slices"
	"strconv"
	"time"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// noMethod is seen.method of a body that is no message.
const noMethod = -1

// seen is what the metrics and the span of the Policy tell of one request
// (docs/architecture/10-observability.md "MCP requests"). It names methods,
// versions and tools by the lists of the server: a name that only the client gave
// is none of them, so nothing here repeats a text of the request.
type seen struct {
	// method is the place of the message's method in Filter.methods, one past the
	// last for any other method.
	method int
	// version is the emit.AIMCPVersion* that the message is in, for an answered
	// initialize the version of the answer.
	version int
	// tool is the tool that the message calls, nil for none of the server.
	tool *tool
	// start is when the body was there, and ran is set once the call of tool passed
	// every check of the message.
	start time.Time
	ran   bool
	// rpc is the code of the JSON-RPC error in the answer, 0 for none, and failed
	// says that the answer is the result of a tool call that failed.
	rpc    int
	failed bool
}

// read notes the method of the message m.
func (s *seen) read(methods []string, m *message) {
	if s.method = slices.IndexFunc(methods, m.method.is); s.method < 0 {
		s.method = len(methods)
	}
}

// speaks notes the protocol version v.
func (s *seen) speaks(v string) {
	if s.version = slices.Index(versions(), v); s.version < 0 {
		s.version = emit.AIMCPVersionOther
	}
}

// tell counts the request of a into the metrics of the Policy and describes it on
// the Policy's span. r is what the Filter returns: only a response carries a
// JSON-RPC error or a result, and a request without one is a failure that the data
// plane counts.
func (f *Filter) tell(a *answer, r filter.Result) {
	s := &a.seen
	if r.Outcome != filter.Respond {
		s.rpc, s.failed = 0, false
	}
	stripe := a.x.Stripe()
	if s.method != noMethod {
		f.metrics.Messages[min(s.method, emit.AIMCPMethodOther)][s.version].Add(stripe, 1)
		f.describe(a.x, s)
	}
	if s.rpc != 0 {
		code := strconv.Itoa(s.rpc)
		if i := slices.Index(catalog.AIMCPErrors(), code); i >= 0 {
			f.metrics.Errors[i].Add(stripe, 1)
		}
		a.x.Annotate(catalog.AttrMCPStatus, slog.StringValue(code))
		if !asked(s.rpc) {
			a.x.Annotate(catalog.AttrErrorType, slog.StringValue(code))
		}
	}
	if !s.ran {
		return
	}
	s.tool.metrics.Duration.Record(stripe, uint64(max(f.clock.Since(s.start), 0)))
	if s.failed {
		s.tool.metrics.Errors.Add(stripe, 1)
		a.x.Annotate(catalog.AttrErrorType, slog.StringValue(catalog.MCPToolError))
	}
}

// describe says on the span of the Policy which message the request was.
func (f *Filter) describe(x filter.Exchange, s *seen) {
	method := catalog.MCPOther
	if s.method < len(f.methods) {
		method = f.methods[s.method]
	}
	x.Annotate(catalog.AttrMCPMethod, slog.StringValue(method))
	if v := versions(); s.version < len(v) {
		x.Annotate(catalog.AttrMCPVersion, slog.StringValue(v[s.version]))
	}
	if s.method == emit.AIMCPToolsCall {
		x.Annotate(catalog.AttrGenAIOperation, slog.StringValue(catalog.GenAIOperationExecuteTool))
	}
	if s.tool != nil {
		x.Annotate(catalog.AttrMCPTool, slog.StringValue(s.tool.name))
	}
}

// asked reports whether the JSON-RPC error rpc says that the client asked for what
// the server cannot serve, which the conventions do not count as an error of the
// server's span.
func asked(rpc int) bool {
	switch rpc {
	case rpcParse, rpcInvalidRequest, rpcMethodNotFound, rpcInvalidParams:
		return true
	default:
		return false
	}
}
