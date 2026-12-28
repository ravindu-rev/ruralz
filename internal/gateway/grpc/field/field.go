// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package field says what the header fields of a proxied call mean in gRPC, the
// one answer that both sides of the call use: which fields are metadata and
// what metadata may hold, and the three fields a call's status travels in
// (docs/architecture/07-multi-protocol.md "Metadata and status").
package field

import (
	"encoding/base64"
	"net/http"
	"strings"
)

// binary ends the names of the entries that hold bytes: base64 in a header
// field, the bytes themselves in the metadata a library hands out.
const binary = "-bin"

// Name returns the metadata name of the header field name, in lower case, and
// whether the field is metadata at all. It is not when it belongs to HTTP or to
// one of the protocols that carry a call, and when gRPC allows no such name
// (https://github.com/grpc/grpc/blob/master/doc/PROTOCOL-HTTP2.md, Header-Name).
func Name(name string) (string, bool) {
	lower := strings.ToLower(name)
	if lower == "" || Reserved(lower) {
		return "", false
	}
	for _, c := range []byte(lower) {
		switch {
		case 'a' <= c && c <= 'z', '0' <= c && c <= '9', c == '-', c == '_', c == '.':
		default:
			return "", false
		}
	}
	return lower, true
}

// Reserved reports whether the field name, in lower case, is no metadata: one
// that HTTP or one of the client protocols reads for itself, or that a library
// writes for itself. An entry that gRPC reserves for its own later use, such as
// grpc-trace-bin or grpc-previous-rpc-attempts, is metadata like any other.
func Reserved(lower string) bool {
	switch lower {
	case "accept-encoding", "connection", "content-encoding", "content-length", "content-type",
		"expect", "host", "keep-alive", "proxy-connection", "te", "trailer", "transfer-encoding",
		"upgrade", "user-agent",
		"grpc-accept-encoding", "grpc-encoding", "grpc-message", "grpc-message-type", "grpc-status",
		"grpc-status-details-bin", "grpc-timeout",
		"x-grpc-web", "x-user-agent":
		return true
	}
	return strings.HasPrefix(lower, "connect-")
}

// Metadata returns the entries that the fields of h are, by their names in
// lower case, the values of binary ones decoded. What gRPC cannot carry is left
// out, as its specification lets a server do instead of failing the call: a name
// outside its characters, a text value with a byte outside printable ASCII, a
// binary value that is no base64. The values may share the memory of h.
func Metadata(h http.Header) map[string][]string {
	md := make(map[string][]string, len(h))
	for name, values := range h {
		key, ok := Name(name)
		if !ok {
			continue
		}
		if strings.HasSuffix(key, binary) {
			values = decoded(values)
		} else {
			values = printable(values)
		}
		if len(values) > 0 {
			md[key] = values
		}
	}
	return md
}

// Add adds the entries of md to h as header fields, binary ones in base64
// without padding, and leaves out what [Metadata] leaves out.
func Add(h http.Header, md map[string][]string) {
	for name, values := range md {
		key, ok := Name(name)
		if !ok {
			continue
		}
		if strings.HasSuffix(key, binary) {
			values = encoded(values)
		} else {
			values = printable(values)
		}
		if len(values) > 0 {
			key = http.CanonicalHeaderKey(key)
			h[key] = append(h[key], values...)
		}
	}
}

// Clean takes out of h what [Metadata] leaves out, the reserved fields apart,
// so that a client gets the rest as metadata in the form it has.
func Clean(h http.Header) {
	for name, values := range h {
		if Reserved(strings.ToLower(name)) {
			continue
		}
		key, ok := Name(name)
		switch {
		case !ok:
			values = nil
		case strings.HasSuffix(key, binary):
			values = encoded(decoded(values))
		default:
			values = printable(values)
		}
		if len(values) == 0 {
			delete(h, name)
			continue
		}
		h[name] = values
	}
}

// printable returns the values that hold only printable ASCII, values itself
// when that is all of them.
func printable(values []string) []string {
	for i, v := range values {
		if isPrintable(v) {
			continue
		}
		out := values[:i:i]
		for _, v := range values[i+1:] {
			if isPrintable(v) {
				out = append(out, v)
			}
		}
		return out
	}
	return values
}

// isPrintable reports whether v is an ASCII-Value of gRPC.
func isPrintable(v string) bool {
	for i := range len(v) {
		if v[i] < 0x20 || v[i] > 0x7e {
			return false
		}
	}
	return true
}

// decoded returns the bytes that the values of a binary entry stand for. A
// field may hold several of them with commas between, each with or without its
// padding.
func decoded(values []string) []string {
	out := make([]string, 0, len(values))
	for _, line := range values {
		for v := range strings.SplitSeq(line, ",") {
			b, err := base64.RawStdEncoding.DecodeString(strings.TrimRight(strings.Trim(v, " \t"), "="))
			if err == nil {
				out = append(out, string(b))
			}
		}
	}
	return out
}

// encoded returns the values of a binary entry as header fields hold them.
func encoded(raw []string) []string {
	out := make([]string, len(raw))
	for i, v := range raw {
		out[i] = base64.RawStdEncoding.EncodeToString([]byte(v))
	}
	return out
}
