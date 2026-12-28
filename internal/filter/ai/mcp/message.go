// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"bytes"
	"errors"
	"io"
	"strings"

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

// maxNameText is the longest JSON text of a member name that the reader decodes:
// that of the longest name it knows, each of its bytes escaped. A longer one is
// none of them.
const maxNameText = maxEscape*len(metaCapabilities) + len(`""`)

// maxStringText is the JSON text up to which a string is decoded, unless a tool
// name is longer still.
const maxStringText = 64 << 10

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
	raw  []byte
	// text is what a string holds. It is empty for a string whose JSON text is
	// longer than that of any the server knows, which long says.
	text string
	long bool
}

// is reports whether v is the string s.
func (v *value) is(s string) bool { return v.kind == jsonval.KindString && !v.long && v.text == s }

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
	// scratch holds the string of an escaped token until the next one.
	scratch []byte
	// longest is the longest JSON text of a string that is decoded.
	longest int
	// invalid is set once the body cannot be a message, whatever follows.
	invalid bool
}

// read reads the message of body. The whole body is read either way, so a body
// that is no JSON is malformed whatever its beginning says.
func (r *reader) read(body []byte) (message, reading) {
	r.invalid = false
	r.open(body)
	defer r.close()
	var m message
	switch err := r.message(&m); {
	case err != nil:
		return message{}, readMalformed
	case r.invalid:
		return message{}, readInvalid
	default:
		return m, readMessage
	}
}

// open starts reading body.
func (r *reader) open(body []byte) {
	r.body = body
	r.sc.Reset(body, jsonval.ScanOptions{})
}

// close lets go of the body, and of a scratch that one long name made large.
func (r *reader) close() {
	r.body = nil
	r.sc.Reset(nil, jsonval.ScanOptions{})
	if cap(r.scratch) > r.longest {
		r.scratch = nil
	}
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
		r.invalid = r.invalid || !strings.HasPrefix(m.method.text, notifications)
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
		var name []byte
		if t.End-t.Offset <= maxNameText {
			name = r.unquote(t)
		}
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
	v := value{kind: t.Kind}
	if t.Kind == jsonval.KindString {
		if v.long = t.End-t.Offset > r.longest; !v.long {
			v.text = string(r.unquote(t))
		}
	}
	if err := r.skip(t); err != nil {
		return value{}, err
	}
	v.raw = r.body[t.Offset:r.sc.Offset()]
	return v, nil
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

// unquote returns what the string or name t holds, valid until the next call.
func (r *reader) unquote(t jsonval.Token) []byte {
	if !t.Escaped {
		return r.body[t.Offset+1 : t.End-1]
	}
	r.scratch = r.sc.AppendText(r.scratch[:0], t)
	return r.scratch
}

// without appends the JSON object raw to dst without the members whose names
// drop holds; the others stay as they were written, in their order. raw is an
// object that read accepted.
func (r *reader) without(dst, raw []byte, drop map[string]struct{}) ([]byte, error) {
	r.open(raw)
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
		_, dropped := drop[string(r.unquote(name))]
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
