// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package goroutine

import (
	"context"
	"sync"
)

// Group is goroutines that one function or one part starts and waits for, like
// a sync.WaitGroup, and that end together when one of them panics: the panic
// ends the context of the group and goes on in the goroutine that waits (Wait,
// Stop, WaitContext) or watches (Watch), with the stack of the place where it
// happened. Only the first of several goes on, and only once.
//
// The zero value is a group without a context. The methods are safe for
// concurrent use, and the goroutines of a group may start others in it. Someone
// has to wait for a group or watch it, or nobody learns of its fault. A Group
// must not be copied.
type Group struct {
	// end ends the context of the group; nil without one.
	end context.CancelFunc

	mu      sync.Mutex
	running int
	// idle is closed when the last goroutine ends, and faulted at the first
	// fault; each is nil while nobody waits for it.
	idle, faulted chan struct{}
	first         *Fault
	// raised is set once the first fault went on.
	raised bool
}

// NewGroup returns a group and its context, which ends with ctx, at the first
// panic of a goroutine and once Wait or Stop returns. The context does not say
// which it was: work that the end of another one's goroutine cuts short has not
// failed by itself.
func NewGroup(ctx context.Context) (*Group, context.Context) {
	ctx, end := context.WithCancel(ctx)
	return &Group{end: end}, ctx
}

// Go runs f on a goroutine of the group.
func (g *Group) Go(f func()) {
	g.mu.Lock()
	g.running++
	g.mu.Unlock()
	go func() {
		// The group has the fault before it stops to wait for the goroutine.
		defer g.ended()
		defer Catch(g.Fail)
		f()
	}()
}

// ended takes a goroutine that ends out of the count.
func (g *Group) ended() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.running--; g.running == 0 && g.idle != nil {
		close(g.idle)
		g.idle = nil
	}
}

// Fail makes f a fault of the group, as if one of its goroutines had panicked
// with it. It takes the faults of goroutines that the group did not start, such
// as those of a timer's callback.
func (g *Group) Fail(f Fault) {
	g.mu.Lock()
	if g.first != nil {
		g.mu.Unlock()
		return
	}
	g.first = &f
	if g.faulted != nil {
		close(g.faulted)
	}
	g.mu.Unlock()
	if g.end != nil {
		g.end()
	}
}

// Wait waits until every goroutine of the group has ended, and panics when one
// of them did. Deferred, it counts a panic of the function that defers it as one
// of the group, so the goroutines end with that function too.
func (g *Group) Wait() { g.wait(Recovered(recover()), false) }

// Stop ends the context of the group and then does what Wait does.
func (g *Group) Stop() { g.wait(Recovered(recover()), true) }

// wait waits for the goroutines of the group, whose context it ends before when
// stop is set. own is the panic of the function that waits, or nil.
func (g *Group) wait(own *Fault, stop bool) {
	if own != nil {
		g.Fail(*own)
	}
	if stop && g.end != nil {
		g.end()
	}
	<-g.Done()
	g.over()
	if own != nil {
		// The fault of the group went on before, and this is it.
		own.Raise()
	}
}

// WaitContext waits as Wait does, but no longer than ctx lasts, whose error it
// then returns.
func (g *Group) WaitContext(ctx context.Context) error {
	done := g.Done()
	select {
	case <-done:
	default:
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	g.over()
	return nil
}

// Watch returns when ctx ends, and panics as soon as a goroutine of the group
// did, without waiting for the others. It is the work of a part whose goroutines
// are started elsewhere, such as by the calls of its methods.
func (g *Group) Watch(ctx context.Context) {
	select {
	case <-g.Faulted():
	case <-ctx.Done():
	}
	g.raise()
	<-ctx.Done()
}

// Done returns a channel that is closed once no goroutine of the group runs, for
// a select. The fault of the group goes on in the Wait that follows.
func (g *Group) Done() <-chan struct{} {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.idle != nil {
		return g.idle
	}
	c := make(chan struct{})
	if g.running == 0 {
		close(c)
	} else {
		g.idle = c
	}
	return c
}

// Faulted returns a channel that is closed once the group has a fault, for the
// select of a part that has other things to wait for. The fault goes on in the
// Watch that follows.
func (g *Group) Faulted() <-chan struct{} {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.faulted == nil {
		g.faulted = make(chan struct{})
		if g.first != nil {
			close(g.faulted)
		}
	}
	return g.faulted
}

// over ends the context of a group whose goroutines have ended, and raises
// their fault.
func (g *Group) over() {
	if g.end != nil {
		g.end()
	}
	g.raise()
}

// raise panics with the first fault of the group, unless it went on already.
func (g *Group) raise() {
	g.mu.Lock()
	f := g.first
	if g.raised {
		f = nil
	}
	g.raised = g.first != nil
	g.mu.Unlock()
	if f != nil {
		f.Raise()
	}
}
