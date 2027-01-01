// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package messaging

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
)

// TestTry checks that a panic in what a client tries is the error of that, which holds the
// goroutine.Fault: OnRecover hears of it once, and the value, which may be a part of a
// message, is in no text, also not in that of the state which has the error. Every other
// result goes through as it is, and OnRecover hears nothing.
func TestTry(t *testing.T) {
	t.Parallel()
	for name, hears := range map[string]bool{"with an OnRecover": true, "without one": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var heard []goroutine.Fault
			c := &Connection{}
			if hears {
				c.OnRecover = func(f goroutine.Fault) { heard = append(heard, f) }
			}
			for _, want := range []error{nil, errors.New("connection reset by peer")} {
				if err := c.Try(func() error { return want }); !errors.Is(err, want) {
					t.Errorf("Try = %v, want %v", err, want)
				}
			}
			if len(heard) != 0 {
				t.Errorf("OnRecover heard of %d panics, and there was none", len(heard))
			}
			err := c.Try(func() error { goroutinetest.Panic(); return nil })
			goroutinetest.CheckError(t, err)
			why := &Error{Kind: resilience.KindReset, Err: err}
			for _, text := range []string{fmt.Sprint(err), fmt.Sprint(why), fmt.Sprintf("%+v", State{Err: why})} {
				if !strings.Contains(text, "the client panicked with a value of type string") || strings.Contains(text, goroutinetest.Value) {
					t.Errorf("the text of the panic is %q, want the type of the value alone", text)
				}
			}
			switch {
			case !hears:
			case len(heard) != 1:
				t.Errorf("OnRecover heard of %d panics, want 1", len(heard))
			default:
				goroutinetest.Check(t, &heard[0])
			}
		})
	}
}
