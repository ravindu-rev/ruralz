// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package stream_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
)

// lines is a Source of the lines of r.
type lines struct{ r io.Reader }

func (l lines) Next(ctx context.Context, h *stream.Half) (stream.Piece, error) {
	return h.Scan(ctx, l.r, newlines{})
}
func (lines) Sent([]byte)                              {}
func (lines) End(stream.End) []byte                    { return nil }
func (lines) Value(stream.Direction, []byte) any       { return nil }
func (lines) Tail(_ stream.Direction, _ []byte) string { return "" }

// newlines splits at line feeds and takes an unfinished last line for one.
type newlines struct{}

func (newlines) Split(data []byte, eof bool) (stream.Cut, error) {
	if i := strings.IndexByte(string(data), '\n'); i >= 0 {
		return stream.Cut{N: i + 1}, nil
	}
	if eof {
		return stream.Cut{N: len(data)}, nil
	}
	return stream.Cut{}, nil
}

// closer records that it was closed and interrupted.
type closer struct{ closed, interrupted int }

func (c *closer) Close() error { c.closed++; return nil }
func (c *closer) Interrupt()   { c.interrupted++ }

// TestReader: a Source read as one body has every chunk as its subscribers
// left it, and a stream that ends before its Source does never ends like a
// whole one.
func TestReader(t *testing.T) {
	reset := errors.New("reset")
	upper := func(_ context.Context, c *stream.Chunk) error {
		return c.Replace([]byte(strings.ToUpper(string(c.Data()))))
	}
	tests := []struct {
		name string
		in   io.Reader
		run  func(context.Context, *stream.Chunk) error
		want string
		err  error
		code string
	}{
		{"whole", strings.NewReader("a\nb\nc"), upper, "A\nB\nC", nil, ""},
		{"empty", strings.NewReader(""), upper, "", nil, ""},
		{"the Upstream fails", io.MultiReader(strings.NewReader("a\nb"), failing{reset}), upper, "A\n", reset, ""},
		{"a chunk is taken out", strings.NewReader("a\nb\nc\n"), func(_ context.Context, c *stream.Chunk) error {
			if string(c.Data()) == "b\n" {
				return c.Replace(nil)
			}
			return nil
		}, "a\nc\n", nil, ""},
		{"a Filter ends the stream", strings.NewReader("a\nb\nc\n"), func(_ context.Context, c *stream.Chunk) error {
			if string(c.Data()) == "b\n" {
				c.End("")
			}
			return nil
		}, "a\nb\n", stream.ErrEnd, ""},
		{"a Filter fails", strings.NewReader("a\nb\n"), func(_ context.Context, c *stream.Chunk) error {
			if string(c.Data()) == "b\n" {
				return errcode.Wrap("RZ-PLG-001", reset)
			}
			return nil
		}, "a\n", reset, "RZ-PLG-001"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b, c := body.NewBudget(1<<20, nil), &closer{}
			r := stream.NewReader(t.Context(), lines{tt.in}, open(t, b, tt.run), c)
			var got strings.Builder
			buf := make([]byte, 1)
			var err error
			for err == nil {
				var n int
				n, err = r.Read(buf)
				got.Write(buf[:n])
			}
			if errors.Is(err, io.EOF) {
				err = nil
			}
			if got.String() != tt.want || !errors.Is(err, tt.err) || code(err) != tt.code {
				t.Errorf("read %q, %v", got.String(), err)
			}
			if n, _ := r.Read(nil); n != 0 {
				t.Error("an empty read returns bytes")
			}
			r.(stream.Interrupter).Interrupt()
			if err := r.Close(); err != nil || *c != (closer{closed: 1, interrupted: 1}) || b.Used() != 0 {
				t.Errorf("Close = %v, body %+v, %d bytes held", err, *c, b.Used())
			}
			if _, err := r.Read(buf); !errors.Is(err, io.ErrClosedPipe) {
				t.Errorf("a read after Close = %v", err)
			}
		})
	}
}

// idling is a Source of lines that says something by itself before each one.
type idling struct {
	lines
	idle bool
}

func (i *idling) Next(ctx context.Context, h *stream.Half) (stream.Piece, error) {
	if i.idle = !i.idle; i.idle {
		return stream.Piece{Data: []byte("nothing yet\n"), Idle: true}, nil
	}
	return i.lines.Next(ctx, h)
}

// TestReaderLeavesSilenceOut: what a Source says while it has nothing is no part of a
// stream that is read whole, and no chunk that a subscriber sees.
func TestReaderLeavesSilenceOut(t *testing.T) {
	var seen []string
	st := open(t, body.NewBudget(1<<20, nil), func(_ context.Context, c *stream.Chunk) error {
		seen = append(seen, string(c.Data()))
		return nil
	})
	r := stream.NewReader(t.Context(), &idling{lines: lines{strings.NewReader("a\nb\n")}}, st, new(closer))
	if got, err := io.ReadAll(r); err != nil || string(got) != "a\nb\n" {
		t.Errorf("read %q, %v, want the lines alone", got, err)
	}
	if want := []string{"a\n", "b\n"}; !slices.Equal(seen, want) || st.Half(stream.ToClient).Count() != 2 {
		t.Errorf("a subscriber saw %q of %d chunks, want %q", seen, st.Half(stream.ToClient).Count(), want)
	}
	if err := r.Close(); err != nil {
		t.Error(err)
	}
}

// trailing is a body that exposes its trailer section.
type trailing struct {
	closer
	tr http.Header
}

func (b *trailing) Trailer() http.Header { return b.tr }

// TestReaderTrailer: a caller that reads a stream whole still finds the
// trailer section behind it, undeclared fields included, which only the body
// exposes.
func TestReaderTrailer(t *testing.T) {
	for _, tt := range []struct {
		name string
		body io.Closer
		want string
	}{
		{"exposed by the body", &trailing{tr: http.Header{"X-Sum": {"7"}}}, "7"},
		{"none", new(closer), ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := stream.NewReader(t.Context(), lines{strings.NewReader("a\n")}, open(t, body.NewBudget(1<<20, nil), nil), tt.body)
			defer func() { _ = r.Close() }()
			if _, err := io.ReadAll(r); err != nil {
				t.Fatal(err)
			}
			tr := r.(interface{ Trailer() http.Header }).Trailer()
			if got := tr.Get("X-Sum"); got != tt.want || (tr == nil) != (tt.want == "") {
				t.Errorf("trailer section %v, want X-Sum %q", tr, tt.want)
			}
		})
	}
}

// TestGated: a gate takes what a Filter let through of a stream it ended on
// purpose for the whole response, marked as cut, and any other early end for
// the failure it is.
func TestGated(t *testing.T) {
	end := func(code string) func(context.Context, *stream.Chunk) error {
		return func(_ context.Context, c *stream.Chunk) error {
			if string(c.Data()) == "b\n" {
				c.End(code)
			}
			return nil
		}
	}
	for _, tt := range []struct {
		name string
		in   string
		run  func(context.Context, *stream.Chunk) error
		want string
		cut  bool
		code string
	}{
		{"whole", "a\nc\n", end(""), "a\nc\n", false, ""},
		{"ended on purpose", "a\nb\nc\n", end(""), "a\nb\n", true, ""},
		{"ended with a code", "a\nb\nc\n", end("RZ-AI-010"), "a\nb\n", false, "RZ-AI-010"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			b := body.NewBudget(1<<20, nil)
			r := stream.NewReader(t.Context(), lines{strings.NewReader(tt.in)}, open(t, b, tt.run), new(closer))
			g := stream.Gated{R: r}
			got, err := io.ReadAll(&g)
			if string(got) != tt.want || g.Cut != tt.cut || code(err) != tt.code || (err != nil) != (tt.code != "") {
				t.Errorf("read %q, %v, cut %t", got, err, g.Cut)
			}
			_ = r.Close()
		})
	}
}

// Example shows the loop of a direction whose protocol cuts its own bytes, as
// the request handler runs it for a response, and what an onChunk subscriber
// does to a chunk.
func Example() {
	chain := &chain{run: func(_ context.Context, c *stream.Chunk) error {
		switch strings.TrimSpace(string(c.Data())) {
		case "secret":
			return c.Replace([]byte("[removed]\n"))
		case "stop":
			c.End("RZ-AI-010")
		}
		return nil
	}}
	s, err := stream.Open(stream.Config{Budget: body.NewBudget(1<<20, nil), MaxChunk: 1 << 20, Chain: chain})
	if err != nil {
		return // 503 RZ-RT-004, before the response is committed.
	}
	defer s.Close()
	ctx, h := context.Background(), s.Half(stream.ToClient)
	src := lines{strings.NewReader("hello\nsecret\nstop\nnever sent\n")}
	for {
		p, err := src.Next(ctx, h)
		if err != nil {
			return // io.EOF, or the Upstream failed.
		}
		out, err := h.Run(ctx, p)
		_, _ = os.Stdout.Write(out)
		src.Sent(out)
		if err != nil {
			code, _ := errcode.CodeOf(err)
			fmt.Println("ends with", code)
			return
		}
		h.Done()
	}
	// Output:
	// hello
	// [removed]
	// stop
	// ends with RZ-AI-010
}
