// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ravindu-rev/ruralz/internal/httpfield"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// Request is one GraphQL request, whichever form of HTTP request carried it.
type Request struct {
	// Query is the document as the client sent it, or empty when the client
	// sent its hash alone.
	Query string
	// OperationName names the operation of the document to run; empty for
	// the only one.
	OperationName string
	// Variables and Extensions are the JSON objects the client sent, their
	// text as it was sent, and nil without one.
	Variables  []byte
	Extensions []byte
	// Hash is the lower-case hexadecimal SHA-256 that
	// extensions.persistedQuery gives of the document, or empty.
	Hash string
	// get is set for the request of a GET, which runs no mutation, and named where its
	// query string has a part of a request.
	get, named bool
	// mem is what is reserved for the Request and its Operation.
	mem account
}

// Free forgets what r holds and gives back what is reserved for it and for its
// Operation, once nobody else refers to them any more but to the texts in kept, for
// which their memory stays reserved until a later Free. Such a text is one of its own,
// as Operation.Text is.
func (r *Request) Free(kept ...string) {
	r.Query, r.OperationName, r.Variables, r.Extensions = "", "", nil, nil
	held := int64(0)
	for _, s := range kept {
		held += jsonval.StringSize(int64(len(s)))
	}
	r.mem.backTo(held)
}

// The members of a GraphQL request, which are the parameters of a query
// string too.
const (
	memberQuery         = "query"
	memberOperationName = "operationName"
	memberVariables     = "variables"
	memberExtensions    = "extensions"
	memberPersisted     = "persistedQuery"
)

// The refusals of a request that both the whole and the partial reader give.
const (
	messageBatch       = "the request body is a list, and a request holds one operation"
	messageNoObject    = "the request body is no JSON object"
	messageQuery       = "query is no string"
	messageName        = "operationName is no string"
	messageExtensions  = "extensions is no JSON object"
	messagePersisted   = "extensions.persistedQuery is no object of a version 1 and a sha256Hash of 64 lower-case hexadecimal digits"
	messageNotStrict   = "the request body is not strict JSON"
	messageNoDocument  = "the request has neither a document nor the hash of one"
	messageQueryString = "a parameter of the query string is not valid"
	messageSemicolon   = "the query string holds a semicolon that is not escaped"
	messageSpelling    = "a parameter of the query string is another spelling of a part of a GraphQL request"
	messageMemberCase  = "a member of the request body is a part of a GraphQL request in other letters"
	messageMediaType   = "the body of a GraphQL request has a JSON media type"
	messageCharset     = "the body of a GraphQL request is UTF-8, and its media type names another charset"
	messageCoding      = "the body of a GraphQL request has no content coding, and this one names one"
	messageBody        = "a GET has its GraphQL request in the query string, and this one has a body too"
	messageMethod      = "a GraphQL request is a GET or a POST"
	messageTwoPlaces   = "the query string of a POST names a part of the GraphQL request that its body holds"
	messageTwice       = "a parameter of the query string stands there twice"
	messageChangedPart = "a part of the GraphQL request in the query string is not the one that was read"
)

// Read returns the GraphQL request that an HTTP request with the header section
// h carries: in the query string of a GET, or in the body of a POST whose
// Content-Type is JSON (docs/architecture/07-multi-protocol.md "Reading a
// request").
//
// Whatever it takes beside the body is reserved in m first, until Request.Free
// gives it back; a nil m reserves nothing. Its error is an *Error, or that of m as
// it is, and nothing stays reserved with one.
//
// A request stands in one place and reads one way. Whatever another reader
// may take for a part of it is refused, since the operation that runs there
// would not be the one that was checked: a parameter in the query string of a
// POST, the body of a GET, a second spelling of a name.
func Read(method string, h http.Header, rawQuery string, body []byte, m Memory) (*Request, error) {
	switch method {
	case http.MethodGet:
		if err := CheckGet(body); err != nil {
			return nil, err
		}
		return DecodeQuery(rawQuery, m)
	case http.MethodPost:
		if err := CheckPost(h, rawQuery); err != nil {
			return nil, err
		}
		return DecodeBody(body, m)
	default:
		return nil, refuse(messageMethod)
	}
}

// CheckGet refuses a GET that has a body, or the beginning of one, where another
// reader could find another request than its query string holds. Its error is an
// *Error.
func CheckGet(body []byte) error {
	if len(body) > 0 {
		return refuse(messageBody)
	}
	return nil
}

// CheckPost refuses a POST for what it says beside its body, where another
// reader could find another request than the body holds: a media type that is
// not JSON in UTF-8, a content coding, and a query string that names a part of
// the request. Its error is an *Error.
func CheckPost(h http.Header, rawQuery string) error {
	lines := h["Content-Type"]
	if len(lines) != 1 || !jsonval.IsJSONMediaType(lines[0]) {
		return refuse(messageMediaType)
	}
	if httpfield.NamesOtherCharset(lines[0]) {
		return refuse(messageCharset)
	}
	if httpfield.NamesCoding(h["Content-Encoding"]) {
		return refuse(messageCoding)
	}
	return parameters(rawQuery, func(string, httpfield.QueryText) error { return refuse(messageTwoPlaces) })
}

// DecodeBody returns the GraphQL request that a JSON request body holds. The
// Request keeps parts of body, which must not change. Its memory and its errors
// are those of Read: CodeNotJSON for a body that is not strict JSON, CodeRefused
// for one that is no request.
func DecodeBody(body []byte, m Memory) (*Request, error) {
	v, err := view(body, true, m)
	if err != nil {
		return nil, err
	}
	return &v.request, nil
}

// bodyView is what a request body says, or as much of it as the beginning of
// one shows.
type bodyView struct {
	request Request
	// cut is set for the beginning of a body that ends within the request,
	// so what is not there may follow.
	cut bool
	// query, name and extensions are set for the members that were read to
	// their end, null ones too.
	query      bool
	name       bool
	extensions bool
	// open is the beginning of a document that goes on beyond the text, if
	// opened is set.
	open   string
	opened bool
}

// view reads a request body, or with complete false the beginning of one, with the
// memory of m. Its error is an *Error, given for a beginning only when every body
// that begins so is refused, or that of m.
func view(data []byte, complete bool, m Memory) (_ *bodyView, err error) {
	if !complete {
		data = wholeRunes(data)
	}
	v := &bodyView{request: Request{mem: account{memory: m}}}
	defer func() {
		if err != nil {
			v.request.Free()
		}
	}()
	s := jsonval.NewScanner(data, jsonval.ScanOptions{Budget: &v.request.mem})
	// The first member that is no part of a request; a body that is not
	// strict JSON to its end is refused as that first.
	var wrong *Error
	// query is where the document ends that data ends within, behind the name of
	// its member.
	query := -1
	err = func() error {
		t, err := s.Next()
		if err != nil {
			return err
		}
		if t.Kind != jsonval.KindObjectStart {
			wrong = refuse(messageNoObject)
			if t.Kind == jsonval.KindArrayStart {
				wrong = refuse(messageBatch)
			}
			if err := skipValue(s, t); err != nil {
				return err
			}
			return afterEnd(s)
		}
		for {
			t, err := s.Next()
			if err != nil {
				return err
			}
			if t.Kind == jsonval.KindObjectEnd {
				return afterEnd(s)
			}
			name, other := partNamed(data[t.Offset+1 : t.End-1])
			err = v.request.member(s, data, name, other)
			var e *Error
			switch {
			case errors.As(err, &e):
				if wrong == nil {
					wrong = e
				}
			case err != nil:
				if name == memberQuery {
					query = t.End
				}
				return err
			default:
				v.query = v.query || name == memberQuery
				v.name = v.name || name == memberOperationName
				v.extensions = v.extensions || name == memberExtensions
			}
		}
	}()
	// The names that the scanner has in mind go back.
	s.Reset(nil, jsonval.ScanOptions{})
	if err != nil {
		var e *jsonval.Error
		if !errors.As(err, &e) {
			// The memory has no more.
			return nil, err
		}
		if complete || e.Kind != jsonval.ErrSyntax || e.Offset < len(data) { //nolint:errorlint // the Kind itself: an error for invalid UTF-8 wraps ErrSyntax too.
			return nil, notStrict(e)
		}
		v.cut = true
	}
	if wrong != nil {
		return nil, wrong
	}
	if v.cut && query >= 0 {
		if v.open, v.opened, err = v.request.openString(data[query:]); err != nil {
			return nil, err
		}
	}
	return v, nil
}

// afterEnd returns nil when nothing but space follows the value s has read.
func afterEnd(s *jsonval.Scanner) error {
	if _, err := s.Next(); !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

// partNamed returns the name of the part of a GraphQL request that a member is
// whose name is raw between its quotes, or the empty string. other says that it is
// one in other letters, which nobody may take for the part.
func partNamed(raw []byte) (name string, other bool) {
	for _, part := range parts() {
		if jsonval.TextIs(raw, part) {
			return part, false
		}
	}
	// A character of the name of a part, in whatever letter, takes no more bytes
	// than an escape has.
	const longest = len(memberOperationName) * len(`\u0000`)
	if len(raw) > longest {
		return "", false
	}
	var text [longest]byte
	return "", partCalled(string(jsonval.AppendUnescaped(text[:0], raw))) != ""
}

// member reads the value of a member into r, the part called name or, for an empty
// name, none. Its error is an *Error, after which s is past the value, or that of
// the scanner or of the memory. A member no request has is skipped, unless its name
// is that of a part in other letters: there are JSON readers that take the one for
// the other.
func (r *Request) member(s *jsonval.Scanner, data []byte, name string, other bool) error {
	t, err := s.Next()
	if err != nil {
		return err
	}
	switch name {
	case memberQuery, memberOperationName:
		into, message := &r.Query, messageQuery
		if name == memberOperationName {
			into, message = &r.OperationName, messageName
		}
		switch t.Kind {
		case jsonval.KindString:
			*into, err = r.text(data[t.Offset+1 : t.End-1])
			return err
		case jsonval.KindNull:
			return nil
		default:
			return wrongValue(s, t, message)
		}
	case memberVariables:
		if t.Kind != jsonval.KindObjectStart && t.Kind != jsonval.KindNull {
			return wrongValue(s, t, "variables is no JSON object")
		}
		if err := skipValue(s, t); err != nil {
			return err
		}
		if t.Kind == jsonval.KindObjectStart {
			r.Variables = data[t.Offset:s.Offset()]
		}
		return nil
	case memberExtensions:
		switch t.Kind {
		case jsonval.KindNull:
			return nil
		case jsonval.KindObjectStart:
		default:
			return wrongValue(s, t, messageExtensions)
		}
		var wrong error
		for {
			n, err := s.Next()
			if err != nil {
				return err
			}
			if n.Kind == jsonval.KindObjectEnd {
				break
			}
			isHash := jsonval.TextIs(data[n.Offset+1:n.End-1], memberPersisted)
			v, err := s.Next()
			if err != nil {
				return err
			}
			if !isHash {
				err = skipValue(s, v)
			} else if r.Hash, err = persistedHash(s, data, v); refusedBy(err) {
				wrong, err = err, nil
			}
			if err != nil {
				return err
			}
		}
		r.Extensions = data[t.Offset:s.Offset()]
		return wrong
	default:
		if other {
			return wrongValue(s, t, messageMemberCase)
		}
		return skipValue(s, t)
	}
}

// text returns the string that raw writes between its quotes.
func (r *Request) text(raw []byte) (string, error) {
	if err := r.mem.Reserve(jsonval.StringSize(int64(jsonval.UnescapedLen(raw)))); err != nil {
		return "", err
	}
	return jsonval.Unescaped(raw), nil
}

// persistedHash reads the value of extensions.persistedQuery in data, whose first
// token is t: null, or an object with the version 1 of the protocol and the
// hash of the document. A refusal leaves s past the value.
func persistedHash(s *jsonval.Scanner, data []byte, t jsonval.Token) (string, error) {
	switch t.Kind {
	case jsonval.KindNull:
		return "", nil
	case jsonval.KindObjectStart:
	default:
		return "", wrongValue(s, t, messagePersisted)
	}
	hash, version := "", false
	for {
		n, err := s.Next()
		if err != nil {
			return "", err
		}
		if n.Kind == jsonval.KindObjectEnd {
			break
		}
		name := data[n.Offset+1 : n.End-1]
		v, err := s.Next()
		if err != nil {
			return "", err
		}
		text := data[v.Offset:v.End]
		switch {
		case jsonval.TextIs(name, "version"):
			version = string(text) == "1"
		case jsonval.TextIs(name, "sha256Hash") && v.Kind == jsonval.KindString:
			// A hash is no longer than this, however it is written.
			if len(text) <= len(`""`)+hashLen*len(`\u0000`) {
				hash = jsonval.Unescaped(text[1 : len(text)-1])
			}
		default:
		}
		if err := skipValue(s, v); err != nil {
			return "", err
		}
	}
	if !version || !IsHash(hash) {
		return "", refuse(messagePersisted)
	}
	return hash, nil
}

// refusedBy reports whether err is an *Error, one that says what is wrong
// with a request and not that its text ended.
func refusedBy(err error) bool {
	var e *Error
	return errors.As(err, &e)
}

// wrongValue skips the value that starts with t and refuses it.
func wrongValue(s *jsonval.Scanner, t jsonval.Token, message string) error {
	if err := skipValue(s, t); err != nil {
		return err
	}
	return refuse(message)
}

// skipValue reads the rest of the value whose first token is t.
func skipValue(s *jsonval.Scanner, t jsonval.Token) error {
	if t.Kind != jsonval.KindObjectStart && t.Kind != jsonval.KindArrayStart {
		return nil
	}
	for depth := s.Depth() - 1; s.Depth() > depth; {
		if _, err := s.Next(); err != nil {
			return err
		}
	}
	return nil
}

// notStrict returns the refusal of a body that the scanner does not read. Its
// message holds the scanner's reason, which is fixed text.
func notStrict(e *jsonval.Error) *Error {
	return &Error{Code: CodeNotJSON, Message: messageNotStrict + ": " + e.Msg}
}

// DecodeQuery returns the GraphQL request that the query string of a GET
// holds in the parameters query, operationName, variables and extensions, the
// last two as JSON texts. An empty parameter is one that is not there, and
// one the request has twice is refused. Its memory and its errors are those of
// Read. The Request may keep rawQuery.
func DecodeQuery(rawQuery string, m Memory) (*Request, error) {
	r := &Request{get: true, mem: account{memory: m}}
	seen := map[string]bool{}
	if err := parameters(rawQuery, func(name string, value httpfield.QueryText) (err error) {
		if seen[name] {
			return refuse(messageTwice)
		}
		seen[name] = true
		r.named = r.named || value.Len() > 0
		switch name {
		case memberQuery:
			r.Query, err = r.value(value)
		case memberOperationName:
			r.OperationName, err = r.value(value)
		default:
			err = r.parameter(name, value)
		}
		return err
	}); err != nil {
		r.Free()
		return nil, err
	}
	return r, nil
}

// value returns what the value of a parameter stands for: the value as it is, or a copy.
func (r *Request) value(of httpfield.QueryText) (string, error) {
	if !of.Plain() {
		if err := r.mem.Reserve(jsonval.StringSize(int64(of.Len()))); err != nil {
			return "", err
		}
	}
	return of.Text(), nil
}

// parameter reads the value of the parameter variables or extensions, a JSON text. An
// empty one is not there.
func (r *Request) parameter(name string, value httpfield.QueryText) error {
	n := value.Len()
	if n == 0 {
		return nil
	}
	if err := r.mem.Reserve(jsonval.AllocSize(int64(n), false)); err != nil {
		return err
	}
	text := value.Append(make([]byte, 0, n))
	s := jsonval.NewScanner(text, jsonval.ScanOptions{Budget: &r.mem})
	err := r.member(s, text, name, false)
	if err == nil {
		err = afterEnd(s)
	}
	s.Reset(nil, jsonval.ScanOptions{})
	var e *jsonval.Error
	if errors.As(err, &e) {
		return refuse("the parameter " + name + " is not strict JSON")
	}
	return err
}

// parameters calls f for each parameter of a query string that names a part
// of a GraphQL request, with its value, until f fails.
//
// Whatever its name, it refuses what another reader may find a part of the
// request in: what pairs refuses, and a name whose first word is that of a
// part in any letters while the name is not the part's own. Some readers drop
// the case of letters, others the spaces and control characters around a name,
// and name[x] and name.x are a value within name to many.
func parameters(rawQuery string, f func(name string, value httpfield.QueryText) error) error {
	return pairs(rawQuery, func(_ string, name, value httpfield.QueryText) error {
		switch part, own := partIn(name); {
		case part == "":
			return nil
		case !own:
			return refuse(messageSpelling)
		default:
			return f(part, value)
		}
	})
}

// pairs calls f for each parameter of a query string, as it stands there, with its name
// and its value, until f fails. It refuses a semicolon that is not escaped, where some
// readers begin the next parameter, and a parameter that does not decode to UTF-8. It
// copies nothing, however long the query string is.
func pairs(rawQuery string, f func(pair string, name, value httpfield.QueryText) error) error {
	if strings.Contains(rawQuery, ";") {
		return refuse(messageSemicolon)
	}
	for rawQuery != "" {
		var p string
		p, rawQuery, _ = strings.Cut(rawQuery, "&")
		if p == "" {
			continue
		}
		k, v, _ := strings.Cut(p, "=")
		name, value := httpfield.QueryText(k), httpfield.QueryText(v)
		if !name.Valid() || !value.Valid() {
			return refuse(messageQueryString)
		}
		if err := f(p, name, value); err != nil {
			return err
		}
	}
	return nil
}

// AddedQuery returns the query string that goes to an Upstream beside a GraphQL
// request (docs/architecture/07-multi-protocol.md "Reading a document"): the
// parameters of written, the ones that Policies wrote, each as it stands there.
// What only the client sent stays behind. A service may know another name for an
// operation than the parts of a request have, and would run one that nobody
// checked.
//
// rawQuery is the query string as the Policies left it, and read the one that
// the request was read from. Policies change a request in the form that they read
// it in, so one with another part in its query string than it was read with is
// refused: it would go on without the change.
//
// Where all of written goes on, the result is written itself. Else its memory, held
// bytes, is reserved in m first; a nil m reserves nothing. Its error is an *Error, or
// that of m as it is.
func AddedQuery(rawQuery, read, written string, m Memory) (added string, held int64, err error) {
	if rawQuery != read {
		if err := sameParts(rawQuery, read); err != nil {
			return "", 0, err
		}
	}
	// goes calls f for each parameter that goes on.
	goes := func(f func(pair string)) error {
		return pairs(written, func(pair string, name, _ httpfield.QueryText) error {
			switch part, own := partIn(name); {
			case part == "":
				f(pair)
			case !own:
				return refuse(messageSpelling)
			default:
			}
			return nil
		})
	}
	size := 0
	if err := goes(func(pair string) { size += len(pair) + len("&") }); err != nil {
		return "", 0, err
	}
	switch size -= len("&"); {
	case size <= 0:
		return "", 0, nil
	case size == len(written):
		return written, 0, nil
	case m != nil:
		held = jsonval.StringSize(int64(size))
		if err := m.Reserve(held); err != nil {
			return "", 0, err
		}
	default:
	}
	var text strings.Builder
	text.Grow(size)
	err = goes(func(pair string) {
		if text.Len() > 0 {
			text.WriteByte('&')
		}
		text.WriteString(pair)
	})
	return text.String(), held, err
}

// sameParts refuses the query string rawQuery unless it has the parts of a GraphQL
// request that read has, each with the same value.
func sameParts(rawQuery, read string) error {
	was, err := partsOf(read)
	if err != nil {
		return err
	}
	is, err := partsOf(rawQuery)
	if err != nil {
		return err
	}
	for i := range was {
		if was[i].there != is[i].there || !was[i].value.Same(is[i].value) {
			return refuse(messageChangedPart)
		}
	}
	return nil
}

// partValue is the value of a part of a GraphQL request in a query string that has it.
type partValue struct {
	there bool
	value httpfield.QueryText
}

// partsOf returns the parts of a GraphQL request that a query string has, in the order
// of parts.
func partsOf(rawQuery string) (found [partCount]partValue, err error) {
	err = parameters(rawQuery, func(name string, value httpfield.QueryText) error {
		for i, part := range parts() {
			if part != name {
				continue
			}
			if found[i].there {
				return refuse(messageTwice)
			}
			found[i] = partValue{there: true, value: value}
		}
		return nil
	})
	return found, err
}

// partCount is how many parts a GraphQL request has.
const partCount = 4

// parts returns the names of the parts of a GraphQL request.
func parts() [partCount]string {
	return [...]string{memberQuery, memberOperationName, memberVariables, memberExtensions}
}

// partCalled returns the name of the part of a GraphQL request that name is
// but for the case of its letters, or the empty string.
func partCalled(name string) string {
	for _, part := range parts() {
		if strings.EqualFold(name, part) {
			return part
		}
	}
	return ""
}

// partIn returns the name of the part of a GraphQL request that the first word of a
// parameter's name is but for the case of its letters, or the empty string, and whether
// the name is the part's own. A word is a run of letters, digits, "_" and "-".
func partIn(name httpfield.QueryText) (part string, own bool) {
	for _, part := range parts() {
		if string(name) == part {
			return part, true
		}
	}
	// A word with more characters than the longest name of a part is none.
	var word [len(memberOperationName) * utf8.UTFMax]byte
	size, length := 0, 0
	for rest := name; rest != ""; {
		var r rune
		r, rest = rest.Cut()
		if r != '_' && r != '-' && !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			if length > 0 {
				break
			}
			continue
		}
		if length++; length > len(memberOperationName) {
			return "", false
		}
		size += utf8.EncodeRune(word[size:], r)
	}
	if part = partCalled(string(word[:size])); part == "" {
		return "", false
	}
	return part, name.Same(httpfield.QueryText(part))
}
