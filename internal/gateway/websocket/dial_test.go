// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package websocket

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
)

// closedBody is a response body that records its Close.
type closedBody struct {
	io.Reader
	closes int
}

// Close implements io.Closer.
func (b *closedBody) Close() error { b.closes++; return nil }

// TestDialWithoutSession checks what a leg returns that opens no connection: its
// error, or its response as it is, whose body the caller still reads.
func TestDialWithoutSession(t *testing.T) {
	failed := errors.New("no Endpoint")
	refused := &closedBody{Reader: strings.NewReader("no")}
	for _, tt := range []struct {
		name string
		legs legs
	}{
		{"a leg that failed", legs{err: failed}},
		{"an Upstream that refused", legs{res: &snapshot.UpstreamResponse{Status: http.StatusForbidden, Body: refused}}},
		{"a Policy that answered", legs{res: &snapshot.UpstreamResponse{Generated: &filter.Response{Status: http.StatusTooManyRequests}}}},
	} {
		o := &snapshot.Outbound{}
		conn, res, err := NewEngine(nil).Dial(t.Context(), &tt.legs, o, func(string) Settings {
			t.Errorf("%s: the settings of a session were asked for", tt.name)
			return Settings{}
		})
		if conn != nil || res != tt.legs.res || !errors.Is(err, tt.legs.err) {
			t.Errorf("%s: Dial = %v, %v, %v, want what the leg returned", tt.name, conn, res, err)
		}
		if len(tt.legs.seen) != 1 || tt.legs.seen[0] != o {
			t.Errorf("%s: %d legs ran, want one over the request's input", tt.name, len(tt.legs.seen))
		}
	}
	if refused.closes != 0 {
		t.Error("the body of the answer was closed before anybody read it")
	}
}

// TestDialSettings checks that a session has the settings of the Upstream its leg
// chose.
func TestDialSettings(t *testing.T) {
	near, far := net.Pipe()
	defer func() { _ = far.Close() }()
	sw := &pipeSwitch{Conn: near, window: 9}
	f := &legs{res: &snapshot.UpstreamResponse{Status: http.StatusSwitchingProtocols, Body: sw, Upstream: "chat-b"}}
	conn, res, err := NewEngine(nil).Dial(t.Context(), f, &snapshot.Outbound{}, func(name string) Settings {
		if name != "chat-b" {
			t.Errorf("the settings of %q were asked for, want those of chat-b", name)
		}
		return Settings{WriteTimeout: 7}
	})
	if err != nil || res != f.res {
		t.Fatalf("Dial = %v, %v", res, err)
	}
	if conn.out.bound.window != 7 || conn.out.window != 9 || !conn.in.deflate || !conn.out.masks || conn.in.client {
		t.Errorf("the hop is bound to %v and compresses in %d bits", conn.out.bound.window, conn.out.window)
	}
	if sw.closes.Load() != 0 {
		t.Error("the connection was closed")
	}
}

// TestDismiss checks a hop that never got a session: its peer learns that the
// Node goes away, and the connection ends without a wait for the answer.
func TestDismiss(t *testing.T) {
	clk := clocktest.New(epoch())
	dismissed := func() (upstream peer, sw *pipeSwitch, over chan struct{}) {
		near, far := net.Pipe()
		sw = &pipeSwitch{Conn: near}
		f := &legs{res: &snapshot.UpstreamResponse{Status: http.StatusSwitchingProtocols, Body: sw}}
		conn, _, err := NewEngine(clk).Dial(t.Context(), f, &snapshot.Outbound{}, func(string) Settings { return pipeSettings() })
		if err != nil {
			t.Fatal(err)
		}
		over = make(chan struct{})
		go func() { defer close(over); conn.Dismiss() }()
		return newPeer(t, far, false), sw, over
	}
	upstream, sw, over := dismissed()
	upstream.wantAway()
	upstream.WantEnd()
	await(t, over, "end of the hop")
	if n := sw.closes.Load(); n != 1 {
		t.Errorf("the connection was closed %d times, want once", n)
	}
	if n := clk.Pending(); n != 0 {
		t.Errorf("%d timers left behind", n)
	}

	// An Upstream that takes nothing holds the Node for the close-frame
	// deadline at most.
	_, _, over = dismissed()
	ctx, cancel := context.WithTimeout(t.Context(), watchdog)
	defer cancel()
	if err := clk.BlockUntilDue(ctx, epoch().Add(CloseTimeout)); err != nil {
		t.Fatal(err)
	}
	clk.Advance(CloseTimeout)
	await(t, over, "end of the hop to an Upstream that takes nothing")
}
