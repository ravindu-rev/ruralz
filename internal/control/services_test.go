// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// TestServices: a service's replica half runs until the replica stops, its
// leader half for one term, and what it does once the deployment is retired
// for one term too, its status kinds and 8091 paths are found
// beside other services', what no service serves is refused, and what a
// service serves ends as the replica stops.
func TestServices(t *testing.T) {
	var mu sync.Mutex
	var log []string
	note := func(s string) {
		mu.Lock()
		defer mu.Unlock()
		log = append(log, s)
	}
	runs := func(name string) func(context.Context) {
		return func(ctx context.Context) {
			<-ctx.Done()
			note(name)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r := &replica{ctx: ctx, services: []service{
		{name: "idle"},
		{
			name: "a", run: runs("run"), lead: runs("lead"), leave: runs("leave"), drain: func() { note("drain") },
			status: map[string]controlstore.StatusKind{"kindA": {Answer: func(_ context.Context, _ controlstore.PeerIdentity, p json.RawMessage) (json.RawMessage, error) {
				return p, nil
			}}},
			stream: map[string]http.Handler{"/a/": http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })},
		},
	}}
	r.startServices()
	term, end := context.WithCancel(ctx)
	end()
	r.leadServices(term)
	r.leaveServices(term)
	r.drainServices()
	cancel()
	r.wg.Wait()
	if want := []string{"lead", "leave", "drain", "run"}; !slices.Equal(log, want) {
		t.Errorf("services ended in %v, want %v", log, want)
	}
	kinds := r.statusKinds()
	if _, found := kinds["kindB"]; found || kinds["kindA"].Answer == nil {
		t.Fatal("statusKinds does not hold kindA alone of the services")
	}
	if out, err := kinds["kindA"].Answer(t.Context(), controlstore.PeerIdentity{}, json.RawMessage(`1`)); err != nil || string(out) != "1" {
		t.Errorf("kindA answered %s, %v", out, err)
	}
	mux := r.streamMux()
	for path, want := range map[string]int{"/a/x": http.StatusTeapot, "/b": http.StatusOK} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, nil))
		if rec.Code != want {
			t.Errorf("%s = %d, want %d", path, rec.Code, want)
		}
		if unknown := rec.Header().Get("Grpc-Status") == grpcUnimplemented; unknown != (want == http.StatusOK) {
			t.Errorf("%s: UNIMPLEMENTED is %v", path, unknown)
		}
	}
}
