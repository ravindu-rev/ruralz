// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package goroutine

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"runtime"
	"strings"
	"testing"
)

// errBroken is a value that is an error.
var errBroken = errors.New("broken")

// explode is the place in the tests where a goroutine panics with v.
//
//go:noinline
func explode(v any) { panic(v) }

// caught returns what f panics with, or nil.
func caught(f func()) (v any) {
	defer func() { v = recover() }()
	f()
	return nil
}

// fromExplode checks that v is a Fault with the value want and the stack of a
// goroutine that was in explode.
func fromExplode(t *testing.T, v, want any) {
	t.Helper()
	f, ok := v.(Fault)
	if !ok {
		t.Fatalf("panic value is %T (%v), want a Fault", v, v)
	}
	if f.Value != want {
		t.Errorf("Fault.Value = %v, want %v", f.Value, want)
	}
	if !strings.Contains(string(f.Stack), "goroutine.explode(") {
		t.Errorf("the stack does not show where the goroutine panicked:\n%s", f.Stack)
	}
}

// carried is a fault in a type of another package.
type carried struct{}

func (carried) Fault() (value any, stack []byte) { return "a bug", []byte("where it was") }

func TestRecovered(t *testing.T) {
	was := Fault{Value: "a bug", Stack: []byte("where it was")}
	for _, tc := range []struct {
		name  string
		value any
	}{
		{"a fault keeps its stack", was},
		{"a pointer to a fault keeps its stack", &was},
		{"a fault of another package keeps its stack", carried{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := Recovered(caught(func() { explode(tc.value) }))
			if f == nil || f.Value != "a bug" || string(f.Stack) != "where it was" {
				t.Errorf("Recovered(%T) = %v, want the fault as it was", tc.value, f)
			}
		})
	}
	t.Run("no panic is no fault", func(t *testing.T) {
		if f := Recovered(caught(func() {})); f != nil {
			t.Errorf("Recovered(nil) = %v, want nil", f)
		}
	})
	t.Run("a panic has the stack of its place", func(t *testing.T) {
		var f *Fault
		func() {
			defer func() { f = Recovered(recover()) }()
			explode("a bug")
		}()
		fromExplode(t, *f, "a bug")
	})
}

func TestFault(t *testing.T) {
	f := Fault{Value: errBroken, Stack: []byte("the stack")}
	if got, want := f.Error(), "panicked with a value of type *errors.errorString\n\nthe stack"; got != want {
		t.Errorf("Fault.Error() = %q, want %q", got, want)
	}
	if got, want := f.Type(), "*errors.errorString"; got != want {
		t.Errorf("Fault.Type() = %q, want %q", got, want)
	}
	err := fmt.Errorf("fetch: %w", f.Err())
	if got, want := err.Error(), "fetch: panicked with a value of type *errors.errorString"; got != want {
		t.Errorf("the error of a fault is %q, want %q", got, want)
	}
	if got, ok := errors.AsType[Fault](err); !ok || string(got.Stack) != "the stack" {
		t.Errorf("errors.AsType of the error of a fault = %v, %t, want the Fault", got, ok)
	}
	if err := (Fault{Value: context.Canceled}).Err(); errors.Is(err, context.Canceled) {
		t.Errorf("a panic with context.Canceled is %v, which counts as the end of a context", err)
	}
}

// posing is an error of this package with the method by which the Go runtime marks
// its own.
type posing struct{}

func (posing) Error() string { return "card 4111" }
func (posing) RuntimeError() {}

// TestRuntimeText: a text about a fault has what the Go runtime said when it raised
// it, and nothing of any other value, which may hold a part of a request or a secret.
func TestRuntimeText(t *testing.T) {
	at := func(list []string, i int) string { return list[i] }
	read := func(f *Fault) any { return f.Value }
	put := func(m map[string]int, key string) { m[key] = 1 }
	for _, tc := range []struct {
		name     string
		f        func()
		typ, say string
	}{
		{"an index out of range", func() { at([]string{"card 4111"}, 3) }, "runtime.boundsError", "runtime error: index out of range [3] with length 1"},
		{"a nil pointer", func() { read(nil) }, "runtime.errorString", "runtime error: invalid memory address or nil pointer dereference"},
		{"a value of another type", func() { _ = any("card 4111").(error) }, "*runtime.TypeAssertionError", "interface conversion: string is not error: missing method Error"},
		{"a write to a nil map", func() { put(nil, "card 4111") }, "runtime.plainError", "assignment to entry in nil map"},
		{"an error", func() { explode(errors.New("card 4111")) }, "*errors.errorString", ""},
		{"an error that poses as one of the runtime", func() { explode(posing{}) }, "goroutine.posing", ""},
		{"a pointer to one", func() { explode(&posing{}) }, "*goroutine.posing", ""},
		{"a text", func() { explode("card 4111") }, "string", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := Recovered(caught(tc.f))
			if f == nil || f.Type() != tc.typ || f.RuntimeText() != tc.say {
				t.Fatalf("the fault is %v, want the type %s and the text %q", f, tc.typ, tc.say)
			}
			want := "panicked with a value of type " + tc.typ
			if tc.say != "" {
				want += ": " + tc.say
			}
			if got := f.Err().Error(); got != want {
				t.Errorf("the error of the fault is %q, want %q", got, want)
			}
		})
	}
}

func TestFaultRaise(t *testing.T) {
	if got, ok := caught(Fault{Value: "a bug"}.Raise).(Fault); !ok || got.Value != "a bug" {
		t.Errorf("Raise panics with %v, want the Fault", got)
	}
	for _, v := range []any{http.ErrAbortHandler, fmt.Errorf("the client left: %w", http.ErrAbortHandler)} {
		if got := caught(Fault{Value: v}.Raise); got != any(http.ErrAbortHandler) {
			t.Errorf("Raise of a fault with %v panics with %v, want http.ErrAbortHandler itself", v, got)
		}
	}
}

func TestCatch(t *testing.T) {
	heard := 0
	var last Fault
	hear := func(f Fault) { heard, last = heard+1, f }
	func() { defer Catch(hear) }()
	if heard != 0 {
		t.Fatalf("hear was called for a function that returned, with %v", last)
	}
	func() {
		defer Catch(hear)
		explode("a bug")
	}()
	if heard != 1 {
		t.Fatalf("hear was called %d times, want once", heard)
	}
	fromExplode(t, last, "a bug")
}

func TestGo(t *testing.T) {
	heard := make(chan Fault, 1)
	Go(func() { explode("a bug") }, func(f Fault) { heard <- f })
	fromExplode(t, <-heard, "a bug")

	done := make(chan struct{})
	Go(func() {
		defer close(done)
		runtime.Goexit()
	}, func(f Fault) { heard <- f })
	<-done
	select {
	case f := <-heard:
		t.Errorf("the owner heard of %v, want nothing of runtime.Goexit", f)
	default:
	}
}

func TestTry(t *testing.T) {
	if err := Try(func() error { return nil }); err != nil {
		t.Errorf("Try of what succeeds = %v, want nil", err)
	}
	if err := Try(func() error { return errBroken }); err != errBroken { //nolint:errorlint // the error comes back as it is.
		t.Errorf("Try of what fails = %v, want its error", err)
	}
	err := Try(func() error { explode("a bug"); return nil })
	f, ok := errors.AsType[Fault](err)
	if !ok {
		t.Fatalf("Try of what panics = %v, want the error of a Fault", err)
	}
	fromExplode(t, f, "a bug")
	if got, want := err.Error(), "panicked with a value of type string"; got != want {
		t.Errorf("the error is %q, want %q", got, want)
	}
}
