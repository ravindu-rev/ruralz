// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// everything writes a text with every method of a writer.
func everything(w *writer) {
	w.object(func() {
		w.field("raw").raw([]byte(`[1, 2]`))
		w.member([]byte(`"a\u0062 c"`)).condense([]byte("{ \"d e\" : [\n1, 2 ] }"))
		w.field("string").string("a\"b\\c\n\x01é😀")
		w.field("inner").inner([]byte("\tdeep\x1f"))
		w.field("text").text(func() {
			put(w, []byte(`a\u0062`))
			put(w, "")
			w.escaped([]byte("\"c\""))
			w.condensed([]byte(`{"a" : "b\n c"}`), true)
		})
		w.field("base64").text(func() {
			put(w, "data:image/png;base64,")
			w.unescaped([]byte(`aGk\u003d\/`))
		})
		w.field("data").base64([]byte(`\/w=\u003d`))
		w.field("lossy").text(func() { w.lossy([]byte("a\xff\xfe\"é\xe2\x82")) })
		w.field("int").int(-42)
		w.field("bool").bool(true)
		w.field("null").null()
		w.field("array").array(func() {
			w.object(func() {})
			w.array(func() { w.int(1); w.int(2) })
		})
		w.someArray("nothing", func() {})
		w.someObject("nothing deep", func() {
			w.someObject("a", func() { w.someArray("b", func() {}) })
		})
		w.someObject("something", func() {
			w.someArray("nothing", func() {})
			w.someObject("deep", func() {
				w.someArray("list", func() { w.string("x"); w.string("y") })
			})
			w.someArray("nothing", func() {})
		})
		w.field("last").string("")
	})
}

// everythingWritten is what everything writes.
const everythingWritten = `{"raw":[1, 2],"a\u0062 c":{"d e":[1,2]},"string":"a\"b\\c\n\u0001é😀","inner":"\tdeep\u001f","text":"a\u0062\"c\"{\"a\":\"b\\n c\"}",` +
	`"base64":"data:image/png;base64,aGk=/","data":"/w==","lossy":"a?\"é?","int":-42,"bool":true,"null":null,` +
	`"array":[{},[1,2]],"something":{"deep":{"list":["x","y"]}},"last":""}`

// TestWriter: the text is one JSON value, and an object or an array of nothing
// is left out where the caller asks for that. It takes its own length at once,
// and nothing where the caller's storage has the room.
func TestWriter(t *testing.T) {
	out, err := written(nil, 0, everything)
	if err != nil || string(out) != everythingWritten {
		t.Errorf("the writer returns %v\n%s, want\n%s", err, out, everythingWritten)
	}
	if !strictJSON(everythingWritten) {
		t.Error("that is no strict JSON")
	}
	if cap(out) != len(out) {
		t.Errorf("a text of %d bytes takes %d", len(out), cap(out))
	}
	room := append(make([]byte, 0, 2*len(out)), "before"...)
	more, err := written(room, 0, everything)
	if err != nil || string(more) != "before"+everythingWritten || &more[0] != &room[0] {
		t.Errorf("behind another text the writer returns %v\n%s", err, more)
	}
	if more, err = written([]byte("before"), 0, everything); err != nil || string(more) != "before"+everythingWritten || cap(more) != len(more) {
		t.Errorf("behind a full one it returns %v\n%s in %d bytes", err, more, cap(more))
	}
}

// TestWriterLimit: a text takes its limit to the byte. Any longer one is an
// error that says the limit, before it takes any memory.
func TestWriterLimit(t *testing.T) {
	size := int64(len(everythingWritten))
	if out, err := written(nil, size, everything); err != nil || string(out) != everythingWritten {
		t.Errorf("a limit of %d bytes gives %v\n%s", size, err, out)
	}
	before := []byte("before")
	for limit := int64(1); limit < size; limit++ {
		out, err := written(before, limit, everything)
		var tooLarge *SizeError
		if !errors.As(err, &tooLarge) || tooLarge.Limit != limit || !errors.Is(err, jsonval.ErrTooLarge) {
			t.Fatalf("a limit of %d bytes gives %v", limit, err)
		}
		if string(out) != "before" || &out[0] != &before[0] {
			t.Errorf("a limit of %d bytes leaves %s", limit, out)
		}
	}
	const want = "dialect: the body is larger than its limit of 7 bytes"
	if got := (&SizeError{Limit: 7}).Error(); got != want {
		t.Errorf("the error says %q, want %q", got, want)
	}
}

// TestWriterStopsAtItsFirstFailure: a string that is no UTF-8 is an error, as is
// what the caller finds wrong while it writes, and nothing is written after it
// or returned.
func TestWriterStopsAtItsFirstFailure(t *testing.T) {
	failure := errors.New("wrong")
	for name, c := range map[string]struct {
		fail func(w *writer)
		want error
	}{
		"no UTF-8":  {func(w *writer) { w.string("a\xff") }, jsonval.ErrInvalidUTF8},
		"a failure": {func(w *writer) { w.err = failure }, failure},
		"one in the writing": {func(w *writer) {
			if !w.counts {
				w.err = failure
			}
		}, failure},
	} {
		at, after := 0, 0
		out, err := written([]byte("before"), 0, func(w *writer) {
			w.array(func() {
				w.string("a")
				if c.fail(w); w.err == nil {
					return
				}
				at = len(w.buf) + w.size
				everything(w)
				w.lossy([]byte("a\xff"))
				after = len(w.buf) + w.size
			})
		})
		if !errors.Is(err, c.want) || string(out) != "before" {
			t.Errorf("%s: %q, %v", name, out, err)
		}
		if at == 0 || after != at {
			t.Errorf("%s: the writer goes on from %d to %d bytes", name, at, after)
		}
	}
}

// TestWriterCondenses: a value goes out without the space between its tokens and
// with every byte of its strings. In a string it is escaped, and reads as the
// same text.
func TestWriterCondenses(t *testing.T) {
	for _, text := range []string{
		`1`, ` "a b" `, "\t[ ]\r\n", `[ 1 , -2.50e+1 , true , false , null ]`,
		"{\n  \"a b\" : { \"c\\\" \" : [ \"\\\\\" , \" \\\\\\\" , \" ] } ,\n  \"\" : \"\\u0020 \"\n}",
		`{"é ` + "\U0001F600" + `" : "[ { , : } ]"}`,
	} {
		var compact bytes.Buffer
		if err := json.Compact(&compact, []byte(text)); err != nil {
			t.Fatalf("%s: %v", text, err)
		}
		want := compact.String()
		got, err := written(nil, 0, func(w *writer) { w.condense([]byte(text)) })
		if err != nil || string(got) != want {
			t.Errorf("%s: got %s, %v, want %s", text, got, err, want)
		}
		quoted, err := written(nil, 0, func(w *writer) {
			w.array(func() { w.text(func() { w.condensed([]byte(text), true) }) })
		})
		var read []string
		if err == nil {
			err = json.Unmarshal(quoted, &read)
		}
		if err != nil || len(read) != 1 || read[0] != want {
			t.Errorf("%s: the string %s reads as %q, %v, want %s", text, quoted, read, err, want)
		}
	}
}

// TestWriterLongNames: what an object of nothing would have opened takes no
// more than a few names, however often it is left out.
func TestWriterLongNames(t *testing.T) {
	const want = `{"last":1}`
	out, err := written(nil, 0, func(w *writer) {
		w.object(func() {
			for range 1000 {
				w.someObject(strings.Repeat("n", 100), func() {
					w.someObject(strings.Repeat("m", 100), func() {})
				})
			}
			w.field("last").int(1)
		})
	})
	if err != nil || string(out) != want {
		t.Errorf("got %s, %v, want %s", out, err, want)
	}
}
