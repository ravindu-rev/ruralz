// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package transcode

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"google.golang.org/protobuf/encoding/protowire"

	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor"
	"github.com/ravindu-rev/ruralz/internal/grpc/message"
	"github.com/ravindu-rev/ruralz/internal/grpc/wire"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// Code is a status code of gRPC
// (https://github.com/googleapis/googleapis/blob/master/google/rpc/code.proto).
type Code uint32

// The status codes.
const (
	OK                 Code = 0
	Canceled           Code = 1
	Unknown            Code = 2
	InvalidArgument    Code = 3
	DeadlineExceeded   Code = 4
	NotFound           Code = 5
	AlreadyExists      Code = 6
	PermissionDenied   Code = 7
	ResourceExhausted  Code = 8
	FailedPrecondition Code = 9
	Aborted            Code = 10
	OutOfRange         Code = 11
	Unimplemented      Code = 12
	Internal           Code = 13
	Unavailable        Code = 14
	DataLoss           Code = 15
	Unauthenticated    Code = 16
)

// statusOf is a code with its name and its HTTP status.
type statusOf struct {
	name string
	http int
}

// codes returns every code, each at its number, with the HTTP status that
// code.proto gives it.
func codes() [Unauthenticated + 1]statusOf {
	return [...]statusOf{
		OK:                 {"OK", http.StatusOK},
		Canceled:           {"CANCELLED", 499}, //nolint:misspell // gRPC spells it with two letters l.
		Unknown:            {"UNKNOWN", http.StatusInternalServerError},
		InvalidArgument:    {"INVALID_ARGUMENT", http.StatusBadRequest},
		DeadlineExceeded:   {"DEADLINE_EXCEEDED", http.StatusGatewayTimeout},
		NotFound:           {"NOT_FOUND", http.StatusNotFound},
		AlreadyExists:      {"ALREADY_EXISTS", http.StatusConflict},
		PermissionDenied:   {"PERMISSION_DENIED", http.StatusForbidden},
		ResourceExhausted:  {"RESOURCE_EXHAUSTED", http.StatusTooManyRequests},
		FailedPrecondition: {"FAILED_PRECONDITION", http.StatusBadRequest},
		Aborted:            {"ABORTED", http.StatusConflict},
		OutOfRange:         {"OUT_OF_RANGE", http.StatusBadRequest},
		Unimplemented:      {"UNIMPLEMENTED", http.StatusNotImplemented},
		Internal:           {"INTERNAL", http.StatusInternalServerError},
		Unavailable:        {"UNAVAILABLE", http.StatusServiceUnavailable},
		DataLoss:           {"DATA_LOSS", http.StatusInternalServerError},
		Unauthenticated:    {"UNAUTHENTICATED", http.StatusUnauthorized},
	}
}

// String returns the name of c, such as "NOT_FOUND", or that of UNKNOWN for a
// number that is no code, which every gRPC library takes for it.
func (c Code) String() string {
	all := codes()
	if int64(c) >= int64(len(all)) {
		c = Unknown
	}
	return all[c].name
}

// HTTPStatus returns the HTTP status of a response with the code, by the
// mapping of code.proto: 499 for a call that the client gave up, and the status
// of UNKNOWN for a number that is no code.
func (c Code) HTTPStatus() int {
	all := codes()
	if int64(c) >= int64(len(all)) {
		c = Unknown
	}
	return all[c].http
}

// CodeFromHTTP returns the code of a call that an HTTP response with status
// ends, whose body says nothing: the inverse of the mapping of code.proto, with
// the statuses beside it that say one thing. Every other one is [Unknown]. A
// status of the class 2xx is [OK].
func CodeFromHTTP(status int) Code {
	switch status {
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		return InvalidArgument
	case http.StatusUnauthorized:
		return Unauthenticated
	case http.StatusForbidden:
		return PermissionDenied
	case http.StatusNotFound:
		return NotFound
	case http.StatusRequestTimeout, http.StatusGatewayTimeout:
		return DeadlineExceeded
	case http.StatusConflict:
		return Aborted
	case http.StatusPreconditionFailed:
		return FailedPrecondition
	case http.StatusRequestEntityTooLarge, http.StatusTooManyRequests:
		return ResourceExhausted
	case http.StatusRequestedRangeNotSatisfiable:
		return OutOfRange
	case 499:
		return Canceled
	case http.StatusInternalServerError:
		return Internal
	case http.StatusNotImplemented:
		return Unimplemented
	case http.StatusBadGateway, http.StatusServiceUnavailable:
		return Unavailable
	default:
		if success(status) {
			return OK
		}
		return Unknown
	}
}

// success reports whether an HTTP status is one of the class 2xx.
func success(status int) bool { return status >= 200 && status <= 299 }

// Status is how a gRPC call ended.
type Status struct {
	Code Code
	// Message is for a developer.
	Message string
	Details []Detail
}

// Detail is a message about an error, as a google.protobuf.Any holds it.
type Detail struct {
	// TypeURL names the type of the message after its last slash.
	TypeURL string
	// Value is the encoded message.
	Value []byte
}

// statuses converts a google.rpc.Status between its wire format and JSON.
type statuses struct {
	// types holds the types of google.rpc.
	types *descriptor.Set
	// codec knows them and the types of the set, which go first, and tolerant writes
	// the value of a detail as base64 text too that is not of its type.
	codec, tolerant *message.Codec
	// status is the type google.rpc.Status, detail google.protobuf.Any, and
	// empty one without fields.
	status, detail, empty *descriptor.Message
}

// newStatuses returns the statuses beside set.
func newStatuses(ctx context.Context, set *descriptor.Set) (*statuses, error) {
	types, err := descriptor.Parse(ctx, statusTypes(), descriptor.DefaultLimits())
	if err != nil {
		return nil, err
	}
	s := &statuses{
		types:  types,
		status: types.Message("google.rpc.Status"), detail: types.Message("google.protobuf.Any"), empty: types.Message("google.protobuf.Empty"),
	}
	return s.of([]*descriptor.Set{set}), nil
}

// of returns the statuses beside sets.
func (s *statuses) of(sets []*descriptor.Set) *statuses {
	beside := *s
	beside.codec = message.NewCodec(append(slices.Clip(sets), s.types)...)
	beside.tolerant = beside.codec.Tolerant()
	return &beside
}

// The fields of a google.rpc.Status and of a google.protobuf.Any.
const (
	statusCode    protowire.Number = 1
	statusMessage protowire.Number = 2
	statusDetails protowire.Number = 3
	anyType       protowire.Number = 1
	anyValue      protowire.Number = 2
)

// sizeOf returns how many bytes a field has whose number is below 16 and whose
// value has n bytes, with its tag and its length.
func sizeOf(n int) int { return 1 + protowire.SizeBytes(n) }

// size returns how many bytes d has as a google.protobuf.Any.
func (d *Detail) size() int {
	n := 0
	if d.TypeURL != "" {
		n += sizeOf(len(d.TypeURL))
	}
	if len(d.Value) > 0 {
		n += sizeOf(len(d.Value))
	}
	return n
}

// size returns how many bytes s has as a google.rpc.Status.
func (s *Status) size() int {
	n := 1 + protowire.SizeVarint(uint64(s.Code))
	if s.Message != "" {
		n += sizeOf(len(s.Message))
	}
	for i := range s.Details {
		n += sizeOf(s.Details[i].size())
	}
	return n
}

// Encode returns s as a google.rpc.Status in the wire format, which is what the
// trailer field grpc-status-details-bin holds.
func (s *Status) Encode() []byte { return s.append(make([]byte, 0, s.size())) }

// append appends what Encode returns to dst.
func (s *Status) append(dst []byte) []byte {
	dst = protowire.AppendVarint(protowire.AppendTag(dst, statusCode, protowire.VarintType), uint64(s.Code))
	if s.Message != "" {
		dst = protowire.AppendString(protowire.AppendTag(dst, statusMessage, protowire.BytesType), s.Message)
	}
	for i := range s.Details {
		d := &s.Details[i]
		dst = protowire.AppendVarint(protowire.AppendTag(dst, statusDetails, protowire.BytesType), uint64(d.size())) //nolint:gosec // G115: a length.
		if d.TypeURL != "" {
			dst = protowire.AppendString(protowire.AppendTag(dst, anyType, protowire.BytesType), d.TypeURL)
		}
		if len(d.Value) > 0 {
			dst = protowire.AppendBytes(protowire.AppendTag(dst, anyValue, protowire.BytesType), d.Value)
		}
	}
	return dst
}

// WriteStatus returns the HTTP response to a call that ended with the status s,
// which is not OK: the HTTP status of its code, and as the body the JSON form
// of its google.rpc.Status, such as
//
//	{"code":5,"message":"no such cart","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"GONE"}]}
//
// There is always a response, whatever s holds. A byte of the message or of a
// type URL that is no UTF-8 becomes U+FFFD. A detail whose type neither the set
// nor google.rpc declares, and one whose value is not of its type, has the value
// as base64 text. whole is false when the body would have more than limit bytes,
// and something of s is left out for it: all details, or the message, or both. A
// message that has more than limit bytes itself is left out.
//
// The details are converted at once, however many there are, so that their time
// and memory grow with their bytes. The error is that of memory, in which all memory
// is reserved, and with it none of that stays so.
func (t *Transcoder) WriteStatus(memory jsonval.Budget, s *Status, limit int) (res *Response, whole bool, err error) {
	code := s.Code
	if code > math.MaxInt32 {
		code = Unknown
	}
	res = &Response{Status: code.HTTPStatus(), ContentType: []string{jsonType}}
	var held jsonval.Buffer // Holds the message as valid text, and then each status as it is encoded.
	held.Reset(memory, 0)
	defer held.Drop()
	parts := []Status{{Code: code, Details: s.Details}}
	if len(s.Message) <= limit {
		text, size, err := validText(&held, s.Message)
		if err != nil {
			return nil, false, err
		}
		defer held.Release(size)
		parts = []Status{{Code: code, Message: text, Details: s.Details}, {Code: code, Message: text}, parts[0]}
	}
	for _, part := range parts {
		// The encoded status is held beside the body, and 64 KiB of that are free.
		room := limit - max(0, part.size()-64<<10)
		if room <= 0 {
			continue
		}
		held.Clear()
		encoded, ok := held.Spare(part.size())
		if !ok {
			return nil, false, held.Err()
		}
		held.Set(part.append(encoded))
		res.Body, res.Held, err = jsonval.Build(memory, part.size(), func(to *jsonval.Buffer) error {
			return t.statuses.tolerant.WriteJSON(to, t.statuses.status, held.Bytes(), room)
		})
		switch {
		case err == nil:
			return res, len(part.Details) == len(s.Details) && (part.Message != "" || s.Message == ""), nil
		case kindOf(err) == 0:
			return nil, false, err
		}
	}
	res.Body, res.Held, err = jsonval.Build(memory, 0, func(to *jsonval.Buffer) error {
		to.AppendText(`{"code":` + strconv.FormatUint(uint64(code), 10) + `}`)
		return to.Err()
	})
	if err != nil {
		return nil, false, err
	}
	return res, s.Message == "" && len(s.Details) == 0, nil
}

// validText returns s with U+FFFD in the place of every run of bytes that are no
// UTF-8, and how many bytes stay reserved in b for that: none where it is s itself.
func validText(b jsonval.Budget, s string) (text string, held int64, err error) {
	if utf8.ValidString(s) {
		return s, 0, nil
	}
	const instead = "\uFFFD"
	n := 0
	for broken, i := false, 0; i < len(s); {
		c, size := utf8.DecodeRuneInString(s[i:])
		switch wrong := c == utf8.RuneError && size == 1; {
		case !wrong:
			n, broken = n+size, false
		case !broken:
			n, broken = n+len(instead), true
		}
		i += size
	}
	// ToValidUTF8 begins with an array of the length of s, and may need one more.
	held = jsonval.StringSize(int64(n))
	beside := jsonval.StringSize(int64(len(s)+len(instead))) + 2*held
	if err := b.Reserve(held + beside); err != nil {
		return "", 0, err
	}
	text = strings.Clone(strings.ToValidUTF8(s, instead))
	b.Release(beside)
	return text, held, nil
}

// kindOf returns the kind of a [message.Error], or 0 for another error.
func kindOf(err error) message.Kind {
	if e := (*message.Error)(nil); errors.As(err, &e) {
		return e.Kind
	}
	return 0
}

// maxTrailers is how many bytes the trailer fields take at the most that carry a
// status which is read from a response, counted as [trailers] counts them. gRPC
// suggests that a client takes 8 KiB of trailer fields
// (https://github.com/grpc/grpc/blob/master/doc/PROTOCOL-HTTP2.md, "Responses"),
// and one that gets more loses the status with them. What is left of the 8 KiB
// is for the other fields of the response.
const maxTrailers = 7 << 10

// maxDetails is how many elements of the details of a status are read at the
// most, those that are left out included. It bounds the work for elements of a
// few bytes each. A status has one detail of each type at the most
// (https://google.aip.dev/193), and so a dozen.
const maxDetails = 64

// trailers returns how many bytes the trailer fields take that carry a status
// with a message of escaped bytes, percent-encoded, and, when it has details,
// encoded bytes as a google.rpc.Status: grpc-status, grpc-message and
// grpc-status-details-bin, which is base64 without padding. Each field counts as
// its name, its value and 32 bytes, as HTTP/2 counts the fields of a response.
func trailers(escaped, encoded int) int {
	const each = 32
	n := len("grpc-status") + len("16") + each
	if escaped > 0 {
		n += len("grpc-message") + escaped + each
	}
	if encoded > 0 {
		n += len("grpc-status-details-bin") + base64.RawStdEncoding.EncodedLen(encoded) + each
	}
	return n
}

// escapedSize returns how many bytes the byte c of a message takes in
// grpc-message, which has every byte in percent encoding that is no printable
// ASCII character, and the percent sign.
func escapedSize(c byte) int {
	if c < ' ' || c > '~' || c == '%' {
		return 3
	}
	return 1
}

// read returns the status of a call that the HTTP response res ends, whose
// status is not of the class 2xx. A body that is the JSON form of a
// google.rpc.Status gives its code, message and details, and so does one with
// the member error of the APIs that https://google.aip.dev/193 describes. The
// code of either has to be one of the HTTP status, or the body is that of an
// API with codes of its own. Otherwise the HTTP status gives the code, and the
// message says no more than that. The error is that of b, whose memory it takes.
func (s *statuses) read(b jsonval.Budget, res *Response) (*Status, error) {
	if !res.Coded && jsonval.IsJSONContent(res.ContentType) {
		if status, err := s.parse(b, res); status != nil || err != nil {
			return status, err
		}
	}
	return &Status{Code: CodeFromHTTP(res.Status), Message: "the Upstream answered with HTTP status " + strconv.Itoa(res.Status)}, nil
}

// parse returns the status that the body of res is, or nil.
func (s *statuses) parse(b jsonval.Budget, res *Response) (*Status, error) {
	// The members of the object that may be a status, and whether it has
	// others.
	var envelope, code, name, msg, details []byte
	others := false
	read := func(member, value []byte) bool {
		var to *[]byte
		switch {
		case jsonval.TextIs(member, "error"):
			to = &envelope
		case jsonval.TextIs(member, "code"):
			to = &code
		case jsonval.TextIs(member, "status"):
			to = &name
		case jsonval.TextIs(member, "message"):
			to = &msg
		case jsonval.TextIs(member, "details"):
			to = &details
		default:
			others = true
			return true
		}
		once := *to == nil
		*to = value
		return once
	}
	if !children(res.Body, jsonval.KindObjectStart, read) {
		return nil, nil
	}
	status := &Status{}
	if envelope != nil && code == nil {
		// The number of the code is that of the HTTP status here, and its name
		// stands beside it. An API may add members of its own.
		text := envelope
		envelope = nil
		if !children(text, jsonval.KindObjectStart, read) {
			return nil, nil
		}
		status.Code = codeNamed(name)
	} else if n, err := strconv.ParseUint(string(code[:min(len(code), 3)]), 10, 8); err == nil && !others && envelope == nil && name == nil {
		status.Code = Code(n)
	}
	sentence, ok := stringOf(msg)
	switch {
	case status.Code == OK, status.Code > Unauthenticated, status.Code.HTTPStatus() != res.Status:
		return nil, nil
	case !ok, !null(details) && details[0] != '[':
		return nil, nil
	}
	return status, s.fill(b, status, sentence, details)
}

// fill puts into status, which has its code, as much of the message, the text of a
// JSON string, and of the JSON array text of its details as maxTrailers takes: the
// first characters of the message, and then of the first maxDetails elements each one
// that is the JSON form of a google.protobuf.Any with a type, and for which there is
// room behind those before it. The error is that of b.
func (s *statuses) fill(b jsonval.Budget, status *Status, sentence, text []byte) error {
	var escaped int
	status.Message, escaped = beginning(sentence)
	if null(text) {
		return nil
	}
	var data jsonval.Buffer
	data.Reset(b, 0)
	defer data.Drop()
	encoded, n := status.size(), 0
	children(text, jsonval.KindArrayStart, func(_, text []byte) bool {
		if n++; n > maxDetails {
			return false
		}
		data.Clear()
		if err := s.codec.WriteWire(&data, s.detail, text, maxTrailers, message.Ignore); err != nil {
			return data.Err() == nil
		}
		d := detailOf(data.Bytes())
		if d.TypeURL == "" || strings.HasSuffix(d.TypeURL, "/") {
			return true
		}
		if size := encoded + sizeOf(d.size()); trailers(escaped, size) <= maxTrailers {
			status.Details, encoded = append(status.Details, d), size
		}
		return true
	})
	return data.Err()
}

// beginning returns as many of the first characters of a message, the text of a JSON
// string, as maxTrailers takes, and how many bytes they have in grpc-message.
func beginning(sentence []byte) (text string, escaped int) {
	var first []byte
	u := jsonval.Unescaper{Raw: sentence}
	for piece := u.Next(); piece != nil; piece = u.Next() {
		for len(piece) > 0 {
			_, n := utf8.DecodeRune(piece)
			size := n * escapedSize(piece[0])
			if trailers(escaped+size, 0) > maxTrailers {
				return string(first), escaped
			}
			first, escaped, piece = append(first, piece[:n]...), escaped+size, piece[n:]
		}
	}
	return string(first), escaped
}

// detailOf returns what a google.protobuf.Any holds that WriteWire wrote.
func detailOf(data []byte) Detail {
	var d Detail
	r := wire.NewReader(data)
	var rec wire.Record
	for ok, err := r.Next(&rec); ok && err == nil; ok, err = r.Next(&rec) {
		if rec.Number == anyType {
			d.TypeURL = string(rec.Data)
		} else {
			d.Value = bytes.Clone(rec.Data)
		}
	}
	return d
}

// codeNamed returns the code whose name the JSON text is, or OK for none.
func codeNamed(text []byte) Code {
	name, _ := stringOf(text)
	for i, c := range codes() {
		if jsonval.TextIs(name, c.name) {
			return Code(i)
		}
	}
	return OK
}

// null reports whether the value of a member is null, or whether there is no
// such member.
func null(text []byte) bool { return len(text) == 0 || string(text) == "null" }

// stringOf returns what stands between the quotes of the value of a member that is a
// string, nothing for one that is null or not there, and false for another value.
func stringOf(text []byte) ([]byte, bool) {
	if null(text) {
		return nil, true
	}
	if text[0] != '"' {
		return nil, false
	}
	return text[1 : len(text)-1], true
}

// children calls f for each member of the object, or each element of the array,
// that text is, by the kind of its first token: with what stands between the quotes of
// the name of the member, or nothing, and with the text of the value. It returns false
// for another text, and after a call of f that does.
func children(text []byte, kind jsonval.Kind, f func(name, value []byte) bool) bool {
	// A name that comes twice is left to f, since finding every one takes memory
	// that grows with the text.
	s := jsonval.NewScanner(text, jsonval.ScanOptions{AllowDuplicateNames: true})
	if t, err := s.Next(); err != nil || t.Kind != kind {
		return false
	}
	var name []byte
	start := -1
	for {
		t, err := s.Next()
		switch {
		case errors.Is(err, io.EOF):
			return true
		case err != nil:
			return false
		case s.Depth() == 0:
			// The end of text itself.
			continue
		case t.Kind == jsonval.KindName && s.Depth() == 1:
			name = text[t.Offset+1 : t.End-1]
			continue
		case start < 0:
			start = t.Offset
		}
		if s.Depth() == 1 {
			if !f(name, text[start:t.End]) {
				return false
			}
			start = -1
		}
	}
}
