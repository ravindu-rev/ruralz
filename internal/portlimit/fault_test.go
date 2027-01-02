// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package portlimit

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
)

// TestLimitFault has each use of the clock panic that a request with a body makes: the
// request ends, and net/http hears of the panic, rather than waiting for what the panic
// left behind.
func TestLimitFault(t *testing.T) {
	goroutinetest.EachUse(t, func(use func()) {
		clk := goroutinetest.OnUse(clocktest.New(epoch()), use)
		h := Limit(clk, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("answer")) }))
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", strings.NewReader("body"))
		if fault := goroutinetest.Run(t, "the request", func() { h.ServeHTTP(httptest.NewRecorder(), r) })(); fault != nil {
			fault.Raise()
		}
	})
}
