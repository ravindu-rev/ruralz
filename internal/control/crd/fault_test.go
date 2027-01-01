// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package crd

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/config"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
	"github.com/ravindu-rev/ruralz/internal/kube"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// msgAgain is the record of a source that panicked.
const msgAgain = "kubernetes object source panicked, started again"

// breakOnce panics the first time that it is called.
func breakOnce(broken *atomic.Bool) {
	if broken.CompareAndSwap(false, true) {
		goroutinetest.Panic()
	}
}

// breakingBuilder panics at the first build of the namespace shop.
type breakingBuilder struct {
	Builder
	broken atomic.Bool
}

func (b *breakingBuilder) Build(ctx context.Context, c Change) error {
	if c.Source.Name == "shop" {
		breakOnce(&b.broken)
	}
	return b.Builder.Build(ctx, c)
}

// breakingAPI panics at the first Follow of the Routes of the namespace shop.
type breakingAPI struct {
	API
	broken atomic.Bool
}

func (a *breakingAPI) Follow(ctx context.Context, res kube.Resource, namespace string, limit kube.ObjectLimit, backoff func(int) time.Duration, ob kube.ObjectObserver) {
	if namespace == "shop" && res.Plural == pluralOf(v1alpha1.KindRoute) {
		breakOnce(&a.broken)
	}
	a.API.Follow(ctx, res, namespace, limit, backoff, ob)
}

// TestSourceFault has a goroutine of one namespace's source panic: the log says so
// once, the source of the other namespace never stops, and that of this one lists its
// objects again after the backoff and builds them.
func TestSourceFault(t *testing.T) {
	for _, tt := range []struct {
		name    string
		breaks  func(*rig)
		follows int
	}{
		{"while it builds", func(r *rig) { r.w.o.Builder = &breakingBuilder{Builder: r.builder} }, 24},
		{"while it writes a status", func(r *rig) {
			var broken atomic.Bool
			r.api.refuse = func(p place, _ string) error {
				if p.namespace == "shop" {
					breakOnce(&broken)
				}
				return nil
			}
		}, 24},
		{"while it follows a kind", func(r *rig) {
			api := &breakingAPI{API: r.api}
			r.w.o.Connect = func() (API, error) { return api, nil }
		}, 23},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := newRig(t, "shop: staging", "pay: prod")
			logger, log := goroutinetest.NewLog()
			r.w.o.Logger = logger
			r.environment("staging", "prod")
			for _, namespace := range []string{"shop", "pay"} {
				r.api.put(v1alpha1.KindRoute, namespace, "orders", `{}`, "kubectl")
			}
			tt.breaks(r)
			r.lead()
			r.until("the record of the fault", func() bool { return len(log.Records(msgAgain)) > 0 })
			names := func(calls []Change) (names []string) {
				for _, c := range calls {
					names = append(names, c.Source.Name)
				}
				slices.Sort(names)
				return names
			}
			if got := names(r.builds(2)); !slices.Equal(got, []string{"pay", "shop"}) {
				t.Errorf("built %v, want each namespace once", got)
			}
			r.until("the conditions of shop", r.is(v1alpha1.KindRoute, "orders", typeAccepted, "True Accepted"))
			r.api.put(v1alpha1.KindRoute, "shop", "orders", `{"n":1}`, "kubectl")
			if c := r.builds(3)[2]; c.Source.Name != "shop" || !strings.Contains(string(c.Files["routes/orders.json"]), `{"n":1}`) {
				t.Errorf("built %v of %s, want the change after the fault", c.Files, c.Source.Name)
			}
			log.Fault(t, msgAgain, `reference="namespace shop"`)
			r.api.mu.Lock()
			defer r.api.mu.Unlock()
			if r.api.lists != tt.follows {
				t.Errorf("the kinds were followed %d times, want %d: those of shop twice and those of pay once", r.api.lists, tt.follows)
			}
		})
	}
}

// askedAPI is an API server whose client does what the test asks of it next: it
// goes on, or panics.
type askedAPI struct {
	API
	panics chan bool
}

func (a *askedAPI) Follow(ctx context.Context, _ kube.Resource, _ string, _ kube.ObjectLimit, _ func(int) time.Duration, _ kube.ObjectObserver) {
	for {
		select {
		case <-ctx.Done():
			return
		case panics := <-a.panics:
			if panics {
				goroutinetest.Panic()
			}
		}
	}
}

// TestSourceFaultBackoff waits longer after each panic of a source in a row, up to
// RetryMax, and as after the first one once a source has worked for that long.
func TestSourceFaultBackoff(t *testing.T) {
	r := newRig(t)
	r.w.o.Rand = fullSource{}
	api := &askedAPI{panics: make(chan bool)}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ended := goroutinetest.Run(t, "the source", func() { r.w.keep(ctx, api, "shop", nil) })
	for _, wait := range []time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 32 * time.Second, RetryMax, RetryMax} {
		api.panics <- true
		r.awaitDue(wait)
		r.clk.Advance(wait)
	}
	api.panics <- false
	r.clk.Advance(RetryMax)
	api.panics <- true
	r.awaitDue(2 * time.Second)
	cancel()
	if fault := ended(); fault != nil {
		t.Errorf("the source ended with %v", fault)
	}
	if n := len(r.logs.lines(msgAgain)); n != 8 {
		t.Errorf("%d records of 8 faults", n)
	}
}

// TestLeadFault has the Watcher's own loop panic, or what starts a source again: the
// panic goes on where the leader's work runs, once every source has ended.
func TestLeadFault(t *testing.T) {
	for name, breaks := range map[string]func(r *rig){
		"the loop": func(r *rig) {
			settings, asked := r.w.o.Settings, 0
			r.w.o.Settings = func() config.CRD {
				if asked++; asked > 1 {
					goroutinetest.Panic()
				}
				return settings()
			}
		},
		"a source that starts again": func(r *rig) {
			r.w.o.Builder = &breakingBuilder{Builder: r.builder}
			r.w.o.Logger = goroutinetest.Logger(slog.DiscardHandler, msgAgain)
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, "shop: staging", "pay: prod")
			r.environment("staging", "prod")
			r.api.put(v1alpha1.KindRoute, "shop", "orders", `{}`, "kubectl")
			breaks(r)
			ended := goroutinetest.Run(t, "the leader's work", func() { r.w.Lead(t.Context()) })
			r.wait("the followers of both namespaces", func() bool { return len(r.api.followed()) == 16 })
			r.commit(controlstore.Put{Bucket: "test", Key: "x", Value: []byte("1")})
			r.until("the end of every source", func() bool { return len(r.api.followed()) == 0 })
			goroutinetest.Check(t, ended())
		})
	}
}
