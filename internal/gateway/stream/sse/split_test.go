// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package sse

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// Tests for cutting a stream into events
// (docs/architecture/07-multi-protocol.md "Server-Sent Events").

// freeBudget is a buffer budget that covers everything.
type freeBudget struct{}

func (freeBudget) ReserveStream(int64, emit.Stripe) error { return nil }
func (freeBudget) AwaitStream(_ context.Context, _, most int64, _ emit.Stripe) (int64, error) {
	return most, nil
}
func (freeBudget) ReleaseStream(int64, emit.Stripe)                 {}
func (freeBudget) BesideStream(_ int64, _ emit.Stripe, move func()) { move() }

// reads returns its strings one Read each and then err.
type reads struct {
	parts []string
	err   error
}

func (r *reads) Read(b []byte) (int, error) {
	if len(r.parts) == 0 {
		return 0, r.err
	}
	n := copy(b, r.parts[0])
	if r.parts[0] = r.parts[0][n:]; r.parts[0] == "" {
		r.parts = r.parts[1:]
	}
	return n, nil
}

// cutAll returns the chunks of the stream that arrives as parts, everything
// a client gets of it, and what ended it: io.EOF or err.
func cutAll(t *testing.T, err error, parts ...string) (chunks []string, sent string, end error) {
	t.Helper()
	s, openErr := stream.Open(stream.Config{Budget: freeBudget{}, MaxChunk: 1 << 20})
	if openErr != nil {
		t.Fatal(openErr)
	}
	defer s.Close()
	src, h := NewSource(&reads{parts: parts, err: err}), s.Half(stream.ToClient)
	for {
		p, err := src.Next(t.Context(), h)
		if err != nil {
			return chunks, sent, err
		}
		if len(p.Data) == 0 {
			t.Fatal("a piece without bytes")
		}
		if !p.Plain {
			chunks = append(chunks, string(p.Data))
		}
		sent += string(p.Data)
		h.Done()
	}
}

// TestSplitEvents: a chunk is one event with its blank line, whatever ends
// its lines; a byte order mark, comments and blank lines between events are
// in no chunk, and a client gets every byte.
func TestSplitEvents(t *testing.T) {
	tests := []struct {
		name, in string
		want     []string
	}{
		{"LF", "data: a\n\ndata: b\n\n", []string{"data: a\n\n", "data: b\n\n"}},
		{"CRLF", "data: a\r\n\r\ndata: b\r\n\r\n", []string{"data: a\r\n\r\n", "data: b\r\n\r\n"}},
		{"CR", "data: a\r\rdata: b\r\r", []string{"data: a\r\r", "data: b\r\r"}},
		{"mixed line ends", "data: a\r\n\ndata: b\n\r\ndata: c\r\n\rdata: d\n\n", []string{"data: a\r\n\n", "data: b\n\r\n", "data: c\r\n\r", "data: d\n\n"}},
		{"several data lines", "event: x\ndata: a\ndata: b\nid: 7\n\n", []string{"event: x\ndata: a\ndata: b\nid: 7\n\n"}},
		{"no space, no value, no colon", "data:a\ndata:\ndata\n\n", []string{"data:a\ndata:\ndata\n\n"}},
		{"a byte order mark", "\xef\xbb\xbfdata: a\n\n", []string{"data: a\n\n"}},
		{"a byte order mark and a comment", "\xef\xbb\xbf: hi\ndata: a\n\n", []string{"data: a\n\n"}},
		{"a byte order mark that comes late is a field name", "data: a\n\n\xef\xbb\xbfdata: b\n\n", []string{"data: a\n\n", "\xef\xbb\xbfdata: b\n\n"}},
		{"a comment before an event", ": hi\ndata: a\n\n", []string{"data: a\n\n"}},
		{"a comment that is a block", ": hi\n\ndata: a\n\n", []string{"data: a\n\n"}},
		{"a comment inside an event", "data: a\n: hi\ndata: b\n\n", []string{"data: a\n: hi\ndata: b\n\n"}},
		{"only comments", ": a\n\n: b\r\n\r\n:\r", nil},
		{"blank lines between events", "\n\r\n\rdata: a\n\n\n\n\r\ndata: b\n\n", []string{"data: a\n\n", "data: b\n\n"}},
		{"fields without data", "id: 1\n\nretry: 5\n\n", []string{"id: 1\n\n", "retry: 5\n\n"}},
		{"an event without its blank line", "data: a\n\ndata: b\n", []string{"data: a\n\n", "data: b\n"}},
		{"an event cut in a line", "data: a\n\ndata: b", []string{"data: a\n\n", "data: b"}},
		{"a comment cut in its line", "data: a\n\n: b", []string{"data: a\n\n"}},
		{"nothing", "", nil},
		{"a lone CR", "\r", nil},
		{"half a byte order mark", "\xef\xbb", []string{"\xef\xbb"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			whole := []string{tt.in}
			if tt.in == "" {
				whole = nil
			}
			for name, parts := range map[string][]string{"in one read": whole, "byte by byte": strings.Split(tt.in, "")} {
				if name == "byte by byte" {
					parts = bytewise(tt.in)
				}
				chunks, sent, err := cutAll(t, io.EOF, parts...)
				if !errors.Is(err, io.EOF) {
					t.Fatalf("%s: the stream ended with %v", name, err)
				}
				if got := joinCR(chunks); !slices.Equal(got, joinCR(tt.want)) {
					t.Errorf("%s: chunks %q, want %q", name, chunks, tt.want)
				}
				if sent != tt.in {
					t.Errorf("%s: the client gets %q, want %q", name, sent, tt.in)
				}
			}
		})
	}
}

// bytewise returns s one byte a string.
func bytewise(s string) []string {
	var out []string
	for i := range len(s) {
		out = append(out, s[i:i+1])
	}
	return out
}

// joinCR drops the LF of a CRLF blank line, which an event read byte by byte
// does not wait for.
func joinCR(chunks []string) []string {
	var out []string
	for _, c := range chunks {
		if strings.HasSuffix(c, "\r\n") {
			c = strings.TrimSuffix(c, "\n")
		}
		out = append(out, c)
	}
	return out
}

// TestSplitDoesNotWait: an event goes out when its blank line is in, also a
// CR one whose LF may still follow, and a comment as its bytes arrive.
func TestSplitDoesNotWait(t *testing.T) {
	tests := []struct {
		name  string
		parts []string
		want  []string
	}{
		{"an event that ends in CR", []string{"data: a\r\n\r", "\ndata: b\r\r"}, []string{"data: a\r\n\r", "\n", "data: b\r\r"}},
		{"an LF that is a blank line of its own", []string{"data: a\n\r", "\n\n"}, []string{"data: a\n\r", "\n\n"}},
		{"a comment in parts", []string{": ke", "ep", "\r", "\n", "\r\ndata: a\n\n"}, []string{": ke", "ep", "\r", "\n", "\r\n", "data: a\n\n"}},
		{"an LF inside an event", []string{"data: a\r", "\ndata: b\r", "\n\r", "\n"}, []string{"data: a\r\ndata: b\r\n\r", "\n"}},
		{"a CR blank line after a CR line end", []string{"data: a\r", "\r", "data: b\r", "\r"}, []string{"data: a\r\r", "data: b\r\r"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var sp Splitter
			var got []string
			var data []byte
			for _, part := range tt.parts {
				data = append(data, part...)
				for len(data) > 0 {
					cut, err := sp.Split(data, false)
					if err != nil {
						t.Fatal(err)
					}
					if cut.N == 0 {
						break
					}
					got = append(got, string(data[:cut.N]))
					data = data[cut.N:]
				}
			}
			if !slices.Equal(got, tt.want) || len(data) > 0 {
				t.Errorf("pieces %q with %q left, want %q", got, data, tt.want)
			}
		})
	}
}

// TestSplitDropsACutEvent: when the Upstream fails inside an event, nobody
// sees what is there of it.
func TestSplitDropsACutEvent(t *testing.T) {
	reset := errors.New("reset")
	chunks, sent, err := cutAll(t, reset, "data: a\n\nda", "ta: b\n")
	if !errors.Is(err, reset) || !slices.Equal(chunks, []string{"data: a\n\n"}) || sent != "data: a\n\n" {
		t.Errorf("chunks %q, sent %q, error %v", chunks, sent, err)
	}
}

// reference cuts a whole stream the way the format describes it: line by
// line. It returns the events, blank line included, and says whether the last
// one is cut.
func reference(in string) (events []string, cut bool) {
	in = strings.TrimPrefix(in, bom)
	begin, open := 0, false
	for i := 0; i < len(in); {
		j := strings.IndexAny(in[i:], lineEnds)
		if j < 0 {
			if in[i] != ':' {
				open = true
			}
			break
		}
		line, next := in[i:i+j], i+j+1
		if in[i+j] == '\r' && next < len(in) && in[next] == '\n' {
			next++
		}
		switch {
		case line == "" && open:
			events, begin, open = append(events, in[begin:next]), next, false
		case line == "", line[0] == ':' && !open:
			begin = next
		default:
			open = true
		}
		i = next
	}
	if open {
		return append(events, in[begin:]), true
	}
	return events, false
}

// FuzzSplit: however reads cut a stream, a client gets every byte of it, the
// chunks are its events and their fields those of the whole event.
func FuzzSplit(f *testing.F) {
	for _, s := range []string{
		"data: a\n\ndata: b\n\n", "\xef\xbb\xbf: hi\r\n\r\nevent: x\r\ndata: a\r\ndata: b\r\n\r\n",
		"data: a\r\rdata: b\r", ":\n\n:x", "\n\r\n\rid\ndata\n\nretry: 5\n\nx",
	} {
		f.Add([]byte(s), []byte{3, 1, 7})
	}
	f.Fuzz(func(t *testing.T, in, cuts []byte) {
		var parts []string
		rest := string(in)
		for i := 0; rest != ""; i++ {
			n := len(rest)
			if len(cuts) > 0 {
				n = min(n, int(cuts[i%len(cuts)])+1)
			}
			parts, rest = append(parts, rest[:n]), rest[n:]
		}
		chunks, sent, err := cutAll(t, io.EOF, parts...)
		if !errors.Is(err, io.EOF) || sent != string(in) {
			t.Fatalf("sent %q with %v, want %q", sent, err, in)
		}
		want, _ := reference(string(in))
		if !slices.Equal(joinCR(chunks), joinCR(want)) {
			t.Fatalf("chunks %q, want %q", chunks, want)
		}
		for _, c := range chunks {
			e := Parse([]byte(c))
			if again := Parse(e.Append(nil)); !same(e, again) {
				t.Fatalf("Parse(%q) = %+v, and %+v once written and read", c, e, again)
			}
		}
	})
}

// same reports whether a and b are one event to a client.
func same(a, b Event) bool {
	return bytes.Equal(a.Name, b.Name) && bytes.Equal(a.Data, b.Data) && a.HasData == b.HasData &&
		bytes.Equal(a.ID, b.ID) && a.HasID == b.HasID && a.Retry == b.Retry
}
