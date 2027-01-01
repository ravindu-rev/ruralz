// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package pluginhost

import (
	"context"
	"crypto/tls"
	"net/netip"
	"strconv"
	"strings"

	"github.com/tetratelabs/wazero/api"

	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/pluginhost/proxywasm"
)

// pwGetProperty is proxy_get_property(path, at, size): one that the filter has set
// for the request itself, else one of the list that the Node serves
// (docs/architecture/05-wasm-plugin-system.md "proxy-wasm adapter", Properties).
func pwGetProperty(ctx context.Context, c *call, m api.Memory, stack []uint64) int32 {
	b, ok := taken(m, u32(stack, 0), u32(stack, 1))
	switch {
	case !ok:
		return proxywasm.StatusInvalidMemoryAccess
	case len(b) > contextBytes:
		return proxywasm.StatusNotFound
	}
	path := proxywasm.SplitPath(string(b))
	if pc := c.pw.on; pc != nil {
		if v, ok := pc.props[strings.Join(path, "\x00")]; ok {
			return c.give(ctx, m, v, u32(stack, 2), u32(stack, 3))
		}
	}
	v, status := c.property(path)
	if status != proxywasm.StatusOK {
		return status
	}
	return c.give(ctx, m, v, u32(stack, 2), u32(stack, 3))
}

// pwSetProperty is proxy_set_property(path, value): a value that the callbacks of this
// request read under the same path, and nobody else. The properties of a request
// take no more than a Policy's request context; past that the write is
// StatusInternalFailure and changes nothing.
func pwSetProperty(c *call, m api.Memory, stack []uint64) int32 {
	path, hasPath := taken(m, u32(stack, 0), u32(stack, 1))
	value, hasValue := taken(m, u32(stack, 2), u32(stack, 3))
	pc := c.pw.on
	switch {
	case !hasPath || !hasValue:
		return proxywasm.StatusInvalidMemoryAccess
	case pc == nil:
		return proxywasm.StatusNotFound
	case len(path)+len(value) > contextBytes:
		return proxywasm.StatusInternalFailure
	}
	key := strings.Join(proxywasm.SplitPath(string(path)), "\x00")
	size := pc.propBytes + len(key) + len(value)
	if old, ok := pc.props[key]; ok {
		size -= len(key) + len(old)
	}
	if size > contextBytes {
		return proxywasm.StatusInternalFailure
	}
	if pc.props == nil {
		pc.props = map[string][]byte{}
	}
	pc.props[key], pc.propBytes = append([]byte{}, value...), size
	return proxywasm.StatusOK
}

// property returns the value of a property that the Node serves, and StatusNotFound
// for every other one.
func (c *call) property(path []string) ([]byte, int32) {
	const fn = "proxy_get_property"
	if len(path) == 3 && path[1] == "headers" {
		h, ok := c.mapIn(path[0])
		if !ok {
			return nil, proxywasm.StatusNotFound
		}
		v, found, status := c.field(fn, h, []byte(path[2]))
		if status == proxywasm.StatusOK && !found {
			status = proxywasm.StatusNotFound
		}
		return []byte(v), status
	}
	needs, read := c.served(strings.Join(path, "."))
	if read == nil {
		return nil, proxywasm.StatusNotFound
	}
	for n := capability(0); n < numCapabilities; n++ {
		if needs.has(n) && !c.may(fn, n) {
			return nil, proxywasm.StatusInternalFailure
		}
	}
	v, ok := read()
	if !ok {
		return nil, proxywasm.StatusNotFound
	}
	return v, proxywasm.StatusOK
}

// mapIn returns the header map of a property path that starts with side, request or
// response, when the Phase has it.
func (c *call) mapIn(side string) (headerMap, bool) {
	id := proxywasm.MapRequestHeaders
	switch side {
	case "request":
	case "response":
		id = proxywasm.MapResponseHeaders
	default:
		return headerMap{}, false
	}
	h, status := c.mapOf(id, false)
	return h, status == proxywasm.StatusOK
}

// served returns the Capabilities that the property name needs, its segments with
// dots between them, and the function that reads it: nil for a name that the Node does
// not serve, or not in this Phase.
func (c *call) served(name string) (needs capSet, read func() ([]byte, bool)) {
	text := func(s string) func() ([]byte, bool) { return func() ([]byte, bool) { return []byte(s), true } }
	known := func(s string) func() ([]byte, bool) { return func() ([]byte, bool) { return []byte(s), s != "" } }
	// What the Plugin is, which every context reads.
	switch name {
	case "plugin_name":
		return 0, text(c.b.plugin)
	case "plugin_root_id": // Without one it is there and empty, as SDKs expect.
		return 0, text(c.b.rootID)
	case "plugin_vm_id": // A Plugin is a VM of its own, and shares it with no other.
		return 0, text("")
	}
	if c.x == nil {
		return 0, nil
	}
	meta := capSet(0).add(capRequestMetadataRead)
	headers := capSet(0).add(capRequestHeadersRead)
	answer := capSet(0).add(capResponseHeadersRead)
	source, leg := c.x.Source(), c.x.Leg()
	switch name {
	case "request.path":
		v, _ := c.pseudo(pseudoPath)
		return meta, text(v)
	case "request.url_path":
		v, _ := c.target()
		return meta, text(v)
	case "request.query":
		_, v := c.target()
		return meta, text(v)
	case "request.host":
		v, _ := c.pseudo(pseudoAuthority)
		return meta, text(v)
	case "request.scheme":
		v, _ := c.pseudo(pseudoScheme)
		return meta, text(v)
	case "request.method":
		v, _ := c.pseudo(pseudoMethod)
		return meta, text(v)
	case "request.protocol":
		return meta, known(c.x.Received().Version)
	case "request.id":
		return meta, known(c.x.RequestID())
	case "request.time":
		return meta, func() ([]byte, bool) { return proxywasm.Timestamp(c.x.Now()), true }
	case "request.duration":
		return meta, func() ([]byte, bool) {
			v := c.x.Vars()
			if v == nil || c.ph != phase.OnLog {
				return nil, false
			}
			return proxywasm.Duration(v.Duration), true
		}
	case "request.size":
		n := c.x.Received().ContentLength
		return meta, func() ([]byte, bool) { return proxywasm.Integer(n), n >= 0 }
	case "request.referer":
		return headers, c.line(headerMap{}, "referer")
	case "request.useragent":
		return headers, c.line(headerMap{}, "user-agent")
	case "request.headers":
		return headers | meta, func() ([]byte, bool) { return proxywasm.Fields(c.fields(headerMap{})), true }
	case "source.address":
		return meta, func() ([]byte, bool) {
			return []byte(netip.AddrPortFrom(source.IP, source.Port).String()), source.IP.IsValid()
		}
	case "source.port":
		return meta, func() ([]byte, bool) { return proxywasm.Integer(int64(source.Port)), source.Port != 0 }
	case "connection.requested_server_name", "connection.tls_version":
		conn := c.x.TLS()
		if conn == nil || conn.State == nil {
			return meta, known("")
		}
		if name == "connection.tls_version" {
			return meta, known(tlsVersion(conn.State.Version))
		}
		return meta, known(conn.State.ServerName)
	case "route_name":
		r := c.x.Route()
		if r == nil {
			return meta, known("")
		}
		return meta, known(r.Name)
	case "cluster_name":
		if leg == nil {
			return meta, known("")
		}
		return meta, known(leg.Upstream)
	case "upstream.address", "upstream.port":
		if leg == nil {
			return meta, known("")
		}
		if name == "upstream.address" {
			return meta, known(leg.Endpoint)
		}
		return meta, func() ([]byte, bool) {
			n, err := strconv.ParseUint(leg.Endpoint[strings.LastIndexByte(leg.Endpoint, ':')+1:], 10, 16)
			return proxywasm.Integer(int64(n)), err == nil
		}
	}
	if h, ok := c.mapIn("response"); ok {
		switch name {
		case "response.code":
			s := c.status()
			return answer, func() ([]byte, bool) { return proxywasm.Integer(int64(s)), s > 0 }
		case "response.size":
			return answer, func() ([]byte, bool) {
				v, _ := c.headerValue(c.headerOf(h), []byte("content-length"))
				n, err := strconv.ParseUint(v, 10, 63)
				return proxywasm.Integer(int64(n)), err == nil
			}
		case "response.headers":
			return answer, func() ([]byte, bool) { return proxywasm.Fields(c.fields(h)), true }
		}
	}
	return 0, nil
}

// line reads one field of a map.
func (c *call) line(h headerMap, name string) func() ([]byte, bool) {
	return func() ([]byte, bool) {
		v, ok := c.headerValue(c.headerOf(h), []byte(name))
		return []byte(v), ok
	}
}

// tlsVersion returns a version of TLS as filters know it, such as TLSv1.3.
func tlsVersion(v uint16) string {
	switch v {
	case tls.VersionTLS12:
		return "TLSv1.2"
	case tls.VersionTLS13:
		return "TLSv1.3"
	default:
		return ""
	}
}
