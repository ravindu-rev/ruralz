// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package wiretest

import (
	"context"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
)

// client is a client that goes to its broker once, and publishes nothing.
type client struct{}

func (client) Publish(context.Context, *messaging.Message, func()) (messaging.Receipt, error) {
	return messaging.Receipt{}, nil
}

func (client) Close(context.Context) {}

// The pauses of a client pass while a test waits for it. From the moment at which it
// goes to a broker until it has told how that ended, the clock stands still: also when
// that moment lies between two looks of the test.
func TestTheClockWaitsForAnAttempt(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		begins, takes time.Duration
		passes        time.Duration
	}{
		{"at once", 0, 20 * time.Millisecond, 0},
		{"between the first look and the second", 3 * time.Millisecond, 20 * time.Millisecond, 0},
		{"between two later looks", 13 * time.Millisecond, time.Second, 2 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				clk := clocktest.New(Epoch())
				dial := func(context.Context, string, string) (net.Conn, error) { return nil, nil }
				_, s := Open(t, func(p messaging.Producer) (messaging.Publisher, error) {
					go func() {
						time.Sleep(tc.begins)
						if _, err := p.Dial(t.Context(), "tcp", "a:1"); err != nil {
							t.Errorf("Dial = %v", err)
						}
						time.Sleep(tc.takes)
						p.OnState(messaging.State{Connected: true})
					}()
					return client{}, nil
				}, Producer(clk, dial, "a:1"))
				s.Connected(t)
				if d := clk.Since(Epoch()); d != tc.passes {
					t.Errorf("the clock went on by %v, want %v", d, tc.passes)
				}
			})
		})
	}
}

// A state that the client tells as the test is about to let time pass holds that up:
// the client counts from the time at which it told it.
func TestTheClockWaitsForTheTest(t *testing.T) {
	t.Parallel()
	clk := clocktest.New(Epoch())
	s := &States{clk: clk, told: make(chan struct{}), attempts: map[*attempt]struct{}{}}
	seen := s.told
	s.pass(seen)
	s.tell(messaging.State{Connected: true})
	s.pass(seen)
	if d := clk.Since(Epoch()); d != time.Second {
		t.Errorf("the clock went on by %v, want the second before the state", d)
	}
}
