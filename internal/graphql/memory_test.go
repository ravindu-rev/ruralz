// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"errors"
	"net/url"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
)

// errNoRoom is what a Memory of these tests refuses with.
var errNoRoom = errors.New("no room")

// numbered returns n of what one returns for the numbers from 0 on, one behind the
// other.
func numbered(n int, one func(i string) string) string {
	var b strings.Builder
	for i := range n {
		b.WriteString(one(strconv.Itoa(i)))
	}
	return b.String()
}

// sent is a request of these tests: the body of a POST, or the query string of a
// GET.
type sent struct {
	name, body, query string
	// refused is set for one that is no request.
	refused bool
}

// read returns the Request that it is.
func (s *sent) read(m Memory) (*Request, error) {
	if s.query != "" {
		return DecodeQuery(s.query, m)
	}
	return DecodeBody([]byte(s.body), m)
}

// requests returns requests that take the most memory for what they are, each by one
// part of them, and one as clients send them.
func requests() []sent {
	body := func(document, more string) string {
		return `{"query":` + string(appendJSON(nil, document)) + more + `}`
	}
	const common = `query Q($a: Int) { a(b: $a) { ...F c d } } fragment F on T { e f(g: "a\nb") }`
	members := numbered(20_000, func(i string) string { return `,"a` + i + `":1` })
	object := `{"a":1` + members + `}`
	const deep = 1300
	chain := "{...F0}" + numbered(deep, func(i string) string {
		n, _ := strconv.Atoi(i)
		return "fragment F" + i + " on T{a{...F" + strconv.Itoa(n+1) + "}}"
	}) + "fragment F" + strconv.Itoa(deep) + " on T{a}"
	return []sent{
		{name: "a common one", body: body(common, `,"operationName":"Q","variables":{"a": 1},"extensions":{"b": {"c": 2}}`)},
		{name: "a common one in a query string", query: "query=" + url.QueryEscape(common) + "&operationName=Q&variables=%7B%22a%22%3A+1%7D"},
		{name: "many fields", body: body("{"+strings.Repeat("a ", MaxTokens-2)+"}", "")},
		{name: "many inline fragments", body: body("{"+strings.Repeat("...{a}", MaxTokens/4-1)+"}", "")},
		{name: "many fragments", body: body("{...F0}"+numbered(2000, func(i string) string { return "fragment F" + i + " on T{a}" }), "")},
		{name: "fragments in each other", body: body(chain, "")},
		{name: "many operations", body: body("query Q{a}"+numbered(2900, func(i string) string { return "query q" + i + "{a}" }), `,"operationName":"Q"`)},
		{name: "a long document", body: body(`{a(b:"`+strings.Repeat("x", 1<<20)+`")}`, "")},
		{name: "a long document of escapes", body: body(`{a(b:"""`+strings.Repeat("x\n", 1<<19)+`x""")}`, "")},
		{name: "a long document of quotes", body: body(`{a(b:"""`+strings.Repeat(`x"`, 1<<19)+`x""")}`, "")},
		{name: "a long name", body: body("query "+strings.Repeat("Q", 1<<20)+"{a}", `,"operationName":"`+strings.Repeat("Q", 1<<20)+`"`)},
		{name: "a long number", body: body("{a(b:"+strings.Repeat("1", 1<<20)+"e1)}", "")},
		{name: "many members", body: `{"query":"{a}"` + members + `}`},
		{name: "many variables", body: body("{a}", `,"variables":`+object)},
		{name: "many extensions", body: body("{a}", `,"extensions":`+object)},
		{name: "a long name of a member", body: `{"query":"{a}","` + strings.Repeat("x", 1<<20) + `":1}`},
		{name: "a long name of an extension", body: body("{a}", `,"extensions":{"`+strings.Repeat(`\u0061`, 1<<18)+`":1}`)},
		{name: "variables of spaces", body: body("{a}", `,"variables":{"a":`+strings.Repeat(" ", 1<<20)+`1}`)},
		{name: "a query string of escapes", query: "query=%7Ba%7D&variables=" + url.QueryEscape(`{"a":"`+strings.Repeat("é", 1<<14)+`"}`)},
		{name: "a long query string without escapes", query: "query={a(b:\"" + strings.Repeat("x", 1<<17) + "\")}&operationName="},
		{name: "a query string of many parameters", query: "query=%7Ba%7D" + strings.Repeat("&%61=%62", 1<<12)},
		{name: "a version that is a long number", refused: true, body: `{"extensions":{"persistedQuery":{"version":` + strings.Repeat("1", 1<<20) + `}}}`},
		{name: "a hash that is a long text", refused: true, body: `{"extensions":{"persistedQuery":{"version":1,"sha256Hash":"` + strings.Repeat("a", 1<<20) + `"}}}`},
		{name: "a long document that ends", refused: true, body: `{"query":"` + strings.Repeat("a", 1<<20) + `","variables":`},
	}
}

// TestRequestsReserveFirst: whatever becomes of a request is reserved before it is
// there, up to the normalized request, and Free gives back all but that and what is
// kept.
func TestRequestsReserveFirst(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	for _, tt := range requests() {
		t.Run(tt.name, func(t *testing.T) {
			l := &allocs.Ledger{Refusal: errNoRoom}
			// all does everything that is done with a request, and returns what is
			// left of it.
			all := func() (r *Request, o *Operation, body []byte, query string, held int64) {
				r, err := tt.read(l)
				if tt.refused {
					wantRefused(t, err)
					return nil, nil, nil, "", 0
				}
				if err != nil {
					t.Fatal(err)
				}
				if o, err = r.Operation(); err != nil {
					t.Fatal(err)
				}
				body, one, err := o.Body(l)
				if err != nil {
					t.Fatal(err)
				}
				query, two, err := o.QueryString("a=b", l)
				if err != nil {
					t.Fatal(err)
				}
				return r, o, body, query, one + two
			}
			// The first time leaves what the runtime and the pools make once.
			all()
			*l = allocs.Ledger{Refusal: errNoRoom}
			l.Heap = allocs.Watch()
			r, o, body, query, held := all()
			l.Heap.Measure(l.Reserved)
			// The body of the request is made anew each time and is the caller's.
			if over := l.Heap.Over - jsonval.AllocSize(int64(len(tt.body)), false); over > 4<<10 {
				t.Errorf("the heap was %d bytes above what was reserved", over)
			}
			if r == nil {
				if l.Reserved != 0 {
					t.Errorf("%d bytes are reserved for a request that was refused", l.Reserved)
				}
				return
			}
			t.Logf("%d bytes of body: %d reserved at most, %d at the end", len(tt.body)+len(tt.query), l.Peak, l.Reserved)
			text := o.Text()
			if whole := l.Reserved; whole <= held+int64(len(text)) {
				t.Errorf("%d bytes are reserved, %d of them for the normalized request and %d for its text", whole, held, len(text))
			}
			if want := jsonval.AllocSize(int64(len(body)), false) + jsonval.StringSize(int64(len(query))); held < want || held > want*4/3+512 {
				t.Errorf("%d bytes are held for the normalized request, whose size is %d", held, want)
			}
			r.Free(text)
			if want := held + jsonval.StringSize(int64(len(text))); l.Reserved != want {
				t.Errorf("%d bytes are reserved when only the text of the operation is kept, want %d", l.Reserved, want)
			}
			if r.Free(); l.Reserved != held {
				t.Errorf("%d bytes are reserved after Free, want %d", l.Reserved, held)
			}
			runtime.KeepAlive(o)
			runtime.KeepAlive(body)
		})
	}
}

// wantRefused fails the test unless err is an *Error.
func wantRefused(t *testing.T, err error) {
	t.Helper()
	var e *Error
	if !errors.As(err, &e) {
		t.Fatalf("error = %v, want an *Error", err)
	}
}

// TestRequestsWithoutRoom: wherever the memory of a request ends, the error of the
// memory comes back as it is and no refusal of the request, and what failed leaves
// nothing reserved.
func TestRequestsWithoutRoom(t *testing.T) {
	for _, tt := range requests() {
		t.Run(tt.name, func(t *testing.T) {
			// step does with m what the client's request takes up to the step at, and
			// returns the error of that one.
			step := func(m *allocs.Ledger, at int) error {
				r, err := tt.read(m)
				if err != nil || at == 0 {
					return err
				}
				defer func() {
					if r.Free(); m.Reserved != 0 {
						t.Errorf("%d bytes are reserved after Free", m.Reserved)
					}
				}()
				o, err := r.Operation()
				if err != nil || at == 1 {
					return err
				}
				reserved := m.Reserved
				switch at {
				case 2:
					_, held, err := o.Body(m)
					if m.Release(held); m.Reserved != reserved {
						t.Errorf("Body leaves %d bytes reserved beside what it returns", m.Reserved-reserved)
					}
					return err
				default:
					_, held, err := o.QueryString("a", m)
					if m.Release(held); m.Reserved != reserved {
						t.Errorf("QueryString leaves %d bytes reserved beside what it returns", m.Reserved-reserved)
					}
					return err
				}
			}
			for at := range 4 {
				all := &allocs.Ledger{Refusal: errNoRoom}
				if err := step(all, at); err != nil {
					if wantRefused(t, err); !tt.refused {
						t.Fatal(err)
					}
				}
				for after := 1; after < all.Calls; after += 1 + all.Calls/40 {
					m := &allocs.Ledger{After: after, Refusal: errNoRoom}
					err := step(m, at)
					if err == nil && at == 2 {
						// A body that has no room for a copy of its exact size stays
						// where it was written.
						continue
					}
					if err != errNoRoom { //nolint:errorlint // the error of the memory itself, not one that wraps it
						t.Fatalf("step %d with room for %d of %d reservations: %v, want the error of the memory", at, after, all.Calls, err)
					}
				}
			}
		})
	}
}

// TestSelectReservesFirst: the reader behind match.graphql reserves what it takes of
// the beginning of a body too, and gives all of it back but for the memory of a long
// name in its answer, which keeps nothing else of what was read.
func TestSelectReservesFirst(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	name, long := strings.Repeat("Q", freeName), strings.Repeat("Q", 20<<10)
	known := "query " + name + `{a(b:"` + strings.Repeat("x", 40<<10) + `")}`
	docs := cacheOf(t, known)
	for _, tt := range []struct{ name, operation, body string }{
		{"a document", name, `{"query":"query ` + name + `{a(b:\"` + strings.Repeat("x", 40<<10) + `\")}"}`},
		{"many fields", name, `{"query":"query ` + name + `{` + strings.Repeat("a ", MaxTokens-4) + `}"}`},
		{"a document that goes on", name, `{"operationName":"` + name + `","query":"` + strings.Repeat("{}", 20<<10) + "query " + name + "{a(b:"},
		{"a document of escapes that goes on", name, `{"operationName":"` + name + `","query":"` + strings.Repeat(`\n`, 20<<10) + "query " + name + "{a(b:"},
		{"many members", name, `{"operationName":"` + name + `","query":"query ` + name + `{a}"` + numbered(4000, func(i string) string { return `,"a` + i + `":1` }) + `}`},
		{"a long name", long, `{"query":"query ` + long + `{a}"}`},
		{"a long name that is given", long, `{"operationName":"` + long + `","query":"query ` + long + `{a}"}`},
		{"a long name of a document that goes on", long, `{"operationName":null,"query":"query ` + long + "{a(b:"},
		{"the hash of a document", name, `{` + hashOf(known) + `}`},
		{"the hash of a document, and more that goes on", name, `{` + hashOf(known) + `,"variables":{"a":`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			prefix := []byte(tt.body)
			complete := prefix[len(prefix)-1] == '}'
			answer := func(m Memory) (Selector, error) {
				return SelectBody(t.Context(), prefix, complete, Needs{Type: true, Name: true}, docs, m)
			}
			if _, err := answer(nil); err != nil {
				t.Fatal(err)
			}
			l := &allocs.Ledger{Refusal: errNoRoom}
			l.Heap = allocs.Watch()
			var err error
			var got Selector
			live := allocs.Held(func() any {
				got, err = answer(l)
				return got
			})
			if err != nil || got.Name != tt.operation || got.Type != "query" {
				t.Fatalf("the operation is %+v, %v", got, err)
			}
			held := int64(0)
			if len(tt.operation) > freeName {
				held = jsonval.StringSize(int64(len(tt.operation)))
			}
			if live > held+512 {
				t.Errorf("the answer keeps %d bytes, and %d are reserved for it", live, held)
			}
			l.Heap.Measure(l.Reserved)
			if over := l.Heap.Over; over > 4<<10 {
				t.Errorf("the heap was %d bytes above what was reserved", over)
			}
			if l.Reserved != held || l.Peak < 1<<10 {
				t.Errorf("%d bytes are reserved after the answer, %d at most, want %d after it", l.Reserved, l.Peak, held)
			}
			for after := 1; after < l.Calls; after += 1 + l.Calls/40 {
				m := &allocs.Ledger{After: after, Refusal: errNoRoom}
				if _, err := answer(m); err != errNoRoom || m.Reserved != 0 { //nolint:errorlint // the error of the memory itself, not one that wraps it
					t.Fatalf("with room for %d of %d reservations: %v, %d reserved", after, l.Calls, err, m.Reserved)
				}
			}
		})
	}
}

// TestReadResultReservesFirst: the list of what a path with a "*" names, and the
// names that reading a result has in mind, are reserved before they are there.
func TestReadResultReservesFirst(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	for _, tt := range []struct{ name, target, body string }{
		{"a list of numbers", "a.*", `{"data":{"a":[1` + strings.Repeat(",1", 1<<19) + `]}}`},
		{"a list of objects", "a.*.b", `{"data":{"a":[{"b":"` + strings.Repeat("x", 1<<10) + `"}` + strings.Repeat(`,{"b":[1, 2, 3],"c":4}`, 1<<14) + `]}}`},
		{"a short list", "a.*", `{"data":{"a":[1,2]}}`},
		{"no list", "a.b", `{"data":{"a":{"b":[1` + strings.Repeat(",1", 1<<19) + `]}}}`},
		{"many members", "a.*", `{"data":{"a":[1]},"extensions":{"a":1` + numbered(20_000, func(i string) string { return `,"a` + i + `":1` }) + `}}`},
		{"a long name of a member", "a.*", `{"data":{"a":[1],"` + strings.Repeat("x", 1<<20) + `":1}}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			target, err := jsonval.ParseDotPath(tt.target)
			if err != nil {
				t.Fatal(err)
			}
			body := []byte(tt.body)
			want, err := ReadResult(body, target, nil)
			if err != nil {
				t.Fatal(err)
			}
			l := &allocs.Ledger{Refusal: errNoRoom}
			l.Heap = allocs.Watch()
			got, err := ReadResult(body, target, l)
			if err != nil || string(got.Value) != string(want.Value) {
				t.Fatalf("ReadResult = %d bytes, %v, want %d", len(got.Value), err, len(want.Value))
			}
			l.Heap.Measure(l.Reserved)
			if over := l.Heap.Over; over > 2<<10 {
				t.Errorf("the heap was %d bytes above what was reserved", over)
			}
			own := int64(0)
			if target.HasStar() {
				own = jsonval.AllocSize(int64(len(got.Value)), false)
			}
			if l.Reserved != got.Held || got.Held < own || got.Held > own*4/3 {
				t.Errorf("%d bytes are held for a value of %d, and %d reserved", got.Held, own, l.Reserved)
			}
			for after := 1; after < l.Calls; after++ {
				m := &allocs.Ledger{After: after, Refusal: errNoRoom}
				if r, err := ReadResult(body, target, m); err != errNoRoom || r.Value != nil || m.Reserved != 0 { //nolint:errorlint // the error of the memory itself, not one that wraps it
					t.Fatalf("with room for %d of %d reservations: %v, %d reserved", after, l.Calls, err, m.Reserved)
				}
			}
			runtime.KeepAlive(got.Value)
		})
	}
}

// TestQueryStringsAreNotCopied: which parts of a request a query string names, and whether
// they are the ones that were read, is found without a copy of the parameters, however long
// these are.
func TestQueryStringsAreNotCopied(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	h := typed("application/json")
	text, same := strings.Repeat("%61+%C3%A9", 30<<10), strings.Repeat("a%20é", 30<<10)
	value, name, part := "tenant="+text, text+"=1", "query="+text
	now, longer := "tenant=1&%71uery="+same, "query="+same+"a"
	for _, tt := range []struct {
		name    string
		refused bool
		do      func() error
	}{
		{"a long value beside a POST", false, func() error { return CheckPost(h, value) }},
		{"a long name beside a POST", false, func() error { return CheckPost(h, name) }},
		{"a long part beside a POST", true, func() error { return CheckPost(h, part) }},
		{"a long part in another spelling", false, func() error {
			_, _, err := AddedQuery(now, part, "tenant=1", nil)
			return err
		}},
		{"a long part with another end", true, func() error {
			_, _, err := AddedQuery(longer, part, "", nil)
			return err
		}},
		{"a long parameter that a Policy wrote", false, func() error {
			_, _, err := AddedQuery(value, "", value, nil)
			return err
		}},
	} {
		if err := tt.do(); (err != nil) != tt.refused {
			t.Errorf("%s: %v, want a refusal: %t", tt.name, err, tt.refused)
		}
		if n := allocs.Least(3, func() { _ = tt.do() }); n > 1<<10 {
			t.Errorf("%s: %d bytes are allocated for a query string of %d", tt.name, n, len(text))
		}
	}
}

// TestAddedQueryReservesFirst: what goes on beside a request is reserved before it is
// there, where it is not all that the Policies wrote.
func TestAddedQueryReservesFirst(t *testing.T) {
	const read = "query=%7Ba%7D"
	written := read + "&tenant=" + strings.Repeat("%61+é", 30<<10) + "&&key=1"
	works := []allocs.Work{{Name: "a part and a long parameter", Do: func(b *allocs.Ledger) (any, int64, error) {
		added, held, err := AddedQuery(written, read, written, b)
		if err == nil && added != written[len(read)+1:len(written)-len("&&key=1")]+"&key=1" {
			t.Errorf("AddedQuery = %d bytes", len(added))
		}
		return added, held, err
	}}}
	allocs.CheckFirst(t, works...)
	allocs.CheckRefusals(t, works...)
}

// TestMessagesReserveFirst: the names that reading a message or a result of a session has in
// mind, and the id of a message, are reserved before they are there. That of the id stays so
// for whoever has the message, and nothing else does.
func TestMessagesReserveFirst(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	const long = 1 << 20
	members := numbered(20_000, func(i string) string { return `,"a` + i + `":1` })
	for _, tt := range []struct {
		name, text string
		// id is that of a message, and result set for a text that is read as a result.
		id     string
		result bool
	}{
		{name: "a message", text: `{"id":"12","type":"subscribe","payload":{"query":"{a}"}}`, id: "12"},
		{name: "a message with a long id", text: `{"type":"complete","id":"` + strings.Repeat("i", long) + `"}`, id: strings.Repeat("i", long)},
		{name: "a message with a long id of escapes", text: `{"type":"complete","id":"` + strings.Repeat(`\u0069`, long/8) + `"}`, id: strings.Repeat("i", long/8)},
		{name: "a message of many members", text: `{"type":"ping"` + members + `}`},
		{name: "a message with a payload of many members", text: `{"type":"next","id":"1","payload":{"data":{"b":1` + members + `}}}`, id: "1"},
		{name: "a result", text: `{"data":{"a":1},"errors":[{"message":"no"}]}`, result: true},
		{name: "a result of many members", text: `{"data":{"b":1` + members + `}}`, result: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			text := []byte(tt.text)
			read := func(m Memory) (string, error) {
				if tt.result {
					_, err := ReadOutcome(text, m)
					return "", err
				}
				got, err := ReadMessage(text, m)
				return got.ID, err
			}
			l := &allocs.Ledger{Refusal: errNoRoom}
			l.Heap = allocs.Watch()
			id, err := read(l)
			if err != nil || id != tt.id {
				t.Fatalf("the id has %d bytes, %v, want %d", len(id), err, len(tt.id))
			}
			l.Heap.Compare(l.Reserved)
			if over := l.Heap.Over; over > 2<<10 {
				t.Errorf("the heap was %d bytes above what was reserved", over)
			}
			if want := jsonval.StringSize(int64(len(id))); l.Reserved != want {
				t.Errorf("%d bytes stay reserved, want the %d of the id", l.Reserved, want)
			}
			without := []*allocs.Ledger{{Limit: 1, Refusal: errNoRoom}}
			for after := 1; after < l.Calls; after++ {
				without = append(without, &allocs.Ledger{After: after, Refusal: errNoRoom})
			}
			for _, m := range without {
				if id, err := read(m); err != errNoRoom || id != "" || m.Reserved != 0 { //nolint:errorlint // the error of the memory itself, not one that wraps it
					t.Errorf("with room for %d of %d reservations: %v, %d reserved", m.After, l.Calls, err, m.Reserved)
				}
			}
			runtime.KeepAlive(id)
		})
	}
}

// TestHashOfNoCopy: the hash of a document, which may be as long as a body, is worked
// out without a copy of it.
func TestHashOfNoCopy(t *testing.T) {
	document := strings.Repeat("abc", 1<<18)
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	if n := allocs.Least(3, func() { Hash(document) }); n > 512 {
		t.Errorf("Hash of %d bytes allocates %d", len(document), n)
	}
}

// TestSizerBytes: what a sizer reserves for a fragment is what it takes.
func TestSizerBytes(t *testing.T) {
	type entry struct {
		_ string
		_ int32
	}
	if n := reflect.TypeFor[entry]().Size(); n != indexEntryBytes {
		t.Errorf("an entry of the index has %d bytes, not %d", n, indexEntryBytes)
	}
	if n := reflect.TypeFor[fragmentSize]().Size(); n != fragmentSizeBytes {
		t.Errorf("a fragmentSize has %d bytes, not %d", n, fragmentSizeBytes)
	}
}
