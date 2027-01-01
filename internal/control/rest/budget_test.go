// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package rest

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/portlimit/portlimittest"
)

// TestLimitsPerSource: the share of a client in the requests that a follower
// forwards and in the source files that a replica holds, and the lock after
// failed sign-ins, count all addresses of one /64 of IPv6 as one source, an
// IPv4 address and its IPv6 notation too, and each link-local address as one
// of its own.
func TestLimitsPerSource(t *testing.T) {
	for _, tt := range []struct {
		name, a, b string
		one        bool
	}{
		{"two addresses of one /64", "[2001:db8:1:2::1]:50001", "[2001:db8:1:2:a:b:c:d]:50002", true},
		{"two /64s", "[2001:db8:1:2::1]:50001", "[2001:db8:1:3::1]:50001", false},
		{"an IPv4 address in both notations", "192.0.2.7:50001", "[::ffff:192.0.2.7]:50002", true},
		{"two hosts of one link", "[fe80::1%eth0]:50001", "[fe80::2%eth0]:50001", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			follower, leader := followBusy(t, 4, 1)
			answers := make(chan answer, 2)
			begin := func(address string) {
				go func() {
					req := asked(t, http.MethodPost, callPath, "token", http.NoBody)
					req.RemoteAddr = address
					answers <- follower.answered(t, req)
				}()
			}
			begin(tt.a)
			first := leader.next(t)
			begin(tt.b)
			if !tt.one {
				leader.next(t).answer <- http.StatusTeapot
			}
			if a := portlimittest.Receive(t, "the answer of the second request", answers); a.shed("from one address now") != tt.one {
				t.Errorf("a second request while the first has its place is answered %d %s", a.status, a.body)
			}
			first.answer <- http.StatusTeapot
			portlimittest.Receive(t, "the answer of the first request", answers)

			s := &Server{held: newBudget("requests with source files", 8, 2)}
			upload := func(address string) (done func(), err error) {
				r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, uploadPath, strings.NewReader("{}"))
				return s.receive(&request{r: r, op: Operation{MaxBody: maxEditBody}, source: address}, func(*json.Decoder, string) (bool, error) { return false, nil })
			}
			done, err := upload(tt.a)
			if err != nil {
				t.Fatal(err)
			}
			second, err := upload(tt.b)
			if (codeOf(err) == controlstream.CodeShed) != tt.one {
				t.Errorf("a second upload while the first is held: %v", err)
			}
			done()
			if tt.one {
				if second, err = upload(tt.b); err != nil {
					t.Fatalf("an upload once the first is done: %v", err)
				}
			}
			second()
			if all, by := s.held.holds(); all != 0 || len(by) != 0 {
				t.Errorf("after both uploads %d bytes are held, by source %v", all, by)
			}

			th := newThrottle(clocktest.New(time.Date(2027, 1, 4, 0, 0, 0, 0, time.UTC)))
			for range throttleFailures {
				th.fail(keysOf("alice", tt.a))
			}
			if got := th.locked(keysOf("bob", tt.b)); got != tt.one {
				t.Errorf("another user who signs in from the second address is locked out: %v", got)
			}
		})
	}
}
