// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
)

// TestReadMessage checks what a message of a session says, and that a text
// which is none, or which another reader may take for another one, is refused.
func TestReadMessage(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, text        string
		typ, id, payload  string
		object, noPayload bool
		err               error
	}{
		{name: "a type alone", text: `{"type":"ping"}`, typ: MessagePing, noPayload: true},
		{
			name: "all members in another order, with spaces", text: "\n{ \"payload\" : { \"query\" : \"{a}\" } ,\t\"id\":\"1\", \"type\":\"subscribe\" } ",
			typ: MessageSubscribe, id: "1", payload: `{ "query" : "{a}" }`, object: true,
		},
		{name: "a member that no message has", text: `{"type":"pong","more":[{"type":"ping"}]}`, typ: MessagePong, noPayload: true},
		{name: "a payload that is null", text: `{"type":"connection_init","payload":null}`, typ: MessageInit, noPayload: true},
		{name: "a payload that is a list", text: `{"type":"error","id":"1","payload":[{"message":"no"}]}`, typ: MessageError, id: "1", payload: `[{"message":"no"}]`},
		{name: "escapes in the id and the type", text: `{"type":"\u0070ing","id":"\u00e9\n"}`, typ: MessagePing, id: "é\n", noPayload: true},
		{name: "an id that is null", text: `{"type":"ping","id":null}`, typ: MessagePing, noPayload: true},
		{name: "a type that neither protocol has", text: `{"type":"other"}`, noPayload: true},
		{name: "a type with another one in it", text: `{"type":"pings"}`, noPayload: true},
		{name: "a type of the older protocol", text: `{"type":"ka"}`, typ: MessageKeepAlive, noPayload: true},
		{name: "a type without a character", text: `{"type":""}`, noPayload: true},
		{name: "nothing", text: ``, err: errMessageStrict},
		{name: "no JSON", text: `{"type":"ping"`, err: errMessageStrict},
		{name: "more than one value", text: `{"type":"ping"}{"type":"ping"}`, err: errMessageStrict},
		{name: "a type that stands there twice", text: `{"type":"ping","type":"pong"}`, err: errMessageStrict},
		{name: "a member of the payload that stands there twice", text: `{"type":"subscribe","id":"1","payload":{"query":"{a}","query":"{b}"}}`, err: errMessageStrict},
		{name: "a list", text: `[{"type":"ping"}]`, err: errMessageObject},
		{name: "no type", text: `{"id":"1"}`, err: errMessageType},
		{name: "a type that is a number", text: `{"type":1}`, err: errMessageType},
		{name: "a type that is null", text: `{"type":null}`, err: errMessageType},
		{name: "an id that is a number", text: `{"type":"complete","id":1}`, err: errMessageID},
		{name: "an id without a character", text: `{"type":"complete","id":""}`, err: errMessageID},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			m, err := ReadMessage([]byte(tt.text), nil)
			if !errors.Is(err, tt.err) {
				t.Fatalf("ReadMessage(%s) = %v, want %v", tt.text, err, tt.err)
			}
			if m.Type != tt.typ || m.ID != tt.id || string(m.Payload) != tt.payload || m.HasObject() != tt.object {
				t.Errorf("ReadMessage(%s) = type %q, id %q, payload %s, an object: %t; want %q, %q, %s, %t",
					tt.text, m.Type, m.ID, m.Payload, m.HasObject(), tt.typ, tt.id, tt.payload, tt.object)
			}
			if (m.Payload == nil) != (tt.noPayload || tt.err != nil) {
				t.Errorf("ReadMessage(%s) has the payload %s", tt.text, m.Payload)
			}
		})
	}
}

// TestMessageHasErrors checks which payloads end an operation with errors: a list of
// one or more.
func TestMessageHasErrors(t *testing.T) {
	t.Parallel()
	for payload, want := range map[string]bool{
		"": false, `{"message":"no"}`: false, `"no"`: false, "[]": false, "[ \n]": false, `[{"message":"no"}]`: true, "[null]": true,
	} {
		m := Message{Type: MessageError, ID: "1", Payload: []byte(payload)}
		if m.HasErrors() != want {
			t.Errorf("HasErrors with %q = %t, want %t", payload, !want, want)
		}
	}
}

// TestMessageAppend checks the text of a message, and that the one written in
// parts is the same.
func TestMessageAppend(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name string
		m    Message
		want string
	}{
		{"a type alone", Message{Type: MessageAck}, `{"type":"connection_ack"}`},
		{"with an id", Message{Type: MessageComplete, ID: "a\"\n\u00e9"}, `{"id":"a\"\né","type":"complete"}`},
		{"with a payload", Message{Type: MessagePong, Payload: []byte(`{"a":1}`)}, `{"type":"pong","payload":{"a":1}}`},
		{"with both", Message{Type: MessageNext, ID: "1", Payload: []byte(`{"data":null}`)}, `{"id":"1","type":"next","payload":{"data":null}}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := string(tt.m.Append([]byte("x")))
			if got != "x"+tt.want {
				t.Errorf("Append = %s, want %s", got, "x"+tt.want)
			}
			back, err := ReadMessage([]byte(got[1:]), nil)
			if err != nil || back.Type != tt.m.Type || back.ID != tt.m.ID || string(back.Payload) != string(tt.m.Payload) {
				t.Errorf("ReadMessage(%s) = %+v, %v", got[1:], back, err)
			}
			if tt.m.Payload == nil {
				return
			}
			if parts := string(tt.m.AppendHead(nil)) + string(tt.m.Payload) + MessageTail; parts != tt.want {
				t.Errorf("the message in parts is %s, want %s", parts, tt.want)
			}
		})
	}
}

// TestMessageCopies checks what reading and writing a message takes beside its text, on
// which a peer has its say: its id once, nothing for the name of a member or for a type that
// neither protocol has, however long they are, and one array for what is written.
func TestMessageCopies(t *testing.T) {
	const n = 64 << 10
	long := strings.Repeat("a", n)
	payload := []byte(long)
	for _, tt := range []struct {
		name string
		run  func()
		most uint64
	}{
		{"a long type", reads(t, `{"type":"`+long+`"}`), n / 8},
		{"a long name", reads(t, `{"type":"ping","`+long+`":1}`), n / 8},
		{"a long id", reads(t, `{"type":"ping","id":"`+long+`"}`), n + n/8},
		{"a message with a long id", func() { (&Message{Type: MessagePong, ID: long, Payload: []byte("{}")}).Append(nil) }, n + n/8},
		{"the head of a message with a long payload", func() { (&Message{Type: MessagePong, Payload: payload}).AppendHead(nil) }, n / 8},
	} {
		if got := allocs.Bytes(tt.run); got > tt.most {
			t.Errorf("%s takes %d bytes, want %d or less", tt.name, got, tt.most)
		}
	}
}

// TestMessageHeadSize checks that what a message takes beside its payload is known before it
// is written, whatever its id is.
func TestMessageHeadSize(t *testing.T) {
	for name, m := range map[string]*Message{
		"no id": {Type: MessagePong}, "a short id": {Type: MessageNext, ID: "1"}, "a long id": {Type: MessageRefused, ID: strings.Repeat("i", 64<<10)},
		"a long id with escapes": {Type: MessageComplete, ID: strings.Repeat("\x01\"\u00e9", 16<<10)},
	} {
		size := m.HeadSize()
		if took := int64(allocs.Bytes(func() { m.AppendHead(nil) })); took != size { //nolint:gosec // a test allocates less than MaxInt64 bytes
			t.Errorf("%s: the message up to its payload takes %d bytes, and HeadSize says %d", name, took, size)
		}
		if took := int64(allocs.Bytes(func() { m.Append(nil) })); took > size { //nolint:gosec // a test allocates less than MaxInt64 bytes
			t.Errorf("%s: the message without a payload takes %d bytes, and HeadSize says %d", name, took, size)
		}
	}
}

// reads returns a function that reads text as a message.
func reads(t *testing.T, text string) func() {
	b := []byte(text)
	return func() {
		if _, err := ReadMessage(b, nil); err != nil {
			t.Errorf("ReadMessage: %v", err)
		}
	}
}

// TestFirstOf checks the first element of a list, as the list has it.
func TestFirstOf(t *testing.T) {
	t.Parallel()
	for list, want := range map[string]string{
		`[{"message":"no"}]`: `{"message":"no"}`,
		"[ {\"message\":\"a ] b\", \"path\":[1,{}]} ,\n null]": `{"message":"a ] b", "path":[1,{}]}`,
		`["no",{}]`:    `"no"`,
		`[null]`:       `null`,
		``:             ``,
		`[{"message":`: ``,
	} {
		if got := string(FirstOf([]byte(list))); got != want {
			t.Errorf("FirstOf(%s) = %s, want %s", list, got, want)
		}
	}
}

// TestReadOutcome checks which texts are GraphQL results, and what they say of
// their operation.
func TestReadOutcome(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, text string
		data       bool
		errors     string
		message    string // of the refusal, or empty
	}{
		{name: "data", text: `{"data":{"a":1}}`, data: true},
		{name: "data that is null", text: `{"data":null}`, data: true},
		{name: "errors", text: ` {"errors":[{"message":"no"}]} `, errors: `[{"message":"no"}]`},
		{name: "both, and more", text: `{"extensions":{"data":1},"errors":[ {"message":"no"} ],"data":null}`, data: true, errors: `[ {"message":"no"} ]`},
		{name: "data and no errors in the list", text: `{"data":{},"errors":[ ]}`, data: true},
		{name: "errors that are null", text: `{"data":{},"errors":null}`, data: true},
		{name: "nothing", text: ``, message: messageResultStrict},
		{name: "no JSON", text: `{"data":{}`, message: messageResultStrict},
		{name: "more than one value", text: `{"data":{}}{}`, message: messageResultStrict},
		{name: "a member that stands there twice", text: `{"data":{"a":1,"a":2}}`, message: messageResultStrict},
		{name: "a list", text: `[{"data":{}}]`, message: messageNoResult},
		{name: "neither", text: `{"extensions":{}}`, message: messageNoResult},
		{name: "errors that are null alone", text: `{"errors":null}`, message: messageNoResult},
		{name: "data that is a list", text: `{"data":[]}`, message: messageNoResult},
		{name: "errors that are an object", text: `{"data":{},"errors":{}}`, message: messageNoResult},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			o, err := ReadOutcome([]byte(tt.text), nil)
			if tt.message != "" {
				var e *Error
				if !errors.As(err, &e) || e.Code != CodeResult || e.Message != tt.message {
					t.Errorf("ReadOutcome(%s) = %v, want %s: %s", tt.text, err, CodeResult, tt.message)
				}
				return
			}
			if err != nil || o.Data != tt.data || string(o.Errors) != tt.errors || (o.Errors == nil) != (tt.errors == "") {
				t.Errorf("ReadOutcome(%s) = data %t, errors %s, %v; want %t, %s", tt.text, o.Data, o.Errors, err, tt.data, tt.errors)
			}
		})
	}
}

// FuzzMessage reads any text as a message of a session, and as the result that stands in
// one. What is read is what a reference reader of JSON finds there, and a message reads
// back the same once it is written again.
func FuzzMessage(f *testing.F) {
	for _, seed := range []string{
		`{"type":"connection_init","payload":{"token":"a"}}`,
		"\n{ \"payload\" : { \"query\" : \"{a}\" } ,\t\"id\":\"\\u00e9\\n\", \"type\":\"\\u0073ubscribe\" } ",
		`{"id":"1","type":"next","payload":{"data":{"a":[1,2.5e3,null]},"errors":[ ]}}`,
		`{"id":"1","type":"error","payload":[ {"message":"a ] b","path":[1,{}]} ,null]}`,
		`{"type":"ping","payload":null,"id":null}`, `{"type":"ping","type":"pong"}`, `{"type":"ping"}{}`, `{"id":1,"type":"stop"}`, `{"id":"","type":2}`,
		`{"data":{"a":1},"errors":null,"extensions":{"data":[]}}`, `{"errors":[{"message":"no"}]}`, `{"data":[],"errors":{}}`, `[{"type":"ping"}]`, ``,
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, text []byte) {
		var found map[string]json.RawMessage
		unread := json.Unmarshal(text, &found)
		var l allocs.Ledger
		m, err := ReadMessage(text, &l)
		if err == nil {
			if unread != nil {
				t.Fatalf("ReadMessage(%q) = %+v, where the reference finds %v", text, m, unread)
			}
			checkMessage(t, &m, found)
		}
		if want := jsonval.StringSize(int64(len(m.ID))); l.Reserved != want {
			t.Errorf("ReadMessage(%q) leaves %d bytes reserved, want the %d of the id", text, l.Reserved, want)
		}
		l.Reserved = 0
		if o, err := ReadOutcome(text, &l); err == nil {
			if unread != nil {
				t.Fatalf("ReadOutcome(%q) = %+v, where the reference finds %v", text, o, unread)
			}
			data, has := found["data"]
			if o.Data != has || has && data[0] != '{' && !isNull(data) {
				t.Errorf("ReadOutcome(%q) says that there is data: %t, where the reference finds %s", text, o.Data, data)
			}
			checkList(t, o.Errors, found["errors"])
		}
		if l.Reserved != 0 {
			t.Errorf("ReadOutcome(%q) leaves %d bytes reserved", text, l.Reserved)
		}
	})
}

// checkMessage compares m with the members that a reference reader has found in its text,
// and with what is read of it once it is written again.
func checkMessage(t *testing.T, m *Message, found map[string]json.RawMessage) {
	t.Helper()
	var typ, id string
	if err := json.Unmarshal(found["type"], &typ); err != nil || typ != m.Type && (m.Type != "" || typeOf(found["type"][1:len(found["type"])-1]) != "") {
		t.Errorf("the type is %q, where the reference finds %s", m.Type, found["type"])
	}
	if raw := found["id"]; len(raw) > 0 {
		if err := json.Unmarshal(raw, &id); err != nil {
			t.Errorf("the id is %q, where the reference finds %s", m.ID, raw)
		}
	}
	if id != m.ID {
		t.Errorf("the id is %q, where the reference finds %q", m.ID, id)
	}
	payload := found["payload"]
	if isNull(payload) {
		payload = nil
	}
	if !bytes.Equal(m.Payload, payload) || (m.Payload == nil) != (payload == nil) {
		t.Errorf("the payload is %s, where the reference finds %s", m.Payload, payload)
	}
	if m.HasObject() != (len(payload) > 0 && payload[0] == '{') {
		t.Errorf("the payload %s is an object: %t", payload, m.HasObject())
	}
	if m.HasErrors() {
		checkList(t, m.Payload, payload)
	} else if len(payload) > 0 && payload[0] == '[' {
		checkList(t, nil, payload)
	}

	whole := m.Append(nil)
	back, err := ReadMessage(whole, nil)
	if err != nil || back.Type != m.Type || back.ID != m.ID || !bytes.Equal(back.Payload, m.Payload) || (back.Payload == nil) != (m.Payload == nil) {
		t.Errorf("ReadMessage(%s) = %+v, %v, want %+v", whole, back, err, m)
	}
	if m.Payload != nil {
		if parts := append(append(m.AppendHead(nil), m.Payload...), MessageTail...); !bytes.Equal(parts, whole) {
			t.Errorf("the message in parts is %s, want %s", parts, whole)
		}
	}
}

// checkList checks got, the text of a list of one element or more, or nil for any other
// value, and the text of its first element, by raw, what a reference reader has found.
func checkList(t *testing.T, got []byte, raw json.RawMessage) {
	t.Helper()
	var list []json.RawMessage
	if len(raw) > 0 && raw[0] == '[' {
		if err := json.Unmarshal(raw, &list); err != nil {
			t.Fatalf("the reference reads no list in %s: %v", raw, err)
		}
	}
	switch {
	case len(list) == 0 && got != nil:
		t.Errorf("the list is %s, where the reference finds %s", got, raw)
	case len(list) == 0:
	case !bytes.Equal(got, raw):
		t.Errorf("the list is %s, where the reference finds %s", got, raw)
	case !bytes.Equal(FirstOf(got), list[0]):
		t.Errorf("the first element of %s is %s, where the reference finds %s", got, FirstOf(got), list[0])
	}
}

// isNull reports whether raw is the JSON null.
func isNull(raw json.RawMessage) bool { return string(raw) == "null" }
