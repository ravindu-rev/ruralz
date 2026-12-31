// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"bytes"
	"errors"
	"io"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// The members of a message that the server reads: of the message itself, of
// its params and of their _meta.
const (
	memberJSONRPC = "jsonrpc"
	memberID      = "id"
	memberMethod  = "method"
	memberParams  = "params"
	memberResult  = "result"
	memberError   = "error"

	memberName      = "name"
	memberArguments = "arguments"
	memberCursor    = "cursor"
	memberVersion   = "protocolVersion"
	memberMeta      = "_meta"

	metaVersion      = "io.modelcontextprotocol/protocolVersion"
	metaCapabilities = "io.modelcontextprotocol/clientCapabilities"
	metaServerInfo   = "io.modelcontextprotocol/serverInfo"
)

// notifications begins the method of every notification that MCP defines.
const notifications = "notifications/"

// maxEscape is how many bytes of JSON text one byte of a string takes at most,
// written as an escape.
const maxEscape = len(`\u0000`)

// longestMember is the length of the longest member name that the reader knows.
const longestMember = len(metaCapabilities)

// maxMethod is the longest JSON text of a method that may be a notification.
const maxMethod = 64 << 10

// message is one JSON-RPC message of a client: a request, or a notification,
// which has no id. The slices of its values alias the body.
type message struct {
	// id is the JSON text of a request's id; nil for a notification.
	id     []byte
	method value
	params params
}

// notification reports whether m wants no answer.
func (m *message) notification() bool { return m.id == nil }

// params are the members of params that the server reads.
type params struct {
	name, arguments, cursor, version value
	// metaVersion and capabilities are members of _meta.
	metaVersion, capabilities value
}

// value is a JSON value of the body.
type value struct {
	// kind is the kind of its first token; KindInvalid for a value the message
	// does not have.
	kind jsonval.Kind
	// raw is its JSON text. What a string holds is read there, without a copy.
	raw []byte
}

// is reports whether v is the string s.
func (v *value) is(s string) bool {
	return v.kind == jsonval.KindString && jsonval.TextIs(inner(v.raw), s)
}

// begins reports whether v is a string that begins with prefix.
func (v *value) begins(prefix string) bool {
	if v.kind != jsonval.KindString {
		return false
	}
	u := jsonval.Unescaper{Raw: inner(v.raw)}
	for prefix != "" {
		piece := u.Next()
		n := min(len(piece), len(prefix))
		if n == 0 || string(piece[:n]) != prefix[:n] {
			return false
		}
		prefix = prefix[n:]
	}
	return true
}

// inner returns the text between the quotes of a string.
func inner(raw []byte) []byte { return raw[1 : len(raw)-1] }

// short returns what a string holds whose text between the quotes is raw, for a
// search among names of at most longest bytes: nil when it can be none of them, as
// its text is longer than one of theirs with every byte escaped. It is raw itself or
// stands in scratch until the next call.
func short(scratch *[]byte, raw []byte, longest int) []byte {
	switch {
	case len(raw) > maxEscape*longest:
		return nil
	case bytes.IndexByte(raw, '\\') < 0:
		return raw
	}
	*scratch = jsonval.AppendUnescaped((*scratch)[:0], raw)
	return *scratch
}

// reading is what a body is.
type reading uint8

const (
	// readMessage is one JSON-RPC request or notification.
	readMessage reading = iota
	// readMalformed is no strict JSON.
	readMalformed
	// readInvalid is JSON, but no single request or notification.
	readInvalid
)

// reader reads messages, one pass of strict JSON over each body. It is owned by
// one goroutine at a time and keeps nothing of a body it has read.
type reader struct {
	sc   jsonval.Scanner
	body []byte
	// scratch holds a name that was written with escapes until the next one
	// (short).
	scratch []byte
	// invalid is set once the body cannot be a message, whatever follows.
	invalid bool
}

// read reads the message of body. The whole body is read either way, so a body
// that is no JSON is malformed whatever its beginning says. What the search for
// repeated member names holds is memory of x, whose error is the only one.
func (r *reader) read(body []byte, x jsonval.Budget) (message, reading, error) {
	r.invalid = false
	r.open(body, jsonval.ScanOptions{Budget: x})
	defer r.close()
	var (
		m      message
		syntax *jsonval.Error
	)
	switch err := r.message(&m); {
	case errors.As(err, &syntax):
		return message{}, readMalformed, nil
	case err != nil:
		return message{}, readMalformed, err
	case r.invalid:
		return message{}, readInvalid, nil
	default:
		return m, readMessage, nil
	}
}

// open starts reading body.
func (r *reader) open(body []byte, o jsonval.ScanOptions) {
	r.body = body
	r.sc.Reset(body, o)
}

// close lets go of the body and of what was reserved to read it.
func (r *reader) close() {
	r.body = nil
	r.sc.Reset(nil, jsonval.ScanOptions{})
}

// message reads the text of a body into m.
func (r *reader) message(m *message) error {
	t, err := r.sc.Next()
	if err != nil {
		return err
	}
	if t.Kind == jsonval.KindObjectStart {
		err = r.object(m)
	} else {
		// A batch, or a value of another type.
		r.invalid = true
		_, err = r.value(t)
	}
	if err != nil {
		return err
	}
	if _, err := r.sc.Next(); !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

// object reads the members of a message, whose "{" was read, into m.
func (r *reader) object(m *message) error {
	var version, id value
	err := r.members(func(name []byte, t jsonval.Token) (err error) {
		switch {
		case r.is(name, memberJSONRPC):
			version, err = r.value(t)
		case r.is(name, memberID):
			id, err = r.value(t)
		case r.is(name, memberMethod):
			m.method, err = r.value(t)
		case r.is(name, memberParams):
			if t.Kind == jsonval.KindObjectStart {
				return r.params(&m.params)
			}
			// MCP has no positional parameters.
			r.invalid = true
			_, err = r.value(t)
		case r.is(name, memberResult), r.is(name, memberError):
			// A response, or something that another reader may take for one.
			r.invalid = true
			_, err = r.value(t)
		default:
			_, err = r.value(t)
		}
		return err
	})
	switch {
	case id.kind == jsonval.KindInvalid:
		// Without an id nobody could take the answer of a request, so one is
		// no message, rather than a call that runs unseen.
		r.invalid = r.invalid || len(m.method.raw) > maxMethod || !m.method.begins(notifications)
	case id.kind == jsonval.KindString, id.kind == jsonval.KindNumber && !bytes.ContainsAny(id.raw, ".eE"):
		m.id = id.raw
	default:
		r.invalid = true
	}
	r.invalid = r.invalid || !version.is("2.0") || m.method.kind != jsonval.KindString
	return err
}

// params reads the members of params, whose "{" was read, into p.
func (r *reader) params(p *params) error {
	return r.members(func(name []byte, t jsonval.Token) (err error) {
		switch {
		case r.is(name, memberName):
			p.name, err = r.value(t)
		case r.is(name, memberArguments):
			p.arguments, err = r.value(t)
		case r.is(name, memberCursor):
			p.cursor, err = r.value(t)
		case r.is(name, memberVersion):
			p.version, err = r.value(t)
		case r.is(name, memberMeta) && t.Kind == jsonval.KindObjectStart:
			err = r.meta(p)
		default:
			_, err = r.value(t)
		}
		return err
	})
}

// meta reads the members of _meta, whose "{" was read, into p.
func (r *reader) meta(p *params) error {
	return r.members(func(name []byte, t jsonval.Token) (err error) {
		switch string(name) {
		case metaVersion:
			p.metaVersion, err = r.value(t)
		case metaCapabilities:
			p.capabilities, err = r.value(t)
		default:
			_, err = r.value(t)
		}
		return err
	})
}

// members calls visit for each member of the object whose "{" was read, up to
// its "}", with the member's name, which is valid until visit reads the value,
// and the first token of its value, which visit reads to its end. The name is
// nil for one too long to be one the server knows.
func (r *reader) members(visit func(name []byte, t jsonval.Token) error) error {
	for {
		t, err := r.sc.Next()
		if err != nil || t.Kind == jsonval.KindObjectEnd {
			return err
		}
		name := short(&r.scratch, inner(r.sc.Bytes(t)), longestMember)
		if t, err = r.sc.Next(); err != nil {
			return err
		}
		if err := visit(name, t); err != nil {
			return err
		}
	}
}

// is reports whether name is member. One that equals it but for the case of its
// letters makes the message invalid: a server that ignores case would read it,
// so the message could say two things
// (docs/architecture/06-ai-llm-gateway.md "Surface decoder").
func (r *reader) is(name []byte, member string) bool {
	if string(name) == member {
		return true
	}
	if bytes.EqualFold(name, []byte(member)) {
		r.invalid = true
	}
	return false
}

// value reads the value whose first token is t to its end.
func (r *reader) value(t jsonval.Token) (value, error) {
	if err := r.skip(t); err != nil {
		return value{}, err
	}
	return value{kind: t.Kind, raw: r.body[t.Offset:r.sc.Offset()]}, nil
}

// skip reads the rest of the value whose first token is t.
func (r *reader) skip(t jsonval.Token) error {
	if t.Kind != jsonval.KindObjectStart && t.Kind != jsonval.KindArrayStart {
		return nil
	}
	for open := r.sc.Depth(); r.sc.Depth() >= open; {
		if _, err := r.sc.Next(); err != nil {
			return err
		}
	}
	return nil
}

// without appends the JSON object raw to dst without the members whose names
// drop holds, each of at most longest bytes; the others stay as they were written, in
// their order. raw is an object that read accepted, so no name repeats another.
func (r *reader) without(dst, raw []byte, drop map[string]struct{}, longest int) ([]byte, error) {
	r.open(raw, jsonval.ScanOptions{AllowDuplicateNames: true})
	defer r.close()
	if _, err := r.sc.Next(); err != nil {
		return nil, err
	}
	dst = append(dst, '{')
	first := true
	for {
		name, err := r.sc.Next()
		if err != nil {
			return nil, err
		}
		if name.Kind == jsonval.KindObjectEnd {
			return append(dst, '}'), nil
		}
		_, dropped := drop[string(short(&r.scratch, inner(r.sc.Bytes(name)), longest))]
		t, err := r.sc.Next()
		if err != nil {
			return nil, err
		}
		if err := r.skip(t); err != nil {
			return nil, err
		}
		if dropped {
			continue
		}
		if !first {
			dst = append(dst, ',')
		}
		first = false
		dst = append(dst, raw[name.Offset:r.sc.Offset()]...)
	}
}

// member returns the text of the value that the JSON object raw has for name, or nil. raw
// is an object that read accepted, so it has the name once at most.
func (r *reader) member(raw []byte, name string) ([]byte, error) {
	r.open(raw, jsonval.ScanOptions{AllowDuplicateNames: true})
	defer r.close()
	if _, err := r.sc.Next(); err != nil {
		return nil, err
	}
	for {
		t, err := r.sc.Next()
		if err != nil || t.Kind == jsonval.KindObjectEnd {
			return nil, err
		}
		found := string(short(&r.scratch, inner(r.sc.Bytes(t)), len(name))) == name
		if t, err = r.sc.Next(); err != nil {
			return nil, err
		}
		if v, err := r.value(t); err != nil || found {
			return v.raw, err
		}
	}
}
