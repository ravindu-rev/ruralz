// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package faultlog

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
)

// TestHandler: a panic in an HTTP handler is logged once, with its type and the
// stack of its place and without its value, and ends the request as net/http wants
// it told; one that is the handler's own end of its answer is not logged.
func TestHandler(t *testing.T) {
	log, records := goroutinetest.NewLog()
	serve := func(h http.HandlerFunc) *goroutine.Fault {
		return goroutinetest.Caught(func() {
			Handler(log, Handler(log, h)).ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil))
		})
	}
	for _, tc := range []struct {
		name    string
		handler http.HandlerFunc
		aborted bool
		records int
	}{
		{name: "an answer", handler: func(http.ResponseWriter, *http.Request) {}},
		{name: "an answer that breaks off", handler: func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }, aborted: true},
		{name: "a fault", handler: func(http.ResponseWriter, *http.Request) { goroutinetest.Panic() }, aborted: true, records: 1},
	} {
		f := serve(tc.handler)
		if aborted := f != nil && f.Value == any(http.ErrAbortHandler); aborted != tc.aborted || (f != nil) != tc.aborted {
			t.Errorf("%s: the handler ended with %v, want http.ErrAbortHandler: %t", tc.name, f, tc.aborted)
		}
		if got := len(records.Records("request handling panic recovered")); got != tc.records {
			t.Errorf("%s: %d records of a panic, want %d", tc.name, got, tc.records)
		}
	}
	records.Fault(t, "request handling panic recovered")
}

// TestOf: the record of work that failed has the type and the stack of the
// panic that failed it, without its value, and nothing more for another error.
func TestOf(t *testing.T) {
	panicked := goroutine.Try(func() error { goroutinetest.Panic(); return nil })
	for _, tc := range []struct {
		name  string
		err   error
		fault bool
	}{
		{name: "a panic", err: panicked, fault: true},
		{name: "a panic in the error of its work", err: fmt.Errorf("fetch: %w", panicked), fault: true},
		{name: "a failure", err: errors.New("connection refused")},
		{name: "no error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			slog.New(slog.NewTextHandler(&out, nil)).Error("the work failed", Of(tc.err)...)
			line := out.String()
			for _, want := range []string{"panic_type=string", goroutinetest.Place} {
				if strings.Contains(line, want) != tc.fault {
					t.Errorf("the record is %q, which holds %q: %t, want %t", line, want, !tc.fault, tc.fault)
				}
			}
			goroutinetest.NoValue(t, "the record", line)
		})
	}
}

// TestAttrsOfTheRuntime: the record of a fault that the Go runtime raised has what the
// runtime said about it between the type and the stack.
func TestAttrsOfTheRuntime(t *testing.T) {
	at := func(list []string, i int) string { return list[i] }
	f := goroutinetest.Caught(func() { at([]string{"a", "b"}, 2) })
	if f == nil {
		t.Fatal("no panic")
	}
	got := Attrs(*f)
	want := []any{"panic_type", "runtime.boundsError", "panic_text", "runtime error: index out of range [2] with length 2", "stack", string(f.Stack)}
	if !slices.Equal(got, want) {
		t.Errorf("Attrs = %q, want %q", got, want)
	}
}
