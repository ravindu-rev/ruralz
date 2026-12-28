// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package protocol

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"golang.org/x/net/http2/hpack"
)

// This file is the QPACK of the suite's HTTP/3 client (RFC 9204), for a
// connection without a dynamic table: the client announces none, so the Node
// may use the static table alone, and sends its own fields as literals.

// encodeSection returns the encoded field section of fields: the prefix of a
// section that uses no dynamic table, then every field line as a literal with
// a literal name, both strings without Huffman coding (RFC 9204 sections 4.5.1
// and 4.5.6).
func encodeSection(fields [][2]string) []byte {
	b := []byte{0, 0}
	for _, f := range fields {
		b = appendString(b, 0b0010_0000, 3, f[0])
		b = appendString(b, 0, 7, f[1])
	}
	return b
}

// appendString appends s as a string literal without Huffman coding, which
// HPACK and QPACK share: its length as an integer with a prefix of bits bits,
// behind the bits of pattern, then its bytes (RFC 7541 sections 5.1 and 5.2,
// RFC 9204 section 4.1). A length that fills the prefix continues in 7-bit
// groups, least significant first, each but the last with its high bit set:
// an unsigned varint.
func appendString(dst []byte, pattern byte, bits int, s string) []byte {
	limit := 1<<bits - 1
	if n := len(s); n < limit {
		dst = append(dst, pattern|byte(n)) //nolint:gosec // G115: n is below limit, and a prefix has at most 8 bits.
	} else {
		dst = binary.AppendUvarint(append(dst, pattern|byte(limit)), uint64(len(s)-limit)) //nolint:gosec // G115: as above.
	}
	return append(dst, s...)
}

// errSection reports an encoded field section that is cut short.
var errSection = errors.New("the encoded field section is cut short")

// decodeSection returns the field lines of an encoded field section, which
// must not name the dynamic table (RFC 9204 section 4.5).
func decodeSection(b []byte) ([][2]string, error) {
	r := &sectionReader{b: b}
	inserts, err := r.integer(8)
	if err != nil {
		return nil, err
	}
	if _, err := r.integer(7); err != nil {
		return nil, err
	}
	if inserts != 0 {
		return nil, fmt.Errorf("the field section requires %d dynamic table entries of a client without a table", inserts)
	}
	table := staticTable()
	var out [][2]string
	for len(r.b) > 0 {
		var f [2]string
		switch first := r.b[0]; {
		case first&0b1100_0000 == 0b1100_0000: // indexed, static
			i, err := r.integer(6)
			if err != nil {
				return nil, err
			}
			if i >= len(table) {
				return nil, fmt.Errorf("static table index %d", i)
			}
			f = table[i]
		case first&0b1101_0000 == 0b0101_0000: // literal with a static name
			i, err := r.integer(4)
			if err != nil {
				return nil, err
			}
			if i >= len(table) {
				return nil, fmt.Errorf("static table index %d", i)
			}
			f[0] = table[i][0]
			if f[1], err = r.str(7); err != nil {
				return nil, err
			}
		case first&0b1110_0000 == 0b0010_0000: // literal with a literal name
			var err error
			if f[0], err = r.str(3); err != nil {
				return nil, err
			}
			if f[1], err = r.str(7); err != nil {
				return nil, err
			}
		default:
			return nil, fmt.Errorf("field line %#08b names the dynamic table", first)
		}
		out = append(out, f)
	}
	return out, nil
}

// sectionReader reads the parts of an encoded field section.
type sectionReader struct{ b []byte }

// integer reads an integer with a prefix of bits bits (RFC 7541 section 5.1).
func (r *sectionReader) integer(bits int) (int, error) {
	if len(r.b) == 0 {
		return 0, errSection
	}
	limit := 1<<bits - 1
	n := int(r.b[0]) & limit
	r.b = r.b[1:]
	if n < limit {
		return n, nil
	}
	for shift := 0; shift < 28; shift += 7 {
		if len(r.b) == 0 {
			return 0, errSection
		}
		c := r.b[0]
		r.b = r.b[1:]
		n += int(c&0x7f) << shift
		if c&0x80 == 0 {
			return n, nil
		}
	}
	return 0, errors.New("an integer of the field section is out of range")
}

// str reads a string whose length has a prefix of bits bits, behind the bit
// that says whether it is Huffman coded (RFC 9204 section 4.1.2).
func (r *sectionReader) str(bits int) (string, error) {
	if len(r.b) == 0 {
		return "", errSection
	}
	huffman := r.b[0]&(1<<bits) != 0
	n, err := r.integer(bits)
	if err != nil {
		return "", err
	}
	if n > len(r.b) {
		return "", errSection
	}
	raw := r.b[:n]
	r.b = r.b[n:]
	if !huffman {
		return string(raw), nil
	}
	return hpack.HuffmanDecodeToString(raw)
}

// splitStatus returns the :status of a response's field lines, 0 for none,
// and its regular fields.
func splitStatus(fields [][2]string) (int, http.Header) {
	status, h := 0, http.Header{}
	for _, f := range fields {
		switch {
		case f[0] == ":status":
			status, _ = strconv.Atoi(f[1])
		case !strings.HasPrefix(f[0], ":"):
			h.Add(f[0], f[1])
		}
	}
	return status, h
}

// staticTable returns the static table of QPACK (RFC 9204 appendix A).
func staticTable() [][2]string {
	return [][2]string{
		{":authority", ""},
		{":path", "/"},
		{"age", "0"},
		{"content-disposition", ""},
		{"content-length", "0"},
		{"cookie", ""},
		{"date", ""},
		{"etag", ""},
		{"if-modified-since", ""},
		{"if-none-match", ""},
		{"last-modified", ""},
		{"link", ""},
		{"location", ""},
		{"referer", ""},
		{"set-cookie", ""},
		{":method", "CONNECT"},
		{":method", "DELETE"},
		{":method", "GET"},
		{":method", "HEAD"},
		{":method", "OPTIONS"},
		{":method", "POST"},
		{":method", "PUT"},
		{":scheme", "http"},
		{":scheme", "https"},
		{":status", "103"},
		{":status", "200"},
		{":status", "304"},
		{":status", "404"},
		{":status", "503"},
		{"accept", "*/*"},
		{"accept", "application/dns-message"},
		{"accept-encoding", "gzip, deflate, br"},
		{"accept-ranges", "bytes"},
		{"access-control-allow-headers", "cache-control"},
		{"access-control-allow-headers", "content-type"},
		{"access-control-allow-origin", "*"},
		{"cache-control", "max-age=0"},
		{"cache-control", "max-age=2592000"},
		{"cache-control", "max-age=604800"},
		{"cache-control", "no-cache"},
		{"cache-control", "no-store"},
		{"cache-control", "public, max-age=31536000"},
		{"content-encoding", "br"},
		{"content-encoding", "gzip"},
		{"content-type", "application/dns-message"},
		{"content-type", "application/javascript"},
		{"content-type", "application/json"},
		{"content-type", "application/x-www-form-urlencoded"},
		{"content-type", "image/gif"},
		{"content-type", "image/jpeg"},
		{"content-type", "image/png"},
		{"content-type", "text/css"},
		{"content-type", "text/html; charset=utf-8"},
		{"content-type", "text/plain"},
		{"content-type", "text/plain;charset=utf-8"},
		{"range", "bytes=0-"},
		{"strict-transport-security", "max-age=31536000"},
		{"strict-transport-security", "max-age=31536000; includesubdomains"},
		{"strict-transport-security", "max-age=31536000; includesubdomains; preload"},
		{"vary", "accept-encoding"},
		{"vary", "origin"},
		{"x-content-type-options", "nosniff"},
		{"x-xss-protection", "1; mode=block"},
		{":status", "100"},
		{":status", "204"},
		{":status", "206"},
		{":status", "302"},
		{":status", "400"},
		{":status", "403"},
		{":status", "421"},
		{":status", "425"},
		{":status", "500"},
		{"accept-language", ""},
		{"access-control-allow-credentials", "FALSE"},
		{"access-control-allow-credentials", "TRUE"},
		{"access-control-allow-headers", "*"},
		{"access-control-allow-methods", "get"},
		{"access-control-allow-methods", "get, post, options"},
		{"access-control-allow-methods", "options"},
		{"access-control-expose-headers", "content-length"},
		{"access-control-request-headers", "content-type"},
		{"access-control-request-method", "get"},
		{"access-control-request-method", "post"},
		{"alt-svc", "clear"},
		{"authorization", ""},
		{"content-security-policy", "script-src 'none'; object-src 'none'; base-uri 'none'"},
		{"early-data", "1"},
		{"expect-ct", ""},
		{"forwarded", ""},
		{"if-range", ""},
		{"origin", ""},
		{"purpose", "prefetch"},
		{"server", ""},
		{"timing-allow-origin", "*"},
		{"upgrade-insecure-requests", "1"},
		{"user-agent", ""},
		{"x-forwarded-for", ""},
		{"x-frame-options", "deny"},
		{"x-frame-options", "sameorigin"},
	}
}
