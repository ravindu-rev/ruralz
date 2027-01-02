// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package pluginhost

import (
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"net/textproto"
	"slices"
	"strings"

	"github.com/tetratelabs/wazero/api"

	"github.com/ravindu-rev/ruralz/internal/httpfield"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/redact"
)

// hostLog is log(level, p, l): one guest log line at level.
func hostLog(c *call, m api.Memory, stack []uint64) int32 {
	level, p, l := s32(stack), u32(stack, 1), u32(stack, 2)
	if level < levelDebug || level > levelError {
		return errInvalid
	}
	checkRange(m, p, l)
	c.guestLog(c.reqCtx, level, view(m, p, min(l, logMessageBytes)), l > logMessageBytes)
	return 0
}

// hostClockNow is clock_now(out): the host clock in Unix nanoseconds, an
// i64 written at out.
func hostClockNow(c *call, m api.Memory, stack []uint64) int32 {
	out := u32(stack, 0)
	checkRange(m, out, 8)
	m.WriteUint64Le(out, uint64(c.e.clk.Now().UnixNano()))
	return 0
}

// hostRandomBytes is random_bytes(o, c): c bytes from the host random
// source.
func hostRandomBytes(c *call, m api.Memory, stack []uint64) int32 {
	o, n := u32(stack, 0), u32(stack, 1)
	checkRange(m, o, n)
	c.random(view(m, o, n))
	return lenResult(int(n))
}

// random fills b, guest memory, from the host random source.
func (c *call) random(b []byte) {
	for piece := range c.pieces(b) {
		if _, err := io.ReadFull(c.e.rand, piece); err != nil {
			panic(fmt.Errorf("pluginhost: host random source: %w", err))
		}
	}
}

// hostRequestInfo is request_info(field, o, c): the method, scheme, host,
// path, query, source address or Route of the request. In upstream-leg
// Phases the path and query are the attempt's outgoing request's.
func hostRequestInfo(c *call, m api.Memory, stack []uint64) int32 {
	field, o, n := s32(stack), u32(stack, 1), u32(stack, 2)
	var v string
	switch field {
	case requestMethod:
		v = c.x.Method()
	case requestScheme:
		v = c.x.Scheme()
	case requestHost:
		v = c.x.Host()
	case requestPath:
		v = c.x.Path()
		if leg := c.x.Leg(); leg != nil && leg.Request != nil && leg.Request.URL != nil {
			v = leg.Request.URL.Path
		}
	case requestQuery:
		v = c.x.Received().RawQuery
		if leg := c.x.Leg(); leg != nil && leg.Request != nil && leg.Request.URL != nil {
			v = leg.Request.URL.RawQuery
		} else if msg := c.x.Message(); msg != nil && c.ph.CanShortCircuit() {
			v = msg.RawQuery()
		}
	case requestSource:
		if ip := c.x.Source().IP; ip.IsValid() {
			v = ip.String()
		}
	case requestRoute:
		if r := c.x.Route(); r != nil {
			v = r.Name
		}
	default:
		return errInvalid
	}
	return output(c, m, o, n, v)
}

// requestHeader returns the request header of the Phase: the attempt's
// outgoing request in upstream-leg Phases, else the client request.
func (c *call) requestHeader() http.Header {
	if leg := c.x.Leg(); leg != nil && leg.Request != nil {
		return leg.Request.Header
	}
	return c.x.Header()
}

// responseHeader returns the response header of the Phase: the leg's
// response in upstream-leg Phases, the client response from onResponse.
func (c *call) responseHeader() http.Header {
	if msg := c.x.Message(); msg != nil {
		return msg.Header()
	}
	return nil
}

// hidden reports whether reads hide header name: a credential header of
// the Revision without credentials.read, and authorization in an
// upstream-leg Phase whose leg runs an upstream-auth Filter, with it too.
func (c *call) hidden(name string) bool {
	if !c.b.creds.Credential(name) {
		return false
	}
	if c.x.Leg() != nil && c.b.hideAuthorization && strings.EqualFold(name, redact.Authorization) {
		return true
	}
	return !c.b.caps.has(capCredentialsRead)
}

// headerValue returns the field lines of name in h joined with ", ", and
// whether any exists that the call may read.
func (c *call) headerValue(h http.Header, name []byte) (string, bool) {
	var vs []string
	for k, lines := range h {
		// name is copied only at the length of a name that is there.
		if len(k) == len(name) && strings.EqualFold(k, string(name)) && !c.hidden(k) {
			vs = append(vs, lines...)
		}
	}
	if len(vs) == 0 {
		return "", false
	}
	return strings.Join(vs, ", "), true
}

// getHeader is request_header_get and response_header_get.
func (c *call) getHeader(h http.Header, m api.Memory, stack []uint64) int32 {
	name, o, n := view(m, u32(stack, 0), u32(stack, 1)), u32(stack, 2), u32(stack, 3)
	checkRange(m, o, n)
	if !c.token(name) {
		return errInvalid
	}
	v, ok := c.headerValue(h, name)
	if !ok {
		return errAbsent
	}
	return output(c, m, o, n, v)
}

// token reports whether name, guest memory of any length, is an RFC 9110 token.
func (c *call) token(name []byte) bool {
	for piece := range c.pieces(name) {
		if !httpfield.IsToken(piece) {
			return false
		}
	}
	return len(name) > 0
}

// hostRequestHeaderGet is request_header_get(name, o, c).
func hostRequestHeaderGet(c *call, m api.Memory, stack []uint64) int32 {
	return c.getHeader(c.requestHeader(), m, stack)
}

// hostResponseHeaderGet is response_header_get(name, o, c).
func hostResponseHeaderGet(c *call, m api.Memory, stack []uint64) int32 {
	return c.getHeader(c.responseHeader(), m, stack)
}

// hostRequestHeadersList is request_headers_list(o, c): every field line
// as a little-endian u32 name length, the lowercase name, a u32 value
// length and the value, names in byte order and each name's lines in
// order; credential headers the call may not read are left out.
func hostRequestHeadersList(c *call, m api.Memory, stack []uint64) int32 {
	o, n := u32(stack, 0), u32(stack, 1)
	checkRange(m, o, n)
	h := c.requestHeader()
	size := 0
	keys := make([]string, 0, len(h))
	for k, lines := range h {
		if c.hidden(k) {
			continue
		}
		keys = append(keys, k)
		for _, v := range lines {
			size += 4 + len(k) + 4 + len(v)
		}
	}
	if size > int(n) {
		return lenResult(size)
	}
	c.work(size)
	slices.SortFunc(keys, func(a, b string) int { return strings.Compare(strings.ToLower(a), strings.ToLower(b)) })
	// The list is written in place: out ends before the guest's buffer does.
	out := view(m, o, n)[:0]
	for _, k := range keys {
		for _, v := range h[k] {
			out = binary.LittleEndian.AppendUint32(out, uint32(len(k))) //nolint:gosec // G115: header names are bounded by the header ceiling.
			out = append(out, k...)
			lower(out[len(out)-len(k):])
			out = binary.LittleEndian.AppendUint32(out, uint32(len(v))) //nolint:gosec // G115: header values are bounded by the header ceiling.
			out = append(out, v...)
		}
	}
	return lenResult(size)
}

// lower sets the upper-case ASCII letters of b, a header name, to lower case.
func lower(b []byte) {
	for i, ch := range b {
		if 'A' <= ch && ch <= 'Z' {
			b[i] = ch + 'a' - 'A'
		}
	}
}

// writeName reads the n bytes at p of guest memory m as the name of a header field
// to write, and reports whether that is allowed
// (docs/architecture/05-wasm-plugin-system.md "Host Function rules",
// Message writes): an RFC 9110 token the Node does not manage (not
// host, a pseudo-header, a hop-by-hop or framing field, expect or the
// trace context).
func writeName(m api.Memory, p, n uint32) (string, bool) {
	name := text(m, p, n, httpfield.MaxNameBytes)
	return name, httpfield.ValidName(name) && httpfield.Protect(name) == httpfield.Unprotected
}

// setHeader is request_header_set and response_header_set: it replaces every line
// of the name in h, under any case, with the value, which has no control bytes but
// HTAB. A value over httpfield.MaxValueBytes, the most that any Policy writes, is
// ERR_LIMIT and changes nothing.
func (c *call) setHeader(h http.Header, m api.Memory, stack []uint64) int32 {
	name, ok := writeName(m, u32(stack, 0), u32(stack, 1))
	value := view(m, u32(stack, 2), u32(stack, 3))
	c.work(len(value))
	switch {
	case !ok:
		return errInvalid
	case len(value) > httpfield.MaxValueBytes:
		return errLimit
	case !httpfield.ValidValue(value):
		return errInvalid
	case h == nil:
		return errAbsent
	}
	removeHeader(h, name)
	h[textproto.CanonicalMIMEHeaderKey(name)] = []string{string(value)}
	return 0
}

// removeHeader removes every line of name in h, under any case.
func removeHeader(h http.Header, name string) {
	for k := range h {
		if strings.EqualFold(k, name) {
			delete(h, k)
		}
	}
}

// hostRequestHeaderSet is request_header_set(name, value).
func hostRequestHeaderSet(c *call, m api.Memory, stack []uint64) int32 {
	return c.setHeader(c.requestHeader(), m, stack)
}

// hostRequestHeaderRemove is request_header_remove(name).
func hostRequestHeaderRemove(c *call, m api.Memory, stack []uint64) int32 {
	name, ok := writeName(m, u32(stack, 0), u32(stack, 1))
	if !ok {
		return errInvalid
	}
	h := c.requestHeader()
	if h == nil {
		return errAbsent
	}
	removeHeader(h, name)
	return 0
}

// hostResponseHeaderSet is response_header_set(name, value).
func hostResponseHeaderSet(c *call, m api.Memory, stack []uint64) int32 {
	return c.setHeader(c.responseHeader(), m, stack)
}

// readBody is request_body_read and response_body_read: the body bytes
// from offset that fit in (o, c), 0 at the end.
func (c *call) readBody(m api.Memory, stack []uint64) int32 {
	offset, o, n := s64(stack, 0), u32(stack, 1), u32(stack, 2)
	checkRange(m, o, n)
	if offset < 0 {
		return errInvalid
	}
	body, err := c.x.Message().Body(c.reqCtx)
	if err != nil {
		return errLimit
	}
	if offset >= int64(len(body)) {
		return 0
	}
	return c.partial(m, o, n, body[offset:])
}

// replaceBody is request_body_replace and response_body_replace: the body
// becomes the guest's bytes, within limit and within what the buffer budget has
// room for; the Node recomputes framing.
func (c *call) replaceBody(m api.Memory, stack []uint64, limit int64) int32 {
	p, l := u32(stack, 0), u32(stack, 1)
	if limit > 0 && int64(l) > limit {
		checkRange(m, p, l)
		return errLimit
	}
	b, held, err := c.kept(view(m, p, l))
	if err != nil {
		return errLimit
	}
	if err := c.x.Message().SetReservedBody(c.reqCtx, b, held); err != nil {
		c.x.Release(held)
		return errLimit
	}
	return 0
}

// hostRequestBodyRead is request_body_read(offset, o, c).
func hostRequestBodyRead(c *call, m api.Memory, stack []uint64) int32 { return c.readBody(m, stack) }

// hostRequestBodyReplace is request_body_replace(p, l), within
// limits.maxRequestBodyBytes.
func hostRequestBodyReplace(c *call, m api.Memory, stack []uint64) int32 {
	return c.replaceBody(m, stack, c.b.limits.MaxRequestBodyBytes)
}

// hostResponseBodyRead is response_body_read(offset, o, c).
func hostResponseBodyRead(c *call, m api.Memory, stack []uint64) int32 { return c.readBody(m, stack) }

// hostResponseBodyReplace is response_body_replace(p, l), within the
// step's maxBodyBytes, else limits.maxResponseBodyBytes.
func hostResponseBodyReplace(c *call, m api.Memory, stack []uint64) int32 {
	limit := c.b.limits.MaxResponseBodyBytes
	if leg := c.x.Leg(); leg != nil && leg.MaxBodyBytes > 0 {
		limit = leg.MaxBodyBytes
	}
	return c.replaceBody(m, stack, limit)
}

// hostConsumerInfo is consumer_info(field, o, c): the bound Consumer's
// name, Tier, tags (a JSON array), auth method or claims (a JSON object);
// ERR_ABSENT without a Consumer.
func hostConsumerInfo(c *call, m api.Memory, stack []uint64) int32 {
	field, o, n := s32(stack), u32(stack, 1), u32(stack, 2)
	checkRange(m, o, n)
	if field < consumerName || field > consumerClaims {
		return errInvalid
	}
	id := c.x.Identity()
	if id == nil || id.Consumer == nil {
		return errAbsent
	}
	var v []byte
	switch field {
	case consumerName:
		v = []byte(id.Consumer.Name)
	case consumerTier:
		v = []byte(id.Consumer.Tier)
	case consumerTags:
		tags := make([]any, len(id.Consumer.Tags))
		for i, t := range id.Consumer.Tags {
			tags[i] = t
		}
		b, err := jsonval.Append(nil, tags)
		if err != nil {
			return errInvalid
		}
		v = b
	case consumerMethod:
		v = []byte(id.Method)
	default:
		v = []byte("{}")
		if id.Claims != nil && !id.Claims.IsNull() {
			b, err := id.Claims.AppendBody(nil)
			if err != nil {
				return errInvalid
			}
			v = b
		}
	}
	return output(c, m, o, n, v)
}

// hostResponseSend is response_send(status, body): the response the
// Policy produces when the Phase returns RESPOND; status 200 to 599. A body that
// the buffer budget has no room for is ERR_LIMIT, and an earlier response stands.
func hostResponseSend(c *call, m api.Memory, stack []uint64) int32 {
	status, sent := s32(stack), view(m, u32(stack, 1), u32(stack, 2))
	if status < 200 || status > 599 {
		return errInvalid
	}
	body, held, err := c.kept(sent)
	if err != nil {
		return errLimit
	}
	c.unsend()
	c.sent, c.sendStatus, c.sendBody, c.sendHeld = true, int(status), body, held
	return 0
}

// hostChunkRead is chunk_read(o, c, out): the bytes of the chunk the call
// got from where its last read ended, 0 at the end, and its direction at out.
func hostChunkRead(c *call, m api.Memory, stack []uint64) int32 {
	o, n, out := u32(stack, 0), u32(stack, 1), u32(stack, 2)
	checkRange(m, o, n)
	checkRange(m, out, 4)
	ch := c.x.Chunk()
	if ch == nil {
		return errAbsent
	}
	if !c.chunkSeen {
		c.chunk, c.chunkSeen = ch.Data(), true
	}
	dir := directionToUpstream
	if ch.ToClient() {
		dir = directionToClient
	}
	m.WriteUint32Le(out, uint32(dir))
	if c.chunkOff >= len(c.chunk) {
		return 0
	}
	w := c.partial(m, o, n, c.chunk[c.chunkOff:])
	c.chunkOff += int(w)
	return w
}

// hostChunkReplace is chunk_replace(p, l): ERR_LIMIT for one the stream
// refuses, over limits.maxChunkBytes or what the buffer budget has free. The
// stream copies the others in one step.
func hostChunkReplace(c *call, m api.Memory, stack []uint64) int32 {
	b := view(m, u32(stack, 0), u32(stack, 1)) // Replace copies it.
	ch := c.x.Chunk()
	if ch == nil {
		return errAbsent
	}
	if !c.chunkSeen {
		c.chunk, c.chunkSeen = ch.Data(), true
	}
	c.work(len(b))
	if err := ch.Replace(b); err != nil {
		return errLimit
	}
	return 0
}

// hostContextGet is context_get(key, o, c): the request's value of key
// for this Policy, which has none for a key longer than all it may hold.
func hostContextGet(c *call, m api.Memory, stack []uint64) int32 {
	key := view(m, u32(stack, 0), u32(stack, 1))
	o, n := u32(stack, 2), u32(stack, 3)
	checkRange(m, o, n)
	if len(key) > contextBytes {
		return errAbsent
	}
	v, ok := c.req.ctx[string(key)]
	if !ok {
		return errAbsent
	}
	return output(c, m, o, n, v)
}

// hostContextSet is context_set(key, value): keys and values of one
// Policy's request context hold at most 4 KiB.
func hostContextSet(c *call, m api.Memory, stack []uint64) int32 {
	key, v := view(m, u32(stack, 0), u32(stack, 1)), view(m, u32(stack, 2), u32(stack, 3))
	if len(key)+len(v) > contextBytes {
		return errLimit
	}
	used := c.req.ctxBytes
	if old, ok := c.req.ctx[string(key)]; ok {
		used -= len(key) + len(old)
	}
	if used+len(key)+len(v) > contextBytes {
		return errLimit
	}
	if c.req.ctx == nil {
		c.req.ctx = map[string][]byte{}
	}
	c.req.ctx[string(key)] = append([]byte{}, v...)
	c.req.ctxBytes = used + len(key) + len(v)
	return 0
}

// hostMetricAdd is metric_add(name, value): value added to
// ruralz_plugin_guest_events_total{policy, name}; a name outside
// ^[a-z][a-z0-9_]{0,31}$ is ERR_INVALID, a negative value or a 17th name
// ERR_LIMIT.
func hostMetricAdd(c *call, m api.Memory, stack []uint64) int32 {
	name := text(m, u32(stack, 0), u32(stack, 1), metricNameMax)
	value := s64(stack, 2)
	if !validEventName(name) {
		return errInvalid
	}
	if value < 0 {
		return errLimit
	}
	if !c.b.events.bind(name) || !c.b.tel.guestEvent(c.stripe(), name, uint64(value)) {
		return errLimit
	}
	return 0
}

// validEventName reports a name matching ^[a-z][a-z0-9_]{0,31}$.
func validEventName(s string) bool {
	if s == "" || len(s) > metricNameMax || s[0] < 'a' || s[0] > 'z' {
		return false
	}
	for i := 1; i < len(s); i++ {
		ch := s[i]
		if (ch < 'a' || ch > 'z') && (ch < '0' || ch > '9') && ch != '_' {
			return false
		}
	}
	return true
}
