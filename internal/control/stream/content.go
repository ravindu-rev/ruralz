// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/config/delta"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/faultlog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// Bounds of the shared content (targets).
const (
	// contentWorkers load and compare content at once, which bounds the
	// memory beside what is in flight.
	contentWorkers = 2
	// maxDeltas and maxSizes bound the changes and the Revision sizes
	// remembered, and maxIdleContent the content kept that no stream sends,
	// so Nodes that connect one after the other share one read.
	maxDeltas      = 64
	maxSizes       = 1024
	maxIdleContent = 64 << 20
	// contentRetry is how long content that could not be read waits before
	// it is read again, and contentTimeout how long one read may take, a
	// fetch from another replica included.
	contentRetry   = 5 * time.Second
	contentTimeout = 30 * time.Second
)

// errLoading reports content that is being read: the stream that asked is
// woken when it is there.
var errLoading = errors.New("the content is loading")

// contentStore is what loading content needs of the Control Store.
type contentStore interface {
	Content(ctx context.Context, d controlstore.Digest) (controlstore.Object, error)
}

// cell is a value a worker computes once for every stream that waits for
// it.
type cell[T any] struct {
	ready bool
	val   T
	err   error
	// retry is when a failed cell may be computed again.
	retry   time.Time
	waiting map[waker]struct{}
	// refs counts the streams that hold the value, and used orders the
	// cells by their last use.
	refs int
	used uint64
}

// change is the change between two Revisions: the ops of a Delta, or
// large when it is over MaxChunkBytes and a Snapshot carries it.
type change struct {
	ops   []*controlv1.DeltaOp
	size  int
	large bool
}

// pair names a change.
type pair struct{ base, target controlstore.Digest }

// contents loads the content the streams of a replica send, each object and
// each change once, on workers of its own: a stream that lacks something
// asks for it, goes on answering its Node and is woken when it is there.
type contents struct {
	store contentStore
	clk   clock.Clock
	log   *slog.Logger

	mu        sync.Mutex
	revisions map[controlstore.Digest]*cell[[]byte]
	sizes     map[controlstore.Digest]int
	changes   map[pair]*cell[change]
	plans     map[controlstore.Digest]*cell[*fleet.PlanIndex]
	stamp     uint64
	// jobs waits for a worker, bounded by the cells there are; more has
	// room for one signal per worker.
	jobs []func(context.Context)
	more chan struct{}
}

func newContents(store contentStore, clk clock.Clock, log *slog.Logger) *contents {
	return &contents{
		store: store, clk: clk, log: log,
		revisions: map[controlstore.Digest]*cell[[]byte]{}, sizes: map[controlstore.Digest]int{},
		changes: map[pair]*cell[change]{}, plans: map[controlstore.Digest]*cell[*fleet.PlanIndex]{},
		more: make(chan struct{}, contentWorkers),
	}
}

// run runs the workers until ctx ends.
func (c *contents) run(ctx context.Context) {
	workers, ctx := goroutine.NewGroup(ctx)
	for range contentWorkers {
		workers.Go(func() {
			for {
				if job := c.next(); job != nil {
					job(ctx)
					continue
				}
				select {
				case <-c.more:
				case <-ctx.Done():
					return
				}
			}
		})
	}
	workers.Wait()
}

// next takes the oldest job, nil when none waits.
func (c *contents) next() func(context.Context) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.jobs) == 0 {
		return nil
	}
	job := c.jobs[0]
	c.jobs[0] = nil
	c.jobs = c.jobs[1:]
	return job
}

// submit queues a job; c.mu is held.
func (c *contents) submit(job func(context.Context)) {
	c.jobs = append(c.jobs, job)
	select {
	case c.more <- struct{}{}:
	default:
	}
}

// ask returns the cell at k, queuing the computation of one that is new or
// failed long enough ago, and leaves w to be woken when it is not ready;
// c.mu is held. A computation that panics has failed.
func ask[K comparable, T any](c *contents, cells map[K]*cell[T], k K, w waker, compute func(context.Context) (T, error)) *cell[T] {
	c.stamp++
	e := cells[k]
	if e != nil && e.ready && e.err != nil && !c.clk.Now().Before(e.retry) {
		e = nil
	}
	if e == nil {
		e = &cell[T]{waiting: map[waker]struct{}{}}
		cells[k] = e
		c.submit(func(ctx context.Context) {
			var val T
			err := goroutine.Try(func() (err error) {
				val, err = compute(ctx)
				return err
			})
			if fault := faultlog.Of(err); fault != nil {
				c.log.ErrorContext(ctx, "content panic recovered", fault...)
			} else if err != nil && ctx.Err() == nil {
				c.log.WarnContext(ctx, "content for a Node is not readable", slog.String(catalog.KeyError, err.Error()))
			}
			for w := range settle(c, e, val, err) {
				w.wake()
			}
		})
	}
	e.used = c.stamp
	if !e.ready {
		e.waiting[w] = struct{}{}
	}
	return e
}

// settle gives a cell its value, or why there is none, and returns who waits for it.
func settle[T any](c *contents, e *cell[T], val T, err error) map[waker]struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err != nil {
		e.retry = c.clk.Now().Add(contentRetry)
	}
	e.ready, e.val, e.err = true, val, err
	waiting := e.waiting
	e.waiting = nil
	return waiting
}

// read reads a Revision's content.
func (c *contents) read(ctx context.Context, d controlstore.Digest) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, contentTimeout)
	defer cancel()
	o, err := c.store.Content(ctx, d)
	if err != nil {
		return nil, fmt.Errorf("the content of Revision %s: %w", d, err)
	}
	if !o.Is(controlstore.KindRevision) {
		return nil, fmt.Errorf("content %s is %s, not a Revision", d, o.Kind)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sized(d, len(o.Data))
	return o.Data, nil
}

// revision asks for a Revision's content; c.mu is held.
func (c *contents) revision(d controlstore.Digest, w waker) *cell[[]byte] {
	e := ask(c, c.revisions, d, w, func(ctx context.Context) ([]byte, error) { return c.read(ctx, d) })
	c.trim(e)
	return e
}

// sized remembers a Revision's size; c.mu is held.
func (c *contents) sized(d controlstore.Digest, size int) {
	if _, ok := c.sizes[d]; !ok && len(c.sizes) >= maxSizes {
		for old := range c.sizes {
			delete(c.sizes, old)
			break
		}
	}
	c.sizes[d] = size
}

// size returns the size of a Revision's content, or errLoading while w
// waits for it, or why it could not be read.
func (c *contents) size(d controlstore.Digest, w waker) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if n, ok := c.sizes[d]; ok {
		return n, nil
	}
	e := c.revision(d, w)
	if !e.ready {
		return 0, errLoading
	}
	return len(e.val), e.err
}

// hold returns a Revision's content, which the caller releases, or
// errLoading while w waits for it, or why it could not be read.
func (c *contents) hold(d controlstore.Digest, w waker) ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.revision(d, w)
	if !e.ready {
		return nil, errLoading
	}
	if e.err != nil {
		return nil, e.err
	}
	e.refs++
	return e.val, nil
}

// release gives a held Revision's content back.
func (c *contents) release(d controlstore.Digest) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e := c.revisions[d]; e != nil && e.refs > 0 {
		e.refs--
	}
	c.trim(nil)
}

// trim forgets the least recently used content past maxIdleContent that no
// stream holds, but for the one just asked for; c.mu is held.
func (c *contents) trim(asked *cell[[]byte]) {
	idle := 0
	for _, e := range c.revisions {
		if e.ready && e.refs == 0 {
			idle += len(e.val)
		}
	}
	for idle > maxIdleContent {
		var oldest *cell[[]byte]
		var at controlstore.Digest
		for d, e := range c.revisions {
			if e.ready && e.refs == 0 && e != asked && (oldest == nil || e.used < oldest.used) {
				oldest, at = e, d
			}
		}
		if oldest == nil {
			return
		}
		idle -= len(oldest.val)
		delete(c.revisions, at)
	}
}

// change returns the change from one Revision to another; false while w
// waits for it. A change that cannot be computed, as when the replica
// lacks the base, is large: a Snapshot carries it.
func (c *contents) change(base, target controlstore.Digest, w waker) (change, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	k := pair{base: base, target: target}
	e := ask(c, c.changes, k, w, func(ctx context.Context) (change, error) { return c.compare(ctx, base, target) })
	if len(c.changes) > maxDeltas {
		var oldest *cell[change]
		var at pair
		for k, o := range c.changes {
			if o.ready && o != e && (oldest == nil || o.used < oldest.used) {
				oldest, at = o, k
			}
		}
		if oldest != nil {
			delete(c.changes, at)
		}
	}
	switch {
	case !e.ready:
		return change{}, false
	case e.err != nil:
		return change{large: true}, true
	}
	return e.val, true
}

// compare computes a change. Its ops hold copies, so they keep neither
// Revision's content.
func (c *contents) compare(ctx context.Context, base, target controlstore.Digest) (change, error) {
	from, err := c.read(ctx, base)
	if err != nil {
		return change{}, err
	}
	to, err := c.read(ctx, target)
	if err != nil {
		return change{}, err
	}
	ops, err := delta.Diff(from, to)
	if err != nil {
		return change{}, err
	}
	out := change{size: delta.Size(ops)}
	if out.size > controlstream.MaxChunkBytes {
		return change{size: out.size, large: true}, nil
	}
	out.ops = make([]*controlv1.DeltaOp, len(ops))
	for i, op := range ops {
		w := &controlv1.DeltaOp{Kind: strings.Clone(op.Kind), Name: strings.Clone(op.Name)}
		if op.Replace == nil {
			w.Change = &controlv1.DeltaOp_Delete{Delete: &emptypb.Empty{}}
		} else {
			w.Change = &controlv1.DeltaOp_Replace{Replace: bytes.Clone(op.Replace)}
		}
		out.ops[i] = w
	}
	return out, nil
}

// plan returns the index of a Rollout's plan; false while w waits for it,
// or after it could not be read.
func (c *contents) plan(d controlstore.Digest, w waker) (*fleet.PlanIndex, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := ask(c, c.plans, d, w, func(ctx context.Context) (*fleet.PlanIndex, error) {
		ctx, cancel := context.WithTimeout(ctx, contentTimeout)
		defer cancel()
		o, err := c.store.Content(ctx, d)
		if err != nil {
			return nil, fmt.Errorf("plan %s: %w", d, err)
		}
		p, err := fleet.ParsePlan(o)
		if err != nil {
			return nil, err
		}
		return p.Index(), nil
	})
	if !e.ready || e.err != nil {
		return nil, false
	}
	return e.val, true
}

// keepPlans forgets the plans live does not name.
func (c *contents) keepPlans(live map[controlstore.Digest]bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for d, e := range c.plans {
		if e.ready && !live[d] {
			delete(c.plans, d)
		}
	}
}
