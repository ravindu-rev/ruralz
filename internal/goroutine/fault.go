// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

// Package goroutine starts the goroutines that a part of a program has
// inside. A panic that no function of its goroutine recovers ends the whole
// process, so each goroutine has someone who answers for its panic
// (docs/architecture/03-data-plane.md "Goroutines"):
//
//   - Group is for goroutines that their starter waits for. A panic of one
//     goes on in the one that waits, so it climbs from goroutine to goroutine
//     to the one that the supervisor of the process started.
//   - Go is for a goroutine that outlives the call which started it. Its
//     owner hears of the panic and decides what it ends.
//   - Catch is for a function that runs on a goroutine which neither of them
//     started, such as the callback of a timer.
//   - Try is for work that the process can do without until the next try: a
//     panic is the error of that try.
//
// On its way a panic is a Fault, which keeps the value and the stack of the
// place where it happened. runtime.Goexit ends its goroutine and nothing
// else, and a panic with http.ErrAbortHandler goes on as that value, which
// net/http compares it with.
package goroutine

import (
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"runtime"
	"runtime/debug"
)

// Fault is a panic that was recovered on the goroutine where it happened, to
// be raised again or reported on another one. Its error does not wrap the value,
// even when that is an error: a panic with context.Canceled is a fault like any
// other, not the end of a context.
type Fault struct {
	// Value is what the goroutine panicked with. It may hold a part of a request or
	// a secret, so a text about the fault has Type and RuntimeText in its place.
	Value any
	// Stack is the stack of that goroutine, which shows where.
	Stack []byte
}

// Recovered returns the fault of v, which recover returned to the function that
// calls Recovered, and nil when there was no panic. A panic that was carried
// here from another goroutine keeps the value and the stack that it had there:
// one raised by this package, and any value with a method Fault.
func Recovered(v any) *Fault {
	switch p := v.(type) {
	case nil:
		return nil
	case Fault:
		return &p
	case *Fault:
		return p
	case interface {
		Fault() (value any, stack []byte)
	}:
		value, stack := p.Fault()
		return &Fault{Value: value, Stack: stack}
	default:
		return &Fault{Value: v, Stack: debug.Stack()}
	}
}

// Type returns the type of the value, which a log may have whatever the value
// holds.
func (f Fault) Type() string { return fmt.Sprintf("%T", f.Value) }

// RuntimeText returns what the Go runtime says about a fault that it raised itself,
// such as "runtime error: index out of range [3] with length 3", and "" for any
// other value. A log may have it, since it has numbers and names of types alone.
func (f Fault) RuntimeText() string {
	err, ok := f.Value.(runtime.Error)
	if !ok {
		return ""
	}
	// Any package can write a type with the methods of runtime.Error.
	t := reflect.TypeOf(err)
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.PkgPath() != "runtime" {
		return ""
	}
	return err.Error()
}

// Error returns the text of Err and the stack, which Go prints about a fault that
// nobody recovered.
func (f Fault) Error() string { return f.Err().Error() + "\n\n" + string(f.Stack) }

// Raise panics with the fault on the goroutine that calls it.
func (f Fault) Raise() {
	if err, ok := f.Value.(error); ok && errors.Is(err, http.ErrAbortHandler) {
		// net/http asks for this very value.
		panic(http.ErrAbortHandler)
	}
	panic(f)
}

// Err returns the fault as the error of the work that it ended. Its text has Type
// and RuntimeText; errors.As finds the Fault, which has the value and the stack.
func (f Fault) Err() error { return &failure{f} }

// failure is a Fault as the error of the work that it ended.
type failure struct{ fault Fault }

func (e *failure) Error() string {
	text := "panicked with a value of type " + e.fault.Type()
	if said := e.fault.RuntimeText(); said != "" {
		text += ": " + said
	}
	return text
}

func (e *failure) Unwrap() error { return e.fault }

// Catch is deferred by a function that nobody waits for, and hands a panic of
// that function to hear, which decides what the fault ends.
func Catch(hear func(Fault)) {
	if f := Recovered(recover()); f != nil {
		hear(*f)
	}
}

// Go runs f on a goroutine that outlives the call which starts it. When f
// panics, hear is called on that goroutine and decides what the fault ends.
func Go(f func(), hear func(Fault)) {
	go func() {
		defer Catch(hear)
		f()
	}()
}

// Try runs f, work that is done again later when it fails. A panic of f is an
// error like any other (Fault.Err).
func Try(f func() error) (err error) {
	defer Catch(func(f Fault) { err = f.Err() })
	return f()
}
