// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package planner

import (
	"context"
	"crypto/sha256"
	"runtime"
	"sync"

	"github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/graphql/lru"
)

// CacheBytes is how much memory the plans of a Node may take (target).
const CacheBytes = 32 << 20

// Workers returns how many operations a Node plans at a time: as many as half
// of its CPUs, and at least one (target). Planning takes a CPU for up to a
// second, and what is planned already has to go on meanwhile.
func Workers() int { return max(1, runtime.GOMAXPROCS(0)/2) }

// Cache holds the plans of all supergraphs of a Node, and makes each once
// however many requests ask for it at a time. It also has the one account of the
// plans that requests run, those that it has let go of included. It is safe for
// concurrent use.
type Cache struct {
	plans *lru.Cache[key, *outcome]
	// slots has a place for each operation that is planned at a time.
	slots chan struct{}

	// mu guards what follows and the closed of every Planner of the Cache.
	mu      sync.Mutex
	flights map[key]*flight
	// planners is how many Planners each Graph has that are not closed. The
	// plans of the others go, and none of theirs is kept.
	planners map[*engine]int

	// memory has the plans that requests run, each once. using guards it, and the
	// users of every plan.
	using  sync.Mutex
	memory graphql.Memory
}

// key is an operation on a supergraph.
type key struct {
	graph     *engine
	operation [sha256.Size]byte
}

// outcome is what planning an operation came to, a plan or a refusal. The
// refusals are kept as well, for they take as long to find.
type outcome struct {
	plan    *Plan
	refused *refused
	// usage is the memory of the plan for the requests that run it.
	usage usage
}

// size returns how many bytes o takes in memory.
func (o *outcome) size() int64 {
	if o.plan == nil {
		return planBytes
	}
	return planBytes + o.plan.size
}

// usage is the memory of a plan while requests run it, which are its users. The Cache
// can let go of the plan meanwhile.
type usage struct {
	of    *Cache
	size  int64
	users int
}

var _ graphql.Shared = (*usage)(nil)

// Use implements graphql.Shared.
func (u *usage) Use() error {
	u.of.using.Lock()
	defer u.of.using.Unlock()
	if u.users == 0 && u.of.memory != nil {
		if err := u.of.memory.Reserve(u.size); err != nil {
			return err
		}
	}
	u.users++
	return nil
}

// Leave implements graphql.Shared.
func (u *usage) Leave() {
	u.of.using.Lock()
	defer u.of.using.Unlock()
	if u.users--; u.users == 0 && u.of.memory != nil {
		u.of.memory.Release(u.size)
	}
}

// flight is an operation that some request is planning. out is set before
// done is closed, unless that request ended first.
type flight struct {
	done chan struct{}
	out  *outcome
}

// NewCache returns an empty Cache of at most maxBytes, that plans as many
// operations at a time as there are workers. Unless it is nil, m holds each plan that
// requests run, once for all of them, from the first one until the last. The Cache
// never asks it for two things at a time.
func NewCache(maxBytes int64, workers int, m graphql.Memory) *Cache {
	return &Cache{
		plans: lru.New[key, *outcome](maxBytes), slots: make(chan struct{}, max(1, workers)),
		flights: map[key]*flight{}, planners: map[*engine]int{}, memory: m,
	}
}

// get returns the outcome for k, which plan works out where there is none.
// The error is that of ctx, for which it may have to wait on another request
// that plans the same operation and on a slot.
func (c *Cache) get(ctx context.Context, k key, plan func() (*outcome, error)) (*outcome, error) {
	for {
		if out, ok := c.plans.Get(k); ok {
			return out, nil
		}
		c.mu.Lock()
		f, others := c.flights[k]
		if !others {
			// The one that planned k may have just ended.
			if out, ok := c.plans.Get(k); ok {
				c.mu.Unlock()
				return out, nil
			}
			f = &flight{done: make(chan struct{})}
			c.flights[k] = f
			c.mu.Unlock()
			return c.lead(ctx, k, f, plan)
		}
		c.mu.Unlock()
		select {
		case <-f.done:
			if f.out != nil {
				return f.out, nil
			}
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// lead works out the outcome for k, for all that wait on f.
func (c *Cache) lead(ctx context.Context, k key, f *flight, plan func() (*outcome, error)) (*outcome, error) {
	defer func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if f.out != nil && c.planners[k.graph] > 0 {
			c.plans.Add(k, f.out, f.out.size())
		}
		delete(c.flights, k)
		close(f.done)
	}()
	if err := c.slot(ctx); err != nil {
		return nil, err
	}
	defer func() { <-c.slots }()
	out, err := plan()
	if out != nil {
		out.usage = usage{of: c, size: out.size()}
	}
	f.out = out
	return out, err
}

// slot takes a place in slots. A request that is over gets none, even where one is
// free: a select with both takes either.
func (c *Cache) slot(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case c.slots <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// open counts a new Planner of the graph e.
func (c *Cache) open(e *engine) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.planners[e]++
}

// close takes p out of the count, and forgets the plans of its graph once
// there is no other.
func (c *Cache) close(p *Planner) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if p.closed {
		return
	}
	p.closed = true
	if c.planners[p.engine]--; c.planners[p.engine] == 0 {
		delete(c.planners, p.engine)
		c.plans.DeleteFunc(func(k key) bool { return k.graph == p.engine })
	}
}

// Len returns how many outcomes c holds, and Bytes what they take.
func (c *Cache) Len() int { return c.plans.Len() }

// Bytes returns how much of its bound c uses.
func (c *Cache) Bytes() int64 { return c.plans.Bytes() }
