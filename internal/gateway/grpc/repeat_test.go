// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package grpc_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect"

	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockgrpc"
)

// again is the field of an Upstream that lets a request go out one more time.
const again = "  retries: {attempts: 1}\n"

// TestRepeatedCalls: by default a unary call whose method may run twice, by the
// descriptors of its Upstream, goes out again after UNAVAILABLE and when it breaks off, as
// a GET does, whatever its client speaks and whatever the Upstream gets for it. What the
// server sent of an answer before that end changes nothing, and the client gets none of it.
// A request that became a call goes out again by its HTTP method too, and a call does not
// by that of the request that it became. Every request goes out again when there was no
// connection (docs/architecture/09-traffic-management-and-resilience.md "Retries").
func TestRepeatedCalls(t *testing.T) {
	// begin sends the response headers of a call, with msgs behind them, and lets the
	// status follow.
	begin := func(w http.ResponseWriter, msgs ...string) {
		w.Header().Set("Trailer", "Grpc-Status")
		w.WriteHeader(http.StatusOK)
		for _, m := range msgs {
			_, _ = w.Write(mockgrpc.Frame([]byte(m)))
		}
		_ = http.NewResponseController(w).Flush()
	}
	abort := func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }
	// A server on top of an HTTP library sends response headers ahead of every status.
	library := connect.NewUnaryHandler(storeGet, func(context.Context, *connect.Request[raw]) (*connect.Response[raw], error) {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("warming up"))
	}, connect.WithCodec(rawCodec("proto")))
	ends := []struct {
		name string
		// call ends a call, and request a request to an http Upstream, nil where that has
		// no such end.
		call, request http.HandlerFunc
	}{
		{
			"UNAVAILABLE",
			func(w http.ResponseWriter, _ *http.Request) { w.Header().Set("Grpc-Status", "14") },
			func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) },
		},
		{"a break", abort, abort},
		{"UNAVAILABLE behind response headers", func(w http.ResponseWriter, _ *http.Request) {
			begin(w)
			w.Header().Set("Grpc-Status", "14")
		}, nil},
		{"UNAVAILABLE behind a message", func(w http.ResponseWriter, _ *http.Request) {
			begin(w, item("pen", 3))
			w.Header().Set("Grpc-Status", "14")
		}, nil},
		{"a break behind response headers", func(w http.ResponseWriter, r *http.Request) {
			begin(w)
			abort(w, r)
		}, nil},
		{"UNAVAILABLE of connect-go", library.ServeHTTP, nil},
	}
	// A server ends the first request as the test says, and answers the next.
	var (
		got   notes
		tries atomic.Int64
		end   atomic.Pointer[http.HandlerFunc]
	)
	calls := raws(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got.add(r.URL.Path + " " + string(b[min(len(b), len(mockgrpc.Frame(nil))):]))
		w.Header().Set("Content-Type", "application/grpc")
		if tries.Add(1) == 1 {
			r.Body = io.NopCloser(bytes.NewReader(b))
			(*end.Load())(w, r)
			return
		}
		begin(w, item("pen", 7))
		w.Header().Set("Grpc-Status", "0")
	})
	requests := api(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got.add(r.Method + " " + r.RequestURI + " " + string(b))
		if tries.Add(1) == 1 {
			(*end.Load())(w, r)
			return
		}
		w.Header().Set("Content-Type", mediaJSON)
		_, _ = io.WriteString(w, penReplied)
	})
	for _, l := range leveledCalls() {
		address := calls
		if l.api {
			address = requests
		}
		for _, e := range ends {
			how := e.call
			if l.api {
				how = e.request
			}
			if how == nil {
				continue
			}
			t.Run(l.name+", after "+e.name, func(t *testing.T) {
				end.Store(&how)
				tries.Store(0)
				n, attempts := l.node(t, again, address), 1
				if l.repeated {
					attempts = 2
				}
				if reply := l.do(t, n); (reply == l.want) != l.repeated {
					t.Errorf("the client got %q, want %q after a second attempt: %t", reply, l.want, l.repeated)
				}
				if r := n.lastRecord(); r.Attempts != attempts {
					t.Errorf("the access record has %d attempts, want %d", r.Attempts, attempts)
				}
				if sent := got.take(); !slices.Equal(sent, slices.Repeat([]string{l.sent}, attempts)) {
					t.Errorf("the Upstream got %q, want %q %d times", sent, l.sent, attempts)
				}
			})
		}
		t.Run(l.name+", without a connection", func(t *testing.T) {
			n := l.node(t, again, closedAddr)
			l.do(t, n)
			if r := n.lastRecord(); r.Attempts != 2 || r.Code != "RZ-UP-007" {
				t.Errorf("the access record has %d attempts and the code %s, want 2 and RZ-UP-007", r.Attempts, r.Code)
			}
		})
	}
}

// TestRepeatedByItsUpstream: the descriptors of the Upstream to which a call goes say
// whether it is repeated, and not those of another one of its Route. Without descriptors
// a call goes out again when there was no connection, and for nothing else.
func TestRepeatedByItsUpstream(t *testing.T) {
	s := serve(t, func(*mockgrpc.Call) error { return mockgrpc.Status(uint32(connect.CodeUnavailable), "no") })
	// The same method has a level in the one set and none in the other.
	with := shopSet(t)
	without := storeOf(t, strings.Replace(shopProto, "option idempotency_level = NO_SIDE_EFFECTS;", "", 1))
	const plainFile = "plain.pb"
	file := "  grpc: {descriptors: {file: " + plainFile + ", digest: \"" + revision.Sum(without).String() + "\"}}\n"
	for _, tc := range []struct {
		name string
		// level and plain are the weights of the Upstreams whose descriptors give the
		// method a level, and give it none.
		level, plain string
		attempts     int
	}{
		{"an Upstream that gives the method a level", "100", "0", 2},
		{"an Upstream that gives it none", "0", "100", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := bundle{
				files: map[string][]byte{shopFile: with, plainFile: without},
				docs: []string{
					upstreamDoc("level", described(with)+again, s.Addr()),
					upstreamDoc("plain", file+again, s.Addr()),
					doc("Route", "cart", "  match: {grpc: {service: shop.v1.Cart}}\n  upstreams: [{name: level, weight: "+tc.level+"}, {name: plain, weight: "+tc.plain+"}]\n"),
				},
			}
			n, before := newNode(t, b), s.Calls()
			r := n.plain(2).client(nativeGRPC).call(within(t), cartGet, unaryKind, nil, item("pen", 0))
			if rec := n.lastRecord(); r.code != connect.CodeUnavailable || rec.Attempts != tc.attempts || s.Calls()-before != tc.attempts {
				t.Errorf("the call ended with %v after %d attempts, of which the Upstream got %d, want UNAVAILABLE after %d", r, rec.Attempts, s.Calls()-before, tc.attempts)
			}
		})
	}
	for _, p := range every() {
		t.Run("an Upstream without descriptors, in "+string(p), func(t *testing.T) {
			for _, tc := range []struct {
				address  string
				attempts int
			}{{s.Addr(), 1}, {closedAddr, 2}} {
				b := opaque("", tc.address)
				b.docs[0] = upstreamDoc("shop", again, tc.address)
				n := newNode(t, b)
				r := n.plain(2).client(p).call(within(t), cartGet, unaryKind, nil, item("pen", 0))
				if rec := n.lastRecord(); r.code != connect.CodeUnavailable || rec.Attempts != tc.attempts {
					t.Errorf("the call to %s ended with %v after %d attempts, want UNAVAILABLE after %d", tc.address, r, rec.Attempts, tc.attempts)
				}
			}
		})
	}
}
