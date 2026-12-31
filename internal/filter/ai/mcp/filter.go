// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/validation/jsonschema"
	"github.com/ravindu-rev/ruralz/internal/httpfield"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

const (
	// CodeRefused is RZ-AI-002: a message, a method or an origin that the server
	// refuses, and a response of a tool's Route that it cannot give its client.
	CodeRefused = "RZ-AI-002"
	// CodeUndecided is RZ-AI-014: the server could not answer.
	CodeUndecided = "RZ-AI-014"
	// codeResponseTooLarge is RZ-UP-010: a response over
	// limits.maxResponseBodyBytes.
	codeResponseTooLarge = "RZ-UP-010"
)

// The methods the server answers.
const (
	methodDiscover   = "server/discover"
	methodInitialize = "initialize"
	methodPing       = "ping"
	methodList       = "tools/list"
	methodCall       = "tools/call"
)

// Sentinel errors: why the server cannot decide.
var (
	errNoMessage = errors.New("ai.mcp: no request message")
	errDecoded   = fmt.Errorf("ai.mcp: the arguments take too much memory: %w", filter.ErrTooLarge)
)

// Filter is a compiled ai.mcp Policy. It is immutable but for its pools and
// safe for concurrent use.
type Filter struct {
	// origins holds the exact allowOrigins entries; anyOrigin is set when one is
	// "*".
	origins   map[string]struct{}
	anyOrigin bool
	tools     map[string]*tool
	targets   []string
	limits    filter.Limits
	// longestTarget is the longest request target that a call builds, and
	// longestName the length of the longest name of a tool.
	longestTarget, longestName int
	// schemas holds the compiled schemas by document, for the next Revision.
	schemas map[[32]byte]*jsonschema.Schema

	// info is serverInfo. The others are the members of the results that are the
	// same for every client: discovery and handshake without the version, list
	// for both kinds of versions.
	info, discovery, handshake, list, statelessList []byte

	clock clock.Clock
	// metrics are the handles of the Policy but those of its tools, which each tool
	// has, and methods the names of catalog.MCPMethods.
	metrics emit.AIMCPMetrics
	methods []string

	readers *sync.Pool // of *reader
	// arguments and results decode under the limits of a request and of a
	// response.
	arguments, results *sync.Pool // of *jsonval.Decoder
}

var _ filter.Dispatcher = (*Filter)(nil)

// Targets implements filter.Dispatcher: the Routes of the tools, each once, by
// name.
func (f *Filter) Targets() []string { return slices.Clone(f.targets) }

// Handle answers the request: in onRequestHeaders one that is no POST or that
// comes from an origin the server does not serve, in onRequestBody any other.
func (f *Filter) Handle(ctx context.Context, p phase.Phase, x filter.Exchange) filter.Result {
	switch p {
	case phase.OnRequestHeaders:
		return f.admit(x)
	case phase.OnRequestBody:
		return f.serve(ctx, x)
	default:
		return filter.Next()
	}
}

// admit refuses a request that no message can come with: one whose method is not
// POST, since the server has neither a stream to open nor a session to end, and
// one a browser sends for a page of an origin that allowOrigins does not hold.
func (f *Filter) admit(x filter.Exchange) filter.Result {
	if x.Method() != http.MethodPost {
		return filter.Deny(http.StatusMethodNotAllowed, CodeRefused, http.Header{"Allow": {http.MethodPost}})
	}
	if !f.anyOrigin {
		for _, o := range x.Header()["Origin"] {
			if _, ok := f.origins[o]; !ok {
				return filter.Deny(http.StatusForbidden, CodeRefused, nil)
			}
		}
	}
	return filter.Next()
}

// serve answers the message of the body and tells what it was, and what has become
// of it, in the metrics and the span of the Policy.
func (f *Filter) serve(ctx context.Context, x filter.Exchange) filter.Result {
	a := &answer{f: f, x: x, seen: seen{method: noMethod, version: emit.AIMCPVersionOther}}
	r := f.respond(ctx, a)
	f.tell(a, r)
	return r
}

// respond reads the message of the body, checks it in the order of
// docs/architecture/06-ai-llm-gateway.md "MCP Server" (Checks) and answers it.
func (f *Filter) respond(ctx context.Context, a *answer) filter.Result {
	x := a.x
	msg := x.Message()
	if msg == nil {
		return filter.Undecided(CodeUndecided, errNoMessage)
	}
	h := msg.Header()
	if !jsonval.IsJSONContent(h["Content-Type"]) {
		return a.refuse(http.StatusBadRequest, rpcInvalidRequest, "Invalid Request: the body is not application/json")
	}
	if httpfield.NamesCoding(h["Content-Encoding"]) {
		return a.refuse(http.StatusBadRequest, rpcInvalidRequest, "Invalid Request: the body has a content coding")
	}
	body, err := msg.Body(ctx)
	if err != nil {
		return filter.Undecided(CodeUndecided, fmt.Errorf("ai.mcp: request body: %w", err))
	}
	a.start = f.clock.Now()
	m, is, err := f.read(body, x)
	if err != nil {
		return filter.Undecided(CodeUndecided, fmt.Errorf("ai.mcp: request body: %w", err))
	}
	switch is {
	case readMalformed:
		return a.refuse(http.StatusBadRequest, rpcParse, "Parse error: the body is not strict JSON")
	case readInvalid:
		return a.refuse(http.StatusBadRequest, rpcInvalidRequest, "Invalid Request: the body is not one JSON-RPC request or notification")
	case readMessage:
	}
	a.id = m.id
	a.read(f.methods, &m)

	v, fault, served := versionOf(h, &m)
	a.speaks(v)
	switch {
	case fault != "":
		return a.refuse(http.StatusBadRequest, rpcHeaderMismatch, "Header mismatch: "+fault)
	case !served:
		return a.unsupported(v)
	}
	a.stateless = v == versionStateless
	c, err := f.callOf(x, &m)
	if err != nil {
		return filter.Undecided(CodeUndecided, err)
	}
	defer c.drop(x)
	a.tool = c.tool
	if a.stateless {
		if fault := mirrored(h, &m, c.tool, c.args); fault != "" {
			return a.refuse(http.StatusBadRequest, rpcHeaderMismatch, "Header mismatch: "+fault)
		}
		if p := &m.params; !m.notification() && (p.metaVersion.kind != jsonval.KindString || p.capabilities.kind != jsonval.KindObjectStart) {
			return a.refuse(http.StatusBadRequest, rpcInvalidParams, "Invalid params: _meta needs "+metaVersion+" and "+metaCapabilities)
		}
	}
	if m.notification() {
		// There is nothing to do for one: the server keeps no session to
		// initialize and no request to cancel but those whose client is still
		// connected, and a client that leaves cancels its own.
		return filter.Reply(&filter.Response{Status: http.StatusAccepted, Body: []byte{}})
	}
	return f.request(ctx, a, &m, &c)
}

// request answers the request m, which passed every check.
func (f *Filter) request(ctx context.Context, a *answer, m *message, c *toolCall) filter.Result {
	switch {
	case m.method.is(methodCall):
		return f.call(ctx, a, c)
	case m.method.is(methodList):
		if k := m.params.cursor.kind; k != jsonval.KindInvalid && k != jsonval.KindNull {
			// The server gives every tool in one page, so it never gave a cursor.
			return a.refuse(http.StatusOK, rpcInvalidParams, "Invalid params: the cursor is not one this server gave")
		}
		if a.stateless {
			return a.result(piece{text: f.statelessList})
		}
		return a.result(piece{text: f.list})
	case m.method.is(methodDiscover) && a.stateless:
		return a.result(piece{text: f.discovery})
	case m.method.is(methodInitialize) && !a.stateless:
		if m.params.version.kind != jsonval.KindString {
			return a.refuse(http.StatusOK, rpcInvalidParams, "Invalid params: protocolVersion is not a string")
		}
		v := versionLatest
		if m.params.version.is(versionJune) {
			v = versionJune
		}
		a.speaks(v)
		return a.result(raw(`"protocolVersion":"`+v+`",`), piece{text: f.handshake})
	case m.method.is(methodPing) && !a.stateless:
		return a.result()
	}
	status := http.StatusOK
	if a.stateless {
		status = http.StatusNotFound
	}
	return a.refuse(status, rpcMethodNotFound, "Method not found")
}

// unsupported refuses the protocol version v, which the server does not speak.
func (a *answer) unsupported(v string) filter.Result {
	return a.refuse(http.StatusBadRequest, rpcUnsupportedVersion, "Unsupported protocol version",
		raw(`"supported":["`+strings.Join(versions(), `","`)+`"],"requested":"`),
		piece{text: []byte(strings.ToValidUTF8(v, "\uFFFD")), quoted: true}, raw(`",`))
}

// toolCall is what a tools/call request asks for; the zero toolCall stands for
// any other message.
type toolCall struct {
	// fault is what is wrong with its params, "" for nothing.
	fault string
	tool  *tool
	// raw is the JSON text of the arguments, nil when the client sent none, args
	// what it holds, and held what that takes of the budget.
	raw  []byte
	args map[string]any
	held int64
}

// drop lets go of the decoded arguments and gives x back what they take.
func (c *toolCall) drop(x filter.Exchange) {
	held := c.held
	c.args, c.held = nil, 0
	x.Release(held)
}

// callOf returns the call that m is, whose arguments it decodes into memory of x,
// which the caller gives back with drop. An error is a request that the Node
// refuses for its size, or has no room for.
func (f *Filter) callOf(x filter.Exchange, m *message) (toolCall, error) {
	if m.notification() || !m.method.is(methodCall) {
		return toolCall{}, nil
	}
	c := toolCall{args: map[string]any{}}
	p := &m.params
	if p.name.kind != jsonval.KindString {
		return toolCall{fault: "Invalid params: name is not a string"}, nil
	}
	var scratch []byte
	switch t := f.tools[string(short(&scratch, inner(p.name.raw), f.longestName))]; {
	case t == nil:
		return toolCall{fault: "Unknown tool"}, nil
	case p.arguments.kind == jsonval.KindInvalid:
		c.tool = t
		return c, nil
	case p.arguments.kind != jsonval.KindObjectStart:
		return toolCall{fault: "Invalid params: arguments is not an object", tool: t}, nil
	default:
		c.tool, c.raw = t, p.arguments.raw
	}
	v, held, err := decode(f.arguments, c.raw, x)
	switch {
	case errors.Is(err, filter.ErrBudget):
		return toolCall{}, fmt.Errorf("ai.mcp: arguments: %w", err)
	case err != nil:
		// The text was read as strict JSON, so only its size is left.
		return toolCall{}, errDecoded
	}
	c.args, _ = v.(map[string]any)
	c.held = held
	return c, nil
}

// call runs the tool of c and answers with what its Route answered.
func (f *Filter) call(ctx context.Context, a *answer, c *toolCall) filter.Result {
	if c.fault != "" {
		return a.refuse(http.StatusOK, rpcInvalidParams, c.fault)
	}
	if err := ctx.Err(); err != nil {
		return filter.Undecided(CodeUndecided, err)
	}
	a.ran = true
	t := c.tool
	at, ok, err := t.input.ValidateReserved(c.args, c.held, f.limits.MaxRequestBodyBytes, a.x)
	switch {
	case err != nil:
		return filter.Undecided(CodeUndecided, fmt.Errorf("ai.mcp: arguments: %w", err))
	case !ok:
		return a.failure("The arguments do not conform to the input schema of the tool" + keyword(at))
	}
	to, refusal, err := t.target(a.x, c.args, f.longestTarget)
	// The Route runs without them.
	c.drop(a.x)
	switch {
	case err != nil:
		return filter.Undecided(CodeUndecided, fmt.Errorf("ai.mcp: target: %w", err))
	case refusal != "":
		return a.failure(refusal)
	}
	q := &filter.InternalRequest{Route: t.route, Method: t.method, Host: t.host, Path: to.path, RawQuery: to.query}
	if q.Body, err = f.content(a.x, t, to.rest, c.raw); err != nil {
		return filter.Undecided(CodeUndecided, err)
	}
	if q.Body != nil {
		q.ContentType = "application/json"
	}
	r, err := a.x.Internal(ctx, q)
	switch {
	case errors.Is(err, filter.ErrTooLarge):
		return a.unusable(codeResponseTooLarge, "")
	case err != nil:
		return filter.Undecided(CodeUndecided, fmt.Errorf("ai.mcp: internal request: %w", err))
	}
	return f.answerOf(ctx, a, t, r)
}

// content returns the JSON body of a call whose request has the arguments args in rest,
// as the client wrote them: those that neither the path nor the query takes, or the one
// that is the body, and nil for a request without a body. A copy stays reserved until the
// request ends.
func (f *Filter) content(x filter.Exchange, t *tool, rest place, args []byte) ([]byte, error) {
	switch {
	case rest.query && rest.body == "":
		return nil, nil
	case args == nil:
		return []byte("{}"), nil
	case !rest.query && len(t.outside) == 0:
		return args, nil
	}
	r, _ := f.readers.Get().(*reader)
	defer f.readers.Put(r)
	if rest.query {
		return r.member(args, rest.body)
	}
	if err := x.Reserve(jsonval.AllocSize(int64(len(args)), false)); err != nil {
		return nil, fmt.Errorf("ai.mcp: body: %w", err)
	}
	return r.without(make([]byte, 0, len(args)), args, t.outside, t.longestOutside)
}

// answerOf returns the result that the response r of a tool's Route becomes.
func (f *Filter) answerOf(ctx context.Context, a *answer, t *tool, r *filter.InternalResponse) filter.Result {
	switch {
	case len(r.Body) > 0 && httpfield.NamesCoding(r.Header["Content-Encoding"]):
		return a.unusable(CodeRefused, "the response of the tool's Route has a content coding")
	case !utf8.Valid(r.Body):
		return a.unusable(CodeRefused, "the response of the tool's Route is not UTF-8")
	case r.Status < http.StatusOK || r.Status >= http.StatusMultipleChoices:
		return a.status(r.Status, retryAfter(r.Status, r.Header), r.Body)
	case t.output == nil:
		return a.content(false, nil, r.Body)
	}
	if err := ctx.Err(); err != nil {
		return filter.Undecided(CodeUndecided, err)
	}
	const refused = "the response of the tool's Route does not conform to the output schema"
	v, held, err := decode(f.results, r.Body, a.x)
	switch {
	case errors.Is(err, filter.ErrBudget):
		return filter.Undecided(CodeUndecided, fmt.Errorf("ai.mcp: result: %w", err))
	case errors.Is(err, jsonval.ErrTooLarge):
		return a.unusable(CodeRefused, tooLarge)
	case err != nil:
		return a.unusable(CodeRefused, refused+": it is not strict JSON")
	}
	at, ok, err := t.output.ValidateReserved(v, held, f.limits.MaxResponseBodyBytes, a.x)
	a.x.Release(held)
	switch {
	case errors.Is(err, filter.ErrTooLarge):
		return a.unusable(CodeRefused, tooLarge)
	case err != nil:
		return filter.Undecided(CodeUndecided, fmt.Errorf("ai.mcp: result: %w", err))
	case !ok:
		return a.unusable(CodeRefused, refused+keyword(at))
	}
	return a.content(false, r.Body, r.Body)
}

// tooLarge is why a result is not compared with its schema.
const tooLarge = "the response of the tool's Route takes too much memory to check it against the output schema"

// keyword names the place of a schema's keyword that refused a value, "" at the
// root. It is text of the Bundle, never of a request or a response.
func keyword(at string) string {
	if at == "" {
		return ""
	}
	return ", at " + at
}

// read reads the message of body with a pooled reader, in memory of x.
func (f *Filter) read(body []byte, x filter.Exchange) (message, reading, error) {
	r, _ := f.readers.Get().(*reader)
	defer f.readers.Put(r)
	return r.read(body, x)
}

// decode decodes the JSON text b with a decoder of pool, objects as maps, whose
// numbers keep their digits, into memory that it reserves of x before it takes it:
// held bytes, which the caller releases once it has dropped v.
func decode(pool *sync.Pool, b []byte, x filter.Exchange) (v any, held int64, err error) {
	d, _ := pool.Get().(*jsonval.Decoder)
	defer pool.Put(d)
	v, _, held, err = d.DecodeWithin(b, x)
	return v, held, err
}
