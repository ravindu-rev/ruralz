// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package grpc

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/ravindu-rev/ruralz/internal/errcode"
)

// Tests for the readers of the messages of a client: envelopes, the message of a
// unary Connect call, and what a client can break in either
// (docs/architecture/07-multi-protocol.md "Streams and chunks").

// errGone is what the reads of a client that is gone fail with.
var errGone = errors.New("the client is gone")

// pack returns an envelope with the flags around the bytes b.
func pack(flags byte, b string) string {
	head := binary.BigEndian.AppendUint32([]byte{flags}, uint32(len(b))) //nolint:gosec // the messages of the tests are short
	return string(head) + b
}

// zip returns b as gzip has it.
func zip(tb testing.TB, b string) string {
	tb.Helper()
	var out bytes.Buffer
	z := gzip.NewWriter(&out)
	if _, err := io.WriteString(z, b); err != nil {
		tb.Fatal(err)
	}
	if err := z.Close(); err != nil {
		tb.Fatal(err)
	}
	return out.String()
}

// says returns the RZ code of err and what it says for the client.
func says(err error) string {
	code, _ := errcode.CodeOf(err)
	return code + ": " + detailOf(err)
}

// ends says how a reader ended: "" at its end, "gone" when the client broke it
// off, and the code and the words of a fault.
func ends(err error) string {
	switch {
	case errors.Is(err, io.EOF):
		return ""
	case errors.Is(err, errGone):
		return "gone"
	default:
		return says(err)
	}
}

// what a client that breaks an envelope is told.
const (
	noGzip   = codeMalformed + ": a message is no gzip, as the call says it is"
	cutShort = codeMalformed + ": the request ends inside a message"
	oddFlags = codeMalformed + ": a message has flags that the protocol does not define"
	noCoding = codeMalformed + ": a message is compressed, and the call does not say how"
)

// TestEnvelopes: the messages of an enveloped call come one after the other, each
// decompressed when its flag says so, until the client ends them; what breaks the
// protocol is a fault that says so, and a client that is gone is none.
func TestEnvelopes(t *testing.T) {
	long := strings.Repeat("a long message ", 5000)
	for _, tc := range []struct {
		name string
		gzip bool
		sent string
		// gone tells that the client breaks off behind sent instead of ending.
		gone bool
		want []string
		// sizes are what next says of the messages.
		sizes []int64
		end   string
	}{
		{name: "no message"},
		{name: "messages", sent: pack(0, "one") + pack(0, "") + pack(0, long), want: []string{"one", "", long}, sizes: []int64{3, 0, int64(len(long))}},
		{name: "compressed messages", gzip: true, sent: pack(1, zip(t, "one")) + pack(1, zip(t, "")) + pack(1, zip(t, long)), want: []string{"one", "", long}, sizes: []int64{-1, -1, -1}},
		{name: "some compressed", gzip: true, sent: pack(0, "one") + pack(1, zip(t, "two")) + pack(0, "three"), want: []string{"one", "two", "three"}, sizes: []int64{3, -1, 5}},
		{name: "nothing, compressed", gzip: true, sent: pack(1, ""), want: []string{""}, sizes: []int64{0}},
		{name: "a message of several gzip members", gzip: true, sent: pack(1, zip(t, "on")+zip(t, "e")), want: []string{"one"}, sizes: []int64{-1}},
		{name: "compressed, though the call does not say so", sent: pack(0, "one") + pack(1, zip(t, "two")), want: []string{"one"}, sizes: []int64{3}, end: noCoding},
		{name: "nothing compressed, though the call does not say so", sent: pack(1, ""), end: noCoding},
		{name: "a flag of the server", sent: pack(2, "{}"), end: oddFlags},
		{name: "a flag of the server on a compressed message", gzip: true, sent: pack(3, zip(t, "{}")), end: oddFlags},
		{name: "the flag of trailers", sent: pack(0x80, "grpc-status: 0\r\n"), end: oddFlags},
		{name: "the end inside a prefix", sent: pack(0, "one") + "\x00\x00", want: []string{"one"}, sizes: []int64{3}, end: cutShort},
		{name: "the end inside a message", sent: pack(0, "one")[:7], want: []string{"on"}, sizes: []int64{3}, end: cutShort},
		{name: "the end ahead of a message", sent: pack(0, "one")[:5], want: []string{""}, sizes: []int64{3}, end: cutShort},
		{name: "the end inside a compressed message", gzip: true, sent: pack(1, zip(t, long))[:30], want: []string{""}, sizes: []int64{-1}, end: cutShort},
		{name: "the end inside the head of a compressed message", gzip: true, sent: pack(1, zip(t, long))[:9], want: []string{""}, sizes: []int64{-1}, end: cutShort},
		{name: "no gzip", gzip: true, sent: pack(1, "not compressed at all"), want: []string{""}, sizes: []int64{-1}, end: noGzip},
		{name: "gzip that ends early", gzip: true, sent: pack(1, zip(t, "one")[:15]) + pack(0, "two"), want: []string{""}, sizes: []int64{-1}, end: noGzip},
		{name: "gzip with a wrong sum", gzip: true, sent: pack(1, zip(t, "one")[:20]+"\x00\x00\x00\x00\x00\x00\x00\x00"), want: []string{"one"}, sizes: []int64{-1}, end: noGzip},
		{name: "something behind the gzip", gzip: true, sent: pack(1, zip(t, "one")+"two"), want: []string{"one"}, sizes: []int64{-1}, end: noGzip},
		{name: "gone between messages", gone: true, sent: pack(0, "one"), want: []string{"one"}, sizes: []int64{3}, end: "gone"},
		{name: "gone inside a prefix", gone: true, sent: "\x00\x00", end: "gone"},
		{name: "gone inside a message", gone: true, sent: pack(0, "one")[:7], want: []string{"on"}, sizes: []int64{3}, end: "gone"},
		{name: "gone inside a compressed message", gzip: true, gone: true, sent: pack(1, zip(t, long))[:30], want: []string{""}, sizes: []int64{-1}, end: "gone"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for how, chop := range map[string]func(io.Reader) io.Reader{
				"whole": func(r io.Reader) io.Reader { return r }, "in bytes": iotest.OneByteReader, "with the end": iotest.DataErrReader,
			} {
				var body io.Reader = strings.NewReader(tc.sent)
				if tc.gone {
					body = io.MultiReader(body, iotest.ErrReader(errGone))
				}
				e := &envelopes{body: source{r: chop(body)}, lib: NewLibrary(nil, nil), gzip: tc.gzip}
				var (
					got   []string
					sizes []int64
					err   error
					b     []byte
				)
				for err == nil {
					var size int64
					if size, err = e.next(); err != nil {
						break
					}
					b, err = io.ReadAll(e)
					got, sizes = append(got, string(b)), append(sizes, size)
				}
				e.release()
				if len(got) > 0 && tc.end != "" && len(tc.want) == len(got) && strings.HasPrefix(got[len(got)-1], tc.want[len(got)-1]) {
					// How much of a broken message comes is the business of the reader of
					// gzip.
					got[len(got)-1] = tc.want[len(got)-1]
				}
				if !slices.Equal(got, tc.want) || !slices.Equal(sizes, tc.sizes) || ends(err) != tc.end {
					t.Errorf("%s: %d messages with the sizes %v and the end %q, want %d, %v and %q", how, len(got), sizes, ends(err), len(tc.want), tc.sizes, tc.end)
				}
			}
		})
	}
}

// TestOnlyMessage: the end of the one message of a call is that of its request, so
// what follows the message is a fault of the message
// (docs/architecture/07-multi-protocol.md "Method types, retries and balancing").
func TestOnlyMessage(t *testing.T) {
	const more = codeNoProcedure + ": the method takes one message"
	for _, tc := range []struct {
		name, sent string
		gone       bool
		want       string
	}{
		{"one", pack(0, "one"), false, ""},
		{"one without content", pack(0, ""), false, ""},
		{"one, compressed", pack(1, zip(t, "one")), false, ""},
		{"two", pack(0, "one") + pack(0, "two"), false, more},
		{"two, the second without content", pack(0, "one") + pack(0, ""), false, more},
		{"two, the second compressed", pack(0, "one") + pack(1, zip(t, "two")), false, more},
		{"half a prefix behind it", pack(0, "one") + "\x00", false, cutShort},
		{"flags behind it", pack(0, "one") + pack(4, ""), false, oddFlags},
		{"no gzip behind it", pack(0, "one") + pack(1, "two"), false, noGzip},
		{"gone behind it", pack(0, "one"), true, "gone"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var body io.Reader = strings.NewReader(tc.sent)
			if tc.gone {
				body = io.MultiReader(body, iotest.ErrReader(errGone))
			}
			e := &envelopes{body: source{r: body}, lib: NewLibrary(nil, nil), gzip: true}
			defer e.release()
			if _, err := e.next(); err != nil {
				t.Fatal(err)
			}
			b, err := io.ReadAll(only{e})
			if err == nil {
				err = io.EOF
			}
			if s := string(b); s != "one" && s != "" || ends(err) != tc.want {
				t.Errorf("the message %q and the end %q, want the end %q", b, ends(err), tc.want)
			}
		})
	}
}

// TestInflated: the compressed message of a unary Connect call, whose body has no
// envelope. A body without content is a message without content.
func TestInflated(t *testing.T) {
	const noGzip = codeMalformed + ": the message is no gzip, as the call says it is"
	long := strings.Repeat("a long message ", 5000)
	for _, tc := range []struct {
		name, sent string
		gone       bool
		want, end  string
	}{
		{"a message", zip(t, long), false, long, ""},
		{"a message without content", zip(t, ""), false, "", ""},
		{"no body", "", false, "", ""},
		{"no gzip", "not compressed at all", false, "", noGzip},
		{"one byte", "\x1f", false, "", noGzip},
		{"cut short", zip(t, long)[:30], false, "", noGzip},
		{"something behind it", zip(t, "one") + "two", false, "one", noGzip},
		{"gone at once", "", true, "", "gone"},
		{"gone in the head", zip(t, "one")[:4], true, "", "gone"},
		{"gone in the message", zip(t, long)[:30], true, "", "gone"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var body io.Reader = strings.NewReader(tc.sent)
			if tc.gone {
				body = io.MultiReader(body, iotest.ErrReader(errGone))
			}
			m := &inflated{body: source{r: body}, lib: NewLibrary(nil, nil)}
			b, err := io.ReadAll(m)
			if err == nil {
				err = io.EOF
			}
			if !strings.HasPrefix(string(b), tc.want) || tc.end == "" && string(b) != tc.want || ends(err) != tc.end {
				t.Errorf("%d bytes and the end %q, want %d and %q", len(b), ends(err), len(tc.want), tc.end)
			}
			if n, again := m.Read(make([]byte, 1)); n != 0 || ends(again) != ends(err) {
				t.Errorf("one more read: %d, %v, want the end again", n, again)
			}
			// Another request may use the memory from here on.
			m.release()
			m.release()
			if n, err := m.Read(make([]byte, 1)); n != 0 || err == nil {
				t.Errorf("a read of a message that was given back: %d, %v", n, err)
			}
		})
	}
}

// TestInflatersForget: a gzip reader that goes back to the Library neither keeps
// the request that it read from nor hands anything of it to the next one.
func TestInflatersForget(t *testing.T) {
	l := NewLibrary(nil, nil)
	z := l.inflater()
	if err := z.Reset(strings.NewReader(zip(t, "secret"))); err != nil {
		t.Fatal(err)
	}
	l.keep(z)
	if b, _ := io.ReadAll(z); len(b) != 0 {
		t.Errorf("a reader that was given back reads %q", b)
	}
	for _, want := range []string{"one", "two"} {
		e := &envelopes{body: source{r: strings.NewReader(pack(1, zip(t, want)))}, lib: l, gzip: true}
		if _, err := e.next(); err != nil {
			t.Fatal(err)
		}
		if b, err := io.ReadAll(e); err != nil || string(b) != want {
			t.Errorf("the message %q, %v, want %q", b, err, want)
		}
		e.release()
		e.release()
	}
}

// FuzzEnvelopes: whatever a client sends, its messages are those that a reader
// finds which has all of it in memory, the reads end with the end of the request or
// with a fault that breaks the protocol, and no message is read over the length
// that its envelope says.
func FuzzEnvelopes(f *testing.F) {
	for _, s := range []string{
		"", pack(0, "one"), pack(0, "") + pack(0, "two"), pack(1, zip(f, "one")), pack(1, ""), pack(2, "{}"), pack(0x80, "x"),
		pack(0, "one")[:6], pack(1, zip(f, "one")[:12]), pack(1, zip(f, "one")+"x"), "\x00\xff\xff\xff\xff" + "short", "\x00\x00",
	} {
		f.Add([]byte(s), true)
		f.Add([]byte(s), false)
	}
	lib := NewLibrary(nil, nil)
	f.Fuzz(func(t *testing.T, sent []byte, zipped bool) {
		e := &envelopes{body: source{r: bytes.NewReader(sent)}, lib: lib, gzip: zipped}
		defer e.release()
		rest := sent
		for {
			want, more, ok := reference(rest, zipped)
			size, err := e.next()
			var got []byte
			if err == nil {
				got, err = io.ReadAll(io.LimitReader(e, 1<<20))
			}
			switch {
			case !ok:
				if err == nil || !errors.Is(err, io.EOF) && !strings.HasPrefix(says(err), codeMalformed+": ") || errors.Is(err, io.EOF) != (len(rest) == 0) {
					t.Fatalf("the end of %q is %v", rest, err)
				}
				return
			case err != nil || !bytes.Equal(got, want) || size != int64(len(want)) && size != -1:
				t.Fatalf("the message is %q with the size %d, %v, want %q", got, size, err, want)
			case len(want) >= 1<<20:
				return
			}
			rest = more
		}
	})
}

// reference returns the first message in b and what follows it, and false for a b
// without a whole one.
func reference(b []byte, zipped bool) (msg, rest []byte, ok bool) {
	if len(b) < 5 || b[0] > 1 || b[0] == 1 && !zipped {
		return nil, nil, false
	}
	n := uint64(b[1])<<24 | uint64(b[2])<<16 | uint64(b[3])<<8 | uint64(b[4])
	rest = b[5:]
	if uint64(len(rest)) < n {
		return nil, nil, false
	}
	msg, rest = rest[:n], rest[n:]
	if b[0] == 1 && n > 0 {
		z, err := gzip.NewReader(bytes.NewReader(msg))
		if err != nil {
			return nil, nil, false
		}
		if msg, err = io.ReadAll(io.LimitReader(z, 1<<20)); err != nil {
			return nil, nil, false
		}
	}
	return msg, rest, true
}
