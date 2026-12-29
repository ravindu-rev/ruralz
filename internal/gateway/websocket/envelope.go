// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package websocket

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

const (
	// maxEscape is the most bytes that a JSON string takes for one of its text:
	// those of an escape sequence such as \u0001.
	maxEscape = 6
	// limitSlack and limitStep turn limits.maxChunkBytes into the limit of an
	// envelope, and limitMost is what the index of a text takes at most.
	limitSlack, limitStep = 32 << 10, 8 << 10
	limitMost             = math.MaxInt32 / limitStep * limitStep
	// envelopeCost bounds the index of an envelope, whose few members take a
	// part of it: a text with more values than that is none, and is refused
	// before the memory for them is taken.
	envelopeCost = 32 * jsonval.IndexEntryBytes
)

// envelopeLimit returns the length of the longest envelope that goes over a
// shared connection either way, for messages of maxMessage bytes at most: what
// the longest text takes in a JSON string whichever of its characters are
// escaped, and room for the other members, in whole steps
// (docs/architecture/07-multi-protocol.md "Envelope format").
func envelopeLimit(maxMessage int64) int {
	n := maxMessage*maxEscape + limitSlack
	return int(min((n+limitStep-1)/limitStep*limitStep, limitMost))
}

// kind is the type of an envelope.
type kind uint8

// Envelope types.
const (
	// kindOpen begins a session, and only the Node sends it.
	kindOpen kind = iota + 1
	// kindMessage carries one message of a session.
	kindMessage
	// kindClose ends a session.
	kindClose
)

// kindOf returns the kind that the type at p of x names, 0 for none.
func kindOf(x *jsonval.Index, p jsonval.Pos) kind {
	switch {
	case x.Is(p, "open"):
		return kindOpen
	case x.Is(p, "message"):
		return kindMessage
	case x.Is(p, "close"):
		return kindClose
	default:
		return 0
	}
}

// Errors of an Upstream's envelope, each of which ends the shared connection.
var (
	errEnvelope = errors.New("websocket: not an envelope")
	errMember   = errors.New("a member that its type does not have")
	errAbsent   = errors.New("a member is missing")
	errValue    = errors.New("a member with a value of another kind")
	errKind     = errors.New("an unknown type")
	errBase64   = errors.New("binary data that is not base64")
	errOpen     = errors.New("websocket: the Upstream opened a session")
	errBinary   = errors.New("websocket: a binary message on a shared connection")
	errLimit    = errors.New("over the read limit, and no message of a session")
)

// member is a member of the envelopes an Upstream sends.
type member uint8

// Members.
const (
	memberType member = iota
	memberSession
	memberData
	memberBinary
	memberCode
	memberReason
	numMembers
)

// envelope is an envelope of an Upstream. Its session and its data are parts of
// the text it was read from.
type envelope struct {
	kind    kind
	session []byte
	// data is the payload of a message, and lost says why there is none.
	data payload
	lost loss
	// close is what the session ends with: the code a close frame may carry or
	// CodeNoStatus, whatever the envelope said.
	close Close
}

// codec reads the envelopes of one shared connection. The zero codec is not
// ready to use.
type codec struct {
	index  jsonval.Index
	base64 *base64.Encoding
}

// newCodec returns a codec.
func newCodec() *codec { return &codec{base64: base64.StdEncoding.Strict()} }

// done lets go of the text that decode read last.
func (c *codec) done() { c.index.Clear() }

// decode reads text, which it may change, as an envelope of an Upstream. The
// codec refers to the text until done, and the envelope does as long as somebody
// has it. An envelope has every member once, the ones its type needs and no
// others: one that is misspelled would else pass for a message without it. binary
// may be false, which says what leaving it out does, and reason may be left out.
// An Upstream that sends another envelope breaks the protocol, and so does one
// that opens a session.
func (c *codec) decode(text []byte) (envelope, error) {
	x := &c.index
	o := jsonval.IndexOptions{MaxDepth: 1, MaxCost: envelopeCost}
	err := x.Reset(text, o)
	if errors.Is(err, jsonval.ErrSurrogate) {
		mend(text)
		err = x.Reset(text, o)
	}
	if err != nil {
		return envelope{}, fmt.Errorf("%w: %w", errEnvelope, err)
	}
	if x.Kind(0) != jsonval.KindObjectStart {
		return envelope{}, fmt.Errorf("%w: no object", errEnvelope)
	}
	k := kindOf(x, x.Get(0, "type"))
	if k == kindOpen {
		return envelope{}, errOpen
	}
	at, err := members(x, k)
	if err != nil {
		return envelope{}, fmt.Errorf("%w: %w", errEnvelope, err)
	}
	e := envelope{kind: k}
	if k == kindClose {
		e.close = closeOf(x, at)
	}
	// The index is of no more use once a string of the text is changed, but for
	// the places of the others.
	e.session = unescape(quoted(x, at[memberSession]))
	if k == kindClose {
		return e, nil
	}
	e.data = payload{raw: quoted(x, at[memberData]), enc: c.base64, binary: x.Kind(at[memberBinary]) == jsonval.KindTrue}
	if e.data.binary {
		e.data.raw = unescape(e.data.raw)
	}
	return e, nil
}

// mend makes U+FFFD of each escape sequence in text that stands for half of a
// surrogate pair and has no other half beside it, as a browser does with a text that it
// sends. No strict JSON has one, but an Upstream writes one that cuts a text by its
// UTF-16 units, which a client can bring about, and no message of one session ends the
// others (docs/architecture/07-multi-protocol.md "Envelope format").
func mend(text []byte) {
	for {
		i := bytes.IndexByte(text, '\\')
		if i < 0 {
			return
		}
		text = text[i:]
		n := 2
		if u, ok := unit(text); ok {
			n = 6
			if v, _ := unit(text[n:]); utf16.IsSurrogate(u) && utf16.DecodeRune(u, v) != utf8.RuneError {
				n = 12
			} else if utf16.IsSurrogate(u) {
				copy(text[2:], "fffd")
			}
		}
		text = text[min(n, len(text)):]
	}
}

// unit returns the UTF-16 code unit whose number the escape sequence has that text
// begins with; ok is false for another one, or none.
func unit(text []byte) (u rune, ok bool) {
	if len(text) < 6 || text[0] != '\\' || text[1] != 'u' {
		return 0, false
	}
	var b [2]byte
	if _, err := hex.Decode(b[:], text[2:6]); err != nil {
		return 0, false
	}
	return rune(b[0])<<8 | rune(b[1]), true
}

// members returns where the members of an envelope of kind k are, NoPos for one
// that is not there.
func members(x *jsonval.Index, k kind) (at [numMembers]jsonval.Pos, err error) {
	if k == 0 {
		return at, errKind
	}
	for m := range at {
		at[m] = jsonval.NoPos
	}
	for name, value := range x.Members(0) {
		m, ok := memberOf(x, name)
		if !ok || !m.of(k) {
			return at, errMember
		}
		if !m.takes(x.Kind(value)) {
			return at, errValue
		}
		at[m] = value
	}
	for m, p := range at {
		if p == jsonval.NoPos && member(m).of(k) && !member(m).optional() {
			return at, errAbsent
		}
	}
	return at, nil
}

// memberOf returns the member that the name at p of x is of.
func memberOf(x *jsonval.Index, p jsonval.Pos) (m member, ok bool) {
	for m, name := range [numMembers]string{"type", "session", "data", "binary", "code", "reason"} {
		if x.Is(p, name) {
			return member(m), true
		}
	}
	return 0, false
}

// of reports whether an envelope of kind k has the member.
func (m member) of(k kind) bool {
	switch m {
	case memberData, memberBinary:
		return k == kindMessage
	case memberCode, memberReason:
		return k == kindClose
	default:
		return true
	}
}

// optional reports whether an Upstream may leave the member out.
func (m member) optional() bool { return m == memberBinary || m == memberReason }

// takes reports whether the member has values of kind k.
func (m member) takes(k jsonval.Kind) bool {
	switch m {
	case memberBinary:
		return k == jsonval.KindTrue || k == jsonval.KindFalse
	case memberCode:
		return k == jsonval.KindNumber
	default:
		return k == jsonval.KindString
	}
}

// quoted returns what is between the quotes of the string at p of x.
func quoted(x *jsonval.Index, p jsonval.Pos) []byte {
	raw := x.Raw(p)
	return raw[1 : len(raw)-1]
}

// closeOf returns what the close envelope with the members at says to the
// client. A code no close frame may carry is CodeInternal, but for the one that
// stands for a frame without a code
// (docs/architecture/07-multi-protocol.md "Multiplexing").
func closeOf(x *jsonval.Index, at [numMembers]jsonval.Pos) Close {
	// A number that is no whole one, or out of the range of a code, is none.
	n, ok := x.Int(at[memberCode])
	if !ok || n < 0 || n > 4999 {
		return Close{Code: CodeInternal}
	}
	c := Close{Code: Code(n)}
	switch {
	case c.Code == CodeNoStatus:
		return c
	case !c.Code.sendable():
		return Close{Code: CodeInternal}
	}
	if p := at[memberReason]; p != jsonval.NoPos {
		c.Reason = reasonOf(quoted(x, p))
	}
	return c
}

// reasonOf returns as much of the string whose text is raw as a close frame has
// room for, however long it is.
func reasonOf(raw []byte) string {
	b := make([]byte, 0, maxReason)
	for u := (jsonval.Unescaper{Raw: raw}); ; {
		piece := u.Next()
		if len(piece) == 0 {
			return string(b)
		}
		if room := maxReason - len(b); len(piece) > room {
			return string(append(b, cut(piece, room)...))
		}
		b = append(b, piece...)
	}
}

// cut returns the longest beginning of s, UTF-8 text, that has n bytes at most
// and ends between two characters.
func cut[T ~string | ~[]byte](s T, n int) T {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// unescape writes the string whose text is raw over that text and returns it:
// an escape sequence is longer than what it stands for.
func unescape(raw []byte) []byte {
	if bytes.IndexByte(raw, '\\') < 0 {
		return raw
	}
	n := 0
	for u := (jsonval.Unescaper{Raw: raw}); ; {
		piece := u.Next()
		if len(piece) == 0 {
			return raw[:n]
		}
		n += copy(raw[n:], piece)
	}
}

// payload is the data of a message as it came: the text between the quotes of a
// JSON string, whose escape sequences are gone already when it is binary.
type payload struct {
	raw    []byte
	binary bool
	enc    *base64.Encoding
}

// size returns the length of the payload, that a binary one has when it is
// base64.
func (p payload) size() int {
	if !p.binary {
		return jsonval.UnescapedLen(p.raw)
	}
	n := len(p.raw) / 4 * 3
	for i := len(p.raw) - 1; i >= 0 && i >= len(p.raw)-2 && p.raw[i] == '='; i-- {
		n--
	}
	return max(n, 0)
}

// decode returns the payload, in memory of its own that is not larger than it.
func (p payload) decode() ([]byte, error) {
	b := make([]byte, 0, p.size())
	if !p.binary {
		return jsonval.AppendUnescaped(b, p.raw), nil
	}
	if err := p.wellFormed(); err != nil {
		return nil, err
	}
	n, err := p.enc.Decode(b[:cap(b)], p.raw)
	if err != nil {
		return nil, fmt.Errorf("%w: %w: %w", errEnvelope, errBase64, err)
	}
	return b[:n], nil
}

// wellFormed returns an error for binary data that decode would have no room
// for, or that its decoder takes though it is not base64: one that has a line
// break in it, which the decoder skips.
func (p payload) wellFormed() error {
	if len(p.raw)%4 != 0 || bytes.ContainsAny(p.raw, "\r\n") {
		return fmt.Errorf("%w: %w", errEnvelope, errBase64)
	}
	return nil
}

// check returns the error that decode has, without the memory for the payload:
// that of a message nobody gets.
func (p payload) check() error {
	if !p.binary {
		return nil
	}
	if err := p.wellFormed(); err != nil {
		return err
	}
	var room [3 << 10]byte
	for raw := p.raw; len(raw) > 0; {
		k := min(len(raw), p.enc.EncodedLen(len(room)))
		n, err := p.enc.Decode(room[:], raw[:k])
		raw = raw[k:]
		if err != nil || len(raw) > 0 && n != len(room) {
			// Padding ends the data.
			return fmt.Errorf("%w: %w", errEnvelope, errBase64)
		}
	}
	return nil
}

// introduction is what the open envelope of a session tells its Upstream. Which of the
// subprotocols the client gets is settled later (draft).
type introduction struct {
	route string
	// consumer is the name of the Consumer, "" for a client that is none.
	consumer string
	// claims are the claims of the identity that websocket.claims names, in
	// that order.
	claims []claim
	// path is the path of the request with its query.
	path string
	// offers are the subprotocols that the client offers.
	offers []string
}

// draft is the open envelope of a session before the client has its 101. Only the last
// member waits: the subprotocol, on which the response Phases have the last word. There is
// room for any that the client may get, so nothing can go wrong with the envelope once
// they ran, and each of its errors is a response that they run on.
type draft struct {
	// text is the envelope with the longest subprotocol that the client may get, or null.
	text []byte
	// at is where the value of the subprotocol begins in text.
	at int
	// offers are the subprotocols that the client offers.
	offers []string
}

// settle returns the envelope with got, the subprotocol of the client's 101 or "" for
// none, in the memory of text. The name is as the client wrote it: a Policy may have it in
// another case.
func (d draft) settle(got string) []byte {
	name := ""
	for _, p := range d.offers {
		if p == got || name == "" && strings.EqualFold(p, got) {
			name = p
		}
	}
	b := d.text[:d.at]
	if name == "" {
		return append(b, "null}"...)
	}
	b, _ = jsonval.AppendString(b, percentEncoded(name)) // The error is for text that is not UTF-8.
	return append(b, '}')
}

// claim is a claim of a verified token: its name and its value, a tree value of
// package jsonval.
type claim struct {
	name  string
	value any
}

// envelope returns the open envelope of the session id with o, in memory from b that is
// no more than it may take. One that may have more than limit bytes is
// jsonval.ErrOutputTooLarge, and an error of b comes back as it is.
func (o introduction) envelope(id string, limit int, b jsonval.Budget) (draft, error) {
	claims := jsonval.NewObject(len(o.claims))
	for _, c := range o.claims {
		claims.Set(c.name, c.value)
	}
	longest, room := "", len("null")
	for _, p := range o.offers {
		p = percentEncoded(p)
		if n := jsonval.EscapedLen(p) + len(`""`); n > room {
			longest, room = p, n
		}
	}
	members := []jsonval.Member{
		{Name: "type", Value: "open"},
		{Name: "session", Value: id},
		{Name: "route", Value: o.route},
		{Name: "consumer", Value: orNull(o.consumer)},
		{Name: "claims", Value: claims},
		{Name: "path", Value: percentEncoded(o.path)},
		{Name: "subprotocol", Value: orNull(longest)},
	}
	open := jsonval.NewObject(len(members))
	for _, m := range members {
		open.Set(m.Name, m.Value)
	}
	e := jsonval.Encoder{Options: jsonval.EncodeOptions{Order: jsonval.OrderInsertion, MaxBytes: limit}}
	text, _, err := e.Encode(open, b)
	if err != nil {
		return draft{}, fmt.Errorf("websocket: the open envelope of a session: %w", err)
	}
	return draft{text: text, at: len(text) - room - len("}"), offers: o.offers}, nil
}

// orNull returns the value of a member that has name, or null when that is empty.
func orNull(name string) any {
	if name == "" {
		return nil
	}
	return name
}

// percentEncoded returns s with the bytes percent-encoded that are not UTF-8,
// which a request may have in its target and its header fields, and a JSON
// string does not.
func percentEncoded(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	b := make([]byte, 0, len(s)+8)
	for len(s) > 0 {
		r, n := utf8.DecodeRuneInString(s)
		if r == utf8.RuneError && n == 1 {
			b = fmt.Appendf(b, "%%%02X", s[0])
		} else {
			b = append(b, s[:n]...)
		}
		s = s[n:]
	}
	return string(b)
}

// appendMessage appends a message envelope of the session id up to its data,
// for appendData and appendMessageEnd to go on with.
func appendMessage(b []byte, id string) []byte {
	b = append(b, `{"type":"message","session":"`...)
	b = append(b, id...)
	return append(b, `","data":"`...)
}

// appendData appends as much of data, the payload of a message, as b has room
// for before it is limit bytes long, and returns the rest. Text is escaped, and
// goes in whole characters.
func appendData(b, data []byte, text bool, limit int) (out, rest []byte, err error) {
	room := limit - len(b)
	if !text {
		n := min(len(data), room/4*3)
		if n < len(data) {
			n -= n % 3
		}
		return base64.StdEncoding.AppendEncode(b, data[:n]), data[n:], nil
	}
	part := cut(data, max(room, 0))
	if jsonval.EscapedLen(part) > room {
		part = cut(part, room/maxEscape)
	}
	if b, err = jsonval.AppendEscaped(b, part); err != nil {
		return nil, nil, fmt.Errorf("websocket: the text of an envelope: %w", err)
	}
	return b, data[len(part):], nil
}

// messageEnd is the most that appendMessageEnd appends.
const messageEnd = len(`","binary":true}`)

// appendMessageEnd appends the end of a message envelope.
func appendMessageEnd(b []byte, text bool) []byte {
	if text {
		return append(b, `"}`...)
	}
	return append(b, `","binary":true}`...)
}

// appendClose appends the close envelope of the session id that says c, whose
// reason is cut to what a close frame has room for.
func appendClose(b []byte, id string, c Close) ([]byte, error) {
	b = append(b, `{"type":"close","session":"`...)
	b = append(b, id...)
	b = append(b, `","code":`...)
	b = strconv.AppendUint(b, uint64(c.Code), 10)
	b = append(b, `,"reason":`...)
	b, err := jsonval.AppendString(b, c.reason())
	if err != nil {
		return nil, fmt.Errorf("websocket: the reason of an envelope: %w", err)
	}
	return append(b, '}'), nil
}
