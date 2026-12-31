// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package sse

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
)

// TestParse: the fields of an event as the event stream format reads them.
func TestParse(t *testing.T) {
	data := func(s string) Event { return Event{Data: []byte(s), HasData: true} }
	tests := []struct {
		name, in string
		want     Event
	}{
		{"one data line", "data: a\n\n", data("a")},
		{"data lines are joined", "data: a\ndata:b\r\ndata:  c\rdata\n\n", data("a\nb\n c\n")},
		{"data without a value", "data\n\n", data("")},
		{"no data", "event: x\n\n", Event{Name: []byte("x")}},
		{"the last name counts", "event: x\nevent: y\ndata: a\n\n", Event{Name: []byte("y"), Data: []byte("a"), HasData: true}},
		{"an id", "id: 7\ndata: a\n\n", Event{ID: []byte("7"), HasID: true, Data: []byte("a"), HasData: true}},
		{"an empty id", "id\n\n", Event{HasID: true}},
		{"an id with a NUL byte is ignored", "id: 7\nid: a\x00b\n\n", Event{ID: []byte("7"), HasID: true}},
		{"a retry", "retry: 1500\n\n", Event{Retry: 1500 * time.Millisecond}},
		{"a retry that is no number is ignored", "retry: 1.5\nretry: -1\nretry: +2\n\n", Event{}},
		{"comments and other fields are ignored", ": a\nfoo: b\nDATA: c\n data: d\n\n", Event{}},
		{"a value keeps its colons", "data: a: b:c\n\n", data("a: b:c")},
		{"no blank line", "data: a", data("a")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Parse([]byte(tt.in)); !same(got, tt.want) {
				t.Errorf("Parse(%q) = %+v, want %+v", tt.in, got, tt.want)
			}
		})
	}
}

// TestJoined: only the data of an event with several data lines is a copy, so whoever
// reads it knows of the memory before.
func TestJoined(t *testing.T) {
	for in, want := range map[string]bool{
		"data: a\n\n":                         false,
		"data: a\ndata: b\n\n":                true,
		"data\r\nevent: next\r\ndata\r\n\r\n": true,
		"event: next\ndata: a\nid: 7\n\n":     false,
		"data: a\ndatum: b\n: data\n\n":       false,
		": nothing\n\n":                       false,
	} {
		if got := Joined([]byte(in)); got != want {
			t.Errorf("Joined(%q) = %t, want %t", in, got, want)
		}
	}
}

// TestParseCopiesOnce: the data lines of an event come together in one array, which is
// shorter than the chunk, however many there are.
func TestParseCopiesOnce(t *testing.T) {
	in := []byte("event: next\n" + strings.Repeat("data: {}\n", 1000) + "data\n\n")
	var e Event
	if n := testing.AllocsPerRun(10, func() { e = Parse(in) }); n != 1 || cap(e.Data) >= len(in) {
		t.Errorf("Parse of a chunk of %d bytes makes %v allocations, with an array of %d bytes at the end; want 1, and fewer bytes", len(in), n, cap(e.Data))
	}
	if want := strings.Repeat("{}\n", 1000); string(e.Data) != want {
		t.Errorf("Parse has the data %q, want %q", e.Data, want)
	}
}

// TestAppend: a written event has one data field a line and its blank line.
func TestAppend(t *testing.T) {
	tests := []struct {
		name string
		e    Event
		want string
	}{
		{"data", Event{Data: []byte("{}"), HasData: true}, "data: {}\n\n"},
		{"every field", Event{Name: []byte("next"), ID: []byte("4"), HasID: true, Retry: time.Second, Data: []byte("a"), HasData: true}, "event: next\nid: 4\nretry: 1000\ndata: a\n\n"},
		{"lines", Event{Data: []byte("a\nb\r\nc\rd\n"), HasData: true}, "data: a\ndata: b\ndata: c\ndata: d\ndata: \n\n"},
		{"empty data", Event{HasData: true}, "data: \n\n"},
		{"no data", Event{Name: []byte("complete")}, "event: complete\n\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := string(tt.e.Append(nil)); got != tt.want {
				t.Errorf("Append = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestPosition: a stream can take an error event at its beginning and behind
// a blank line only, and a retry hint anywhere, which never completes an
// event the stream was cut in.
func TestPosition(t *testing.T) {
	const hint = "retry: 2500\n"
	tests := []struct {
		sent    string
		between bool
		retry   string
	}{
		{"", true, hint + "\n"},
		{"\n", true, hint + "\n"},
		{"\r\n", true, hint + "\n"},
		{"data: a\n\n", true, hint + "\n"},
		{"data: a\r\n\r\n", true, hint + "\n"},
		{"data: a\r\r", true, hint + "\n"},
		{"data: a\n\r", true, hint + "\n"},
		{"data: a\n\r\n", true, hint + "\n"},
		{"data: a\r\r\n", true, hint + "\n"},
		{"data: a\r\n\n", true, hint + "\n"},
		{"data: a\r\n", false, hint},
		{"data: a\n", false, hint},
		{"data: a\r", false, hint},
		{"data: a", false, "\n" + hint},
		{"d", false, "\n" + hint},
		{"data: \x00\n", false, hint},
	}
	for _, tt := range tests {
		var whole, split Position
		whole.Write([]byte(tt.sent))
		for _, c := range []byte(tt.sent) {
			split.Write([]byte{c})
			split.Write(nil)
		}
		for name, p := range map[string]*Position{"one write": &whole, "a write a byte": &split} {
			if got := p.Between(); got != tt.between {
				t.Errorf("%s of %q: Between = %t, want %t", name, tt.sent, got, tt.between)
			}
			if got := string(p.AppendRetry(nil, 2500*time.Millisecond)); got != tt.retry {
				t.Errorf("%s of %q: hint %q, want %q", name, tt.sent, got, tt.retry)
			}
		}
	}
}

// TestSourceTail: what a Filter puts in the place of an event gets the blank
// line it lacks.
func TestSourceTail(t *testing.T) {
	for in, want := range map[string]string{
		"data: a\n\n": "", "data: a\r\n\r\n": "", "data: a\n": "\n", "data: a\r": "\n", "data: a": "\n\n",
		"data: a\n\ndata: b": "\n\n", "\n": "",
	} {
		if got := NewSource(nil).Tail(stream.ToClient, []byte(in)); got != want {
			t.Errorf("Tail(%q) = %q, want %q", in, got, want)
		}
	}
}

// marker is a stream.Chain whose one Filter puts a comment line in front of
// each event.
type marker struct{}

func (marker) Run(_ context.Context, c *stream.Chunk) error {
	return c.Replace(append([]byte(": mark\n"), c.Data()...))
}

func (marker) Close() {}

// TestReplacedCutEvent: a client drops the event a stream is over inside of,
// and drops it as well when a Filter put something in its place.
func TestReplacedCutEvent(t *testing.T) {
	const sent = "data: a\n\ndata: b\n"
	for cut, want := range map[string]string{
		"\n":            ": mark\ndata: a\n\n: mark\ndata: b\n\n",
		"":              ": mark\ndata: a\n\n: mark\ndata: b\n",
		"id: 1":         ": mark\ndata: a\n\n: mark\ndata: b\nid: 1",
		"\n: a comment": ": mark\ndata: a\n\n: mark\ndata: b\n\n: a comment",
	} {
		src := NewSource(strings.NewReader(sent + cut))
		s, err := stream.Open(stream.Config{Budget: freeBudget{}, MaxChunk: 1 << 10, Codec: src, Chain: marker{}})
		if err != nil {
			t.Fatal(err)
		}
		var got []byte
		h := s.Half(stream.ToClient)
		for {
			p, err := src.Next(t.Context(), h)
			if errors.Is(err, io.EOF) {
				break
			} else if err != nil {
				t.Fatal(err)
			}
			b, err := h.Run(t.Context(), p)
			if err != nil {
				t.Fatal(err)
			}
			src.Sent(b)
			got = append(got, b...)
			h.Done()
		}
		s.Close()
		if string(got) != want {
			t.Errorf("%q with a mark = %q, want %q", sent+cut, got, want)
		}
	}
}

// TestSourceEnd: the words a stream ends early with, by where what the client
// got of its last piece leaves it.
func TestSourceEnd(t *testing.T) {
	const (
		doc    = `{"title":"t","code":"RZ-RT-013"}`
		failed = "event: error\ndata: " + doc + "\n\n"
		goes   = "retry: 1000\n\n"
		asIs   = "as it is"
	)
	tests := []struct {
		name, in string
		// last is what the client got of the last piece.
		last         string
		failed, goes string
	}{
		{"nothing sent", "", asIs, failed, goes},
		{"behind an event", "data: a\n\n", asIs, failed, goes},
		{"behind a comment line", ": a\n", asIs, failed, goes},
		{"inside a comment", "data: a\n\n: a", asIs, "\n" + failed, "\n" + goes},
		{"inside an event the stream was over in", "data: a", asIs, "", "\nretry: 1000\n"},
		{"behind such an event a Filter took out", "data: a\n\ndata: b", "", failed, goes},
		{"behind what a Filter put in its place", "data: a\n\ndata: b", "data: c\n\n", failed, goes},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, err := stream.Open(stream.Config{Budget: freeBudget{}, MaxChunk: 1 << 10})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			src, h := NewSource(&reads{parts: bytewise(tt.in), err: io.EOF}), s.Half(stream.ToClient)
			for read := 0; ; {
				p, err := src.Next(t.Context(), h)
				if err != nil {
					break
				}
				if read += len(p.Data); read == len(tt.in) && tt.last != asIs {
					p.Data = []byte(tt.last)
				}
				src.Sent(p.Data)
				h.Done()
			}
			if got := string(src.End(stream.End{Code: "RZ-RT-013", Problem: []byte(doc)})); got != tt.failed {
				t.Errorf("a failed stream ends with %q, want %q", got, tt.failed)
			}
			if got := string(src.End(stream.End{Code: "RZ-RT-016", Retry: time.Second})); got != tt.goes {
				t.Errorf("a stream that goes away ends with %q, want %q", got, tt.goes)
			}
		})
	}
}
