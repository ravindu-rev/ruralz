// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package resolver

import (
	"context"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
	"github.com/ravindu-rev/ruralz/internal/secret"
)

// Tests of panics on the goroutines of a Resolver (docs/architecture/03-data-plane.md
// "Goroutines").

// faultyRemote is a provider whose client a test has panic: in Read where read does, and
// in Follow where follow does.
type faultyRemote struct {
	*fakeRemote
	read   func()
	follow func(observe func(secret.Entries, error))
}

func (f *faultyRemote) Read(ctx context.Context, name string) (secret.Entries, error) {
	if f.read != nil {
		f.read()
	}
	return f.fakeRemote.Read(ctx, name)
}

func (f *faultyRemote) Follow(ctx context.Context, name string, from secret.Entries, observe func(secret.Entries, error)) {
	if f.follow != nil {
		f.follow(observe)
	}
	f.fakeRemote.Follow(ctx, name, from, observe)
}

// waitingRemote is a provider whose one read waits for the end of its context.
type waitingRemote struct {
	*fakeRemote
	began, ended chan struct{}
}

func (w *waitingRemote) Read(ctx context.Context, _ string) (secret.Entries, error) {
	close(w.began)
	<-ctx.Done()
	close(w.ended)
	return secret.Entries{}, ctx.Err()
}

// TestReadFault checks a panic while remote secrets are read: it ends the other read, which
// has begun, and goes on in Resolve, so it rejects the Revision that the secrets are for, and
// the next Resolve reads the secrets.
func TestReadFault(t *testing.T) {
	vault := &waitingRemote{fakeRemote: newFakeRemote(), began: make(chan struct{}), ended: make(chan struct{})}
	kube := &faultyRemote{fakeRemote: newFakeRemote(), read: func() { <-vault.began; goroutinetest.Panic() }}
	kube.set("s", map[string]string{"k": "v"})
	h := newHarness(t, func(c *Config) { c.Kubernetes, c.Vault = kube, vault })
	ref := kubeRef("s", "k")
	goroutinetest.Check(t, goroutinetest.Caught(func() {
		h.r.Resolve(t.Context(), []secret.Use{use(ref, secret.KindOpaque), use(vaultRef("kv/data/app", "user"), secret.KindOpaque)})
	}))
	select {
	case <-vault.ended:
	default:
		t.Error("Resolve ended before the read of the other secret")
	}
	kube.read = nil
	goroutinetest.Within(t, "the next Resolve", func() {
		if st := h.resolve(use(ref, secret.KindOpaque)); get(t, st, ref) != "v" {
			t.Errorf("the value is %q, want v", get(t, st, ref))
		}
	})
}

// TestFollowFault checks a panic of a goroutine that follows a remote secret, in the client
// of its provider and where the Resolver takes the value under its lock: it goes on in Run,
// once the other followers have ended, and the requests and activations of a Node that
// drains find the lock free.
func TestFollowFault(t *testing.T) {
	for _, tc := range []struct {
		name string
		// follow panics on the follower's goroutine.
		follow func(clk *goroutinetest.Clock, observe func(secret.Entries, error))
	}{
		{"in the client", func(*goroutinetest.Clock, func(secret.Entries, error)) { goroutinetest.Panic() }},
		{"where a value is taken", func(clk *goroutinetest.Clock, observe func(secret.Entries, error)) {
			clk.Break()
			observe(secret.Entries{Values: map[string][]byte{"k": []byte("v2")}}, nil)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kube, vault := &faultyRemote{fakeRemote: newFakeRemote()}, newFakeRemote()
			h := newHarness(t, func(c *Config) { c.Kubernetes, c.Vault = kube, vault })
			clk := goroutinetest.NewClock(h.clock)
			h.r.clock = clk
			kube.follow = func(observe func(secret.Entries, error)) {
				waitName(t, vault.started, "kv/data/app", "followed")
				tc.follow(clk, observe)
			}
			kube.set("s", map[string]string{"k": "v"})
			vault.set("kv/data/app", map[string]string{"user": "u"})
			ref := kubeRef("s", "k")
			h.r.Activate(h.resolve(use(ref, secret.KindOpaque), use(vaultRef("kv/data/app", "user"), secret.KindOpaque)))
			goroutinetest.Check(t, goroutinetest.Run(t, "Run", func() { _ = h.r.Run(t.Context()) })())
			select {
			case <-vault.stopped:
			default:
				t.Error("Run ended before the other follower")
			}
			goroutinetest.Within(t, "an activation", func() { h.r.Activate(nil) })
		})
	}
}

// TestActivateFault checks a panic while a Store becomes current, which fails one
// activation: the next one finds the Resolver free.
func TestActivateFault(t *testing.T) {
	h := newHarness(t, nil)
	clk := goroutinetest.NewClock(h.clock)
	h.r.clock = clk
	clk.Break()
	goroutinetest.Check(t, goroutinetest.Caught(func() { h.r.Activate(nil) }))
	goroutinetest.Within(t, "the next activation", func() { h.r.Activate(nil) })
}
