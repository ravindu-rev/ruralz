// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/problem"
)

// The codes of the JSON-RPC errors the server gives, those of JSON-RPC and the
// two that MCP adds.
const (
	rpcParse              = -32700
	rpcInvalidRequest     = -32600
	rpcMethodNotFound     = -32601
	rpcInvalidParams      = -32602
	rpcHeaderMismatch     = -32020
	rpcUnsupportedVersion = -32022
)

// answer builds the answer to one message.
type answer struct {
	f *Filter
	x filter.Exchange
	// id is the JSON text of the request's id; nil while there is none to repeat.
	id []byte
	// stateless is set for a message of the stateless version, whose results
	// say more.
	stateless bool
	seen
}

// piece is a part of the JSON text of an answer: text as it is, or, when quoted
// is set, bytes of valid UTF-8 inside a string.
type piece struct {
	text   []byte
	quoted bool
}

// raw returns the piece of the JSON text s.
func raw(s string) piece { return piece{text: []byte(s)} }

// send returns the response with status whose body is the JSON text of ps. The
// body is reserved until the request ends, since the client takes it after the
// Filter returns.
func (a *answer) send(status int, code string, ps []piece) filter.Result {
	n := 0
	for _, p := range ps {
		n += p.size()
	}
	if err := a.x.Reserve(jsonval.AllocSize(int64(n), false)); err != nil {
		return filter.Undecided(CodeUndecided, fmt.Errorf("ai.mcp: answer: %w", err))
	}
	body := make([]byte, 0, n)
	for _, p := range ps {
		body = p.append(body)
	}
	return filter.Reply(&filter.Response{
		Status: status, Code: code, Body: body,
		Header: http.Header{"Content-Type": {"application/json"}, "Cache-Control": {"no-store"}},
	})
}

// result returns the result of the request whose members are ps, JSON text
// without the braces.
func (a *answer) result(ps ...piece) filter.Result {
	out := make([]piece, 0, len(ps)+6)
	out = append(out, raw(`{"jsonrpc":"2.0","id":`), piece{text: a.id}, raw(`,"result":{`))
	if a.stateless {
		out = append(out, raw(`"resultType":"complete",`))
	}
	out = append(out, ps...)
	if a.stateless {
		out = append(out, raw(`,"_meta":{"`+metaServerInfo+`":`), piece{text: a.f.info}, raw(`}`))
	}
	return a.send(http.StatusOK, "", append(out, raw(`}}`)))
}

// refuse returns the JSON-RPC error rpc with the text message, which never holds
// content of the request, in a response with status. data are further members of
// error.data, JSON text that ends in a comma.
func (a *answer) refuse(status, rpc int, message string, data ...piece) filter.Result {
	a.rpc = rpc
	out := make([]piece, 0, len(data)+6)
	out = append(out, raw(`{"jsonrpc":"2.0"`))
	if a.id != nil {
		out = append(out, raw(`,"id":`), piece{text: a.id})
	}
	out = append(out, raw(`,"error":{"code":`+strconv.Itoa(rpc)+`,"message":"`), piece{text: []byte(message), quoted: true}, raw(`","data":{`))
	out = append(out, data...)
	return a.send(status, CodeRefused, append(out, raw(`"code":"`+CodeRefused+`"}}}`)))
}

// content returns the result of a tool call: one text part that holds the pieces
// text, then structured, the JSON text of structuredContent, unless it is nil.
func (a *answer) content(isError bool, structured []byte, text ...[]byte) filter.Result {
	a.failed = isError
	ps := make([]piece, 0, len(text)+4)
	ps = append(ps, raw(`"content":[{"type":"text","text":"`))
	for _, t := range text {
		ps = append(ps, piece{text: t, quoted: true})
	}
	ps = append(ps, raw(`"}]`))
	if structured != nil {
		ps = append(ps, raw(`,"structuredContent":`), piece{text: structured})
	}
	return a.result(append(ps, raw(`,"isError":`+strconv.FormatBool(isError)))...)
}

// failure returns the result of a tool call that failed before it became a
// request, with the text that lets the model correct it.
func (a *answer) failure(text string) filter.Result { return a.content(true, nil, []byte(text)) }

// status returns the result of a tool call whose request was answered with
// status, which is no success, and body. after is what retryAfter found in the
// header of the answer, "" for nothing.
func (a *answer) status(status int, after string, body []byte) filter.Result {
	line := "HTTP " + strconv.Itoa(status)
	if text := http.StatusText(status); text != "" {
		line += " " + text
	}
	if after != "" {
		line += "\n" + headerRetryAfter + ": " + after
	}
	return a.content(true, nil, []byte(line+"\n\n"), body)
}

// headerRetryAfter names the field that says when to ask again.
const headerRetryAfter = "Retry-After"

// retryAfter returns the time that a 429 or a 503 with the header h names in
// Retry-After (RFC 9110 section 10.2.3), a number of seconds or a date, written
// anew, so that nothing else of the field gets into a result. It is "" for any
// other status and for a field that holds neither.
func retryAfter(status int, h http.Header) string {
	if status != http.StatusTooManyRequests && status != http.StatusServiceUnavailable {
		return ""
	}
	v := strings.Trim(h.Get(headerRetryAfter), " \t")
	if seconds, err := strconv.ParseUint(v, 10, 64); err == nil {
		return strconv.FormatUint(seconds, 10)
	}
	if at, err := http.ParseTime(v); err == nil {
		return at.UTC().Format(http.TimeFormat)
	}
	return ""
}

// unusable returns the result of a tool call whose response the server cannot
// give the client, for the reason detail: a 502 with a problem document in the
// place of the body.
func (a *answer) unusable(code, detail string) filter.Result {
	const status = http.StatusBadGateway
	return a.status(status, "", problem.Append(nil, problem.Problem{
		Title: problem.Title(code, status), Status: status, Code: code, RequestID: a.x.RequestID(), Detail: detail,
	}))
}

// size returns how many bytes p takes.
func (p piece) size() int {
	n := len(p.text)
	if p.quoted {
		for _, c := range p.text {
			n += escapes(c)
		}
	}
	return n
}

// append appends p to dst.
func (p piece) append(dst []byte) []byte {
	if !p.quoted {
		return append(dst, p.text...)
	}
	const hex = "0123456789abcdef"
	start := 0
	for i, c := range p.text {
		if escapes(c) == 0 {
			continue
		}
		dst = append(dst, p.text[start:i]...)
		start = i + 1
		switch c {
		case '"', '\\':
			dst = append(dst, '\\', c)
		case '\b':
			dst = append(dst, '\\', 'b')
		case '\t':
			dst = append(dst, '\\', 't')
		case '\n':
			dst = append(dst, '\\', 'n')
		case '\f':
			dst = append(dst, '\\', 'f')
		case '\r':
			dst = append(dst, '\\', 'r')
		default:
			dst = append(dst, '\\', 'u', '0', '0', hex[c>>4], hex[c&0xf])
		}
	}
	return append(dst, p.text[start:]...)
}

// escapes returns how many bytes the JSON escape of c adds to it, 0 for a byte
// that a JSON string holds as it is.
func escapes(c byte) int {
	switch {
	case c == '"', c == '\\', c == '\b', c == '\t', c == '\n', c == '\f', c == '\r':
		return 1
	case c < ' ':
		return maxEscape - 1
	default:
		return 0
	}
}

// quote returns s as a JSON string.
func quote(s string) ([]byte, error) { return jsonval.AppendString(nil, s) }

// object returns the JSON text of members, each a name and its JSON text, without
// the braces; a member without text is left out.
func object(members ...[2]string) []byte {
	members = slices.DeleteFunc(members, func(m [2]string) bool { return m[1] == "" })
	var b []byte
	for i, m := range members {
		if i > 0 {
			b = append(b, ',')
		}
		b = append(append(append(append(b, '"'), m[0]...), `":`...), m[1]...)
	}
	return b
}
