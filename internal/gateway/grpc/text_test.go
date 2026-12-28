// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package grpc

import (
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
)

// Tests for the text form of gRPC-Web, which has base64 around the bytes of the
// binary form (docs/architecture/07-multi-protocol.md "Libraries and
// pass-through").

// noText is what a client is told whose text is none.
const noText = codeMalformed + ": the body is no base64, as its content type says it is"

// inText returns the pieces given as the text form has them, each with the padding
// that it needs.
func inText(pieces ...string) string {
	var b strings.Builder
	for _, p := range pieces {
		b.WriteString(base64.StdEncoding.EncodeToString([]byte(p)))
	}
	return b.String()
}

// fromText returns what text stands for, read four characters at a time, up to the
// first that are no base64, and whether all of them are.
func fromText(text string) (string, bool) {
	var b []byte
	for ; len(text) >= 4; text = text[4:] {
		some, err := base64.StdEncoding.DecodeString(text[:4])
		if err != nil || strings.ContainsAny(text[:4], "\r\n") {
			return string(b), false
		}
		b = append(b, some...)
	}
	return string(b), text == ""
}

// TestTextReader: a client writes base64 in one piece or in several, each with the
// padding that it needs, and gets what it sent back out however the text comes in.
// What is no base64 is a fault of the client, behind what came ahead of it, and a
// client that is gone is none.
func TestTextReader(t *testing.T) {
	long := strings.Repeat("a long message, ", 1000)
	for _, tc := range []struct {
		name, sent string
		// gone tells that the client breaks off behind sent instead of ending.
		gone      bool
		want, end string
	}{
		{name: "nothing"},
		{name: "a piece without padding", sent: inText("pen"), want: "pen"},
		{name: "a piece with one character of padding", sent: inText("pens!"), want: "pens!"},
		{name: "a piece with two characters of padding", sent: inText("pens"), want: "pens"},
		{name: "every character", sent: "+/+/abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789==", want: must(t, "+/+/abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789==")},
		{name: "pieces", sent: inText("a", "bc", "def", "", "ghij", "k"), want: "abcdefghijk"},
		{name: "a long piece", sent: inText(long), want: long},
		{name: "long pieces", sent: inText(long[:5000], long[:1], long[:5001], long), want: long[:5000] + long[:1] + long[:5001] + long},
		{name: "another character", sent: inText("pen") + "pe*s", want: "pen", end: noText},
		{name: "a character of the other alphabet", sent: inText("pen") + "pe_s", want: "pen", end: noText},
		{name: "a line break between pieces", sent: inText("pen") + "\n" + inText("ink"), want: "pen", end: noText},
		{name: "four line breaks", sent: inText("pen") + "\r\n\r\n" + inText("ink"), want: "pen", end: noText},
		{name: "a line break behind another character", sent: inText("pen") + "p*\nn", want: "pen", end: noText},
		{name: "three characters of padding", sent: inText("pen") + "p===", want: "pen", end: noText},
		{name: "padding alone", sent: "====", end: noText},
		{name: "padding ahead of more", sent: inText("pen") + "pe=s", want: "pen", end: noText},
		{name: "the end inside four characters", sent: inText("pen", "p") + "pe=", want: "penp", end: noText},
		{name: "the end behind one character", sent: "p", end: noText},
		{name: "gone", sent: inText("pen", "p"), gone: true, want: "penp", end: "gone"},
		{name: "gone inside four characters", sent: inText("pen", "p") + "pe=", gone: true, want: "penp", end: "gone"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for how, chop := range map[string]func(io.Reader) io.Reader{
				"whole": func(r io.Reader) io.Reader { return r }, "in bytes": iotest.OneByteReader, "in halves": iotest.HalfReader, "with the end": iotest.DataErrReader,
			} {
				var body io.Reader = strings.NewReader(tc.sent)
				if tc.gone {
					body = io.MultiReader(body, iotest.ErrReader(errGone))
				}
				r := newTextReader(chop(body))
				if n, err := r.Read(nil); n != 0 || err != nil {
					t.Errorf("%s: a read of nothing returns %d, %v", how, n, err)
				}
				b, err := io.ReadAll(r)
				if err == nil {
					err = io.EOF
				}
				if string(b) != tc.want || ends(err) != tc.end {
					t.Errorf("%s: %d bytes %.40q with the end %q, want %d %.40q and %q", how, len(b), b, ends(err), len(tc.want), tc.want, tc.end)
				}
				if _, again := r.Read(make([]byte, 1)); ends(again) != tc.end {
					t.Errorf("%s: the next read ends with %q, want %q", how, ends(again), tc.end)
				}
			}
		})
	}
}

// must returns what text stands for.
func must(tb testing.TB, text string) string {
	tb.Helper()
	b, ok := fromText(text)
	if !ok {
		tb.Fatalf("%q is no base64", text)
	}
	return b
}

// taken is a response that keeps what is done to it.
type taken struct {
	header http.Header
	did    []string
	// fails is what writes return.
	fails error
}

// Header implements http.ResponseWriter.
func (w *taken) Header() http.Header { return w.header }

// WriteHeader implements http.ResponseWriter.
func (w *taken) WriteHeader(status int) {
	w.did = append(w.did, http.StatusText(status)+" "+w.header.Get("Content-Type"))
}

// Write implements http.ResponseWriter.
func (w *taken) Write(b []byte) (int, error) {
	w.did = append(w.did, string(b))
	if w.fails != nil {
		return 0, w.fails
	}
	return len(b), nil
}

// Flush implements http.Flusher.
func (w *taken) Flush() { w.did = append(w.did, "flush") }

// TestTextWriter: what connect-go writes of a gRPC-Web answer goes out as base64
// under the content type of the text form. Every flush ends a piece, so that the
// client can read all that was sent, and between two of them one piece holds
// everything, in parts of a bounded size.
func TestTextWriter(t *testing.T) {
	const media = "application/grpc-web-text+proto"
	long := strings.Repeat("a long message, ", 500)
	for _, tc := range []struct {
		name string
		do   func(w *textWriter)
		want []string
	}{
		{"nothing", func(*textWriter) {}, nil},
		{"a header section", func(w *textWriter) { w.WriteHeader(http.StatusOK); w.Flush() }, []string{"OK " + media, "flush"}},
		{"a flush alone", func(w *textWriter) { w.Flush() }, []string{"flush"}},
		{"a piece at the end", func(w *textWriter) { put(t, w, "pe", "ns") }, []string{inText("pens")}},
		{"pieces", func(w *textWriter) {
			put(t, w, "p", "", "ens")
			w.Flush()
			w.Flush()
			put(t, w, "ink")
			w.Flush()
			put(t, w, "a")
		}, []string{inText("pens"), "flush", "flush", inText("ink"), "flush", inText("a")}},
		{"a long piece", func(w *textWriter) {
			put(t, w, "a", long)
			w.Flush()
		}, []string{inText("a" + long[:3071]), inText(long[3071:6143]), inText(long[6143:]), "flush"}},
		{"a piece of the size of a part", func(w *textWriter) {
			put(t, w, long[:3072])
			w.Flush()
		}, []string{inText(long[:3072]), "flush"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := &taken{header: http.Header{"Content-Type": {"application/grpc-web+proto"}}}
			w := newTextWriter(got, media)
			tc.do(w)
			w.send()
			if !slices.Equal(got.did, tc.want) {
				t.Errorf("%.80q went out, want %.80q", got.did, tc.want)
			}
			if len(got.did) > 0 && got.header.Get("Content-Type") != media {
				t.Errorf("the content type is %q, want %s", got.header.Get("Content-Type"), media)
			}
		})
	}
}

// put writes the parts given.
func put(tb testing.TB, w io.Writer, parts ...string) {
	tb.Helper()
	for _, p := range parts {
		if n, err := io.WriteString(w, p); n != len(p) || err != nil {
			tb.Errorf("Write of %d bytes = %d, %v", len(p), n, err)
		}
	}
}

// TestTextWriterFails: once the client takes no more, the writes after that say so,
// and nothing else goes out.
func TestTextWriterFails(t *testing.T) {
	got := &taken{header: http.Header{}, fails: errGone}
	w := newTextWriter(got, "application/grpc-web-text")
	put(t, w, "pen")
	w.Flush()
	for range 2 {
		if n, err := io.WriteString(w, "ink"); n != 0 || !errors.Is(err, errGone) {
			t.Errorf("Write = %d, %v, want 0, %v", n, err, errGone)
		}
		w.Flush()
	}
	if want := []string{inText("pen"), "flush", "flush", "flush"}; !slices.Equal(got.did, want) {
		t.Errorf("%q went out, want %q", got.did, want)
	}
}

// FuzzText: what a client reads four characters at a time is what was written,
// however that was cut into pieces, and the Node reads whatever a client sends as if
// it did so too.
func FuzzText(f *testing.F) {
	f.Add("one message and another", uint16(7), uint16(3))
	f.Add(inText("a", "bc", "def"), uint16(1), uint16(1))
	f.Add("cGVu\r\n\r\ncGVu", uint16(4), uint16(5))
	f.Add("cGVucA==cGU=c===", uint16(100), uint16(1000))
	f.Fuzz(func(t *testing.T, data string, size, chunk uint16) {
		got := &taken{header: http.Header{}}
		w := newTextWriter(got, "application/grpc-web-text")
		for part := range slices.Chunk([]byte(data), int(size)+1) {
			put(t, w, string(part))
			w.Flush()
		}
		// Five letters are no text.
		text := strings.Join(slices.DeleteFunc(got.did, func(s string) bool { return s == "flush" }), "")
		if back, ok := fromText(text); !ok || back != data {
			t.Errorf("%q went out for %q, which reads as %q, %t", text, data, back, ok)
		}
		want, ok := fromText(data)
		b, err := io.ReadAll(iotest.OneByteReader(newTextReader(&chunks{data, int(chunk) + 1})))
		if string(b) != want || (err == nil) != ok {
			t.Errorf("%q reads as %q, %v, want %q, %t", data, b, err, want, ok)
		}
	})
}

// chunks reads text in chunks of the size given.
type chunks struct {
	text string
	size int
}

// Read implements io.Reader.
func (c *chunks) Read(p []byte) (int, error) {
	if c.text == "" {
		return 0, io.EOF
	}
	n := copy(p, c.text[:min(c.size, len(c.text))])
	c.text = c.text[n:]
	return n, nil
}
