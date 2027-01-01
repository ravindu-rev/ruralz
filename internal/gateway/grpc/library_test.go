// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package grpc

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/grpc/transport"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// Tests for what the Servers of a Node share, and for the end of a stream that a
// fault of the Node brings about.

// TestBlankMessage: the message that stands in the place of the client's is an
// envelope around nothing, however it is read.
func TestBlankMessage(t *testing.T) {
	for how, r := range map[string]io.Reader{"whole": new(blank), "in bytes": iotest.OneByteReader(new(blank))} {
		if b, err := io.ReadAll(r); err != nil || !bytes.Equal(b, make([]byte, prefixBytes)) {
			t.Errorf("%s: %q, %v, want %d bytes of zero", how, b, err, prefixBytes)
		}
	}
}

// TestCodec: connect-go gets nothing of a message, and encodes the details of an error by
// the same codec, which are Protobuf messages.
func TestCodec(t *testing.T) {
	c := codec{"proto"}
	b, err := c.Marshal(new(frame))
	if err != nil || len(b) > 0 || c.Name() != "proto" {
		t.Fatalf("Marshal() = %q, %v by the codec %q", b, err, c.Name())
	}
	if b, err = c.MarshalAppend([]byte("ahead"), new(frame)); err != nil || string(b) != "ahead" {
		t.Errorf("MarshalAppend() = %q, %v", b, err)
	}
	if b, err = c.MarshalAppend([]byte("!"), wrapperspb.String("hi")); err != nil || string(b) != "!\x0a\x02hi" {
		t.Errorf("MarshalAppend() of a Protobuf message = %q, %v", b, err)
	}
	if b, err = c.Marshal("text"); err == nil {
		t.Errorf("Marshal() of no message = %q", b)
	}
	if err = c.Unmarshal([]byte("client's"), new(frame)); err != nil {
		t.Errorf("Unmarshal() = %v, want nothing", err)
	}
}

// TestAnswerOutlivesItsCall: the time of a call bounds the call and not the words
// that end it, so an answer goes out whole though the context of its request is over.
func TestAnswerOutlivesItsCall(t *testing.T) {
	ctx, cancel := context.WithDeadline(t.Context(), time.Unix(1, 0))
	defer cancel()
	l := NewLibrary(nil, nil)
	for media, want := range map[string]string{mediaGRPC: pack(0, "message"), mediaUnary: "message"} {
		c, r := callOf(t, media)
		terms, err := termsOf(c, r)
		if err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		l.write(ctx, w, terms, &answer{
			message: []byte("message"), trailer: http.Header{"Shop": {"south"}},
			stream: func(out *outlet) error {
				out.trailer().Set("Shop", "south")
				return out.only([]byte("message"), false)
			},
		})
		res := w.Result()
		shop := res.Trailer.Get("Shop") + res.Header.Get("Trailer-Shop")
		if b := w.Body.String(); b != want || shop != "south" || res.StatusCode != http.StatusOK {
			t.Errorf("%s: the answer %d with %q and the metadata %q behind it, want %q", media, res.StatusCode, b, shop, want)
		}
	}
}

// panicking is the body of a request whose reads panic.
type panicking struct{}

// Read implements io.Reader.
func (panicking) Read([]byte) (int, error) { panic(errors.New("hunter2 in a message")) }

// TestPanicInThePump: the goroutine that reads the messages of a client recovers
// from a panic, which ends the stream with RZ-RT-025. The log has the type of the
// panic and the stack, and never its text, which may hold what is in a message
// (docs/architecture/03-data-plane.md "Streaming").
func TestPanicInThePump(t *testing.T) {
	var logged bytes.Buffer
	l := NewLibrary(slog.New(slog.NewJSONHandler(&logged, nil)), nil)
	chunks, err := stream.Open(stream.Config{Budget: body.NewBudget(body.DefaultMaxBufferedBytes, nil), MaxChunk: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer chunks.Close()
	c, r := callOf(t, mediaGRPC)
	terms, err := termsOf(c, r)
	if err != nil {
		t.Fatal(err)
	}
	life, stop := context.WithCancelCause(t.Context())
	defer stop(nil)
	s := &streamed{
		served: &served{s: &Server{lib: l}, r: r, t: terms}, stop: stop, chunks: chunks, up: newUplink(),
		in: envelopes{body: source{r: panicking{}}, lib: l},
	}
	pumped := make(chan struct{})
	s.pump(t.Context(), life, pumped)
	select {
	case <-pumped:
	default:
		t.Error("the pump does not say that it has ended")
	}
	cause := context.Cause(life)
	if code, _ := errcode.CodeOf(cause); code != codeFault || !errors.Is(cause, errPanic) || detailOf(cause) != "" {
		t.Errorf("the stream ends with %v, want RZ-RT-025", cause)
	}
	out := logged.String()
	for _, want := range []string{"stream pump panic recovered", `"` + catalog.KeyPanicType + `":"*errors.errorString"`, "library_test.go"} {
		if !strings.Contains(out, want) {
			t.Errorf("the log %s lacks %q", out, want)
		}
	}
	if strings.Contains(out, "hunter2") || strings.Contains(cause.Error(), "hunter2") {
		t.Errorf("the text of the panic went on: %v, %s", cause, out)
	}
}

// quiet is the body of a client that sends one message and then nothing more, until
// the Node stops reading.
type quiet struct {
	message io.Reader
	// reads is closed once the Node waits for the next message, and stopped by the Node.
	reads, stopped chan struct{}
}

// Read implements io.Reader.
func (q *quiet) Read(p []byte) (int, error) {
	if n, err := q.message.Read(p); err == nil {
		return n, nil
	}
	close(q.reads)
	<-q.stopped
	return 0, errors.New("the Node stopped reading")
}

// brokenLeg is the request of a stream, and the Forwarder whose leg panics while the
// pump waits for the client.
type brokenLeg struct {
	snapshot.Call
	client *quiet
	out    snapshot.Outbound
}

func (c *brokenLeg) StopReading()                 { close(c.client.stopped) }
func (c *brokenLeg) Outbound() *snapshot.Outbound { return &c.out }
func (*brokenLeg) Messages(int64, int64)          {}

// Forward implements snapshot.Forwarder.
func (c *brokenLeg) Forward(_ context.Context, o *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
	// The attempt takes the one message of the client.
	m, _ := o.Body.(*messages)
	m.up.Start(taking{})
	<-c.client.reads
	goroutinetest.Panic()
	return nil, nil
}

// taking is the transport.Sender of a server that takes every message.
type taking struct{}

func (taking) Send([]byte) error                               { return nil }
func (taking) Last([]byte, func()) (*transport.Goodbye, error) { return nil, nil }
func (taking) CloseSend() error                                { return nil }

// TestPanicOfTheLeg: a panic on the goroutine of the request, which runs the leg of a
// stream, goes on only when the pump has ended and the memory of the stream is given
// back.
func TestPanicOfTheLeg(t *testing.T) {
	l, budget := NewLibrary(nil, nil), body.NewBudget(body.DefaultMaxBufferedBytes, nil)
	chunks, err := stream.Open(stream.Config{Budget: budget, MaxChunk: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	c, r := callOf(t, mediaGRPC)
	terms, err := termsOf(c, r)
	if err != nil {
		t.Fatal(err)
	}
	r.ProtoMajor = 2
	life, stop := context.WithCancelCause(t.Context())
	defer stop(nil)
	leg := &brokenLeg{client: &quiet{message: strings.NewReader(pack(0, "message")), reads: make(chan struct{}), stopped: make(chan struct{})}}
	up := newUplink()
	s := &streamed{
		served: &served{s: &Server{lib: l, forward: leg, limits: snapshot.Limits{MaxChunkBytes: 1 << 20}}, c: leg, r: r, t: terms}, stop: stop, chunks: chunks, up: up,
		in: envelopes{body: source{r: leg.client}, lib: l}, down: downlink{h: chunks.Half(stream.ToClient)},
	}
	goroutinetest.Check(t, goroutinetest.Caught(func() { s.run(t.Context(), life) }))
	if !up.over {
		t.Error("the way to the Upstream stays open")
	}
	if used := budget.Used(); used != 0 {
		t.Errorf("%d bytes of the budget are in use after the stream, want none", used)
	}
}
