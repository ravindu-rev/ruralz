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

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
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

// TestCodec: messages are bytes to connect-go. It gets a copy, so that the memory of
// a message stays that of the Server, and encodes the details of an error by the same
// codec, which are Protobuf messages.
func TestCodec(t *testing.T) {
	c := codec{"proto"}
	data := []byte("message")
	b, err := c.Marshal(&frame{data})
	if err != nil || string(b) != "message" || c.Name() != "proto" {
		t.Fatalf("Marshal() = %q, %v by the codec %q", b, err, c.Name())
	}
	b[0] = 'M'
	if string(data) != "message" {
		t.Error("connect-go got the memory of the Server")
	}
	if b, err = c.MarshalAppend([]byte("ahead of "), &frame{data}); err != nil || string(b) != "ahead of message" {
		t.Errorf("MarshalAppend() = %q, %v", b, err)
	}
	if b, err = c.MarshalAppend([]byte("!"), wrapperspb.String("hi")); err != nil || string(b) != "!\x0a\x02hi" {
		t.Errorf("MarshalAppend() of a Protobuf message = %q, %v", b, err)
	}
	if b, err = c.Marshal("text"); err == nil {
		t.Errorf("Marshal() of no message = %q", b)
	}
	var f frame
	if err = c.Unmarshal([]byte("client's"), &f); err != nil || f.data != nil {
		t.Errorf("Unmarshal() = %v and left %q, want nothing", err, f.data)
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
			stream: func(out *connect.ServerStream[frame]) error {
				out.ResponseTrailer().Set("Shop", "south")
				return out.Send(&frame{[]byte("message")})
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
	s.pump(t.Context(), life)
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
