// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"bytes"
	"context"
	"unicode/utf8"

	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// PrefixBytes is how much of a request body match.graphql reads (target)
// (docs/architecture/07-multi-protocol.md "Route selection by operation").
const PrefixBytes = 64 << 10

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
// DecodeBody or Request.Operation for a request that no Route can run.
//
// An answer for the beginning of a body is the answer for each body that
// begins so and is not refused whole.
func SelectBody(ctx context.Context, prefix []byte, complete bool, needs Needs, docs Documents) (Selector, error) {
	v, err := view(prefix, complete)
	if err != nil {
		return Selector{}, err
	}
	return v.selector(ctx, needs, docs)
}

// SelectQuery returns the Selector of a GET with the given query string, as
// SelectBody does of a whole body.
func SelectQuery(ctx context.Context, rawQuery string, needs Needs, docs Documents) (Selector, error) {
	r, err := DecodeQuery(rawQuery)
	if err != nil {
		return Selector{}, err
	}
	v := bodyView{request: *r}
	return v.selector(ctx, needs, docs)
}

// selector returns the Selector of the request that v shows.
func (v *bodyView) selector(ctx context.Context, needs Needs, docs Documents) (Selector, error) {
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
	d, err := syntax.ParseExecutable(document, MaxTokens)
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
	heads, err := syntax.Heads(v.open)
	if err != nil {
		return Selector{}, syntaxError(v.open, err)
	}
	name := v.request.OperationName
	for _, h := range heads {
		// Without an operationName the operation is the only one. That it is
		// shows for an anonymous one, which stands alone, and for the first
		// one of a request that gives no operationName.
		if name != "" && h.Name == name || name == "" && (h.Name == "" || v.name) {
			return Selector(h), nil
		}
	}
	return Selector{}, beyondPrefix()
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
// value that is no string or did not begin.
func openString(data []byte) (string, bool) {
	const space = " \t\r\n"
	data, ok := bytes.CutPrefix(bytes.TrimLeft(data, space), []byte(":"))
	if !ok {
		return "", false
	}
	data, ok = bytes.CutPrefix(bytes.TrimLeft(data, space), []byte(`"`))
	if !ok {
		return "", false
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
	text := make([]byte, 0, end+2)
	text = append(append(append(text, '"'), data[:end]...), '"')
	s := jsonval.NewScanner(text, jsonval.ScanOptions{})
	t, err := s.Next()
	if err != nil {
		return "", false
	}
	return s.Text(t), true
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
