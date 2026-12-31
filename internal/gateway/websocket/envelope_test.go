// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package websocket

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
)

// sessionID is the identifier of the examples in
// docs/architecture/07-multi-protocol.md "Envelope format".
const sessionID = "01K5ZQ8M2V3T9B7C4D6E8F0G1H"

// TestEnvelopeLimit checks the longest envelope of a shared connection for the
// messages that limits.maxChunkBytes allows.
func TestEnvelopeLimit(t *testing.T) {
	for _, tt := range []struct {
		most int64
		want int
	}{
		{1 << 20, 6176 << 10},
		{4 << 20, 24608 << 10},
		{100_000, 624 << 10},
		{32 << 10, 224 << 10},
		{1 << 30, 1<<31 - 8<<10},
	} {
		if got := envelopeLimit(tt.most); got != tt.want {
			t.Errorf("envelopeLimit(%d) = %d, want %d", tt.most, got, tt.want)
		}
	}
}

// TestEnvelopeFitsItsLimit checks that every message within the cap has an
// envelope within the limit: each one the Node writes, whose bound is the one an
// Upstream reads by, and each one of an Upstream, whichever characters of a text
// its serializer escapes.
func TestEnvelopeFitsItsLimit(t *testing.T) {
	const most = 1 << 20
	limit := envelopeLimit(most)
	fill := func(s string) string { return strings.Repeat(s, most/len(s)) }
	for _, tt := range []struct {
		name, data string
		text       bool
	}{
		{"a plain text", fill("a"), true},
		{"a text of control characters", fill("\x01"), true},
		{"a text of quotes", fill(`"`), true},
		{"a text of characters of three bytes", fill("\u4e2d"), true},
		{"bytes", fill("\xfb\xef\xbe"), false},
	} {
		if n := len(whole(t, []byte(tt.data), tt.text, pieceSize)); n > limit {
			t.Errorf("the Node's envelope of %s at the cap has %d bytes, over the limit of %d", tt.name, n, limit)
		}
	}
	others := len(`{ "type": "message", "session": "", "data": "", "binary": true }`) + len(sessionID)
	for _, tt := range []struct {
		name, data string
	}{
		{"every letter escaped", strings.Repeat(`\u0061`, most)},
		{"control characters", strings.Repeat(`\u0001`, most)},
		{"characters of two bytes escaped", strings.Repeat(`\u00e9`, most/2)},
		{"characters of three bytes escaped", strings.Repeat(`\u4e2d`, most/3)},
		{"characters of four bytes escaped", strings.Repeat(`\ud83d\ude00`, most/4)},
		{"base64 with every slash escaped", strings.Repeat(`\/`, base64.StdEncoding.EncodedLen(most))},
	} {
		if n := others + len(tt.data); n > limit {
			t.Errorf("an Upstream's envelope at the cap with %s has %d bytes, over the limit of %d", tt.name, n, limit)
		}
	}
}

// TestEnvelopeRead checks the envelopes of an Upstream that the Node takes: the
// members in any order and spelling, with what may be left out.
func TestEnvelopeRead(t *testing.T) {
	const id = `"session":"` + sessionID + `"`
	for _, tt := range []struct {
		name, text string
		kind       kind
		session    string
		payload    string
		binary     bool
		close      Close
	}{
		{"a text message", `{"type": "message", ` + id + `, "data": "hello"}`, kindMessage, sessionID, "hello", false, Close{}},
		{"a binary message", `{"type": "message", ` + id + `, "data": "AAEC/w==", "binary": true}`, kindMessage, sessionID, "\x00\x01\x02\xff", true, Close{}},
		{"the end of a session", `{"type": "close", ` + id + `, "code": 1000, "reason": ""}`, kindClose, sessionID, "", false, Close{Code: 1000}},
		{"without whitespace", `{"type":"message",` + id + `,"data":"a"}`, kindMessage, sessionID, "a", false, Close{}},
		{"with whitespace around everything", " \r\n\t{ \"type\" : \"message\" , \"session\" : \"" + sessionID + "\" , \"data\" : \"a\" } \n", kindMessage, sessionID, "a", false, Close{}},
		{"the members in another order", `{"binary":true,"data":"YQ==",` + id + `,"type":"message"}`, kindMessage, sessionID, "a", true, Close{}},
		{"names and a type with escape sequences", `{"\u0074ype":"mess\u0061ge",` + id + `,"d\u0061ta":"a"}`, kindMessage, sessionID, "a", false, Close{}},
		{"a text that says that it is not binary", `{"type":"message",` + id + `,"data":"YQ==","binary":false}`, kindMessage, sessionID, "YQ==", false, Close{}},
		{"an empty text", `{"type":"message",` + id + `,"data":""}`, kindMessage, sessionID, "", false, Close{}},
		{"empty binary data", `{"type":"message",` + id + `,"data":"","binary":true}`, kindMessage, sessionID, "", true, Close{}},
		{"a text with every escape sequence", `{"type":"message",` + id + `,"data":"\"\\\/\b\f\n\r\t\u0000\u00e9\ud83d\ude00é😀"}`, kindMessage, sessionID, "\"\\/\b\f\n\r\t\x00é😀é😀", false, Close{}},
		{"base64 with escape sequences", `{"type":"message",` + id + `,"data":"AAEC\/w=\u003d","binary":true}`, kindMessage, sessionID, "\x00\x01\x02\xff", true, Close{}},
		{"a session with escape sequences", `{"type":"message","session":"\u00301K5ZQ8M2V3T9B7C4D6E8F0G1\u0048","data":"a"}`, kindMessage, sessionID, "a", false, Close{}},
		{"an identifier the Node never gave", `{"type":"message","session":"room 7","data":"a"}`, kindMessage, "room 7", "a", false, Close{}},
		{"no reason", `{"type":"close",` + id + `,"code":4001}`, kindClose, sessionID, "", false, Close{Code: 4001}},
		{"a reason", `{"type":"close",` + id + `,"code":4001,"reason":"b\u00fde"}`, kindClose, sessionID, "", false, Close{Code: 4001, Reason: "býe"}},
		{"a code in another spelling", `{"type":"close",` + id + `,"code":1.0e3,"reason":"bye"}`, kindClose, sessionID, "", false, Close{Code: 1000, Reason: "bye"}},
		{"a close without a code of its own", `{"type":"close",` + id + `,"code":1005,"reason":"bye"}`, kindClose, sessionID, "", false, Close{Code: CodeNoStatus}},
		{"the code of a lost connection", `{"type":"close",` + id + `,"code":1006,"reason":"bye"}`, kindClose, sessionID, "", false, Close{Code: CodeInternal}},
		{"the code of a TLS failure", `{"type":"close",` + id + `,"code":1015,"reason":"bye"}`, kindClose, sessionID, "", false, Close{Code: CodeInternal}},
		{"a code nobody defined", `{"type":"close",` + id + `,"code":2000,"reason":"bye"}`, kindClose, sessionID, "", false, Close{Code: CodeInternal}},
		{"no code at all", `{"type":"close",` + id + `,"code":-1}`, kindClose, sessionID, "", false, Close{Code: CodeInternal}},
		{"a code no close frame has room for", `{"type":"close",` + id + `,"code":66536,"reason":"bye"}`, kindClose, sessionID, "", false, Close{Code: CodeInternal}},
		{"a code that is no whole number", `{"type":"close",` + id + `,"code":1000.5}`, kindClose, sessionID, "", false, Close{Code: CodeInternal}},
		{"a reason as long as a close frame has room for", `{"type":"close",` + id + `,"code":1000,"reason":"` + strings.Repeat("a", 123) + `"}`, kindClose, sessionID, "", false, Close{Code: 1000, Reason: strings.Repeat("a", 123)}},
		{"a longer reason", `{"type":"close",` + id + `,"code":1000,"reason":"` + strings.Repeat("a", 122) + `éa"}`, kindClose, sessionID, "", false, Close{Code: 1000, Reason: strings.Repeat("a", 122)}},
		{"a longer reason with escape sequences", `{"type":"close",` + id + `,"code":1000,"reason":"` + strings.Repeat(`\u00e9`, 62) + `"}`, kindClose, sessionID, "", false, Close{Code: 1000, Reason: strings.Repeat("é", 61)}},
	} {
		e, err := newCodec().decode([]byte(tt.text))
		if err != nil {
			t.Errorf("%s: %v", tt.name, err)
			continue
		}
		if e.kind != tt.kind || string(e.session) != tt.session || e.close != tt.close || e.data.binary != tt.binary {
			t.Errorf("%s reads as type %d for %q, binary %t, close %v, want type %d for %q, binary %t, close %v",
				tt.name, e.kind, e.session, e.data.binary, e.close, tt.kind, tt.session, tt.binary, tt.close)
		}
		if tt.kind != kindMessage {
			continue
		}
		if n := e.data.size(); n != len(tt.payload) {
			t.Errorf("%s has a payload of %d bytes, want %d", tt.name, n, len(tt.payload))
		}
		if err := e.data.check(); err != nil {
			t.Errorf("%s does not pass the check: %v", tt.name, err)
		}
		if got, err := e.data.decode(); err != nil || string(got) != tt.payload || cap(got) > len(got)+7 {
			t.Errorf("%s holds %q in %d bytes, %v, want %q", tt.name, got, cap(got), err, tt.payload)
		}
	}
}

// TestEnvelopeWithHalfAPair checks the text of an Upstream that cuts one by its UTF-16
// units, as a program in JavaScript does that shortens a name: half of a surrogate pair
// is U+FFFD, wherever it stands, and everything around it stays what it is.
func TestEnvelopeWithHalfAPair(t *testing.T) {
	for _, tt := range []struct{ name, data, want string }{
		{"the first half at the end", `a\ud83d`, "a\ufffd"},
		{"the first half alone", `\ud83d`, "\ufffd"},
		{"the second half at the beginning", `\ude00a`, "\ufffda"},
		{"the first half before a whole pair", `\ud83d\ud83d\ude00`, "\ufffd😀"},
		{"the second half behind a whole pair", `\ud83d\ude00\ude00`, "😀\ufffd"},
		{"both halves the wrong way round", `\ude00\ud83d`, "\ufffd\ufffd"},
		{"in capitals", `\uD83D\uDBFF\uDFFF`, "\ufffd\U0010ffff"},
		{"before another escape sequence", `\ud83d\n\ud83d\u0041\ud83d\"`, "\ufffd\n\ufffdA\ufffd\""},
		{"behind a backslash", `\\\ud83d`, "\\\ufffd"},
		{"beside its own spelling", `\ud83d\\ud83d`, "\ufffd\\ud83d"},
		{"among other characters", `é\ud83d😀\ud7ff\ue000`, "é\ufffd😀\ud7ff\ue000"},
	} {
		text := `{"type":"message","session":"` + sessionID + `","data":"` + tt.data + `"}`
		e, err := newCodec().decode([]byte(text))
		if err != nil {
			t.Errorf("%s: %v", tt.name, err)
			continue
		}
		if got, err := e.data.decode(); err != nil || string(got) != tt.want || e.data.size() != len(tt.want) || string(e.session) != sessionID {
			t.Errorf("%s reads as %q of %d bytes, %v, want %q", tt.name, got, e.data.size(), err, tt.want)
		}
	}
	e, err := newCodec().decode([]byte(`{"type":"close","session":"a","code":4001,"reason":"no room for \ud83d"}`))
	if want := (Close{Code: 4001, Reason: "no room for \ufffd"}); err != nil || e.close != want {
		t.Errorf("a reason with one closes with %v, %v, want %v", e.close, err, want)
	}
	for _, text := range []string{
		`{"type":"message","session":"a","data":"\ud83d\ud83"}`,
		`{"type":"message","session":"a","data":"\ud83d\u"}`,
		`{"type":"message","session":"a","data":"\ud83d\`,
		`{"type":"message","session":"a","data":"\ud83d","data":"b"}`,
		`{"type":"message","session":"a","data":"\ud83d","\ud83d":"b"}`,
	} {
		if e, err := newCodec().decode([]byte(text)); !errors.Is(err, errEnvelope) {
			t.Errorf("%s: %v, %v, want %v", text, e, err, errEnvelope)
		}
	}
}

// TestEnvelopeRefused checks what is no envelope of an Upstream: each of these
// ends the shared connection.
func TestEnvelopeRefused(t *testing.T) {
	const id = `"session":"` + sessionID + `"`
	for _, tt := range []struct {
		name, text string
		want       error
	}{
		{"nothing", ``, errEnvelope},
		{"no JSON", `hello`, errEnvelope},
		{"a text that breaks off", `{"type":"message",` + id + `,"data":"a"`, errEnvelope},
		{"two envelopes in one message", `{"type":"message",` + id + `,"data":"a"}{"type":"message",` + id + `,"data":"b"}`, errEnvelope},
		{"an array of envelopes", `[{"type":"message",` + id + `,"data":"a"}]`, errEnvelope},
		{"a string", `"message"`, errEnvelope},
		{"an empty object", `{}`, errKind},
		{"no type", `{` + id + `,"data":"a"}`, errKind},
		{"an unknown type", `{"type":"ping",` + id + `}`, errKind},
		{"a type in capitals", `{"type":"MESSAGE",` + id + `,"data":"a"}`, errKind},
		{"a type that is no string", `{"type":2,` + id + `,"data":"a"}`, errKind},
		{"a session the Upstream opens", `{"type":"open",` + id + `,"route":"chat-ws","consumer":null,"path":"/"}`, errOpen},
		{"no session", `{"type":"message","data":"a"}`, errAbsent},
		{"a session that is no string", `{"type":"message","session":7,"data":"a"}`, errValue},
		{"a session of null", `{"type":"message","session":null,"data":"a"}`, errValue},
		{"a message without data", `{"type":"message",` + id + `}`, errAbsent},
		{"data that is no string", `{"type":"message",` + id + `,"data":1}`, errValue},
		{"data that is an object", `{"type":"message",` + id + `,"data":{}}`, errEnvelope},
		{"binary that is no boolean", `{"type":"message",` + id + `,"data":"YQ==","binary":"true"}`, errValue},
		{"binary of null", `{"type":"message",` + id + `,"data":"a","binary":null}`, errValue},
		{"a misspelled member", `{"type":"message",` + id + `,"data":"YQ==","binnary":true}`, errMember},
		{"a member in capitals", `{"type":"message",` + id + `,"data":"YQ==","Binary":true}`, errMember},
		{"a member of its own", `{"type":"message",` + id + `,"data":"a","sent":"2026-12-26"}`, errMember},
		{"a message with the members of a close", `{"type":"message",` + id + `,"data":"a","code":1000}`, errMember},
		{"a close with the members of a message", `{"type":"close",` + id + `,"code":1000,"data":"a"}`, errMember},
		{"a close without a code", `{"type":"close",` + id + `,"reason":"bye"}`, errAbsent},
		{"a code that is no number", `{"type":"close",` + id + `,"code":"1000"}`, errValue},
		{"a code of null", `{"type":"close",` + id + `,"code":null}`, errValue},
		{"a reason that is no string", `{"type":"close",` + id + `,"code":1000,"reason":7}`, errValue},
		{"a reason of null", `{"type":"close",` + id + `,"code":1000,"reason":null}`, errValue},
		{"the type twice", `{"type":"message","type":"message",` + id + `,"data":"a"}`, errEnvelope},
		{"the data twice", `{"type":"message",` + id + `,"data":"a","data":"b"}`, errEnvelope},
		{"the session twice, once with an escape sequence", `{"type":"message",` + id + `,"sessi\u006fn":"` + sessionID + `","data":"a"}`, errEnvelope},
		{"a line break in a string", `{"type":"message",` + id + ",\"data\":\"a\nb\"}", errEnvelope},
		{"bytes that are not UTF-8", `{"type":"message",` + id + ",\"data\":\"\xff\"}", errEnvelope},
		{"more members than any envelope has", `{` + strings.Repeat(`"a":0,`, 1<<10) + `"type":"message"}`, errEnvelope},
	} {
		if e, err := newCodec().decode([]byte(tt.text)); !errors.Is(err, tt.want) {
			t.Errorf("%s: %v, %v, want %v", tt.name, e, err, tt.want)
		}
	}
}

// TestEnvelopeBase64 checks which binary data is base64: that of the standard
// alphabet with its padding (RFC 4648 section 4) and nothing else in it. A
// message that somebody gets and one that nobody does are held to the same.
func TestEnvelopeBase64(t *testing.T) {
	long := bytes.Repeat([]byte{0xfb, 0xef, 0xbe}, 5<<10)
	for _, tt := range []struct {
		name, data string
		want       []byte
	}{
		{"nothing", "", []byte{}},
		{"a byte", "/w==", []byte{0xff}},
		{"two bytes", "//8=", []byte{0xff, 0xff}},
		{"three bytes", "////", []byte{0xff, 0xff, 0xff}},
		{"many bytes", base64.StdEncoding.EncodeToString(long), long},
		{"many bytes and one more", base64.StdEncoding.EncodeToString(append(long[:len(long):len(long)], 1)), append(long[:len(long):len(long)], 1)},
		{"no padding", "/w", nil},
		{"half of the padding", "/w=", nil},
		{"only padding", "====", nil},
		{"padding that is too long", "/w======", nil},
		{"one character more", "////A", nil},
		{"the alphabet for URLs", "__-_", nil},
		{"a character of no alphabet", "//*/", nil},
		{"bits behind the last byte", "/x==", nil},
		{"data behind the padding", "/w==////", nil},
		{"data behind the padding of the first piece", base64.StdEncoding.EncodeToString(long[:3<<10-1]) + "////", nil},
		{"a wrong character behind the first piece", base64.StdEncoding.EncodeToString(long)[:5<<10] + "//*/", nil},
		{"line breaks", `////\r\n////`, nil},
		{"four of them", `\n\n\n\n////`, nil},
		{"a space", "//// ////", nil},
	} {
		text := `{"type":"message","session":"a","binary":true,"data":"` + tt.data + `"}`
		e, err := newCodec().decode([]byte(text))
		if err != nil {
			t.Errorf("%s: %v", tt.name, err)
			continue
		}
		checked := e.data.check()
		got, err := e.data.decode()
		if (checked == nil) != (err == nil) {
			t.Errorf("%s: the check says %v, and decoding %v", tt.name, checked, err)
		}
		switch {
		case tt.want == nil:
			if !errors.Is(err, errBase64) || !errors.Is(err, errEnvelope) || !errors.Is(checked, errBase64) {
				t.Errorf("%s reads as %d bytes, %v and %v, want %v", tt.name, len(got), err, checked, errBase64)
			}
		case err != nil || !bytes.Equal(got, tt.want):
			t.Errorf("%s reads as %d bytes, %v, want %d", tt.name, len(got), err, len(tt.want))
		}
	}
}

// TestOpenEnvelopeNamesTheSubprotocol checks the last member of an open envelope, which is
// always there: the subprotocol that the client got, as the client wrote it, or null. It
// is settled in the memory that the envelope has by then, whichever it is.
func TestOpenEnvelopeNamesTheSubprotocol(t *testing.T) {
	const long = "a.subprotocol.with.a.name.of.many.parts.v12"
	for _, tt := range []struct {
		name   string
		offers []string
		got    string
		want   string
	}{
		{"no offer", nil, "", `null`},
		{"none of those that it offers", []string{"chat.v1", long}, "", `null`},
		{"none, where the offer is shorter than null", []string{"a"}, "", `null`},
		{"an offer shorter than null", []string{"a"}, "a", `"a"`},
		{"the first one", []string{"chat.v2", "chat.v1"}, "chat.v2", `"chat.v2"`},
		{"the longest one", []string{"chat.v2", long, "chat.v1"}, long, `"` + long + `"`},
		{"one behind the longest", []string{"chat.v2", long, "chat.v1"}, "chat.v1", `"chat.v1"`},
		{"one that a Policy wrote in another case", []string{long, "chat.v1"}, "Chat.V1", `"chat.v1"`},
		{"one of two that differ in their case", []string{"CHAT.V1", "chat.v1", "Chat.V1"}, "chat.v1", `"chat.v1"`},
		{"one that takes escapes", []string{`a"\b`, "chat.v1"}, `a"\b`, `"a\"\\b"`},
		{"one that is not UTF-8", []string{"caf\xe9", "chat"}, "caf\xe9", `"caf%E9"`},
	} {
		b := new(allocs.Ledger)
		open, err := introduction{route: "r", path: "/", offers: tt.offers}.envelope(sessionID, 1<<20, b)
		if err != nil {
			t.Fatalf("%s: %v", tt.name, err)
		}
		memory := &open.text[0]
		got := open.settle(tt.got)
		if want := `{"type":"open","session":"` + sessionID + `","route":"r","consumer":null,"claims":{},"path":"/","subprotocol":` + tt.want + `}`; string(got) != want {
			t.Errorf("%s: the open envelope is %s, want %s", tt.name, got, want)
		}
		if n := int64(sizeOf(got)); &got[0] != memory || n != b.Reserved {
			t.Errorf("%s: the envelope is in %d bytes of its own, want it in the %d that are reserved", tt.name, n, b.Reserved)
		}
	}
	// The longest one counts, since the client may still get it.
	o := introduction{route: "r", path: "/", offers: []string{"chat.v1", long}}
	open, err := o.envelope(sessionID, 1<<20, new(allocs.Ledger))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = o.envelope(sessionID, len(open.text), new(allocs.Ledger)); err != nil {
		t.Errorf("an envelope at the limit with the longest subprotocol = %v", err)
	}
	if _, err = o.envelope(sessionID, len(open.text)-1, new(allocs.Ledger)); !errors.Is(err, jsonval.ErrOutputTooLarge) {
		t.Errorf("an envelope over the limit with the longest subprotocol = %v, want %v", err, jsonval.ErrOutputTooLarge)
	}
}

// TestEnvelopesWritten checks the text of the envelopes the Node writes: every
// member of the type, in the order of the document, and nothing else.
func TestEnvelopesWritten(t *testing.T) {
	for _, tt := range []struct {
		name string
		say  introduction
		want string
	}{
		{
			"an identity",
			introduction{route: "chat-ws", consumer: "partner-app", claims: []claim{{"sub", "user-42"}}, path: "/v1/chat/ws?room=7"},
			`"route":"chat-ws","consumer":"partner-app","claims":{"sub":"user-42"},"path":"/v1/chat/ws?room=7"`,
		},
		{
			"nobody",
			introduction{route: "chat-ws", path: "/"},
			`"route":"chat-ws","consumer":null,"claims":{},"path":"/"`,
		},
		{
			"claims of every kind",
			introduction{route: "r", consumer: "c", claims: []claim{
				{"roles", []any{"a", "b"}},
				{"address", map[string]any{"zip": json.Number("08001"[1:]), "city": "Zürich"}},
				{"level", json.Number("1.50")},
				{"admin", false},
				{"none", nil},
				{`a "name"`, "a\nb"},
			}, path: "/"},
			`"route":"r","consumer":"c","claims":{"roles":["a","b"],"address":{"city":"Zürich","zip":8001},"level":1.50,"admin":false,"none":null,"a \"name\"":"a\nb"},"path":"/"`,
		},
		{
			"a path with quotes and a query that is not UTF-8",
			introduction{route: "r", path: "/a%22?q=\"é\xffb\xc3"},
			`"route":"r","consumer":null,"claims":{},"path":"/a%22?q=\"é%FFb%C3"`,
		},
	} {
		open, err := tt.say.envelope(sessionID, 1<<20, new(allocs.Ledger))
		if err != nil {
			t.Fatalf("the open envelope of %s: %v", tt.name, err)
		}
		if got, want := open.settle(""), `{"type":"open","session":"`+sessionID+`",`+tt.want+`,"subprotocol":null}`; string(got) != want {
			t.Errorf("the open envelope of %s = %s, want %s", tt.name, got, want)
		}
	}
	if _, err := (introduction{claims: []claim{{"sub", make(chan int)}}}).envelope(sessionID, 1<<20, new(allocs.Ledger)); err == nil {
		t.Error("an open envelope with a claim that has no JSON is written")
	}
	for _, tt := range []struct {
		name string
		say  Close
		want string
	}{
		{"a code with a reason", Close{Code: 4001, Reason: `the "end"`}, `"code":4001,"reason":"the \"end\""}`},
		{"no reason", Close{Code: CodeNormal}, `"code":1000,"reason":""}`},
		{"no code", Close{Code: CodeNoStatus}, `"code":1005,"reason":""}`},
		{"no close frame", Close{Code: CodeLost}, `"code":1006,"reason":""}`},
		{"a reason too long", Close{Code: CodeInternal, Reason: strings.Repeat("a", 122) + "é"}, `"code":1011,"reason":"` + strings.Repeat("a", 122) + `"}`},
		{"a reason that is not UTF-8", Close{Code: CodeInternal, Reason: "a\xff"}, `"code":1011,"reason":"a�"}`},
	} {
		got, err := appendClose(nil, sessionID, tt.say)
		if want := `{"type":"close","session":"` + sessionID + `",` + tt.want; err != nil || string(got) != want {
			t.Errorf("the close envelope with %s = %s, %v, want %s", tt.name, got, err, want)
		}
	}
	for _, tt := range []struct {
		name, data string
		text       bool
		want       string
	}{
		{"a text", "a\"b\\c/\x00\n<é😀", true, `"data":"a\"b\\c/\u0000\n<é😀"}`},
		{"an empty text", "", true, `"data":""}`},
		{"bytes", "\x00\x01\x02\xff", false, `"data":"AAEC/w==","binary":true}`},
		{"no bytes", "", false, `"data":"","binary":true}`},
	} {
		if got, want := whole(t, []byte(tt.data), tt.text, 1<<10), `{"type":"message","session":"`+sessionID+`",`+tt.want; got != want {
			t.Errorf("the envelope of %s = %s, want %s", tt.name, got, want)
		}
	}
}

// whole returns the message envelope of data that is written in pieces of limit
// bytes at most, and fails for a piece that is longer or takes nothing.
func whole(tb testing.TB, data []byte, text bool, limit int) string {
	tb.Helper()
	var out []byte
	b := appendMessage(nil, sessionID)
	for rest := data; ; {
		had, left := len(b), len(rest)
		var err error
		if b, rest, err = appendData(b, rest, text, limit); err != nil {
			tb.Fatalf("a piece of %q: %v", data, err)
		}
		if len(b) > limit {
			tb.Fatalf("a piece of %d bytes, over the limit of %d", len(b), limit)
		}
		if len(rest) == 0 {
			return string(append(out, appendMessageEnd(b, text)...))
		}
		if had == 0 && len(rest) == left {
			tb.Fatalf("a piece of %d bytes takes nothing of the %d left", limit, left)
		}
		out, b = append(out, b...), b[:0]
	}
}

// TestEnvelopeInPieces checks that a message comes out the same whatever pieces
// it is written in: texts go in whole characters and stay within a piece however
// much their escape sequences take, and base64 in whole groups.
func TestEnvelopeInPieces(t *testing.T) {
	for _, tt := range []struct {
		name string
		data string
		text bool
	}{
		{"a plain text", strings.Repeat("abcdefgh", 100), true},
		{"characters of every length", strings.Repeat("aé€😀", 100), true},
		{"nothing but control characters", strings.Repeat("\x01", 300), true},
		{"quotes among letters", strings.Repeat("ab\"cd\\", 100), true},
		{"escape sequences behind letters", strings.Repeat("a", 90) + strings.Repeat("\x02", 90), true},
		{"bytes", strings.Repeat("\xff\x00\x10", 100), false},
		{"bytes that need padding", strings.Repeat("\xff\x00\x10", 100) + "a", false},
	} {
		want := whole(t, []byte(tt.data), tt.text, 1<<20)
		for limit := 80; limit < 140; limit++ {
			if got := whole(t, []byte(tt.data), tt.text, limit); got != want {
				t.Errorf("%s in pieces of %d bytes = %s, want %s", tt.name, limit, got, want)
			}
		}
		e, err := newCodec().decode([]byte(want))
		if err != nil {
			t.Errorf("%s: the Node does not read its own envelope: %v", tt.name, err)
			continue
		}
		if got, err := e.data.decode(); err != nil || string(got) != tt.data {
			t.Errorf("%s comes back as %q, %v", tt.name, got, err)
		}
	}
}

// TestEnvelopeKeepsNoText checks that what a close envelope says stays as it was
// once the next envelope is read into the same memory.
func TestEnvelopeKeepsNoText(t *testing.T) {
	c := newCodec()
	text := []byte(`{"type":"close","session":"a","code":4000,"reason":"first"}`)
	e, err := c.decode(text)
	if err != nil {
		t.Fatal(err)
	}
	copy(text, `{"type":"close","session":"b","code":4001,"reason":"other"}`)
	if _, err := c.decode(text); err != nil {
		t.Fatal(err)
	}
	if want := (Close{Code: 4000, Reason: "first"}); e.close != want {
		t.Errorf("the first close = %v, want %v", e.close, want)
	}
}

// FuzzEnvelope: whatever an Upstream sends as an envelope, the Node reads what a
// lenient reader of JSON does or refuses it, the check of a payload agrees with
// its decoding, which takes the memory it said, and a message of any payload
// comes back from the envelope the Node writes for it. What the Node keeps of an
// envelope that is too long says the same of whose it is.
func FuzzEnvelope(f *testing.F) {
	for _, s := range []string{
		`{"type":"message","session":"a","data":"hello"}`,
		`{"type":"message","session":"a","data":"AAEC\/w==","binary":true}`,
		`{"type":"message","session":"a","data":"AAEC/x==","binary":true}`,
		`{"type":"message","session":"a","data":"\ud83d\ude00\"","binary":false}`,
		`{"type":"message","session":"\uDC00","data":"\\\ud83d\ud83d\ude00\\ud83d\ude00\ud83"}`,
		`{"type":"close","session":"a","code":1005,"reason":"bye"}`,
		`{"type":"close","session":"a","code":1e3}`,
		`{"type":"open","session":"a"}`,
		`{"type":"message","session":"a","data":"a","data":"b"}`,
		"\x00\"\\\xff",
	} {
		f.Add([]byte(s), uint8(0))
		f.Add([]byte(s), uint8(200))
		f.Add([]byte(strings.Replace(s, `"data":"`, `"data": \n "`+strings.Repeat(`\"a`, maxString), 1)), uint8(6))
	}
	f.Fuzz(func(t *testing.T, b []byte, limit uint8) {
		readAlike(t, b)
		skimAlike(t, b, int(limit)+1)
		for _, text := range []bool{true, false} {
			if text && !utf8.Valid(b) {
				continue
			}
			e, err := newCodec().decode([]byte(whole(t, b, text, 80+int(limit))))
			if err != nil {
				t.Fatalf("the Node does not read its envelope of %q: %v", b, err)
			}
			if got, err := e.data.decode(); err != nil || !bytes.Equal(got, b) || e.data.binary == text {
				t.Errorf("%q comes back as %q, %v", b, got, err)
			}
		}
	})
}

// readAlike checks what the Node reads in b against encoding/json, which takes
// every envelope and more.
func readAlike(t *testing.T, b []byte) {
	t.Helper()
	var want struct {
		Type, Session, Data, Reason string
		Binary                      bool
		Code                        json.Number
	}
	lenient := json.Unmarshal(b, &want)
	e, err := newCodec().decode(bytes.Clone(b))
	if err != nil {
		return
	}
	if lenient != nil {
		t.Fatalf("the Node takes %q, which is refused with %v", b, lenient)
	}
	if string(e.session) != want.Session {
		t.Errorf("%q is for %q, want %q", b, e.session, want.Session)
	}
	switch e.kind {
	case kindClose:
		if want.Type != "close" || len(e.close.Reason) > maxReason || !strings.HasPrefix(want.Reason, e.close.Reason) {
			t.Errorf("%q closes with %v", b, e.close)
		}
	case kindMessage:
		checked := e.data.check()
		got, err := e.data.decode()
		if (checked == nil) != (err == nil) {
			t.Errorf("%q: the check says %v, and decoding %v", b, checked, err)
		}
		if err != nil {
			return
		}
		data := []byte(want.Data)
		if want.Binary {
			if data, err = base64.StdEncoding.DecodeString(want.Data); err != nil {
				t.Errorf("%q has data that is refused with %v", b, err)
			}
		}
		if want.Type != "message" || e.data.binary != want.Binary || !bytes.Equal(got, data) || e.data.size() != len(got) {
			t.Errorf("%q holds %q of %d bytes, binary %t, want %q", b, got, e.data.size(), e.data.binary, data)
		}
	default:
		t.Errorf("%q is an envelope of type %d", b, e.kind)
	}
}

// skimAlike checks what a skimmer that gets b in pieces of n bytes leaves of it
// against b itself: the same envelope but for strings no envelope needs whole,
// and as long as it dropped none, the same verdict.
func skimAlike(t *testing.T, b []byte, n int) {
	t.Helper()
	var s skimmer
	dropped := false
	for piece := range slices.Chunk(b, n) {
		s.add(piece)
		dropped = dropped || s.long
	}
	got, skimmed := s.envelope(newCodec())
	want, err := newCodec().decode(bytes.Clone(b))
	switch {
	case len(s.text) > maxSkimmed:
		t.Errorf("%d bytes are left of %q", len(s.text), b)
	case s.full:
	case err == nil && (skimmed != nil || got.kind != want.kind || got.close.Code != want.close.Code || !bytes.Equal(got.session, want.session)):
		t.Errorf("%q is left of %q: type %d for %q, %v, want type %d for %q", s.text, b, got.kind, got.session, skimmed, want.kind, want.session)
	case err != nil && skimmed == nil && !dropped && !s.long && len(b) <= maxString:
		t.Errorf("%q is left of %q, which is refused with %v", s.text, b, err)
	}
}
