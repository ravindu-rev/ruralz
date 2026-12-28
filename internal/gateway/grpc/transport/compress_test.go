// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package transport

import (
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

// TestCompressedReplies checks that the messages a server compresses come
// without their compression, and that the limit of a message holds for what is in
// it, not for what it has on the wire.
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
		{name: "a message that is far over the limit", size: 1000 * limit, over: true},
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
			msgs, err := messagesOf(resp.Body)
			switch {
			case tc.over && (len(msgs) > 0 || !errors.Is(err, filter.ErrTooLarge)):
				t.Errorf("the streamed call gave %d messages, %v; want none, %v", len(msgs), err, filter.ErrTooLarge)
			case !tc.over && (err != nil || !slices.Equal(msgs, []string{msg})):
				t.Errorf("the streamed call gave %d messages, %v; want the one of %d bytes", len(msgs), err, tc.size)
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
