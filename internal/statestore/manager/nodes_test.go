// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package manager

import (
	"context"
	"slices"
	"sync"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/secret"
	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// sharedDriver is a fake driver that divides its store bytes by the number
// of Nodes (statestore.NodeSetter): it records every number it is handed.
type sharedDriver struct {
	*driver

	nmu     sync.Mutex
	numbers []int64
}

var _ statestore.NodeSetter = (*sharedDriver)(nil)

func (d *sharedDriver) SetNodes(n int64) {
	d.nmu.Lock()
	defer d.nmu.Unlock()
	d.numbers = append(d.numbers, n)
}

// handed returns the numbers SetNodes received, in order.
func (d *sharedDriver) handed() []int64 {
	d.nmu.Lock()
	defer d.nmu.Unlock()
	return slices.Clone(d.numbers)
}

// sharedOpener opens sharedDrivers and records them.
type sharedOpener struct {
	mu     sync.Mutex
	opened []*sharedDriver
}

func (o *sharedOpener) open(_ context.Context, cfg statestore.Config, _ statestore.Deps) (statestore.Driver, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	d := &sharedDriver{driver: &driver{cfg: cfg, name: cfg.URL}}
	o.opened = append(o.opened, d)
	return d, nil
}

func (o *sharedOpener) drivers() []*sharedDriver {
	o.mu.Lock()
	defer o.mu.Unlock()
	return slices.Clone(o.opened)
}

// sharedSpec returns a Spec whose main and cache connections count with n
// Nodes.
func sharedSpec(n int64) Spec {
	s := redisSpec("redis://127.0.0.1:6379")
	s.Main.Nodes = n
	s.Cache = cacheConfig("redis://127.0.0.1:6380")
	s.Cache.Nodes = n
	return s
}

// TestSpecOfNodes checks where stateStore.nodes goes: to the redis main
// connection and to the cache connection, whichever driver stands beside it,
// which share what the caches may write among as many Nodes; to no memory
// driver, whose store no other Node shares, nor to the fallback URL, which no
// stateStore configures.
func TestSpecOfNodes(t *testing.T) {
	redis, memory := v1alpha1.StateStoreDriverRedis, v1alpha1.StateStoreDriverMemory
	url := &v1alpha1.SecretValue{SecretRef: mainRef}
	cache := &v1alpha1.StateStoreCache{URL: v1alpha1.SecretValue{SecretRef: cacheRef}}
	tests := []struct {
		name        string
		ss          *v1alpha1.StateStore
		main, cache int64
	}{
		{"redis with a cache connection", &v1alpha1.StateStore{Driver: &redis, URL: url, Nodes: ptr(int32(12)), Cache: cache}, 12, 12},
		{"redis alone", &v1alpha1.StateStore{Driver: &redis, URL: url, Nodes: ptr(int32(1))}, 1, 0},
		{"redis without the field", &v1alpha1.StateStore{Driver: &redis, URL: url, Cache: cache}, 0, 0},
		{"memory with a cache connection", &v1alpha1.StateStore{Driver: &memory, Nodes: ptr(int32(12)), Cache: cache}, 0, 12},
		{"the default driver with a cache connection", &v1alpha1.StateStore{Nodes: ptr(int32(12)), Cache: cache}, 0, 12},
		{"memory alone", &v1alpha1.StateStore{Driver: &memory, Nodes: ptr(int32(12))}, 0, 0},
		{"the fallback URL", nil, 0, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec, err := SpecOf(tt.ss, fixtureSecrets())
			if err != nil {
				t.Fatal(err)
			}
			if spec.Main.Nodes != tt.main {
				t.Errorf("the main connection counts with %d Nodes, want %d", spec.Main.Nodes, tt.main)
			}
			if (spec.Cache != nil) != (tt.ss != nil && tt.ss.Cache != nil) {
				t.Fatalf("SpecOf returned the cache connection %+v", spec.Cache)
			}
			if spec.Cache != nil && spec.Cache.Nodes != tt.cache {
				t.Errorf("the cache connection counts with %d Nodes, want %d", spec.Cache.Nodes, tt.cache)
			}
		})
	}
}

// TestNodesFollowTheSwap checks a Hot Reload that changes only
// stateStore.nodes: both drivers are kept, opened with their first snapshot's
// number; the newer snapshot's number reaches each at that snapshot's first
// call through it, after the swap, a removed one as 0; calls of the older
// snapshot never hand its own back; and a snapshot that is never published
// changes nothing.
func TestNodesFollowTheSwap(t *testing.T) {
	o := &sharedOpener{}
	f := newFixture(t, Openers{Memory: o.open, Redis: o.open})
	ctx, rb := t.Context(), budget()

	s1 := f.acquire(t, sharedSpec(3))
	ds := o.drivers()
	if len(ds) != 2 || ds[0].cfg.Nodes != 3 || ds[1].cfg.Nodes != 3 {
		t.Fatalf("opened %d drivers, want a main and a cache one that count with 3 Nodes", len(ds))
	}
	main, cache := ds[0], ds[1]
	s1.Main.Store().Consume(ctx, rb, nil)

	s2 := f.acquire(t, sharedSpec(8))
	if n := len(o.drivers()); n != 2 {
		t.Fatalf("another number of Nodes opened %d drivers, want the 2 kept ones", n)
	}
	s1.Main.Store().Read(ctx, rb, nil)
	if got := main.handed(); len(got) != 0 {
		t.Fatalf("the main driver was handed %v before the newer snapshot served", got)
	}
	s2.Main.Store().Read(ctx, rb, nil)
	if got := main.handed(); !slices.Equal(got, []int64{8}) {
		t.Fatalf("after the newer snapshot's call the main driver was handed %v, want 8", got)
	}
	if got := cache.handed(); len(got) != 0 {
		t.Fatalf("a call on the main connection handed the cache driver %v", got)
	}
	s2.Cache.Store().Read(ctx, rb, nil)
	if got := cache.handed(); !slices.Equal(got, []int64{8}) {
		t.Fatalf("after the newer snapshot's call the cache driver was handed %v, want 8", got)
	}
	s1.Main.Store().Consume(ctx, rb, nil)
	s1.Cache.Store().Write(ctx, nil)

	s3 := f.acquire(t, sharedSpec(99))
	s3.Release()
	s2.Main.Store().Write(ctx, nil)
	s2.Cache.Store().Write(ctx, nil)
	for _, d := range ds {
		if got := d.handed(); !slices.Equal(got, []int64{8}) {
			t.Fatalf("%s was handed %v, want 8 alone: neither an older snapshot's number nor an unpublished one's", d.name, got)
		}
	}

	s4 := f.acquire(t, sharedSpec(0))
	s4.Main.Store().Read(ctx, rb, nil)
	if got := main.handed(); !slices.Equal(got, []int64{8, 0}) {
		t.Fatalf("without the field the main driver was handed %v, want 0 last", got)
	}
	s1.Release()
	s2.Release()
	s4.Release()
}

// TestRotationCarriesTheNodes checks that the new driver of a rotated URL
// opens with the number of Nodes the connection holds, the newest snapshot's
// whose call handed it over.
func TestRotationCarriesTheNodes(t *testing.T) {
	o := &sharedOpener{}
	f := newFixture(t, Openers{Memory: o.open, Redis: o.open})
	secrets := newWatchedSecrets(map[secret.Ref]string{urlRef: "redis://127.0.0.1:6379"})
	s1 := fileSpec("redis://127.0.0.1:6379", secrets)
	s1.Main.Nodes = 3
	s2 := s1
	s2.Main.Nodes = 8
	f.acquire(t, s1)
	f.acquire(t, s2).Main.Store().Consume(t.Context(), budget(), nil)
	if err := secrets.rotate(urlRef, "redis://127.0.0.2:6379"); err != nil {
		t.Fatalf("the rotation watch = %v", err)
	}
	ds := o.drivers()
	if len(ds) != 2 || ds[1].cfg.Nodes != 8 {
		t.Fatalf("%d drivers, the last counting with %d Nodes; want a second one that counts with 8", len(ds), ds[len(ds)-1].cfg.Nodes)
	}
}
