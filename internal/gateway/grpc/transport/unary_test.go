// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package transport

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"reflect"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/grpc/field"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockgrpc"
)

// code returns the number of a status code for mockgrpc.
func code(c codes.Code) uint32 { return uint32(c) }

func TestUnaryAnswers(t *testing.T) {
	header := map[string][]string{"x-head": {"h"}, "x-head-bin": {"\x01\x02"}}
	trailer := map[string][]string{"x-tail": {"t"}}
	tests := []struct {
		name    string
		answer  mockgrpc.Handler
		status  int
		body    string
		header  map[string]string
		trailer map[string]string
	}{
		{
			name: "a message",
			answer: mockgrpc.Unary(func(c *mockgrpc.Call, m []byte) ([]byte, error) {
				c.SetTrailer(trailer)
				return bytes.ToUpper(m), c.SetHeader(header)
			}),
			status:  200,
			body:    "HELLO",
			header:  map[string]string{"X-Head": "h", "X-Head-Bin": "AQI", "Content-Type": "application/grpc+proto"},
			trailer: map[string]string{"X-Tail": "t", "Grpc-Status": "0"},
		},
		{
			name:    "an empty message",
			answer:  mockgrpc.Unary(func(*mockgrpc.Call, []byte) ([]byte, error) { return nil, nil }),
			status:  200,
			header:  map[string]string{"Content-Type": "application/grpc+proto"},
			trailer: map[string]string{"Grpc-Status": "0"},
		},
		{
			name: "a status without response headers",
			answer: func(c *mockgrpc.Call) error {
				c.SetTrailer(trailer)
				return mockgrpc.Status(code(codes.NotFound), "no such\nthing", wrapperspb.String("d"))
			},
			status: 404,
			header: map[string]string{
				"X-Tail": "t", "Grpc-Status": "5", "Grpc-Message": "no such%0Athing",
				"Grpc-Status-Details-Bin": "CAUSDW5vIHN1Y2gKdGhpbmcaNgovdHlwZS5nb29nbGVhcGlzLmNvbS9nb29nbGUucHJvdG9idWYuU3RyaW5nVmFsdWUSAwoBZA",
			},
		},
		{
			name: "a status after response headers",
			answer: func(c *mockgrpc.Call) error {
				_ = c.SetHeader(header)
				_ = c.SendHeader()
				c.SetTrailer(trailer)
				return mockgrpc.Status(code(codes.Unavailable), "try again")
			},
			status:  503,
			header:  map[string]string{"X-Head": "h", "Grpc-Status": "14", "Grpc-Message": "try again"},
			trailer: map[string]string{"X-Tail": "t"},
		},
		{
			name: "a status after a message",
			answer: func(c *mockgrpc.Call) error {
				_ = c.Send([]byte("half"))
				return mockgrpc.Status(code(codes.Internal), "broke")
			},
			status:  500,
			header:  map[string]string{"Grpc-Status": "13", "Grpc-Message": "broke"},
			trailer: map[string]string{},
		},
		{
			name:   "a status code that gRPC does not know",
			answer: func(*mockgrpc.Call) error { return mockgrpc.Status(77, "own") },
			status: 500,
			header: map[string]string{"Grpc-Status": "77", "Grpc-Message": "own"},
		},
		{
			name:   "a status without a message",
			answer: func(*mockgrpc.Call) error { return mockgrpc.Status(code(codes.Aborted), "") },
			status: 409,
			header: map[string]string{"Grpc-Status": "10"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newRig(t, server(t, mockgrpc.Config{Handler: tt.answer}).Addr(), nil)
			resp, body, err := r.unary(t.Context(), &Call{}, nil, "hello")
			if err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != tt.status || body != tt.body {
				t.Errorf("the response is %d %q, want %d %q", resp.StatusCode, body, tt.status, tt.body)
			}
			for k, v := range tt.header {
				if got := resp.Header.Get(k); got != v {
					t.Errorf("header %s = %q, want %q", k, got, v)
				}
			}
			if _, ok := resp.Header["Grpc-Status"]; ok != (tt.header["Grpc-Status"] != "") {
				t.Errorf("the header is %v", resp.Header)
			}
			if (resp.Trailer == nil) != (tt.trailer == nil) {
				t.Errorf("the trailer is %v, want %v", resp.Trailer, tt.trailer)
			}
			for k, v := range tt.trailer {
				if got := resp.Trailer.Get(k); got != v {
					t.Errorf("trailer %s = %q, want %q", k, got, v)
				}
			}
			if tt.body != "" && resp.ContentLength != int64(len(tt.body)) {
				t.Errorf("ContentLength = %d, want %d", resp.ContentLength, len(tt.body))
			}
		})
	}
}

// TestUnaryRequest checks what of a request the server gets.
func TestUnaryRequest(t *testing.T) {
	var got *mockgrpc.Call
	s := server(t, mockgrpc.Config{Handler: mockgrpc.Unary(func(c *mockgrpc.Call, m []byte) ([]byte, error) {
		got = c
		return m, nil
	})})
	r := newRig(t, s.Addr(), nil)
	h := http.Header{
		"X-Text":        {"a", "b"},
		"X-Data-Bin":    {"AP8=", "AP8"},
		"Authorization": {"Bearer x"},
		"Traceparent":   {"00-1-2-01"},
		"Grpc-Timeout":  {"1S"},
		"Te":            {"trailers"},
		"Connection":    {"close"},
		"Content-Type":  {"application/json"},
		"X-Bad":         {"caf\u00e9"},
	}
	_, body, err := r.unary(t.Context(), &Call{}, h, strings.Repeat("m", 100_000))
	if err != nil || len(body) != 100_000 {
		t.Fatalf("the call returned %d bytes, %v; want its message back", len(body), err)
	}
	if got.Procedure != "/a.B/C" || got.Authority != s.Addr() || got.Timeout != 0 {
		t.Errorf("the server got %s at %s with timeout %v; want /a.B/C at %s without one", got.Procedure, got.Authority, got.Timeout, s.Addr())
	}
	for k, want := range map[string][]string{
		"x-text": {"a", "b"}, "x-data-bin": {"\x00\xff", "\x00\xff"}, "authorization": {"Bearer x"},
		"traceparent": {"00-1-2-01"}, "content-type": {"application/grpc+proto"},
		"x-bad": nil, "connection": nil, "te": nil,
	} {
		if !reflect.DeepEqual(got.Metadata[k], want) {
			t.Errorf("metadata %s = %q, want %q", k, got.Metadata[k], want)
		}
	}
}

// TestHost checks that a request's own Host is the authority of the call.
func TestHost(t *testing.T) {
	var authority string
	s := server(t, mockgrpc.Config{Handler: mockgrpc.Unary(func(c *mockgrpc.Call, m []byte) ([]byte, error) {
		authority = c.Authority
		return m, nil
	})})
	r := newRig(t, s.Addr(), nil)
	req := r.request(t.Context(), &Call{}, nil, http.NoBody, 0)
	req.Host = "users.example"
	resp, err := r.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if authority != "users.example" {
		t.Errorf("the authority is %q, want users.example", authority)
	}
}

// TestAsSent checks that a request says of a call what its server gets, and that the call
// is the same afterwards.
func TestAsSent(t *testing.T) {
	got := make(chan http.Header, 2)
	s := raw(t, func(w http.ResponseWriter, req *http.Request) {
		got <- req.Header
		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Set("Grpc-Status", "0")
	})
	r := newRig(t, s.Addr(), nil)
	var sent []http.Header
	for _, as := range []bool{false, true} {
		req := r.request(t.Context(), &Call{MaxMessage: 1 << 10}, http.Header{
			"X-Text": {"a", "caf\xc3\xa9"}, "Ticket-Bin": {"AP8="}, "Content-Type": {"application/json"}, "Content-Length": {"5"},
			"Accept-Encoding": {"br"}, "Grpc-Timeout": {"1n"}, "Connect-Protocol-Version": {"1"}, "Bad!Name": {"1"},
		}, &memory{b: []byte("hello")}, 5)
		if as {
			AsSent(req)
			want := http.Header{"X-Text": {"a"}, "Ticket-Bin": {"AP8"}, "Content-Type": {"application/grpc+proto"}}
			if !reflect.DeepEqual(req.Header, want) || req.ContentLength != -1 {
				t.Errorf("the request has the fields %q and the length %d, want %q and none", req.Header, req.ContentLength, want)
			}
		}
		// The server ends the call without a message, which is an error of the call.
		if resp, err := r.RoundTrip(req); err == nil {
			_ = resp.Body.Close()
		}
		sent = append(sent, <-got)
		for name, values := range req.Header {
			if as && !reflect.DeepEqual(sent[1][name], values) {
				t.Errorf("the server got %s: %q, want %q", name, sent[1][name], values)
			}
		}
	}
	if !reflect.DeepEqual(sent[0], sent[1]) {
		t.Errorf("the server got %q, want %q as before", sent[1], sent[0])
	}
}

// TestGRPCTimeout checks that the server learns how much time the call has left,
// on the pool's clock.
func TestGRPCTimeout(t *testing.T) {
	got := make(chan []string, 1)
	s := raw(t, func(w http.ResponseWriter, req *http.Request) {
		got <- req.Header["Grpc-Timeout"]
		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Set("Grpc-Status", "0")
	})
	r := newRig(t, s.Addr(), nil)

	_, _, err := r.unary(t.Context(), &Call{Deadline: r.clk.Now().Add(5 * time.Hour)}, nil, "")
	if !errors.Is(err, errNone) {
		t.Errorf("a call that ended with OK and no message returned %v, want %v", err, errNone)
	}
	v := <-got
	if len(v) != 1 {
		t.Fatalf("grpc-timeout = %q, want one value", v)
	}
	if d, err := field.Timeout(v[0]); err != nil || d <= 4*time.Hour || d > 5*time.Hour {
		t.Errorf("grpc-timeout = %q, %v; want just under 5 hours", v[0], err)
	}

	_, _, _ = r.unary(t.Context(), &Call{}, nil, "")
	if v := <-got; v != nil {
		t.Errorf("a call without a deadline has grpc-timeout %q", v)
	}

	_, _, err = r.unary(t.Context(), &Call{Deadline: r.clk.Now()}, nil, "")
	if !errors.Is(err, context.DeadlineExceeded) || len(got) > 0 {
		t.Errorf("a call without time left returned %v and sent %d requests; want %v and none", err, len(got), context.DeadlineExceeded)
	}
}

// memory is a Message.
type memory struct {
	b      []byte
	closed bool
}

func (m *memory) Read([]byte) (int, error) { return 0, errors.New("a Message is not read") }
func (m *memory) Close() error             { m.closed = true; return nil }
func (m *memory) Message() []byte          { return m.b }

func TestUnaryBodies(t *testing.T) {
	r := newRig(t, server(t, mockgrpc.Config{Handler: mockgrpc.Echo}).Addr(), nil)
	whole := &memory{b: []byte("whole")}
	tests := []struct {
		name string
		body io.ReadCloser
		size int64
		want string
		err  string
	}{
		{name: "a message in memory", body: whole, size: -1, want: "whole"},
		{name: "a reader of known length", body: io.NopCloser(strings.NewReader("read")), size: 4, want: "read"},
		{name: "no body", want: ""},
		{name: "a reader of unknown length", body: io.NopCloser(strings.NewReader("read")), size: -1, err: "known length"},
		{name: "a reader that ends early", body: io.NopCloser(strings.NewReader("re")), size: 4, err: "unexpected EOF"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, err := r.RoundTrip(r.request(t.Context(), &Call{}, nil, tt.body, tt.size))
			if tt.err != "" {
				if err == nil || !strings.Contains(err.Error(), tt.err) {
					t.Fatalf("RoundTrip returned %v, want an error with %q", err, tt.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = resp.Body.Close() }()
			if b, err := io.ReadAll(resp.Body); err != nil || string(b) != tt.want {
				t.Errorf("the server got %q, %v; want %q", b, err, tt.want)
			}
		})
	}
	if !whole.closed {
		t.Error("a Message was not closed")
	}
	resp, err := r.RoundTrip(r.request(t.Context(), &Call{}, nil, nil, 0).WithContext(t.Context()))
	if err == nil {
		_ = resp.Body.Close()
	}
	if !errors.Is(err, errNoCall) {
		t.Errorf("a request without a Call returned %v, want %v", err, errNoCall)
	}
}

// TestReplyOverLimit checks the message that is larger than the caller takes,
// and that a server which says the same of its own limit is believed.
func TestReplyOverLimit(t *testing.T) {
	size := 0
	s := server(t, mockgrpc.Config{Handler: func(c *mockgrpc.Call) error {
		if size < 0 {
			return mockgrpc.Status(code(codes.ResourceExhausted), "grpc: received message larger than max (101 vs. 100)")
		}
		return c.Send(make([]byte, size))
	}})
	r := newRig(t, s.Addr(), nil)
	for _, limit := range []int{0, 1, 100} {
		call := &Call{MaxMessage: int64(limit)}
		req := func() *http.Request {
			q := r.request(t.Context(), &Call{}, nil, http.NoBody, 0)
			return q.WithContext(With(t.Context(), call))
		}
		size = limit
		resp, err := r.RoundTrip(req())
		if err != nil {
			t.Fatal(err)
		}
		if n, err := io.Copy(io.Discard, resp.Body); err != nil || n != int64(limit) {
			t.Errorf("limit %d: a message of as many bytes gave %d, %v", limit, n, err)
		}
		_ = resp.Body.Close()
		for _, over := range []int{1, 2, 1000} {
			size = limit + over
			resp, err := r.RoundTrip(req())
			if err != nil {
				t.Fatal(err)
			}
			if _, err := io.ReadAll(resp.Body); !errors.Is(err, filter.ErrTooLarge) || resp.StatusCode != http.StatusOK || resp.ContentLength != int64(limit)+1 {
				t.Errorf("limit %d: a message of %d bytes gave %d with length %d, %v; want 200 with %d, %v",
					limit, size, resp.StatusCode, resp.ContentLength, err, limit+1, filter.ErrTooLarge)
			}
			_ = resp.Body.Close()
		}
	}
	size = -1
	resp, _, err := r.unary(t.Context(), &Call{MaxMessage: 100}, nil, "")
	if err != nil || resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Grpc-Status") != "8" {
		t.Errorf("a server's own RESOURCE_EXHAUSTED gave %v, %v; want 429", resp, err)
	}
}

// faults are what a server may send that is no answer to a call.
func faults() map[string]http.HandlerFunc {
	grpc := func(w http.ResponseWriter) { w.Header().Set("Content-Type", "application/grpc") }
	return map[string]http.HandlerFunc{
		"no status": func(w http.ResponseWriter, _ *http.Request) {
			grpc(w)
			_, _ = w.Write(mockgrpc.Frame([]byte("m")))
		},
		"another content type": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/html")
			_, _ = io.WriteString(w, "<html>")
		},
		"an HTTP error": func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "no", http.StatusBadGateway) },
		"headers over the cap": func(w http.ResponseWriter, _ *http.Request) {
			grpc(w)
			for i := range 20 {
				w.Header().Set(fmt.Sprintf("X-%d", i), strings.Repeat("v", 1000))
			}
			_, _ = w.Write(mockgrpc.Frame([]byte("m")))
		},
		"a trailer over the cap": func(w http.ResponseWriter, _ *http.Request) {
			grpc(w)
			_, _ = w.Write(mockgrpc.Frame([]byte("m")))
			for i := range 20 {
				w.Header().Set(fmt.Sprintf("%sX-%d", http.TrailerPrefix, i), strings.Repeat("v", 1000))
			}
			w.Header().Set(http.TrailerPrefix+"Grpc-Status", "0")
		},
		"a reset before the headers": func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) },
		"a reset after the headers": func(w http.ResponseWriter, _ *http.Request) {
			grpc(w)
			_ = http.NewResponseController(w).Flush()
			panic(http.ErrAbortHandler)
		},
		"a reset after a message": func(w http.ResponseWriter, _ *http.Request) {
			grpc(w)
			_, _ = w.Write(mockgrpc.Frame([]byte("m")))
			_ = http.NewResponseController(w).Flush()
			panic(http.ErrAbortHandler)
		},
		"half a message": func(w http.ResponseWriter, _ *http.Request) {
			grpc(w)
			_, _ = w.Write(mockgrpc.Frame([]byte("message"))[:8])
			w.Header().Set(http.TrailerPrefix+"Grpc-Status", "0")
		},
		"half a prefix": func(w http.ResponseWriter, _ *http.Request) {
			grpc(w)
			_, _ = w.Write([]byte{0, 0})
			w.Header().Set(http.TrailerPrefix+"Grpc-Status", "0")
		},
		"a message in an encoding that nobody asked for": func(w http.ResponseWriter, _ *http.Request) {
			grpc(w)
			w.Header().Set("Grpc-Encoding", "snappy")
			m := mockgrpc.Frame([]byte("m"))
			m[0] = 1
			_, _ = w.Write(m)
			w.Header().Set(http.TrailerPrefix+"Grpc-Status", "0")
		},
		"a compressed message without an encoding": func(w http.ResponseWriter, _ *http.Request) {
			grpc(w)
			m := mockgrpc.Frame([]byte("m"))
			m[0] = 1
			_, _ = w.Write(m)
			w.Header().Set(http.TrailerPrefix+"Grpc-Status", "0")
		},
		"a status that is no number": func(w http.ResponseWriter, _ *http.Request) {
			grpc(w)
			w.Header().Set("Grpc-Status", "fine")
		},
	}
}

func TestUnaryFaults(t *testing.T) {
	cases := faults()
	cases["two messages"] = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/grpc")
		_, _ = w.Write(append(mockgrpc.Frame([]byte("1")), mockgrpc.Frame([]byte("2"))...))
		w.Header().Set(http.TrailerPrefix+"Grpc-Status", "0")
	}
	cases["OK without a message"] = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Set("Grpc-Status", "0")
	}
	for name, h := range cases {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, raw(t, h).Addr(), nil)
			resp, body, err := r.unary(t.Context(), &Call{}, nil, "hello")
			if err == nil {
				t.Errorf("the call returned %d %v %q, want an error", resp.StatusCode, resp.Header, body)
			}
		})
	}
}

// TestTrailerWithoutStatus checks that a server which ends a call properly but
// names no status is taken at the word of the gRPC specification: UNKNOWN.
func TestTrailerWithoutStatus(t *testing.T) {
	r := newRig(t, raw(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/grpc")
		_, _ = w.Write(mockgrpc.Frame([]byte("m")))
		w.Header().Set(http.TrailerPrefix+"X-Tail", "t")
	}).Addr(), nil)
	resp, _, err := r.unary(t.Context(), &Call{}, nil, "")
	if err != nil || resp.Header.Get("Grpc-Status") != "2" || resp.StatusCode != http.StatusInternalServerError || resp.Trailer.Get("X-Tail") != "t" {
		t.Errorf("the call returned %v, %v; want UNKNOWN", resp, err)
	}
}

func TestUnaryCancellation(t *testing.T) {
	entered, left := make(chan struct{}), make(chan struct{})
	s := server(t, mockgrpc.Config{Handler: func(c *mockgrpc.Call) error {
		_ = c.SendHeader()
		close(entered)
		<-c.Context().Done()
		close(left)
		return c.Context().Err()
	}})
	r := newRig(t, s.Addr(), nil)
	ctx, cancel := context.WithCancelCause(t.Context())
	why := errors.New("the client left")
	headers := make(chan struct{})
	go func() {
		<-entered
		<-headers
		cancel(why)
	}()
	_, _, err := r.unary(ctx, &Call{Headers: func() { close(headers) }}, nil, "")
	if !errors.Is(err, why) {
		t.Errorf("a canceled call returned %v, want %v", err, why)
	}
	<-left
}

// TestGotConn checks that a trace learns the connection of each call.
func TestGotConn(t *testing.T) {
	r := newRig(t, server(t, mockgrpc.Config{Handler: mockgrpc.Echo}).Addr(), nil)
	var infos []httptrace.GotConnInfo
	ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
		GotConn: func(i httptrace.GotConnInfo) { infos = append(infos, i) },
	})
	for range 2 {
		if _, _, err := r.unary(ctx, &Call{}, nil, "x"); err != nil {
			t.Fatal(err)
		}
	}
	if len(infos) != 2 || infos[0].Reused || !infos[1].Reused || infos[0].Conn != infos[1].Conn || infos[0].Conn.RemoteAddr().String() != r.addr {
		t.Errorf("the trace got %v; want one connection to %s, used again", infos, r.addr)
	}
}
