// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rest

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/raft"
)

// silentLeader is the Control Store of a replica whose leader falls silent
// before it takes a connection, before it takes the request on it, or once
// it answered with these bytes.
type silentLeader struct {
	Store
	connects, takes bool
	answer          string
}

func (silentLeader) LeaderInfo() int64 { return 0 }

func (s silentLeader) DialLeader(context.Context) (net.Conn, error) {
	if !s.connects {
		return nil, controlstore.Errorf(controlstore.ErrNoLeader, "dial the leader: controlstore: dial 192.0.2.1:8092: %w", raft.ErrSilent)
	}
	conn, leader := net.Pipe()
	go func() {
		defer func() { _ = leader.Close() }()
		if !s.takes {
			return
		}
		req, err := http.ReadRequest(bufio.NewReader(leader))
		if err != nil {
			return
		}
		_, _ = io.Copy(io.Discard, req.Body)
		_, _ = io.WriteString(leader, s.answer)
	}()
	return silencedConn{conn}, nil
}

// silencedConn takes the end of a connection for the silence of the other
// replica.
type silencedConn struct{ net.Conn }

func (c silencedConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	return n, silenced(err)
}

func (c silencedConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	return n, silenced(err)
}

func silenced(err error) error {
	if err != nil {
		return raft.ErrSilent
	}
	return nil
}

// TestForwardToSilentLeader: a request whose leader falls silent is answered
// 503 with RZ-CP-004, which says so in plain words, and an answer in which
// it does is broken off.
func TestForwardToSilentLeader(t *testing.T) {
	for _, tc := range []struct {
		name   string
		store  silentLeader
		aborts bool
	}{
		{"takes no connection", silentLeader{}, false},
		{"takes no request", silentLeader{connects: true}, false},
		{"answers nothing", silentLeader{connects: true, takes: true}, false},
		{"answers half", silentLeader{connects: true, takes: true, answer: "HTTP/1.1 200 OK\r\nContent-Length: 64\r\n\r\n[{"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			follower := newGitRig(t)
			follower.o.Store = tc.store
			req := asked(t, http.MethodPost, "/api/v1/changes/validate", "token", strings.NewReader(`{"environment":"dev"}`))
			var a answer
			aborted := func() (aborted bool) {
				defer func() {
					if v := recover(); v != nil {
						if err, ok := v.(error); !ok || !errors.Is(err, http.ErrAbortHandler) {
							panic(v)
						}
						aborted = true
					}
				}()
				a = follower.answered(t, req)
				return false
			}()
			if aborted != tc.aborts {
				t.Fatalf("the answer is broken off: %t, want %t", aborted, tc.aborts)
			}
			const says = controlstore.CodeNoLeader + ": forward to the leader: the replica was silent for 10s"
			if !tc.aborts && (a.status != http.StatusServiceUnavailable || a.Code != controlstore.CodeNoLeader || a.Detail != says) {
				t.Errorf("the answer is %d %s, want 503 %q", a.status, a.body, says)
			}
		})
	}
}
