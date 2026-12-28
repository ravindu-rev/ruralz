// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package supergraph

import (
	"github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// output is a text while it is written for a request. Each piece counts toward the
// bound of the budget before it is written, and the array that it is written into
// is reserved there before it is made. After a piece that the budget does not have,
// err says so and nothing more is written, so whoever writes looks at err only where
// there is much left to do.
type output struct {
	buf    jsonval.Buffer
	budget *graphql.Budget
}

func newOutput(b *graphql.Budget) output {
	o := output{budget: b}
	o.buf.Reset(b, 0)
	return o
}

// err returns why the text has ended, or nil.
func (o *output) err() error { return o.buf.Err() }

// fail ends the text with err, unless err is nil or the text ended before.
func (o *output) fail(err error) {
	if err != nil {
		o.buf.Fail(err)
	}
}

// written returns the text, which nobody may write to. It is valid until more is
// written.
func (o *output) written() []byte { return o.buf.Bytes() }

// count counts n bytes toward the bound and reports whether they can be written.
func (o *output) count(n int) bool {
	if o.buf.Err() != nil {
		return false
	}
	o.fail(o.budget.Count(int64(n)))
	return o.buf.Err() == nil
}

// text writes s.
func (o *output) text(s string) {
	if o.count(len(s)) {
		o.buf.AppendText(s)
	}
}

// bytes writes b.
func (o *output) bytes(b []byte) {
	if o.count(len(b)) {
		o.buf.Append(b)
	}
}

// str writes s as a JSON string.
func (o *output) str(s string) {
	if n := jsonval.EscapedLen(s) + 2; o.count(n) {
		o.buf.Extend(n, func(dst []byte) ([]byte, error) { return jsonval.AppendString(dst, s) })
	}
}

// quoted writes what str writes for the string that raw is in a JSON text. Without
// escapes that is raw itself.
func (o *output) quoted(raw []byte, escaped bool) {
	if !escaped {
		o.bytes(raw)
		return
	}
	raw = raw[1 : len(raw)-1]
	if n := jsonval.MinimalLen(raw) + 2; o.count(n) {
		o.buf.Extend(n, func(dst []byte) ([]byte, error) {
			return append(jsonval.AppendMinimal(append(dst, '"'), raw), '"'), nil
		})
	}
}

// values are the JSON texts of the variables of a request, one after the
// other in one buffer. Each value is written once and read where it lies:
// first the variables that the client declares, then those that stand for the
// arguments of the prepared operation.
type values struct {
	out output
	// named says where each value is, by its name, in the memory mem.
	named table[string, span]
	mem   *memory
	// begun is the name of the value that is written, and from its start.
	begun string
	from  int
}

// span is where in the buffer a value is.
type span struct{ start, end int }

// newValues returns the values of a request without any.
func newValues(b *graphql.Budget, m *memory) *values { return &values{out: newOutput(b), mem: m} }

// open begins the value called name. The caller writes it to out and calls
// close.
func (vs *values) open(name string) { vs.begun, vs.from = name, len(vs.out.written()) }

// close ends the value that open began.
func (vs *values) close() { vs.named.set(vs.mem, vs.begun, span{vs.from, len(vs.out.written())}) }

// get returns the JSON text of the value called name, and whether there is
// one. Nobody may write to it, and it is valid until more is written.
func (vs *values) get(name string) ([]byte, bool) {
	at, ok := vs.named.at[name]
	if !ok {
		return nil, false
	}
	return vs.out.written()[at.start:at.end:at.end], true
}
