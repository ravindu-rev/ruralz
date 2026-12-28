// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package grpc

import (
	"errors"
	"maps"
	"math"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor/descriptortest"
	"github.com/ravindu-rev/ruralz/internal/grpc/transcode"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
)

// Tests for what the descriptors of a Route's Upstreams say of its methods, and
// for the forms of their messages.

// carts returns the descriptors of a service shop.v1.Cart with the methods.
func carts(tb testing.TB, methods ...string) *descriptor.Set {
	tb.Helper()
	return descriptortest.Parse(tb, descriptortest.Text("syntax = \"proto3\";\npackage shop.v1;\n"+
		"message Item { string name = 1; int64 count = 2; }\nservice Cart {\n"+strings.Join(methods, "\n")+"\n}\nservice Other { rpc Get(Item) returns (Item); }\n"))
}

// The methods of the services of the tests, each in the shapes that it may have.
const (
	getSafe   = "rpc Get(Item) returns (Item) { option idempotency_level = NO_SIDE_EFFECTS; }"
	getPlain  = "rpc Get(Item) returns (Item);"
	getStream = "rpc Get(Item) returns (stream Item) { option idempotency_level = NO_SIDE_EFFECTS; }"
	putAgain  = "rpc Put(Item) returns (Item) { option idempotency_level = IDEMPOTENT; }"
	upload    = "rpc Upload(stream Item) returns (Item);"
	uploadOne = "rpc Upload(Item) returns (Item);"
	watch     = "rpc Watch(Item) returns (stream Item);"
	chat      = "rpc Chat(stream Item) returns (stream Item);"
)

// TestMethodsOf: a call may go to any Upstream of its Route, so the Node knows of a
// method only what the descriptors of all of them say
// (docs/architecture/07-multi-protocol.md "Method types, retries and balancing").
func TestMethodsOf(t *testing.T) {
	all := carts(t, getSafe, putAgain, upload, watch, chat)
	for _, tc := range []struct {
		name, service, method string
		sets                  []*descriptor.Set
		// want has a word for each method: its shape, and "safe".
		want map[string]string
	}{
		{"every method of the service", "shop.v1.Cart", "", []*descriptor.Set{all}, map[string]string{
			"Get": "unary safe", "Put": "unary", "Upload": "upload", "Watch": "stream", "Chat": "stream",
		}},
		{"the one of the Route", "shop.v1.Cart", "Put", []*descriptor.Set{all}, map[string]string{"Put": "unary"}},
		{"one that the service does not have", "shop.v1.Cart", "Drop", []*descriptor.Set{all}, nil},
		{"a service that the descriptors do not have", "shop.v2.Cart", "", []*descriptor.Set{all}, nil},
		{"no descriptors", "shop.v1.Cart", "", []*descriptor.Set{nil}, nil},
		{"no Upstream", "shop.v1.Cart", "", nil, nil},
		{"two that say the same", "shop.v1.Cart", "", []*descriptor.Set{all, carts(t, chat, watch, upload, putAgain, getSafe)}, map[string]string{
			"Get": "unary safe", "Put": "unary", "Upload": "upload", "Watch": "stream", "Chat": "stream",
		}},
		{"one of two without descriptors", "shop.v1.Cart", "", []*descriptor.Set{all, nil}, nil},
		{"one of two without the service", "shop.v1.Cart", "", []*descriptor.Set{nil, all}, nil},
		{"methods that one of two has", "shop.v1.Cart", "", []*descriptor.Set{all, carts(t, getSafe, watch)}, map[string]string{"Get": "unary safe", "Watch": "stream"}},
		{"side effects that one of two has", "shop.v1.Cart", "Get", []*descriptor.Set{all, carts(t, getPlain)}, map[string]string{"Get": "unary"}},
		{"a method that is unary at one of two", "shop.v1.Cart", "Get", []*descriptor.Set{all, carts(t, getStream)}, map[string]string{"Get": "stream"}},
		{"an upload at one of two", "shop.v1.Cart", "Upload", []*descriptor.Set{carts(t, uploadOne), all}, map[string]string{"Upload": "stream"}},
		{"the third says otherwise", "shop.v1.Cart", "Get", []*descriptor.Set{all, all, carts(t, getPlain)}, map[string]string{"Get": "unary"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := map[string]string{}
			for path, m := range methodsOf(tc.service, tc.method, tc.sets) {
				name, ok := strings.CutPrefix(path, "/"+tc.service+"/")
				if !ok || m.request == nil || m.reply == nil {
					t.Errorf("the method %q has the forms %v and %v", path, m.request, m.reply)
				}
				word := "stream"
				switch {
				case m.unary && m.upload:
					word = "both"
				case m.unary:
					word = "unary"
				case m.upload:
					word = "upload"
				}
				if m.safe {
					word += " safe"
				}
				got[name] = word
			}
			if !maps.Equal(got, tc.want) {
				t.Errorf("methodsOf() = %v, want %v", got, tc.want)
			}
		})
	}
}

// wireItem returns the message of an Item, with a field behind it that the type
// does not declare when more is not empty.
func wireItem(name string, count uint64, more string) []byte {
	var b []byte
	if name != "" {
		b = protowire.AppendString(protowire.AppendTag(b, 1, protowire.BytesType), name)
	}
	if count != 0 {
		b = protowire.AppendVarint(protowire.AppendTag(b, 2, protowire.VarintType), count)
	}
	if more != "" {
		b = protowire.AppendString(protowire.AppendTag(b, 99, protowire.BytesType), more)
	}
	return b
}

// textBy returns the text that f writes of msg, which has at most limit bytes.
func textBy(f snapshot.Form, msg []byte, limit int64) (string, error) {
	var to jsonval.Buffer
	err := f.WriteText(&to, msg, limit)
	return string(to.Bytes()), err
}

// messageBy returns the message that f writes for text, which has at most limit bytes.
func messageBy(f snapshot.Form, was []byte, text string, limit int64) (string, error) {
	var to jsonval.Buffer
	err := f.WriteMessage(&to, was, []byte(text), limit)
	return string(to.Bytes()), err
}

// TestForm: the text of a message and the message of a text, and what an edited text
// leaves of the message it was made of
// (docs/architecture/07-multi-protocol.md "JSON calls and edited messages").
func TestForm(t *testing.T) {
	m := methodsOf("shop.v1.Cart", "Get", []*descriptor.Set{carts(t, getSafe)})["/shop.v1.Cart/Get"]
	for name, f := range map[string]snapshot.Form{"request": m.request, "reply": m.reply} {
		text, err := textBy(f, wireItem("tea", 7, "kept"), 100)
		if err != nil || text != `{"name":"tea","count":"7"}` {
			t.Errorf("%s: WriteText() = %q, %v", name, text, err)
		}
		msg, err := messageBy(f, nil, `{"count":"7","name":"tea"}`, 100)
		if err != nil || msg != string(slices.Concat(wireItem("", 7, ""), wireItem("tea", 0, ""))) {
			t.Errorf("%s: WriteMessage() = %q, %v", name, msg, err)
		}
		msg, err = messageBy(f, wireItem("tea", 7, "kept"), `{"name":"mint"}`, 100)
		if err != nil || msg != string(wireItem("mint", 0, "kept")) {
			t.Errorf("%s: WriteMessage() of an edit = %q, %v", name, msg, err)
		}
		// What was a message without content is an edit all the same.
		if msg, err = messageBy(f, []byte{}, `{"name":"mint"}`, 100); err != nil || msg != string(wireItem("mint", 0, "")) {
			t.Errorf("%s: WriteMessage() of an edit of nothing = %q, %v", name, msg, err)
		}
	}
}

// TestFormBudget: a conversion takes its memory from the budget of the Buffer that it
// writes to, whose error comes back as it is, under no code of the call.
func TestFormBudget(t *testing.T) {
	m := methodsOf("shop.v1.Cart", "Get", []*descriptor.Set{carts(t, getSafe)})["/shop.v1.Cart/Get"]
	name := strings.Repeat("tea ", 1<<10)
	msg, text := wireItem(name, 0, ""), []byte(`{"name":"`+name+`"}`)
	var works []allocs.Work
	for side, f := range map[string]snapshot.Form{"request": m.request, "reply": m.reply} {
		for form, write := range map[string]func(to *jsonval.Buffer) error{
			"text":           func(to *jsonval.Buffer) error { return f.WriteText(to, msg, 1<<20) },
			"message":        func(to *jsonval.Buffer) error { return f.WriteMessage(to, nil, text, 1<<20) },
			"edited message": func(to *jsonval.Buffer) error { return f.WriteMessage(to, msg, text, 1<<20) },
		} {
			works = append(works, allocs.Work{Name: form + " of the " + side, Do: func(b *allocs.Ledger) (any, int64, error) {
				var to jsonval.Buffer
				to.Reset(b, 0)
				defer to.Drop()
				if err := write(&to); err != nil {
					if code, coded := errcode.CodeOf(err); coded {
						t.Errorf("the error of the budget has the code %s", code)
					}
					return nil, 0, err
				}
				return to.Take()
			}})
		}
	}
	allocs.CheckRefusals(t, works...)
	allocs.CheckFirst(t, works...)
}

// TestFormFaults: a text or a message that has no other form is the client's fault
// in a request and the Upstream's in a reply, and says which field is to blame and
// nothing of what stands in it.
func TestFormFaults(t *testing.T) {
	m := methodsOf("shop.v1.Cart", "Get", []*descriptor.Set{carts(t, getSafe)})["/shop.v1.Cart/Get"]
	const secret = "hunter2"
	toText := func(b []byte, limit int64) func(snapshot.Form) error {
		return func(f snapshot.Form) error {
			_, err := textBy(f, b, limit)
			return err
		}
	}
	toMessage := func(was []byte, text string, limit int64) func(snapshot.Form) error {
		return func(f snapshot.Form) error {
			_, err := messageBy(f, was, text, limit)
			return err
		}
	}
	for _, tc := range []struct {
		name string
		do   func(snapshot.Form) error
		// request and reply are the codes, and detail begins what the client reads.
		request, reply, detail string
		large                  bool
	}{
		{"no message", toText([]byte("\x0a\x09"+secret), 100), "RZ-RT-029", "RZ-UP-004", "the message ", false},
		{"no UTF-8", toText(wireItem("\xff"+secret, 0, ""), 100), "RZ-RT-029", "RZ-UP-004", `field "name" `, false},
		{"a text over the limit", toText(wireItem(secret, 0, ""), 5), "RZ-RT-003", "RZ-UP-010", "", true},
		{"no JSON", toMessage(nil, `{"name":"`+secret, 100), "RZ-RT-028", "RZ-UP-004", "the JSON text ", false},
		{"a member twice", toMessage(nil, `{"name":"`+secret+`","name":""}`, 100), "RZ-RT-028", "RZ-UP-004", "the JSON text ", false},
		{"another type", toMessage(nil, `{"count":"`+secret+`"}`, 100), "RZ-RT-029", "RZ-UP-004", `field "count" `, false},
		{"a member that the type does not declare", toMessage(nil, `{"`+secret+`":1}`, 100), "RZ-RT-029", "RZ-UP-004", "", false},
		{"a message over the limit", toMessage(nil, `{"name":"`+secret+`"}`, 5), "RZ-RT-003", "RZ-UP-010", "", true},
		{"an edit over the limit", toMessage(wireItem("a", 0, ""), `{"name":"`+secret+`"}`, 5), "RZ-RT-003", "RZ-UP-010", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, side := range []struct {
				name string
				form snapshot.Form
				code string
			}{{"request", m.request, tc.request}, {"reply", m.reply, tc.reply}} {
				err := tc.do(side.form)
				if err == nil {
					t.Fatalf("%s: no error", side.name)
				}
				code, detail, _ := strings.Cut(says(err), ": ")
				if code != side.code || !strings.HasPrefix(detail, tc.detail) || detail == "" {
					t.Errorf("%s: the fault %q, want %s and %q", side.name, says(err), side.code, tc.detail)
				}
				if errors.Is(err, filter.ErrTooLarge) != tc.large {
					t.Errorf("%s: %v is ErrTooLarge = %t", side.name, err, !tc.large)
				}
				if strings.Contains(err.Error()+detail, secret) {
					t.Errorf("%s: %v repeats what the message holds", side.name, err)
				}
			}
		})
	}
}

// TestExplainedOther: an error that is none of a conversion goes on as it is.
func TestExplainedOther(t *testing.T) {
	other := errors.New("other")
	for _, coded := range []func(error) error{transcode.RequestError, transcode.ReplyError} {
		if err := explained(other, coded); err != other { //nolint:errorlint // the very error.
			t.Errorf("explained() = %v", err)
		}
	}
	if err := explained(nil, transcode.RequestError); err != nil {
		t.Errorf("explained(nil) = %v", err)
	}
}

// TestBytesOf: a limit of the configuration is one of the conversions, whatever its
// size.
func TestBytesOf(t *testing.T) {
	for limit, want := range map[int64]int{-1: 0, 0: 0, 5: 5, math.MaxInt64: math.MaxInt} {
		if got := bytesOf(limit); got != want {
			t.Errorf("bytesOf(%d) = %d, want %d", limit, got, want)
		}
	}
}
