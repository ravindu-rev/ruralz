// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package exchange

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/phase"
)

// TestReadPrefix checks a request whose body was begun before its Route was known:
// PrepareBody reads the rest and holds all of it, whatever the Route needs; the
// Policies see it on a Route that gates it alone, as without the prefix; and every
// byte is counted once.
func TestReadPrefix(t *testing.T) {
	const size = 8
	payload := `{"a":"` + strings.Repeat("x", 3*size) + `"}`
	for name, gate := range map[string]bool{"a Route that gates the body": true, "a Route that streams it": false} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			x := f.begin(serverRequest(http.MethodPost, "/", payload, jsonHeader()))
			if x.ReadsWhole() || x.BodyRead() != 0 {
				t.Errorf("a request that was not read reads its body whole: %t, and has %d bytes of it", x.ReadsWhole(), x.BodyRead())
			}
			p, err := x.ReadPrefix(t.Context(), size)
			if err != nil || string(p.Bytes()) != payload[:size] || p.Whole() || x.BodyRead() != size {
				t.Fatalf("ReadPrefix = %q (whole %t), %v with %d bytes read, want the first %d", p.Bytes(), p.Whole(), err, x.BodyRead(), size)
			}
			x.SetRoute(testRoute("r", snapshot.BodyNeeds{RequestGate: gate, StrictJSON: gate}), nil)
			if !x.ReadsWhole() {
				t.Error("the body whose beginning was read is not read whole")
			}
			if err := x.PrepareBody(t.Context()); err != nil {
				t.Fatalf("PrepareBody: %v", err)
			}
			if b, ok := x.RequestBody().Gated(); !ok || string(b) != payload || x.BodyRead() != int64(len(payload)) {
				t.Errorf("the request holds %q (%t) and counts %d bytes, want the whole body", b, ok, x.BodyRead())
			}
			x.Enter(testPolicy("p", 0, phase.ClassValidation, phase.ScopeRoute, 0), phase.OnRequestBody, nil)
			want, wantErr := payload, error(nil)
			if !gate {
				want, wantErr = "", filter.ErrNotAvailable
			}
			if b, err := x.Exchange().Message().Body(t.Context()); string(b) != want || !errors.Is(err, wantErr) {
				t.Errorf("a Policy reads %q, %v, want %q, %v", b, err, want, wantErr)
			}
			if cel := x.Exchange().Vars().Request.Body; (cel != nil) != gate {
				t.Errorf("CEL request.body = %v, want one: %t", cel, gate)
			}
			f.pool.Put(x)
			if used := f.bud.Used(); used != 0 {
				t.Errorf("%d bytes stay reserved after the request", used)
			}
		})
	}
}

// TestReadPrefixErrors checks that a prefix that cannot be read leaves the request
// as it was, with the errors of a gate, and that a Request forgets its prefix with
// its request.
func TestReadPrefixErrors(t *testing.T) {
	f := newFixtureBudget(t, 0)
	x := f.begin(serverRequest(http.MethodPost, "/", "{}", jsonHeader()))
	if _, err := x.ReadPrefix(t.Context(), 8); body.Code(err, body.SideRequest) != "RZ-RT-004" {
		t.Errorf("ReadPrefix without a budget: %v, want ErrBudget", err)
	}
	if x.ReadsWhole() || x.BodyRead() != 0 {
		t.Error("a prefix that was refused stays with the request")
	}
	f.pool.Put(x)

	f = newFixture(t)
	r := serverRequest(http.MethodPost, "/", "{}", jsonHeader())
	r.ContentLength = testLimits().MaxRequestBodyBytes + 1
	x = f.begin(r)
	if _, err := x.ReadPrefix(t.Context(), 8); body.Code(err, body.SideRequest) != "RZ-RT-003" {
		t.Errorf("ReadPrefix of a body that is declared too long: %v, want ErrTooLarge", err)
	}
	f.pool.Put(x)

	x = f.begin(serverRequest(http.MethodPost, "/", "{}", jsonHeader()))
	if _, err := x.ReadPrefix(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	rest := x.ClientBody()
	f.pool.Put(x)
	if b, err := io.ReadAll(rest); len(b) != 0 || err == nil {
		t.Errorf("a reader of a request that is over reads %q, %v, want an error", b, err)
	}
	if x = f.begin(serverRequest(http.MethodPost, "/", "{}", jsonHeader())); x.ReadsWhole() {
		t.Error("the prefix of a request stays with the next one")
	}
	f.pool.Put(x)
}

// TestClientBody checks the body that a protocol's Server reads itself: all of it
// from the first byte, with and without a prefix, and an empty one for a request
// without a body.
func TestClientBody(t *testing.T) {
	const payload = "0123456789"
	for _, size := range []int64{0, 4, 64} {
		f := newFixture(t)
		x := f.begin(serverRequest(http.MethodPost, "/", payload, nil))
		if size > 0 {
			if _, err := x.ReadPrefix(t.Context(), size); err != nil {
				t.Fatal(err)
			}
		}
		if b, err := io.ReadAll(x.ClientBody()); string(b) != payload || err != nil {
			t.Errorf("after a prefix of %d bytes ClientBody reads %q, %v, want %q", size, b, err, payload)
		}
		f.pool.Put(x)
	}
	f := newFixture(t)
	r := serverRequest(http.MethodPost, "/", "", nil)
	r.Body = nil
	x := f.begin(r)
	if b, err := io.ReadAll(x.ClientBody()); len(b) != 0 || err != nil {
		t.Errorf("ClientBody of a request without a body reads %q, %v", b, err)
	}
	f.pool.Put(x)
}
