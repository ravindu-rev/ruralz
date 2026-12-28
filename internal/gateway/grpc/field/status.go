// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package field

import (
	"encoding/base64"
	"net/http"
	"strconv"
	"strings"

	"google.golang.org/protobuf/encoding/protowire"

	"github.com/ravindu-rev/ruralz/internal/grpc/transcode"
)

// The header fields that carry the status of a call.
const (
	StatusCode    = "Grpc-Status"
	StatusMessage = "Grpc-Message"
	StatusDetails = "Grpc-Status-Details-Bin"
)

// Status is how a call ended, as the server says it.
type Status struct {
	Code transcode.Code
	// Message is the text for a developer, decoded.
	Message string
	// Details is the encoded google.rpc.Status that repeats the code and the
	// message and adds the details; nil without one.
	Details []byte
}

// Of returns s as the fields of a response carry it. Without details they need no
// google.rpc.Status, which would only repeat the other two.
func Of(s *transcode.Status) *Status {
	out := &Status{Code: s.Code, Message: s.Message}
	if len(s.Details) > 0 {
		out.Details = s.Encode()
	}
	return out
}

// Put writes s into the fields of h, in the place of any status there.
func (s *Status) Put(h http.Header) {
	h[StatusCode] = []string{strconv.FormatUint(uint64(s.Code), 10)}
	delete(h, StatusMessage)
	delete(h, StatusDetails)
	if s.Message != "" {
		h[StatusMessage] = []string{escape(s.Message)}
	}
	if len(s.Details) > 0 {
		h[StatusDetails] = []string{base64.RawStdEncoding.EncodeToString(s.Details)}
	}
}

// StatusOf returns the status in the fields of h, and false when there is none.
// A code that is no number is that of UNKNOWN.
func StatusOf(h http.Header) (Status, bool) {
	codes := h[StatusCode]
	if len(codes) == 0 {
		return Status{}, false
	}
	s := Status{Code: transcode.Unknown}
	if n, err := strconv.ParseUint(codes[0], 10, 32); err == nil {
		s.Code = transcode.Code(n)
	}
	if v := h[StatusMessage]; len(v) > 0 {
		s.Message = unescape(v[0])
	}
	if v := decoded(h[StatusDetails]); len(v) > 0 && v[0] != "" {
		s.Details = []byte(v[0])
	}
	return s, true
}

// The fields of a google.rpc.Status and of a google.protobuf.Any that a detail
// is made of.
const (
	statusDetails protowire.Number = 3
	anyType       protowire.Number = 1
	anyValue      protowire.Number = 2
)

// List returns the messages in the details of s, in their order. There are none
// in Details that are no google.rpc.Status.
func (s *Status) List() []transcode.Detail {
	var list []transcode.Detail
	whole := bytesOf(s.Details, func(n protowire.Number, v []byte) bool {
		if n != statusDetails {
			return true
		}
		var d transcode.Detail
		ok := bytesOf(v, func(n protowire.Number, v []byte) bool {
			switch n {
			case anyType:
				d.TypeURL = string(v)
			case anyValue:
				d.Value = v
			default:
			}
			return true
		})
		list = append(list, d)
		return ok
	})
	if !whole {
		return nil
	}
	return list
}

// bytesOf calls f with every field of the encoded message b whose value is bytes,
// and reports whether b is a message and f took them all.
func bytesOf(b []byte, f func(n protowire.Number, v []byte) bool) bool {
	for len(b) > 0 {
		n, typ, size := protowire.ConsumeTag(b)
		if size < 0 {
			return false
		}
		b = b[size:]
		if size = protowire.ConsumeFieldValue(n, typ, b); size < 0 {
			return false
		}
		if typ == protowire.BytesType {
			if v, _ := protowire.ConsumeBytes(b); !f(n, v) {
				return false
			}
		}
		b = b[size:]
	}
	return true
}

// Strip takes the status out of h.
func Strip(h http.Header) {
	delete(h, StatusCode)
	delete(h, StatusMessage)
	delete(h, StatusDetails)
}

const hexDigits = "0123456789ABCDEF"

// escape returns text as the grpc-message field holds it: every byte outside
// printable ASCII, and the percent sign, as % and two hexadecimal digits.
func escape(text string) string {
	plain := 0
	for plain < len(text) && !escapes(text[plain]) {
		plain++
	}
	if plain == len(text) {
		return text
	}
	var b strings.Builder
	b.Grow(len(text) + 8)
	b.WriteString(text[:plain])
	for i := plain; i < len(text); i++ {
		c := text[i]
		if !escapes(c) {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte(hexDigits[c>>4])
		b.WriteByte(hexDigits[c&15])
	}
	return b.String()
}

// escapes reports whether grpc-message holds c only escaped.
func escapes(c byte) bool { return c < 0x20 || c > 0x7e || c == '%' }

// unescape is the inverse of escape. What is no escape stays as it is, as the
// specification asks of a reader.
func unescape(text string) string {
	if !strings.Contains(text, "%") {
		return text
	}
	var b strings.Builder
	b.Grow(len(text))
	for i := 0; i < len(text); i++ {
		if text[i] == '%' && i+2 < len(text) {
			if n, err := strconv.ParseUint(text[i+1:i+3], 16, 8); err == nil {
				b.WriteByte(byte(n))
				i += 2
				continue
			}
		}
		b.WriteByte(text[i])
	}
	return b.String()
}
