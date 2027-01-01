// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package goroutine

import (
	"context"
	"errors"
	"net/http"
	"runtime"
	"testing"
)

func TestGroupWaitWaitsForItsGoroutines(t *testing.T) {
	var g Group
	release := make(chan struct{})
	ended := [2]bool{}
	g.Go(func() {
		<-release
		// A goroutine of the group starts another one.
		g.Go(func() { ended[1] = true })
		ended[0] = true
	})
	close(release)
	g.Wait()
	if !ended[0] || !ended[1] {
		t.Errorf("Wait returned with goroutines ended: %v, want both", ended)
	}
	// It is ready for more.
	again := false
	g.Go(func() { again = true })
	g.Wait()
	if !again {
		t.Error("a second Wait returned before the goroutine started since had ended")
	}
}

func TestGroupFaultGoesOnInWait(t *testing.T) {
	g, ctx := NewGroup(t.Context())
	ended := false
	g.Go(func() {
		<-ctx.Done()
		ended = true
	})
	g.Go(func() { explode(errBroken) })
	fromExplode(t, caught(g.Wait), errBroken)
	if !ended {
		t.Error("Wait returned before the other goroutine had ended")
	}
	if cause := context.Cause(ctx); !errors.Is(cause, context.Canceled) {
		t.Errorf("the context of the group ended with %v, want context.Canceled", cause)
	}
}

func TestGroupFaultGoesOnOnce(t *testing.T) {
	var g Group
	g.Go(func() { explode("first") })
	fromExplode(t, caught(g.Wait), "first")
	if v := caught(g.Wait); v != nil {
		t.Errorf("the second Wait panics with %v, want nothing", v)
	}
	g.Go(func() { explode("second") })
	if v := caught(g.Wait); v != nil {
		t.Errorf("Wait after a later panic raises %v, want nothing: the group had its first", v)
	}
}

func TestGroupKeepsTheFirstFault(t *testing.T) {
	g, ctx := NewGroup(t.Context())
	g.Go(func() {
		<-ctx.Done()
		explode("second")
	})
	g.Go(func() { explode("first") })
	fromExplode(t, caught(g.Wait), "first")
}

func TestGroupFaultClimbsWithItsStack(t *testing.T) {
	var outer Group
	outer.Go(func() {
		var middle Group
		middle.Go(func() {
			var inner Group
			inner.Go(func() { explode("deep down") })
			inner.Wait()
		})
		middle.Wait()
	})
	fromExplode(t, caught(outer.Wait), "deep down")
}

func TestGroupGoexitEndsOneGoroutine(t *testing.T) {
	g, ctx := NewGroup(t.Context())
	g.Go(runtime.Goexit)
	g.Go(func() {})
	if err := g.WaitContext(t.Context()); err != nil {
		t.Fatalf("WaitContext = %v, want nil", err)
	}
	if cause := context.Cause(ctx); !errors.Is(cause, context.Canceled) {
		t.Errorf("the context of the group ended with %v, want context.Canceled", cause)
	}
}

func TestGroupAbortHandlerGoesOnAsItIs(t *testing.T) {
	var g Group
	g.Go(func() { panic(http.ErrAbortHandler) })
	if v := caught(g.Wait); v != any(http.ErrAbortHandler) {
		t.Errorf("Wait panics with %v, want http.ErrAbortHandler itself", v)
	}
}

func TestGroupStop(t *testing.T) {
	t.Run("ends the goroutines", func(t *testing.T) {
		g, ctx := NewGroup(t.Context())
		g.Go(func() { <-ctx.Done() })
		g.Stop()
		if cause := context.Cause(ctx); !errors.Is(cause, context.Canceled) {
			t.Errorf("the context of the group ended with %v, want context.Canceled", cause)
		}
	})
	t.Run("raises the fault of a goroutine", func(t *testing.T) {
		g, ctx := NewGroup(t.Context())
		g.Go(func() {
			<-ctx.Done()
			explode("at the end")
		})
		fromExplode(t, caught(g.Stop), "at the end")
	})
}

// TestGroupDeferred has a function panic itself while the goroutines of its group
// run: they end, and the first panic goes on.
func TestGroupDeferred(t *testing.T) {
	for _, tc := range []struct {
		name string
		stop bool
	}{{"Wait", false}, {"Stop", true}} {
		t.Run(tc.name, func(t *testing.T) {
			ended := false
			v := caught(func() {
				g, ctx := NewGroup(t.Context())
				if tc.stop {
					defer g.Stop()
				} else {
					defer g.Wait()
				}
				g.Go(func() {
					<-ctx.Done()
					ended = true
				})
				explode("its own")
			})
			fromExplode(t, v, "its own")
			if !ended {
				t.Error("the function returned before the goroutine of its group had ended")
			}
		})
	}
	t.Run("the fault of a goroutine came first", func(t *testing.T) {
		v := caught(func() {
			g, ctx := NewGroup(t.Context())
			defer g.Stop()
			g.Go(func() { explode("in a goroutine") })
			<-ctx.Done()
			panic("its own, since the group ended")
		})
		fromExplode(t, v, "in a goroutine")
	})
	t.Run("a watched fault goes on past it", func(t *testing.T) {
		v := caught(func() {
			g, ctx := NewGroup(t.Context())
			defer g.Stop()
			g.Go(func() { explode("in a goroutine") })
			g.Watch(ctx)
		})
		fromExplode(t, v, "in a goroutine")
	})
}

func TestGroupWaitContext(t *testing.T) {
	var g Group
	release := make(chan struct{})
	g.Go(func() { <-release })
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := g.WaitContext(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("WaitContext with a goroutine that runs on = %v, want context.Canceled", err)
	}
	close(release)
	if err := g.WaitContext(t.Context()); err != nil {
		t.Errorf("WaitContext = %v, want nil", err)
	}
	if err := g.WaitContext(ctx); err != nil {
		t.Errorf("WaitContext of a group at rest = %v, want nil though the context has ended", err)
	}
	g.Go(func() { explode("a bug") })
	fromExplode(t, caught(func() { _ = g.WaitContext(t.Context()) }), "a bug")
}

func TestGroupWatch(t *testing.T) {
	t.Run("raises a fault while others run", func(t *testing.T) {
		var g Group
		release := make(chan struct{})
		g.Go(func() { <-release })
		g.Go(func() { explode("a bug") })
		fromExplode(t, caught(func() { g.Watch(t.Context()) }), "a bug")
		close(release)
		g.Wait()
	})
	t.Run("raises a fault from before", func(t *testing.T) {
		var g Group
		g.Go(func() { explode("a bug") })
		<-g.Done()
		fromExplode(t, caught(func() { g.Watch(t.Context()) }), "a bug")
	})
	t.Run("returns with its context", func(t *testing.T) {
		var g Group
		ctx, cancel := context.WithCancel(t.Context())
		g.Go(cancel)
		g.Watch(ctx)
		g.Wait()
	})
	t.Run("waits on when someone else has raised the fault", func(t *testing.T) {
		var g Group
		g.Go(func() { explode("a bug") })
		_ = caught(g.Wait)
		ctx, cancel := context.WithCancel(t.Context())
		watched := make(chan any, 1)
		go func() { watched <- caught(func() { g.Watch(ctx) }) }()
		cancel()
		if v := <-watched; v != nil {
			t.Errorf("Watch panics with %v, want nothing", v)
		}
	})
}

func TestGroupFail(t *testing.T) {
	g, ctx := NewGroup(t.Context())
	g.Go(func() { <-ctx.Done() })
	g.Fail(Fault{Value: "from a timer", Stack: []byte("its stack")})
	g.Fail(Fault{Value: "later"})
	f, _ := caught(g.Wait).(Fault)
	if f.Value != "from a timer" || string(f.Stack) != "its stack" {
		t.Errorf("Wait panics with %v, want the first fault the group was given", f)
	}
}
