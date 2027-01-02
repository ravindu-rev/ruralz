// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

// Package faultlog writes the fault of a goroutine into a log record
// (docs/architecture/03-data-plane.md "Goroutines").
package faultlog

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// Attrs returns the attributes of f in a log record: the type of what the
// goroutine panicked with, the text of an error that the Go runtime raised, and the
// stack of the place. No record has any other value, since it may hold a part of a
// request or a secret.
func Attrs(f goroutine.Fault) []any {
	attrs := []any{catalog.KeyPanicType, f.Type()}
	if said := f.RuntimeText(); said != "" {
		attrs = append(attrs, catalog.KeyPanicText, said)
	}
	return append(attrs, catalog.KeyStack, string(f.Stack))
}

// Of returns the attributes of the fault that err holds, for the record of work
// that failed with err, and none when err holds no fault.
func Of(err error) []any {
	if f, ok := errors.AsType[goroutine.Fault](err); ok {
		return Attrs(f)
	}
	return nil
}

// Handler returns next for an http.Server that logs its own errors where nobody
// looks for a fault. A panic of next is logged at error and ends that request
// alone: its connection, or its stream over HTTP/2.
func Handler(log *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer goroutine.Catch(Abort(r.Context(), log))
		next.ServeHTTP(w, r)
	})
}

// Abort returns what hears of a panic of the HTTP handler whose request has the
// context ctx. It logs the panic, unless the handler ends its own answer with it,
// and has net/http end the request.
func Abort(ctx context.Context, log *slog.Logger) func(goroutine.Fault) {
	return func(f goroutine.Fault) {
		if err, ok := f.Value.(error); !ok || !errors.Is(err, http.ErrAbortHandler) {
			log.ErrorContext(ctx, "request handling panic recovered", Attrs(f)...)
		}
		panic(http.ErrAbortHandler)
	}
}
