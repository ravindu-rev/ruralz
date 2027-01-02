// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package session

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/gateway/source"
	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// refusing is a Dialer that opens no stream.
type refusing struct{}

func (refusing) Open(context.Context, *controlv1.Hello) (controlstream.ClientStream, error) {
	return nil, errors.New("no stream")
}

func (refusing) Serves(context.Context) error { goroutinetest.Panic(); return nil }

// brokenStatus is an emit.NodeStatus that panics.
type brokenStatus struct{ *status }

func (brokenStatus) SetDegraded(catalog.Reason, string, bool) { goroutinetest.Panic() }

// brokenRevocations is a Revocations whose Apply panics.
type brokenRevocations struct{ *revocations }

func (brokenRevocations) Apply([]signed.Envelope, signed.Envelope, map[string]*ecdsa.PublicKey) error {
	goroutinetest.Panic()
	return nil
}

// TestPanicGoesOnInServe: a panic on any goroutine of the Session, or in the
// callback that ends its boot wait, goes on in Serve once, with the stack that
// it had, after everything that Serve runs ended: the stream is closed, nobody
// waits for a first delivery, and Stop returns at once.
func TestPanicGoesOnInServe(t *testing.T) {
	// accepted is closed once Ruralz Control has the stream, which a panic before
	// that would end unseen.
	accepted := make(chan struct{})
	for _, tc := range []struct {
		name string
		// prepare sets what panics, and cause has the Session use it.
		prepare, cause func(t *testing.T, r *rig)
	}{
		{
			name: "the dial loop",
			prepare: func(_ *testing.T, r *rig) {
				r.enroll()
				r.reaches(Address{HostPort: "control.example:9900", Client: refusing{}})
				r.cfg.Rand = func() float64 { goroutinetest.Panic(); return 0 }
			},
			cause: func(*testing.T, *rig) {},
		},
		{
			name: "the Node's messages",
			prepare: func(_ *testing.T, r *rig) {
				r.enroll()
				r.cfg.Ready = func() bool { <-accepted; goroutinetest.Panic(); return true }
			},
			cause: func(t *testing.T, r *rig) {
				st := r.srv.Accept(t)
				close(accepted)
				st.Gone(t)
			},
		},
		{
			name: "the questions to the first address",
			prepare: func(_ *testing.T, r *rig) {
				r.enroll()
				at := r.cfg.Addresses.list[first]
				r.reaches(Address{HostPort: "control.example:9900", Client: refusing{}}, at)
				r.cfg.Addresses.Adopt(Absence{Address: "control.example:9900", Second: true})
			},
			cause: func(t *testing.T, r *rig) {
				st := r.srv.Accept(t)
				r.s.Reload()
				st.Gone(t)
			},
		},
		{
			name: "an Enrollment",
			prepare: func(_ *testing.T, r *rig) {
				r.cfg.Enroller = enrollFunc(func(context.Context) error { goroutinetest.Panic(); return nil })
			},
			cause: func(*testing.T, *rig) {},
		},
		{
			name: "a delivery",
			prepare: func(_ *testing.T, r *rig) {
				r.enroll()
				r.loader.outcome = func(*source.Delivery) source.Outcome { goroutinetest.Panic(); return source.Outcome{} }
			},
			cause: func(t *testing.T, r *rig) {
				r.run()
				st := r.attach()
				content := document("1", "orders")
				st.Snapshot(t, content, r.srv.Deliver(t, revision.Sum(content), "", nil))
				st.Gone(t)
			},
		},
		{
			name: "a revocation",
			prepare: func(_ *testing.T, r *rig) {
				r.enroll()
				r.cfg.Revocations = brokenRevocations{newRevocations(r)}
			},
			cause: func(t *testing.T, r *rig) {
				st := r.attach()
				revoke(t, r, st, 1, 1)
				st.Gone(t)
			},
		},
		{
			name: "the end of the boot wait",
			prepare: func(_ *testing.T, r *rig) {
				r.enroll()
				r.cfg.Status = brokenStatus{r.status}
			},
			cause: func(t *testing.T, r *rig) {
				st := r.srv.Accept(t)
				r.pass(BootWait)
				st.Gone(t)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			tc.prepare(t, r)
			r.serve()
			r.s.Start()
			tc.cause(t, r)
			goroutinetest.Check(t, get(r, "the panic in Serve", r.fault))
			if ld := r.s.Load(t.Context()); ld.Delivery == nil && !errors.Is(ld.Err, source.ErrUnavailable) {
				t.Errorf("Load() = %+v, want no delivery", ld)
			}
			r.s.Stop()
			r.wait("Serve to return", r.served)
		})
	}
}
