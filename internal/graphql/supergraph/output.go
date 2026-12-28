// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package supergraph

import (
	"github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// output is a text while it is written for a request. Each piece is taken
// from the budget of the request before it is written. After a piece that the
// budget does not have, err says so and nothing more is written, so whoever
// writes looks at err only where there is much left to do.
type output struct {
	budget *graphql.Budget
	buf    []byte
	err    error
}

// fail ends the text with err, unless err is nil or the text ended before.
func (o *output) fail(err error) {
	if o.err == nil {
		o.err = err
	}
}

// take takes n bytes from the budget and reports whether they can be written.
func (o *output) take(n int) bool {
	if o.err == nil {
		o.err = o.budget.Take(int64(n))
	}
	return o.err == nil
}

// text writes s.
func (o *output) text(s string) {
	if o.take(len(s)) {
		o.buf = append(o.buf, s...)
	}
}

// bytes writes b, which may be a part of the text itself.
func (o *output) bytes(b []byte) {
	if o.take(len(b)) {
		o.buf = append(o.buf, b...)
	}
}

// str writes s as a JSON string. Its escapes are counted once they are
// written: they are no longer than what the document or the schema that s
// comes from took for them, but for the line ends of a block string, which
// were half as long there.
func (o *output) str(s string) {
	if !o.take(len(s) + 2) {
		return
	}
	buf, err := jsonval.AppendString(o.buf, s)
	if err != nil {
		o.err = err
		return
	}
	if o.take(len(buf) - len(o.buf) - len(s) - 2) {
		o.buf = buf
	}
}

// values are the JSON texts of the variables of a request, one after the
// other in one buffer. Each value is written once and read where it lies:
// first the variables that the client declares, then those that stand for the
// arguments of the prepared operation.
type values struct {
	out   output
	named map[string]span
	// begun is the name of the value that is written, and from its start.
	begun string
	from  int
}

// span is where in the buffer a value is.
type span struct{ start, end int }

// newValues returns the values of a request without any.
func newValues(b *graphql.Budget) *values {
	return &values{out: output{budget: b}, named: map[string]span{}}
}

// open begins the value called name. The caller writes it to out and calls
// close.
func (vs *values) open(name string) { vs.begun, vs.from = name, len(vs.out.buf) }

// close ends the value that open began.
func (vs *values) close() { vs.named[vs.begun] = span{vs.from, len(vs.out.buf)} }

// get returns the JSON text of the value called name, and whether there is
// one. Nobody may write to it.
func (vs *values) get(name string) ([]byte, bool) {
	at, ok := vs.named[name]
	if !ok {
		return nil, false
	}
	return vs.out.buf[at.start:at.end:at.end], true
}
