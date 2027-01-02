// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package pluginhost

import (
	"cmp"
	"context"
	"maps"
	"net/http"
	"net/textproto"
	"slices"
	"strconv"
	"strings"

	"github.com/tetratelabs/wazero/api"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/httpfield"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/pluginhost/proxywasm"
	"github.com/ravindu-rev/ruralz/internal/routematch"
)

// The pseudo-headers that a filter reads in a header map, and host, which stands
// for :authority.
const (
	pseudoMethod    = ":method"
	pseudoPath      = ":path"
	pseudoAuthority = ":authority"
	pseudoScheme    = ":scheme"
	pseudoStatus    = ":status"
	fieldHost       = "host"
)

// headerMap is a header map as a host function uses it in the Phase of a call.
type headerMap struct {
	// response is the map of the response, else it is that of the request.
	response bool
	// trailers are always empty: no Phase has any.
	trailers bool
}

// mapOf returns the header map of a number for a function that reads it or, with
// write, changes it, and StatusBadArgument for one that the Phase does not have.
func (c *call) mapOf(id uint32, write bool) (headerMap, int32) {
	h, ok := headerMap{}, c.x != nil
	switch id {
	case proxywasm.MapRequestHeaders:
		ok = ok && (!write || phase.Of(phase.OnRequestHeaders, phase.OnRequestBody, phase.OnUpstreamRequest).Has(c.ph))
	case proxywasm.MapResponseHeaders:
		h.response = true
		reads := phase.Of(phase.OnUpstreamResponseHeaders, phase.OnUpstreamResponseBody, phase.OnResponse)
		ok = ok && (reads.Has(c.ph) || !write && c.ph == phase.OnLog)
	case proxywasm.MapRequestTrailers, proxywasm.MapResponseTrailers:
		h.trailers = true
		ok = ok && !write
	default:
		ok = false
	}
	if !ok {
		return h, proxywasm.StatusBadArgument
	}
	return h, proxywasm.StatusOK
}

// pseudo returns the value of a pseudo-header of the request, or of host, and false
// for another name.
func (c *call) pseudo(name string) (string, bool) {
	out := c.outgoing()
	switch name {
	case pseudoMethod:
		if out != nil {
			return out.Method, true
		}
		return c.x.Method(), true
	case pseudoPath:
		path, query := c.target()
		if query != "" {
			path += "?" + query
		}
		return path, true
	case pseudoAuthority, fieldHost:
		if out != nil {
			return cmp.Or(out.Host, out.URL.Host), true
		}
		return cmp.Or(c.x.Received().Authority, c.x.Host()), true
	case pseudoScheme:
		if out != nil {
			return out.URL.Scheme, true
		}
		return c.x.Scheme(), true
	default:
		return "", false
	}
}

// pseudoRequest are the pseudo-headers of a request, in the order in which a filter
// finds them.
func pseudoRequest() []string {
	return []string{pseudoMethod, pseudoPath, pseudoAuthority, pseudoScheme}
}

// outgoing returns the request of the attempt in the Phases of an upstream leg.
func (c *call) outgoing() *http.Request {
	if leg := c.x.Leg(); leg != nil && leg.Request != nil && leg.Request.URL != nil {
		return leg.Request
	}
	return nil
}

// target returns the path and the query that the request goes on with.
func (c *call) target() (path, query string) {
	if out := c.outgoing(); out != nil {
		return out.URL.EscapedPath(), out.URL.RawQuery
	}
	return filter.Target(c.x)
}

// status returns the status of the response of the Phase, 0 without one.
func (c *call) status() int {
	if m := c.x.Message(); m != nil {
		return m.Status()
	}
	return 0
}

// headerOf returns the header that a map stands for.
func (c *call) headerOf(h headerMap) http.Header {
	if h.response {
		return c.responseHeader()
	}
	return c.requestHeader()
}

// fields returns the entries of a map that the filter sees: the pseudo-headers, then
// each field line under its name in lower case, in the order of the names. A
// credential that the filter must not read is not among them.
func (c *call) fields(h headerMap) []proxywasm.Field {
	if h.trailers {
		return nil
	}
	var out []proxywasm.Field
	if h.response {
		if s := c.status(); s > 0 {
			out = append(out, proxywasm.Field{Name: pseudoStatus, Value: strconv.Itoa(s)})
		}
	} else {
		for _, name := range pseudoRequest() {
			v, _ := c.pseudo(name)
			out = append(out, proxywasm.Field{Name: name, Value: v})
		}
	}
	first := len(out)
	for k, lines := range c.headerOf(h) {
		if c.hidden(k) {
			continue
		}
		name := strings.ToLower(k)
		for _, v := range lines {
			out = append(out, proxywasm.Field{Name: name, Value: v})
		}
	}
	// The lines of one name stay in their order: no map has a name twice.
	slices.SortStableFunc(out[first:], func(a, b proxywasm.Field) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// entries returns how many entries of a map the filter would see, which a headers
// callback is told whether or not the Plugin may read them.
func (c *call) entries(h headerMap) int {
	n := len(pseudoRequest())
	if h.response {
		n = min(c.status(), 1)
	}
	for k, lines := range c.headerOf(h) {
		if !c.hidden(k) {
			n += len(lines)
		}
	}
	return n
}

// field returns the value of one entry of a map for the host function fn, its lines
// joined with ", ", and whether there is any.
func (c *call) field(fn string, h headerMap, name []byte) (v string, found bool, status int32) {
	if h.trailers {
		return "", false, proxywasm.StatusOK
	}
	needs, special := capRequestHeadersRead, ""
	if n := len(name); n == len(fieldHost) || n > 0 && n <= len(pseudoAuthority) && name[0] == ':' {
		special = strings.ToLower(string(name)) // The longest of these names bounds the copy.
	}
	if h.response {
		needs = capResponseHeadersRead
	} else if v, found = c.pseudo(special); found {
		needs = capRequestMetadataRead
	}
	if !c.may(fn, needs) {
		return "", false, proxywasm.StatusInternalFailure
	}
	switch {
	case found:
		return v, true, proxywasm.StatusOK
	case h.response && special == pseudoStatus:
		s := c.status()
		return strconv.Itoa(s), s > 0, proxywasm.StatusOK
	}
	v, found = c.headerValue(c.headerOf(h), name)
	return v, found, proxywasm.StatusOK
}

// mayList reports whether the Policy has the Capabilities to read a whole map: those
// of each of its entries.
func (c *call) mayList(fn string, h headerMap) bool {
	switch {
	case h.trailers:
		return true
	case h.response:
		return c.may(fn, capResponseHeadersRead)
	default:
		return c.may(fn, capRequestMetadataRead) && c.may(fn, capRequestHeadersRead)
	}
}

// pwMapSize is proxy_get_header_map_size(map, out): the bytes that
// proxy_get_header_map_pairs answers with.
func pwMapSize(c *call, m api.Memory, stack []uint64) int32 {
	h, status := c.mapOf(u32(stack, 0), false)
	switch {
	case status != proxywasm.StatusOK:
		return status
	case !c.mayList("proxy_get_header_map_size", h):
		return proxywasm.StatusInternalFailure
	case !m.WriteUint32Le(u32(stack, 1), uint32(proxywasm.SizeOf(c.fields(h)))): //nolint:gosec // G115: the header limits bound a map.
		return proxywasm.StatusInvalidMemoryAccess
	default:
		return proxywasm.StatusOK
	}
}

// pwGetMap is proxy_get_header_map_pairs(map, at, size).
func pwGetMap(ctx context.Context, c *call, m api.Memory, stack []uint64) int32 {
	h, status := c.mapOf(u32(stack, 0), false)
	switch {
	case status != proxywasm.StatusOK:
		return status
	case !c.mayList("proxy_get_header_map_pairs", h):
		return proxywasm.StatusInternalFailure
	default:
		return c.give(ctx, m, proxywasm.Fields(c.fields(h)), u32(stack, 1), u32(stack, 2))
	}
}

// pwGetMapValue is proxy_get_header_map_value(map, key, at, size). To a filter of
// 0.1.0 a name that is not there has an empty value.
func pwGetMapValue(ctx context.Context, c *call, m api.Memory, stack []uint64) int32 {
	name, ok := taken(m, u32(stack, 1), u32(stack, 2))
	if !ok {
		return proxywasm.StatusInvalidMemoryAccess
	}
	h, status := c.mapOf(u32(stack, 0), false)
	if status != proxywasm.StatusOK {
		return status
	}
	v, found, status := c.field("proxy_get_header_map_value", h, name)
	switch {
	case status != proxywasm.StatusOK:
		return status
	case !found && c.pw.pi.version != proxywasm.Version010:
		return proxywasm.StatusNotFound
	default:
		return c.give(ctx, m, []byte(v), u32(stack, 3), u32(stack, 4))
	}
}

// writing is what a filter's write of a name does to a header map.
type writing uint8

const (
	// writesField changes the field of that name.
	writesField writing = iota
	// writesNothing is for the fields of a connection and of the framing, which the
	// Node makes itself: the write is accepted and has no effect.
	writesNothing
	// writesTarget gives the request another path and query.
	writesTarget
	// writesSame is for what a filter cannot change: writing the value that is there
	// is accepted, as a filter does that puts back a map that it has read.
	writesSame
	// writesWrong is no name of a field.
	writesWrong
)

// writingOf returns what a write of name does.
func writingOf(h headerMap, name string) writing {
	switch httpfield.Protect(name) {
	case httpfield.Unprotected:
		if !httpfield.ValidName(name) {
			return writesWrong
		}
		return writesField
	case httpfield.HopByHop, httpfield.Framing, httpfield.ExpectField:
		return writesNothing
	case httpfield.TraceContext:
		return writesSame
	default: // A pseudo-header, or host.
		switch strings.ToLower(name) {
		case pseudoPath:
			if !h.response {
				return writesTarget
			}
		case pseudoMethod, pseudoAuthority, pseudoScheme, fieldHost:
			if !h.response {
				return writesSame
			}
		case pseudoStatus:
			if h.response {
				return writesSame
			}
		}
		return writesWrong
	}
}

// same reports whether value is what the map has under name already.
func (c *call) same(h headerMap, name, value string) bool {
	if name = strings.ToLower(name); h.response && name == pseudoStatus {
		return value == strconv.Itoa(c.status())
	}
	if !h.response {
		if v, ok := c.pseudo(name); ok {
			return v == value
		}
	}
	v, ok := c.headerValue(c.headerOf(h), []byte(name))
	return ok && v == value
}

// fieldValue returns a value that a filter writes as a Node sends it, and false for
// one that no Policy may write: longer than httpfield.MaxValueBytes, or with a
// control byte.
func fieldValue(v []byte) (string, bool) {
	if len(v) > httpfield.MaxValueBytes {
		return "", false
	}
	s := httpfield.TrimOWS(string(v))
	return s, httpfield.ValidValue(s)
}

// targetOf reads v as the path and query that a request goes on with, under the rules
// of a transform.request that rewrites a path: the path starts with "/", has no "."
// or ".." segment in any spelling, passes the hardening of a client's path and is
// normalized as one.
func targetOf(v string) (path, query string, ok bool) {
	path, query, _ = strings.Cut(v, "?")
	if strings.Contains(v, "#") || routematch.CheckForwardPath(path) != nil || routematch.CheckForwardQuery(query) != nil {
		return "", "", false
	}
	path, err := routematch.NormalizePath(path)
	return path, query, err == nil
}

// setTarget makes the request go on with path and query.
func (c *call) setTarget(path, query string) {
	m := c.x.Message()
	if was, old := c.target(); was != path || old != query {
		m.SetPath(path)
		m.SetRawQuery(query)
	}
}

// addField adds a line to the field name of h.
func addField(h http.Header, name, value string) {
	for k, lines := range h {
		if strings.EqualFold(k, name) {
			h[k] = append(slices.Clip(lines), value)
			return
		}
	}
	h[textproto.CanonicalMIMEHeaderKey(name)] = []string{value}
}

// write reads the map, the name and the value that the host function fn writes, and
// what the write of that name does. A name or a value that cannot be written is
// StatusBadArgument.
func (c *call) write(fn string, m api.Memory, stack []uint64, valued bool) (h headerMap, name, value string, does writing, status int32) {
	rawName, ok := taken(m, u32(stack, 1), u32(stack, 2))
	var rawValue []byte
	if valued && ok {
		rawValue, ok = taken(m, u32(stack, 3), u32(stack, 4))
	}
	if !ok {
		return h, "", "", 0, proxywasm.StatusInvalidMemoryAccess
	}
	if h, status = c.mapOf(u32(stack, 0), true); status != proxywasm.StatusOK {
		return h, "", "", 0, status
	}
	needs := capRequestHeadersWrite
	if h.response {
		needs = capResponseHeadersWrite
	}
	if !c.may(fn, needs) {
		return h, "", "", 0, proxywasm.StatusInternalFailure
	}
	name = string(rawName[:min(len(rawName), httpfield.MaxNameBytes+1)])
	does = writingOf(h, name)
	value, ok = fieldValue(rawValue)
	if !ok && does != writesNothing || does == writesWrong || c.headerOf(h) == nil {
		return h, "", "", 0, proxywasm.StatusBadArgument
	}
	return h, name, value, does, proxywasm.StatusOK
}

// pwAddMapValue is proxy_add_header_map_value(map, key, value): one more line of a
// field. A pseudo-header has one value, to which nothing can be added.
func pwAddMapValue(c *call, m api.Memory, stack []uint64) int32 {
	h, name, value, does, status := c.write("proxy_add_header_map_value", m, stack, true)
	switch {
	case status != proxywasm.StatusOK:
		return status
	case does == writesField:
		addField(c.headerOf(h), name, value)
	case does != writesNothing:
		return proxywasm.StatusBadArgument
	}
	return proxywasm.StatusOK
}

// pwReplaceMapValue is proxy_replace_header_map_value(map, key, value): the value
// takes the place of every line of the field.
func pwReplaceMapValue(c *call, m api.Memory, stack []uint64) int32 {
	h, name, value, does, status := c.write("proxy_replace_header_map_value", m, stack, true)
	if status != proxywasm.StatusOK {
		return status
	}
	switch does {
	case writesField:
		header := c.headerOf(h)
		removeHeader(header, name)
		addField(header, name, value)
	case writesTarget:
		path, query, ok := targetOf(value)
		if !ok {
			return proxywasm.StatusBadArgument
		}
		c.setTarget(path, query)
	case writesSame:
		if !c.same(h, name, value) {
			return proxywasm.StatusBadArgument
		}
	default:
	}
	return proxywasm.StatusOK
}

// pwRemoveMapValue is proxy_remove_header_map_value(map, key). A name that is not
// there is removed already.
func pwRemoveMapValue(c *call, m api.Memory, stack []uint64) int32 {
	h, name, _, does, status := c.write("proxy_remove_header_map_value", m, stack, false)
	switch {
	case status != proxywasm.StatusOK:
		return status
	case does == writesField:
		removeHeader(c.headerOf(h), name)
	case does != writesNothing:
		return proxywasm.StatusBadArgument
	}
	return proxywasm.StatusOK
}

// pwSetMap is proxy_set_header_map_pairs(map, pairs): the entries take the place of
// every field that the filter sees. Nothing changes when one of them cannot be
// written. What the Node makes itself stays, and so does a credential that the filter
// must not read, unless the filter writes one of that name.
func pwSetMap(c *call, m api.Memory, stack []uint64) int32 {
	b, ok := taken(m, u32(stack, 1), u32(stack, 2))
	if !ok {
		return proxywasm.StatusInvalidMemoryAccess
	}
	h, status := c.mapOf(u32(stack, 0), true)
	if status != proxywasm.StatusOK {
		return status
	}
	needs := capRequestHeadersWrite
	if h.response {
		needs = capResponseHeadersWrite
	}
	if !c.may("proxy_set_header_map_pairs", needs) {
		return proxywasm.StatusInternalFailure
	}
	pairs, err := proxywasm.ReadFields(b, mapEntries)
	header := c.headerOf(h)
	if err != nil || header == nil {
		return proxywasm.StatusBadArgument
	}
	path, query := c.targetIn(h)
	lines := make(http.Header, len(pairs))
	for _, p := range pairs {
		c.work(len(p.Name) + len(p.Value))
		name := string(p.Name[:min(len(p.Name), httpfield.MaxNameBytes+1)])
		does := writingOf(h, name)
		value, ok := fieldValue(p.Value)
		if does == writesNothing {
			continue
		}
		switch {
		case !ok || does == writesWrong:
			return proxywasm.StatusBadArgument
		case does == writesField:
			lines.Add(name, value)
		case does == writesSame:
			if !c.same(h, name, value) {
				return proxywasm.StatusBadArgument
			}
		default:
			if path, query, ok = targetOf(value); !ok {
				return proxywasm.StatusBadArgument
			}
		}
	}
	for k := range header {
		_, written := lines[textproto.CanonicalMIMEHeaderKey(k)]
		if written || !c.hidden(k) && httpfield.Protect(k) == httpfield.Unprotected {
			delete(header, k)
		}
	}
	maps.Copy(header, lines)
	if !h.response {
		c.setTarget(path, query)
	}
	return proxywasm.StatusOK
}

// targetIn returns the path and query of a map: none for that of a response.
func (c *call) targetIn(h headerMap) (path, query string) {
	if h.response {
		return "", ""
	}
	return c.target()
}

// answerHeader returns the header of the answer of a filter, and nil when one of its
// entries is no field. The fields that the Node makes itself are left out.
func (c *call) answerHeader(fields []proxywasm.RawField) http.Header {
	h := make(http.Header, len(fields))
	for _, f := range fields {
		c.work(len(f.Name) + len(f.Value))
		name := string(f.Name[:min(len(f.Name), httpfield.MaxNameBytes+1)])
		value, ok := fieldValue(f.Value)
		switch writingOf(headerMap{response: true}, name) {
		case writesNothing:
		case writesField:
			if !ok {
				return nil
			}
			h.Add(name, value)
		default:
			return nil
		}
	}
	return h
}

// The fields of a gRPC answer that is all header.
const (
	headerContentType = "Content-Type"
	headerGRPCStatus  = "Grpc-Status"
	headerGRPCMessage = "Grpc-Message"
)

// mediaOfCall returns the media type of a request with header h that is a gRPC or a
// gRPC-Web call, and false for any other request.
func mediaOfCall(h http.Header) (media string, ok bool) {
	media, _, _ = strings.Cut(h.Get(headerContentType), ";")
	media = strings.ToLower(strings.TrimSpace(media))
	name, _, _ := strings.Cut(media, "+")
	switch name {
	case "application/grpc", "application/grpc-web", "application/grpc-web-text":
		return media, true
	default:
		return "", false
	}
}

// answerGRPC makes r the answer of a call of the media type media that ends with
// status, and with message as the text of it, as far as a field holds it. The gateway
// puts it into the words of the client's protocol on a Route for calls.
func answerGRPC(r *filter.Response, media string, status int32, message []byte) {
	r.Status = http.StatusOK
	r.Header.Set(headerContentType, media)
	r.Header.Set(headerGRPCStatus, strconv.Itoa(int(status)))
	r.Header.Del(headerGRPCMessage)
	if len(message) == 0 {
		return
	}
	const hex = "0123456789ABCDEF"
	b := make([]byte, 0, min(len(message), httpfield.MaxValueBytes))
	for _, ch := range message {
		// Every byte outside printable ASCII, and the percent sign, is escaped.
		if ch >= ' ' && ch <= '~' && ch != '%' {
			b = append(b, ch)
		} else {
			b = append(b, '%', hex[ch>>4], hex[ch&15])
		}
		if len(b) > httpfield.MaxValueBytes-3 {
			break
		}
	}
	r.Header.Set(headerGRPCMessage, httpfield.TrimOWS(string(b)))
}
