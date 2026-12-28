// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package transport

import (
	"compress/gzip"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/encoding"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockgrpc"
)

// other is a compression that some other part of the program knows, and leaves
// messages as they are.
type other struct{ io.Writer }

func (other) Name() string { return "other" }

func (other) Compress(w io.Writer) (io.WriteCloser, error) { return other{w}, nil }

func (other) Decompress(r io.Reader) (io.Reader, error) { return r, nil }

func (other) Close() error { return nil }

// grpc-go takes a compression only while the program starts.
var _ = func() bool {
	encoding.RegisterCompressor(other{})
	return true
}()

// TestOfferedCompression checks that a call offers the server gzip and nothing
// else, whatever the program knows, and that its own message goes out as it is.
func TestOfferedCompression(t *testing.T) {
	seen := make(chan http.Header, 2)
	flags := make(chan byte, 2)
	s := raw(t, func(w http.ResponseWriter, r *http.Request) {
		seen <- r.Header.Clone()
		var prefix [1]byte
		_, _ = io.ReadFull(r.Body, prefix[:])
		flags <- prefix[0]
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/grpc")
		_, _ = w.Write(mockgrpc.Frame([]byte("m")))
		w.Header().Set(http.TrailerPrefix+"Grpc-Status", "0")
	})
	r := newRig(t, s.Addr(), nil)
	check := func(shape string) {
		t.Helper()
		h, flag := <-seen, <-flags
		if got := h.Values("Grpc-Accept-Encoding"); !slices.Equal(got, []string{"gzip"}) {
			t.Errorf("a %s call offers the compressions %q, want gzip alone", shape, got)
		}
		if got := h.Values("Grpc-Encoding"); len(got) > 0 || flag != 0 {
			t.Errorf("a %s call sent its message with the encoding %q and the flags %d, want neither", shape, got, flag)
		}
	}
	long := strings.Repeat("message ", 10_000)
	if _, body, err := r.unary(t.Context(), &Call{}, nil, long); body != "m" || err != nil {
		t.Errorf("the unary call gave %q, %v", body, err)
	}
	check("unary")
	resp, err := r.stream(t.Context(), &Call{}, sending(long))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := messagesOf(resp.Body); !slices.Equal(got, []string{"m"}) || err != nil {
		t.Errorf("the streamed call gave %q, %v", got, err)
	}
	_ = resp.Body.Close()
	check("streamed")
}

// zipped returns s compressed.
func zipped(tb testing.TB, s string) string {
	tb.Helper()
	var b strings.Builder
	z := gzip.NewWriter(&b)
	if _, err := io.WriteString(z, s); err != nil {
		tb.Fatal(err)
	}
	if err := z.Close(); err != nil {
		tb.Fatal(err)
	}
	return b.String()
}

// unzipped returns what the gzip data holds.
func unzipped(data string) (string, error) {
	z, err := gzip.NewReader(strings.NewReader(data))
	if err != nil {
		return "", err
	}
	b, err := io.ReadAll(z)
	return string(b), err
}

// TestCompressedReplies checks that the message of a unary call comes without the
// compression that the server gave it, and that its limit holds for what is in it, not
// for what it has on the wire. A message of a stream comes as the server sent it, and
// says so: whoever reads it decompresses it, within the memory and the limit of the
// stream.
func TestCompressedReplies(t *testing.T) {
	const limit = 10_000
	for _, tc := range []struct {
		name string
		size int
		over bool
	}{
		{name: "nothing"},
		{name: "a short message", size: 1},
		{name: "a message of the limit", size: limit},
		{name: "a byte over the limit", size: limit + 1, over: true},
		{name: "two bytes over the limit", size: limit + 2, over: true},
		{name: "a message that is far over the limit", size: 500 * limit, over: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msg := strings.Repeat("m", tc.size)
			s := server(t, mockgrpc.Config{Handler: func(c *mockgrpc.Call) error {
				return errors.Join(grpc.SetSendCompressor(c.Context(), "gzip"), c.Send([]byte(msg)))
			}})
			r := newRig(t, s.Addr(), nil)

			got, body, err := r.unary(t.Context(), &Call{MaxMessage: limit}, nil, "")
			switch {
			case got.StatusCode == 0:
				t.Errorf("the unary call failed: %v", err)
			case tc.over && (!errors.Is(err, filter.ErrTooLarge) || got.StatusCode != http.StatusOK || got.ContentLength != limit+1):
				t.Errorf("the unary call gave %d with length %d, %v; want 200 with %d, %v", got.StatusCode, got.ContentLength, err, limit+1, filter.ErrTooLarge)
			case !tc.over && (err != nil || body != msg || got.ContentLength != int64(tc.size)):
				t.Errorf("the unary call gave %d bytes with length %d, %v; want the %d of the message", len(body), got.ContentLength, err, tc.size)
			}

			resp, err := r.stream(t.Context(), &Call{MaxMessage: limit}, sending())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = resp.Body.Close() }()
			raw, zip, err := nextRaw(resp.Body)
			if err != nil || zip != (tc.size > 0) {
				t.Fatalf("the streamed call gave a message of %d bytes, compressed %t, %v; want a compressed one", len(raw), zip, err)
			}
			if zip {
				raw, err = unzipped(raw)
			}
			if err != nil || raw != msg {
				t.Errorf("the message of the streamed call holds %d bytes, %v; want the %d of the message", len(raw), err, tc.size)
			}
			if _, _, err := nextRaw(resp.Body); !errors.Is(err, io.EOF) {
				t.Errorf("after the message of the streamed call came %v, want its end", err)
			}
		})
	}
}

// TestBrokenCompression checks that a unary call fails whose reply is no gzip, or not a
// whole one, and that a stream hands over whatever calls itself compressed, but for a
// message without content.
func TestBrokenCompression(t *testing.T) {
	whole := zipped(t, strings.Repeat("reply ", 10_000))
	for _, tc := range []struct{ name, msg string }{
		{"nothing", ""},
		{"no gzip", "no gzip at all, but long enough for one"},
		{"cut off", whole[:len(whole)-1]},
		{"a wrong checksum", whole[:len(whole)-5] + "\x00" + whole[len(whole)-4:]},
		{"something behind it", whole + "more"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := raw(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/grpc")
				w.Header().Set("Grpc-Encoding", "gzip")
				m := mockgrpc.Frame([]byte(tc.msg))
				m[0] = zippedFlag
				_, _ = w.Write(m)
				w.Header().Set(http.TrailerPrefix+"Grpc-Status", "0")
			})
			r := newRig(t, s.Addr(), nil)
			p := &purse{limit: 1 << 30}
			resp, body, err := r.unary(t.Context(), &Call{Memory: p}, nil, "")
			if resp.StatusCode != 0 || err == nil {
				t.Errorf("the unary call gave %d %.20q, %v; want an error", resp.StatusCode, body, err)
			}
			if held, _ := p.count(); held != 0 {
				t.Errorf("after the unary call %d bytes are reserved, want none", held)
			}
			stream, err := r.stream(t.Context(), &Call{}, sending())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = stream.Body.Close() }()
			got, zip, err := nextRaw(stream.Body)
			if fails := tc.msg == ""; (err != nil) != fails || !fails && (!zip || got != tc.msg) {
				t.Errorf("the streamed call gave %.20q, compressed %t, %v", got, zip, err)
			}
		})
	}
}

// TestCompressionNotOffered checks that a message in a compression which the
// call did not offer is a fault of the server, even if the program knows it.
func TestCompressionNotOffered(t *testing.T) {
	s := raw(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Set("Grpc-Encoding", other{}.Name())
		m := mockgrpc.Frame([]byte("m"))
		m[0] = 1
		_, _ = w.Write(m)
		w.Header().Set(http.TrailerPrefix+"Grpc-Status", "0")
	})
	r := newRig(t, s.Addr(), nil)
	if resp, body, err := r.unary(t.Context(), &Call{}, nil, ""); err == nil {
		t.Errorf("the unary call gave %d %q, want an error", resp.StatusCode, body)
	}
	resp, err := r.stream(t.Context(), &Call{}, sending())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if got, err := messagesOf(resp.Body); err == nil {
		t.Errorf("the streamed call gave %q, want an error", got)
	}
}
