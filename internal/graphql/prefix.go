// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// PrefixBytes is how much of a request body match.graphql reads (target)
// (docs/architecture/07-multi-protocol.md "Route selection by operation").
const PrefixBytes = 64 << 10

// freeName is how long the name in a Selector may be that takes no memory of a budget
// (target), as no short text of a request does: a budget gives out more than a name has
// at once, and would hold it for each request.
const freeName = 256

// ErrNoOperation is the error of SelectQuery for a GET that carries no operation, such
// as that of a browser that opens a page. It refuses nothing: no match.graphql matches
// the request, and another Route may.
var ErrNoOperation = errors.New("graphql: the query string has no part of a GraphQL request")

// Selector is what match.graphql compares with a request: the type and the
// name of the operation it runs. The name is the operation's own, whether or
// not the request gives it in operationName, and empty for an anonymous
// operation.
type Selector struct {
	Type syntax.OperationType
	Name string
}

// Needs says which members of a Selector the Routes in play compare. The
// others are not looked for, and may be empty in the answer.
type Needs struct {
	Type bool
	Name bool
}

// SelectBody returns the Selector of a POST whose body begins with prefix, or
// is prefix when complete is set. docs finds the document of a request that
// names it by its hash alone, and may be nil. Its error is an *Error:
// CodeBeyondPrefix when what a Route needs may stand after prefix,
// CodeQueryNotFound for a hash that docs does not know, and the refusal of
// DecodeBody or Request.Operation for a request that no Route can run. What
// reading takes is reserved in m, whose error it is too, as it is, and has gone
// back when SelectBody returns; a nil m reserves nothing. Only the memory of a name
// that is longer than 256 bytes stays reserved, for the request that the Selector is
// kept with.
//
// An answer for the beginning of a body is the answer for each body that
// begins so and is not refused whole, which CheckBody says.
func SelectBody(ctx context.Context, prefix []byte, complete bool, needs Needs, docs Documents, m Memory) (Selector, error) {
	v, err := view(prefix, complete, m)
	if err != nil {
		return Selector{}, err
	}
	return v.selector(ctx, needs, docs)
}

// SelectQuery returns the Selector of a GET with the given query string, as
// SelectBody does of a whole body. Its error is ErrNoOperation, whatever the Routes
// need, for a query string that has no part of a GraphQL request.
func SelectQuery(ctx context.Context, rawQuery string, needs Needs, docs Documents, m Memory) (Selector, error) {
	r, err := DecodeQuery(rawQuery, m)
	if err != nil {
		return Selector{}, err
	}
	if !r.named {
		return Selector{}, ErrNoOperation
	}
	v := bodyView{request: *r}
	return v.selector(ctx, needs, docs)
}

// CheckBody refuses the body of a POST that, read whole, is no GraphQL request
// that runs. What passes runs the operation that SelectBody saw, for a service
// that reads it in any way, so it is for a request that goes on as it came to a
// service that Ruralz does not read requests for. Its error is an *Error. A
// document that the request names by its hash alone is for that service to find.
// It takes memory as SelectBody does.
func CheckBody(body []byte, m Memory) error {
	r, err := DecodeBody(body, m)
	if err != nil {
		return err
	}
	defer r.Free()
	return r.runs()
}

// CheckQuery refuses the query string of a GET as CheckBody does the body of a
// POST. What passes runs the operation that SelectQuery saw.
func CheckQuery(rawQuery string, m Memory) error {
	r, err := DecodeQuery(rawQuery, m)
	if err != nil {
		return err
	}
	defer r.Free()
	return r.runs()
}

// runs refuses a request without one operation that runs, but for one that says
// the hash of its document alone.
func (r *Request) runs() error {
	switch {
	case r.Hash != "" && r.Query == "":
		return nil
	case r.Hash != "" && Hash(r.Query) != r.Hash:
		return refuse(messageOtherHash)
	}
	_, err := r.Operation()
	return err
}

// selector returns the Selector of the request that v shows, and gives back what v
// takes, but for the memory of a long name in it.
func (v *bodyView) selector(ctx context.Context, needs Needs, docs Documents) (Selector, error) {
	s, err := v.find(ctx, needs, docs)
	var kept []string
	if err == nil && len(s.Name) > freeName {
		if err = v.request.mem.Reserve(jsonval.StringSize(int64(len(s.Name)))); err == nil {
			kept = append(kept, s.Name)
		}
	}
	if err != nil {
		v.open = ""
		v.request.Free()
		return Selector{}, err
	}
	// The name is a part of the document, which goes.
	s.Name, v.open = strings.Clone(s.Name), ""
	v.request.Free(kept...)
	return s, nil
}

// find returns the Selector of the request that v shows.
func (v *bodyView) find(ctx context.Context, needs Needs, docs Documents) (Selector, error) {
	r := &v.request
	switch {
	case !needs.Type && (!needs.Name || r.OperationName != ""):
		// The operation of a request with an operationName has that name.
		return Selector{Name: r.OperationName}, nil
	case r.Query != "":
		if r.Hash != "" && Hash(r.Query) != r.Hash {
			return Selector{}, refuse(messageOtherHash)
		}
		return v.ofDocument(r.Query)
	case v.opened:
		return v.ofHeads()
	case r.Hash != "":
		err := r.find(ctx, docs)
		switch {
		case err == nil:
			return v.ofDocument(r.Query)
		case !refusedBy(err):
			// The memory has no more.
			return Selector{}, err
		case v.cut && !v.query:
			// The document may follow.
			return Selector{}, beyondPrefix()
		default:
			return Selector{}, err
		}
	case v.cut && (!v.query || !v.extensions):
		return Selector{}, beyondPrefix()
	default:
		return Selector{}, refuse(messageNoDocument)
	}
}

// ofDocument returns the Selector of the operation that runs of a document.
func (v *bodyView) ofDocument(document string) (Selector, error) {
	d, _, err := syntax.ParseWithin(document, MaxTokens, &v.request.mem)
	if err != nil {
		return Selector{}, syntaxError(document, err)
	}
	if v.cut && !v.name && len(d.Operations) > 1 {
		return Selector{}, beyondPrefix()
	}
	def, err := selectOperation(d, v.request.OperationName)
	if err != nil {
		return Selector{}, err
	}
	if v.request.get && def.Type == syntax.Mutation {
		return Selector{}, refusal(document, def.Offset, messageGetMutation)
	}
	return Selector{Type: def.Type, Name: def.Name}, nil
}

// ofHeads returns the Selector of the operation that runs of a document that
// goes on beyond the prefix.
func (v *bodyView) ofHeads() (Selector, error) {
	name := v.request.OperationName
	runs, found := Selector{}, false
	for h, err := range syntax.Heads(v.open) {
		if err != nil {
			return Selector{}, syntaxError(v.open, err)
		}
		// Without an operationName the operation is the only one. That it is
		// shows for an anonymous one, which stands alone, and for the first
		// one of a request that gives no operationName.
		if !found && (name != "" && h.Name == name || name == "" && (h.Name == "" || v.name)) {
			runs, found = Selector(h), true
		}
	}
	if !found {
		return Selector{}, beyondPrefix()
	}
	return runs, nil
}

// beyondPrefix is the refusal of a request whose operation is not known from
// the beginning of its body.
func beyondPrefix() error {
	return &Error{Code: CodeBeyondPrefix, Message: "the operation of the request does not show in the first 64 KiB of its body: send operationName, extensions and query before variables"}
}

// wholeRunes returns data without a last character that its end cuts.
func wholeRunes(data []byte) []byte {
	for n := 1; n < utf8.UTFMax && n <= len(data); n++ {
		last := data[len(data)-n:]
		if !utf8.RuneStart(last[0]) {
			continue
		}
		if !utf8.FullRune(last) {
			return data[:len(data)-n]
		}
		break
	}
	return data
}

// openString returns the text of a string value that data ends within, where
// data begins right after the name of the value's member and is JSON as far
// as it goes. It leaves out an escape that is cut, and reports false for a
// value that is no string or did not begin. Its error is that of the memory.
func (r *Request) openString(data []byte) (string, bool, error) {
	const space = " \t\r\n"
	data, ok := bytes.CutPrefix(bytes.TrimLeft(data, space), []byte(":"))
	if !ok {
		return "", false, nil
	}
	data, ok = bytes.CutPrefix(bytes.TrimLeft(data, space), []byte(`"`))
	if !ok {
		return "", false, nil
	}
	end := 0
	for end < len(data) {
		n := 1
		if data[end] == '\\' {
			if n = escapeLength(data[end:]); n > len(data)-end {
				break
			}
		}
		end += n
	}
	quoted := jsonval.AllocSize(int64(end)+2, false)
	if err := r.mem.Reserve(quoted); err != nil {
		return "", false, err
	}
	defer r.mem.Release(quoted)
	text := append(append(append(make([]byte, 0, end+2), '"'), data[:end]...), '"')
	if _, err := jsonval.NewScanner(text, jsonval.ScanOptions{}).Next(); err != nil {
		return "", false, nil // What is wrong with the value was found before.
	}
	open, err := r.text(data[:end])
	return open, err == nil, err
}

// escapeLength returns the length of the escape sequence that data begins
// with, or one beyond the end of data for a sequence that is cut. A high
// surrogate goes with the low one after it.
func escapeLength(data []byte) int {
	if len(data) < 2 || data[1] != 'u' {
		return 2
	}
	const one, two = len(`\ud83d`), len(`\ud83d\ude00`)
	if len(data) >= one && (data[2] == 'd' || data[2] == 'D') && bytes.IndexByte([]byte("89abAB"), data[3]) >= 0 {
		return two
	}
	return one
}
