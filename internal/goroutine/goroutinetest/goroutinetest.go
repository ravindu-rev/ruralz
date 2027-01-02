// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

// Package goroutinetest is for the tests of parts that start goroutines: a fake
// of the test has one of them panic, and the test checks where that arrives
// (docs/architecture/03-data-plane.md "Goroutines").
package goroutinetest

import (
	"errors"
	"runtime/debug"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/goroutine"
)

const (
	// Value is what Panic panics with.
	Value = "a bug in a goroutine"
	// Place is in the stack of every goroutine that panicked in Panic, and so in
	// every log record and fault that kept that stack.
	Place = "goroutinetest.Panic("
)

// Panic panics in the place of a fake.
//
//go:noinline
func Panic() { panic(Value) }

// PanicIn returns what a fake calls at each of its uses, and what panics, once, when
// the function that place names in a stack, such as "(*Relay).land(", is the one that
// uses it.
func PanicIn(place string) func() {
	var panicked atomic.Bool
	return func() {
		if strings.Contains(string(debug.Stack()), place) && panicked.CompareAndSwap(false, true) {
			Panic()
		}
	}
}

// Caught runs f and returns the fault that it panics with, or nil.
func Caught(f func()) (fault *goroutine.Fault) {
	defer func() { fault = goroutine.Recovered(recover()) }()
	f()
	return nil
}

// patience bounds how long Run and Within wait: it ends a test whose part hangs, and no
// result depends on it.
const patience = 10 * time.Second

// Run runs f, a part that a test named by what starts, on a goroutine of its own. The
// function that it returns waits until f has ended, and gives the fault that f panicked
// with, or nil. It fails the test when f does not end.
func Run(t testing.TB, what string, f func()) (ended func() *goroutine.Fault) {
	t.Helper()
	done := make(chan *goroutine.Fault, 1)
	go func() { done <- Caught(f) }()
	return func() *goroutine.Fault {
		t.Helper()
		select {
		case fault := <-done:
			return fault
		case <-time.After(patience):
			t.Fatalf("%s did not end", what)
			return nil
		}
	}
}

// Within runs f, named by what, and fails the test unless it returns: a lock that a
// goroutine held when it panicked would stop it.
func Within(t testing.TB, what string, f func()) {
	t.Helper()
	if fault := Run(t, what, f)(); fault != nil {
		t.Errorf("%s panicked with %v\n%s", what, fault.Value, fault.Stack)
	}
}

// EachUse runs f once for each use that it makes of a fake, which calls use,
// and has that one use panic. The panic has to go on in f, on whatever goroutine
// the fake was used. At most the first 100 uses panic.
func EachUse(t testing.TB, f func(use func())) {
	t.Helper()
	for broken := int64(1); broken <= 100; broken++ {
		var uses atomic.Int64
		fault := Caught(func() {
			f(func() {
				if uses.Add(1) == broken {
					Panic()
				}
			})
		})
		if uses.Load() < broken {
			if broken == 1 {
				t.Error("nothing uses the fake")
			}
			return
		}
		Check(t, fault)
	}
}

// CheckError checks that err holds the panic of Panic with the stack that it had there,
// and that its text, which may go into a log, does not have the value.
func CheckError(t testing.TB, err error) {
	t.Helper()
	f, ok := errors.AsType[goroutine.Fault](err)
	if !ok {
		t.Errorf("the error is %v, want one that holds the panic", err)
		return
	}
	Check(t, &f)
	NoValue(t, "the text of the error", err.Error())
}

// NoValue checks that text, named by what, does not have the value of Panic: that of
// another panic may hold a part of a request or a secret.
func NoValue(t testing.TB, what, text string) {
	t.Helper()
	if strings.Contains(text, Value) {
		t.Errorf("%s has the value of the panic:\n%s", what, text)
	}
}

// Check checks that f is the panic of Panic with the stack that it had there.
func Check(t testing.TB, f *goroutine.Fault) {
	t.Helper()
	switch {
	case f == nil:
		t.Error("no fault arrived")
	case f.Value != any(Value):
		t.Errorf("a fault arrived with the value %v, want %q\n%s", f.Value, Value, f.Stack)
	case !strings.Contains(string(f.Stack), Place):
		t.Errorf("the stack of the fault does not show where the goroutine panicked:\n%s", f.Stack)
	}
}
