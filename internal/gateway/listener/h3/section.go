// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package h3

import (
	"strings"

	"github.com/quic-go/quic-go/quicvarint"

	"github.com/ravindu-rev/ruralz/internal/httpfield"
)

// frameTypeHeaders is the type of a HEADERS frame (RFC 9114 section 7.2.2).
const frameTypeHeaders = 0x1

// section is a field section under construction, encoded with QPACK (RFC
// 9204) as literal field lines: the short sections this package writes
// itself, informational responses and trailers, gain nothing that counts
// from the static table or Huffman codes.
type section struct {
	b []byte
	n int // field lines
}

// newSection returns an empty section. Its prefix is a Required Insert Count
// and a Delta Base of 0: no line refers to the dynamic table.
func newSection() *section { return &section{b: []byte{0, 0}} }

// empty reports whether the section holds no field line.
func (s *section) empty() bool { return s.n == 0 }

// addField adds one line per value of the field name, as net/http does on
// HTTP/2: a name or a value the protocol does not allow is left out.
func (s *section) addField(name string, values []string) {
	if !httpfield.ValidName(name) || connectionSpecific(name) {
		return
	}
	name = strings.ToLower(name)
	for _, v := range values {
		if v = httpfield.TrimOWS(v); httpfield.ValidValue(v) {
			s.add(name, v)
		}
	}
}

// add adds a literal field line with a literal name (RFC 9204 section
// 4.5.6): 001, the N and H bits, and the length of the name on 3 bits.
func (s *section) add(name, value string) {
	s.b = appendPrefixed(s.b, 0x20, 3, len(name))
	s.b = append(s.b, name...)
	s.b = appendPrefixed(s.b, 0, 7, len(value))
	s.b = append(s.b, value...)
	s.n++
}

// frame returns the section as a HEADERS frame.
func (s *section) frame() []byte {
	n := uint64(len(s.b))
	b := make([]byte, 0, quicvarint.Len(frameTypeHeaders)+quicvarint.Len(n)+len(s.b))
	b = quicvarint.Append(b, frameTypeHeaders)
	b = quicvarint.Append(b, n)
	return append(b, s.b...)
}

// appendPrefixed appends n as an integer with a prefix of the given number
// of bits (RFC 7541 section 5.1, which RFC 9204 section 4.1.1 takes over);
// pattern holds the bits before the prefix.
func appendPrefixed(b []byte, pattern byte, bits, n int) []byte {
	limit := 1<<bits - 1
	if n < limit {
		return append(b, pattern|byte(n)) //nolint:gosec // G115: n is below 1<<bits - 1, and a prefix has at most 8 bits.
	}
	b = append(b, pattern|byte(limit)) //nolint:gosec // G115: a prefix has at most 8 bits.
	for n -= limit; n >= 0x80; n >>= 7 {
		b = append(b, 0x80|byte(n&0x7f))
	}
	return append(b, byte(n)) //nolint:gosec // G115: the loop leaves n below 0x80.
}

// connectionSpecific reports the fields HTTP/3 does not carry (RFC 9114
// section 4.2). TE is one of them in a response.
func connectionSpecific(name string) bool {
	switch strings.ToLower(name) {
	case "connection", "keep-alive", "proxy-connection", "te", "transfer-encoding", "upgrade":
		return true
	default:
		return false
	}
}

// trailerAllowed reports whether a trailer section may hold the field name,
// given in canonical form. net/http's servers leave out the same fields, so
// a client gets the same trailers over every HTTP version, and quic-go's
// client refuses a response whose trailer section holds one.
func trailerAllowed(name string) bool {
	switch name {
	case "Authorization", "Cache-Control", "Connection", "Content-Encoding", "Content-Length", "Content-Range",
		"Content-Type", "Expect", "Host", "Keep-Alive", "Max-Forwards", "Pragma", "Proxy-Authenticate",
		"Proxy-Authorization", "Proxy-Connection", "Range", "Realm", "Te", "Trailer", "Transfer-Encoding",
		"Www-Authenticate":
		return false
	default:
		return !strings.HasPrefix(name, "If-")
	}
}
