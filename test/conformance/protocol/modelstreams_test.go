// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package protocol

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"hash/crc32"
	"io"
	"mime"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/quic-go/quic-go/http3"
	"golang.org/x/net/http2"

	"github.com/ravindu-rev/ruralz/internal/testkit/mockai"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// caseStreamWaits checks that the client gets what a model writes as it comes, in the framing
// of every API: the first word while the provider still holds back the second.
func caseStreamWaits(t *testing.T, n *dialectNode) {
	for _, c := range modelRequests(true) {
		t.Run(c.name, func(t *testing.T) {
			eachProto(t, servedProtos(), func(t *testing.T, p proto) {
				ctx, gate := guard(t, exchangeGuard), mockai.NewGate()
				defer gate.Open()
				n.enqueue(t, c.dialect, mockai.Generate, mockai.Answer{Text: []string{"one ", "two"}, Holds: []mockai.Hold{{At: mockai.AfterPiece(1), Gate: gate}}})
				s := n.openStream(ctx, t, p, c.request(string(c.dialect)))
				for !bytes.Contains(readable(t, s.got), []byte("one ")) && s.end == nil {
					s.read(ctx)
				}
				first := string(s.got)
				if s.status != http.StatusOK || s.end != nil || bytes.Contains(readable(t, s.got), []byte("two")) {
					t.Fatalf("%v: %d %s (%v), want the first word alone", s, s.status, brief(s.got), s.end)
				}
				gate.Open()
				whole := s.rest(ctx)
				n.top.Capture("client", []byte(whole))
				if !strings.HasPrefix(whole, first) || !bytes.Contains(readable(t, []byte(whole)), []byte("two")) || !errors.Is(s.end, io.EOF) {
					t.Errorf("%v: the stream goes on with %s (%v), want the second word and the end", s, brief([]byte(whole)), s.end)
				}
			})
		})
	}
}

// failed sends c over p, whose answer has begun when it fails with code: the client has to
// get the error in one more event of the stream, as its API has one, and the end of a whole
// response, and the code has to be in the access record. It returns what came before the
// error.
func (n *dialectNode) failed(t *testing.T, p proto, c modelRequest, code string) string {
	t.Helper()
	trace := newTraceID(t)
	r := n.do(t, p, c.request(string(c.dialect), [2]string{"Traceparent", "00-" + trace + "-00f067aa0ba902b7-01"}))
	if r.Status != http.StatusOK || r.Broken != nil || r.WasReset {
		t.Fatalf("response %v, want a whole one that has begun as an answer", r)
	}
	before, event, doc := lastEvent(t, r)
	all := wantAPIError(t, c.api, doc, http.StatusBadGateway, code, "")
	want := "error"
	switch c.api {
	case string(v1alpha1.AIDialectGemini), string(v1alpha1.AIDialectOllama):
		want = ""
	case string(v1alpha1.AIDialectBedrock):
		want = "modelStreamErrorException"
	case responsesAPI:
		// An error is an event with the next number.
		next := float64(bytes.Count(before, []byte(`"sequence_number":`)))
		if all["type"] != "error" || all["sequence_number"] != next || all["message"] == nil {
			t.Errorf("the client of %s reads %s, want an error event with the number %v", c.api, doc, next)
		}
	}
	if event != want {
		t.Errorf("the error is an event of the name %q, want %q", event, want)
	}
	if rec := n.record(t, trace); rec["code"] != code || rec["status"] != float64(http.StatusOK) {
		t.Errorf("access record %v, want 200 and %s", rec, code)
	}
	return string(before)
}

// lastEvent cuts the last event off the stream in r: the last message of an AWS event
// stream, the last line of an NDJSON stream or the last element of an array. It returns what
// stands before it, the name of the event, if it has one, and the document in it.
func lastEvent(t testing.TB, r *response) (before []byte, name string, doc []byte) {
	t.Helper()
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil {
		t.Fatal(err)
	}
	stream := r.Body
	last := func(end string) []byte {
		events := bytes.SplitAfter(stream, []byte(end))
		if n := len(events) - 2; n > 0 && len(events[n+1]) == 0 {
			before = bytes.Join(events[:n], nil)
			return bytes.TrimSuffix(events[n], []byte(end))
		}
		t.Fatalf("the stream %s of the type %s has no last event", brief(r.Body), media)
		return nil
	}
	switch media {
	case eventStreamType:
		// Google ends its lines as HTTP does.
		stream = bytes.ReplaceAll(stream, []byte("\r\n"), []byte("\n"))
		text := last("\n\n")
		if named, ok := bytes.CutPrefix(text, []byte("event: ")); ok {
			line, rest, _ := bytes.Cut(named, []byte("\n"))
			name, text = string(line), rest
		}
		data, ok := bytes.CutPrefix(text, []byte("data: "))
		if !ok {
			t.Fatalf("the stream ends with the event %q, want one with data", text)
		}
		return before, name, data
	case "application/x-ndjson":
		return before, "", last("\n")
	case "application/vnd.amazon.eventstream":
		messages := awsMessages(t, r.Body)
		if len(messages) < 2 || messages[len(messages)-1].header[":message-type"] != "exception" {
			t.Fatalf("the stream %s ends without an exception", brief(r.Body))
		}
		for _, m := range messages[:len(messages)-1] {
			before = append(before, m.event(t)...)
		}
		m := messages[len(messages)-1]
		return before, m.header[":exception-type"], m.payload
	default:
		var elements []json.RawMessage
		if err := json.Unmarshal(r.Body, &elements); err != nil || len(elements) < 2 {
			t.Fatalf("the stream %s of the type %s is no array of events: %v", brief(r.Body), media, err)
		}
		for _, e := range elements[:len(elements)-1] {
			before = append(before, e...)
		}
		return before, "", elements[len(elements)-1]
	}
}

// awsMessage is a message of an AWS event stream.
type awsMessage struct {
	header  map[string]string
	payload []byte
}

// event returns the JSON text of the event in m: that of InvokeModel is in base64 in a
// message of the name chunk.
func (m awsMessage) event(t testing.TB) []byte {
	t.Helper()
	if m.header[":event-type"] != "chunk" {
		return m.payload
	}
	var chunk struct{ Bytes []byte }
	if err := json.Unmarshal(m.payload, &chunk); err != nil {
		t.Fatalf("%v in the chunk %q", err, m.payload)
	}
	return chunk.Bytes
}

// readable returns b, the bytes of an answer as far as they have come, with the texts of its
// events as JSON has them: of an AWS event stream the events of the messages that are
// complete, and of any other answer the bytes themselves.
func readable(t testing.TB, b []byte) []byte {
	t.Helper()
	if len(b) == 0 || b[0] != 0 {
		// A message of an event stream begins with its length, whose first byte is 0.
		return b
	}
	var out []byte
	for len(b) >= 4 {
		size := int(binary.BigEndian.Uint32(b))
		if size > len(b) {
			break
		}
		for _, m := range awsMessages(t, b[:size]) {
			out = append(append(out, m.event(t)...), '\n')
		}
		b = b[size:]
	}
	return out
}

// awsMessages returns the messages of b, an AWS event stream
// (https://smithy.io/2.0/aws/amazon-eventstream.html), and fails the test where a length or a
// checksum of one is wrong.
func awsMessages(t testing.TB, b []byte) []awsMessage {
	t.Helper()
	var out []awsMessage
	for len(b) > 0 {
		if len(b) < 16 {
			t.Fatalf("the stream ends with %d bytes, which are no message", len(b))
		}
		size, head := int(binary.BigEndian.Uint32(b)), int(binary.BigEndian.Uint32(b[4:]))
		if size > len(b) || head+16 > size {
			t.Fatalf("a message of %d bytes with a header of %d in %d bytes", size, head, len(b))
		}
		if binary.BigEndian.Uint32(b[8:]) != crc32.ChecksumIEEE(b[:8]) || binary.BigEndian.Uint32(b[size-4:]) != crc32.ChecksumIEEE(b[:size-4]) {
			t.Fatalf("a wrong checksum in the message %q", b[:size])
		}
		m := awsMessage{header: map[string]string{}, payload: b[12+head : size-4]}
		for h := b[12 : 12+head]; len(h) > 0; {
			// The length of the name, the name, the type of a string, the length of the
			// value and the value.
			name := h[1 : 1+int(h[0])]
			if h = h[1+len(name):]; h[0] != 7 {
				t.Fatalf("the header %s is of type %d, want a string", name, h[0])
			}
			value := h[3 : 3+int(binary.BigEndian.Uint16(h[1:]))]
			h = h[3+len(value):]
			m.header[string(name)] = string(value)
		}
		out, b = append(out, m), b[size:]
	}
	return out
}

// caseStreamBreaks checks a provider that breaks off its stream: the client keeps what it
// has and gets RZ-AI-009 behind it, whatever the framing.
func caseStreamBreaks(t *testing.T, n *dialectNode) {
	for _, c := range modelRequests(true) {
		t.Run(c.name, func(t *testing.T) {
			eachProto(t, servedProtos(), func(t *testing.T, p proto) {
				n.enqueue(t, c.dialect, mockai.Generate, mockai.Answer{Text: []string{"one ", "two ", "three"}, Fault: &mockai.Fault{At: mockai.AfterPiece(2), Kind: mockai.Cut}})
				before := n.failed(t, p, c, "RZ-AI-009")
				if !strings.Contains(before, "one ") || !strings.Contains(before, "two ") || strings.Contains(before, "three") {
					t.Errorf("the client gets %s, want the first two words", brief([]byte(before)))
				}
			})
		})
	}
}

// caseStreamOverCap checks a provider that writes on past the cap of the Node, 40 tokens:
// once 44 are over, the stream ends with RZ-AI-008 and the provider is told to stop. The
// guard counts the last word only when it is sure that this has ended. An answer of 44
// tokens is within the tolerance and comes to its own end.
func caseStreamOverCap(t *testing.T, n *dialectNode) {
	// One token each.
	words := append([]string{"hello"}, slices.Repeat([]string{" hello"}, 59)...)
	for _, c := range modelRequests(true) {
		t.Run(c.name, func(t *testing.T) {
			eachProto(t, servedProtos(), func(t *testing.T, p proto) {
				gate := mockai.NewGate()
				defer gate.Open()
				n.enqueue(t, c.dialect, mockai.Generate, mockai.Answer{Text: words, Holds: []mockai.Hold{{At: mockai.AfterPiece(50), Gate: gate}}})
				before := n.failed(t, p, c, "RZ-AI-008")
				if got := strings.Count(before, "hello"); got < 44 || got > 46 {
					t.Errorf("the client gets %d tokens, want the 44 of the tolerance and at most two more", got)
				}
				n.wantAbandoned(t, c.dialect)

				n.enqueue(t, c.dialect, mockai.Generate, mockai.Answer{Text: append(slices.Clone(words[:43]), " end")})
				r := n.do(t, p, c.request(string(c.dialect)))
				if got := readable(t, r.Body); r.Status != http.StatusOK || r.Broken != nil || r.WasReset || !bytes.Contains(got, []byte(" end")) || bytes.Contains(got, []byte("RZ-AI")) {
					t.Errorf("response %v, want all 44 tokens and the end of the answer", r)
				}
			})
		})
	}
}

// wantAbandoned fails the test unless the newest call of the provider of dialect d ends
// before its answer does.
func (n *dialectNode) wantAbandoned(t testing.TB, d v1alpha1.AIDialect) {
	t.Helper()
	mock := n.accounts[d].mock
	if err := mock.WaitEnded(guard(t, exchangeGuard), n.count(d)); err != nil {
		t.Fatal(err)
	}
	if got := n.called(t, d).Outcome; got != mockai.Abandoned {
		t.Errorf("the call of the provider ends as %q, want %q", got, mockai.Abandoned)
	}
}

// caseReaderLeaves checks a client that leaves in the middle of a stream: the call of the
// provider ends at once, since the provider goes on to bill what it writes.
func caseReaderLeaves(t *testing.T, n *dialectNode) {
	for _, c := range modelRequests(true) {
		t.Run(c.name, func(t *testing.T) {
			eachProto(t, servedProtos(), func(t *testing.T, p proto) {
				ctx, gate := guard(t, exchangeGuard), mockai.NewGate()
				defer gate.Open()
				n.enqueue(t, c.dialect, mockai.Generate, mockai.Answer{Text: []string{"one ", "two"}, Holds: []mockai.Hold{{At: mockai.AfterPiece(1), Gate: gate}}})
				s := n.openStream(ctx, t, p, c.request(string(c.dialect)))
				for !bytes.Contains(readable(t, s.got), []byte("one ")) && s.end == nil {
					s.read(ctx)
				}
				if s.end != nil {
					t.Fatalf("%v: %s (%v), want the first word", s, brief(s.got), s.end)
				}
				s.leave()
				n.wantAbandoned(t, c.dialect)
			})
		})
	}
}

// leave has the client give the stream up as its protocol has it: a closed connection on
// HTTP/1.1, and a reset of the stream in both directions on the others.
func (s *eventStream) leave() {
	s.t.Helper()
	switch {
	case s.h1 != nil:
		s.h1.close()
	case s.h2 != nil:
		if err := s.h2.writeFrames(func(fr *http2.Framer) error { return fr.WriteRSTStream(s.on, http2.ErrCodeCancel) }); err != nil {
			s.t.Fatal(err)
		}
	default:
		s.str.cancel()
	}
}

// caseDocumentBreaks checks a provider that breaks off an answer that is one document. The
// Node has begun to pass it on, so nothing but the end of the response can say it: no client
// takes what it has got, if anything, for a whole one. The access record has RZ-AI-009. The
// façade holds the document until it is whole, so its client gets an error instead.
func caseDocumentBreaks(t *testing.T, n *dialectNode) {
	for _, c := range modelRequests(false) {
		t.Run(c.name, func(t *testing.T) {
			eachProto(t, servedProtos(), func(t *testing.T, p proto) {
				n.enqueue(t, c.dialect, mockai.Generate, mockai.Answer{Text: []string{"one two three"}, Fault: &mockai.Fault{At: mockai.BeforeUsage(), Kind: mockai.Cut}})
				trace := newTraceID(t)
				r := n.do(t, p, c.request(string(c.dialect), [2]string{"Traceparent", "00-" + trace + "-00f067aa0ba902b7-01"}))
				status, code := http.StatusOK, "RZ-AI-009"
				if c.facade {
					status, code = http.StatusBadGateway, "RZ-AI-005"
					wantProblem(t, r, status, code)
				} else {
					cut := r.Broken != nil
					switch {
					case p.isH2():
						cut = r.WasReset && r.Reset == http2.ErrCodeInternal
					case p == h3:
						cut = r.WasReset && r.H3Reset == http3.ErrCodeInternalError
					}
					if r.Status != status && r.Status != 0 || !cut || json.Valid(r.Body) {
						t.Errorf("response %v, want one that is cut short", r)
					}
				}
				if rec := n.record(t, trace); rec["code"] != code || rec["status"] != float64(status) {
					t.Errorf("access record %v, want %d and %s", rec, status, code)
				}
			})
		})
	}
}
