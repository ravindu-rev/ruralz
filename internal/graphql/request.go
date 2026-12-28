// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"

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
	// get is set for the request of a GET, which runs no mutation.
	get bool
	// found is set once a document was found by its hash: it is not the
	// client's to register.
	found bool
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
)

// Read returns the GraphQL request that an HTTP request carries: in the query
// string of a GET, or in the body of a POST whose Content-Type is JSON. Its
// error is an *Error (docs/architecture/07-multi-protocol.md "Reading a
// request").
//
// A request stands in one place and reads one way. Whatever another reader
// may take for a part of it is refused, since the operation that runs there
// would not be the one that was checked: a parameter in the query string of a
// POST, the body of a GET, a second spelling of a name.
func Read(method, contentType, rawQuery string, body []byte) (*Request, error) {
	switch method {
	case http.MethodGet:
		if len(body) > 0 {
			return nil, refuse("a GET has its GraphQL request in the query string, and this one has a body too")
		}
		return DecodeQuery(rawQuery)
	case http.MethodPost:
	default:
		return nil, refuse("a GraphQL request is a GET or a POST")
	}
	if !jsonval.IsJSONMediaType(contentType) {
		return nil, refuse("the body of a GraphQL request has a JSON media type")
	}
	named := false
	if err := parameters(rawQuery, func(string, string) error { named = true; return nil }); err != nil {
		return nil, err
	}
	if named {
		return nil, refuse("the query string of a POST names a part of the GraphQL request that its body holds")
	}
	return DecodeBody(body)
}

// DecodeBody returns the GraphQL request that a JSON request body holds. The
// Request keeps parts of body, which must not change. Its error is an *Error:
// CodeNotJSON for a body that is not strict JSON, CodeRefused for one that is
// no request.
func DecodeBody(body []byte) (*Request, error) {
	v, err := view(body, true)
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

// view reads a request body, or with complete false the beginning of one. Its
// error is an *Error, given for a beginning only when every body that begins
// so is refused.
func view(data []byte, complete bool) (*bodyView, error) {
	if !complete {
		data = wholeRunes(data)
	}
	v := &bodyView{}
	s := jsonval.NewScanner(data, jsonval.ScanOptions{})
	// The first member that is no part of a request; a body that is not
	// strict JSON to its end is refused as that first.
	var wrong *Error
	err := func() error {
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
			name := s.Text(t)
			err = v.request.member(s, data, name)
			var e *Error
			switch {
			case errors.As(err, &e):
				if wrong == nil {
					wrong = e
				}
			case err != nil:
				if name == memberQuery {
					v.open, v.opened = openString(data[t.End:])
				}
				return err
			default:
				v.query = v.query || name == memberQuery
				v.name = v.name || name == memberOperationName
				v.extensions = v.extensions || name == memberExtensions
			}
		}
	}()
	if err != nil {
		var e *jsonval.Error
		if complete || !errors.As(err, &e) || e.Kind != jsonval.ErrSyntax || e.Offset < len(data) { //nolint:errorlint // the Kind itself: an error for invalid UTF-8 wraps ErrSyntax too.
			return nil, notStrict(err)
		}
		v.cut = true
	}
	if wrong != nil {
		return nil, wrong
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

// member reads the value of the member called name into r. Its error is an
// *Error, after which s is past the value, or the scanner's own. A member no
// request has is skipped, unless its name is that of a part in other letters:
// there are JSON readers that take the one for the other.
func (r *Request) member(s *jsonval.Scanner, data []byte, name string) error {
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
			*into = s.Text(t)
			return nil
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
			isHash := s.Text(n) == memberPersisted
			v, err := s.Next()
			if err != nil {
				return err
			}
			if !isHash {
				err = skipValue(s, v)
			} else if r.Hash, err = persistedHash(s, v); refusedBy(err) {
				wrong, err = err, nil
			}
			if err != nil {
				return err
			}
		}
		r.Extensions = data[t.Offset:s.Offset()]
		return wrong
	default:
		if partCalled(name) != "" {
			return wrongValue(s, t, messageMemberCase)
		}
		return skipValue(s, t)
	}
}

// persistedHash reads the value of extensions.persistedQuery, whose first
// token is t: null, or an object with the version 1 of the protocol and the
// hash of the document. A refusal leaves s past the value.
func persistedHash(s *jsonval.Scanner, t jsonval.Token) (string, error) {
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
		name := s.Text(n)
		v, err := s.Next()
		if err != nil {
			return "", err
		}
		switch {
		case name == "version":
			version = v.Kind == jsonval.KindNumber && s.Text(v) == "1"
		case name == "sha256Hash" && v.Kind == jsonval.KindString:
			hash = s.Text(v)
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
func notStrict(err error) *Error {
	message := messageNotStrict
	var e *jsonval.Error
	if errors.As(err, &e) {
		message += ": " + e.Msg
	}
	return &Error{Code: CodeNotJSON, Message: message}
}

// DecodeQuery returns the GraphQL request that the query string of a GET
// holds in the parameters query, operationName, variables and extensions, the
// last two as JSON texts. An empty parameter is one that is not there, and
// one the request has twice is refused. Its error is an *Error.
func DecodeQuery(rawQuery string) (*Request, error) {
	r := &Request{get: true}
	seen := map[string]bool{}
	err := parameters(rawQuery, func(name, value string) error {
		if seen[name] {
			return refuse("a parameter of the query string stands there twice")
		}
		seen[name] = true
		switch name {
		case memberQuery:
			r.Query = value
		case memberOperationName:
			r.OperationName = value
		default:
			if value == "" {
				return nil
			}
			return r.parameter(name, []byte(value))
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return r, nil
}

// parameter reads the JSON text of the parameter variables or extensions.
func (r *Request) parameter(name string, text []byte) error {
	s := jsonval.NewScanner(text, jsonval.ScanOptions{})
	err := r.member(s, text, name)
	if err == nil {
		err = afterEnd(s)
	}
	if err == nil || refusedBy(err) {
		return err
	}
	return refuse("the parameter " + name + " is not strict JSON")
}

// parameters calls f for each parameter of a query string that names a part
// of a GraphQL request, its value decoded, until f fails.
//
// Whatever its name, it refuses what another reader may find a part of the
// request in. Those are a semicolon that is not escaped, where some readers
// begin the next parameter, a parameter that does not decode to UTF-8, and a
// name whose first word is that of a part in any letters while the name is
// not the part's own: some readers drop the case of letters, others the spaces
// and control characters around a name, and name[x] and name.x are a value
// within name to many.
func parameters(rawQuery string, f func(name, value string) error) error {
	if strings.Contains(rawQuery, ";") {
		return refuse(messageSemicolon)
	}
	for rawQuery != "" {
		var p string
		p, rawQuery, _ = strings.Cut(rawQuery, "&")
		k, v, _ := strings.Cut(p, "=")
		name, err := url.QueryUnescape(k)
		if err != nil || !utf8.ValidString(name) {
			return refuse(messageQueryString)
		}
		value, err := url.QueryUnescape(v)
		if err != nil || !utf8.ValidString(value) {
			return refuse(messageQueryString)
		}
		part := partCalled(firstWord(name))
		if part == "" {
			continue
		}
		if name != part {
			return refuse(messageSpelling)
		}
		if err := f(name, value); err != nil {
			return err
		}
	}
	return nil
}

// partCalled returns the name of the part of a GraphQL request that name is
// but for the case of its letters, or the empty string.
func partCalled(name string) string {
	for _, part := range [...]string{memberQuery, memberOperationName, memberVariables, memberExtensions} {
		if strings.EqualFold(name, part) {
			return part
		}
	}
	return ""
}

// firstWord returns the first run of letters, digits, "_" and "-" in name.
func firstWord(name string) string {
	other := func(r rune) bool { return r != '_' && r != '-' && !unicode.IsLetter(r) && !unicode.IsDigit(r) }
	name = strings.TrimLeftFunc(name, other)
	if end := strings.IndexFunc(name, other); end >= 0 {
		name = name[:end]
	}
	return name
}
