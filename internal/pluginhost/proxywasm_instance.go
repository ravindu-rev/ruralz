// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package pluginhost

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tetratelabs/wazero/api"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/pluginhost/proxywasm"
)

// rootContext is the number of the root context of every instance, which stands for
// the Plugin with the config of its Policy. The contexts of requests have the numbers
// behind it.
const rootContext = 1

// pwInstance is what an instance of a filter has beside what every instance has
// (docs/architecture/05-wasm-plugin-system.md "proxy-wasm adapter", Instances and
// requests). One call runs on it at a time, which the pool grants: that is the run
// token of the instance. Whoever has it may use every field of the first group.
type pwInstance struct {
	inst    *instance
	version proxywasm.Version
	// callbacks are the exports that the host calls, by name.
	callbacks map[string]api.Function
	// allocator gives the host memory of the filter, and allocating is set while it
	// runs.
	allocator  api.Function
	allocating bool
	// contexts are the contexts of requests that the filter knows, by number, and
	// last is the newest number.
	contexts map[uint32]*pwContext
	last     uint32
	// paused is set when a request has begun to wait for the filter to go on.
	paused bool

	// period is the time from the end of one proxy_on_tick to the next one, 0
	// without a timer. retimed tells the goroutine that makes them of another one.
	period  atomic.Int64
	retimed chan struct{}
	// ticking is set once a goroutine makes the ticks.
	ticking atomic.Bool

	// lost closes when the instance has left the pool, with lostCode and lostErr for
	// the requests that still have a context here.
	lost     chan struct{}
	lostCode string
	lostErr  error

	// The mutex of the pool guards the rest, which pwPool uses.

	// number tells the instances of a pool apart, the oldest first.
	number int
	// running is set while a call has the run token, and own with it while that is a
	// call for which no request waits.
	running, own bool
	// gone is set when the instance has left the pool.
	gone bool
	// draining is set when the instance takes no new request, and overdue when those
	// it has took too long to end; drain is the timer until then.
	draining, overdue bool
	drain             clock.Timer
	// pinned counts the contexts of requests, and ended are those among them whose
	// request is over and that the filter still has to forget.
	pinned int
	ended  []*pwContext
	// waits are the calls that wait for this instance, the longest waiting first.
	waits list.List
	// turn is its place in pwPool.turn, nil outside, and place that in pwPool.open,
	// -1 outside.
	turn  *list.Element
	place int
}

// newPWInstance returns what inst has as an instance of a filter, before its start.
func newPWInstance(inst *instance, v proxywasm.Version) *pwInstance {
	return &pwInstance{
		inst: inst, version: v, callbacks: map[string]api.Function{}, contexts: map[uint32]*pwContext{}, last: rootContext,
		retimed: make(chan struct{}, 1), lost: make(chan struct{}), place: -1,
	}
}

// pwContext is the context of one request, or of one attempt of an upstream leg, in
// the instance to which it is pinned from its first Phase on.
type pwContext struct {
	pi *pwInstance
	// id is its number in the filter, 0 before the filter knows it.
	id uint32
	b  *binding
	// probe marks a request that the half-open fault breaker let through.
	probe bool

	// Whoever has the run token of pi uses the following.

	// props are the properties that the filter has set, which take propBytes.
	props     map[string][]byte
	propBytes int
	// done tells that proxy_on_done has run. deferred is set when it returned false,
	// until the filter calls proxy_done.
	done, deferred bool

	// The rest belongs to the call for this context, and while its request waits to a
	// call that acts on it under mu, which has lent it x in Phase ph.
	mu      sync.Mutex
	waiting bool
	x       filter.Exchange
	ph      phase.Phase
	// resumed is set when the filter has ended the pause, and abandoned when nothing
	// can any more.
	resumed, abandoned bool
	// sent is the answer that the filter has given, whose body holds held bytes of
	// the buffer budget.
	sent *filter.Response
	held int64
	// wake tells the waiting request that one of these is set.
	wake chan struct{}
}

// awake wakes the request of pc, when it waits.
func (pc *pwContext) awake() {
	if !pc.waiting {
		return
	}
	select {
	case pc.wake <- struct{}{}:
	default:
	}
}

// lend begins the wait of pc for the filter: until it ends, a call of the filter for
// something else may act on x. The caller has the run token.
func (pc *pwContext) lend(x filter.Exchange, ph phase.Phase) {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	select {
	case <-pc.wake: // Of an earlier wait that ended in another way.
	default:
	}
	pc.waiting, pc.abandoned, pc.x, pc.ph = true, false, x, ph
	pc.pi.paused = true
}

// answer takes the answer of the filter out of pc.
func (pc *pwContext) answer() (r *filter.Response, held int64) {
	r, held = pc.sent, pc.held
	pc.sent, pc.held = nil, 0
	return r, held
}

// run calls the callback name of the filter in c and returns its result; known is false
// for one that the filter does not export, which is not called. A callback begins on the
// context that it is for, whatever context the one before has made the effective one.
func (pi *pwInstance) run(ctx context.Context, c *call, name string, args ...uint64) (result int32, known bool, err error) {
	fn := pi.callbacks[name]
	if fn == nil {
		return 0, false, nil
	}
	c.act(ctx, c.pw.own)
	res, err := fn.Call(ctx, args...)
	if err != nil {
		return 0, true, err
	}
	if len(res) > 0 {
		result = int32(uint32(res[0])) //nolint:gosec // G115: an i32 result is its low 32 bits.
	}
	return result, true, nil
}

// adopt makes pc known to the filter, under a number that no other context has.
func (pi *pwInstance) adopt(ctx context.Context, c *call, pc *pwContext) error {
	if pc.id != 0 {
		return nil
	}
	for pc.id == 0 {
		if pi.last == math.MaxUint32 {
			pi.last = rootContext
		}
		if pi.last++; pi.contexts[pi.last] == nil {
			pc.id = pi.last
		}
	}
	pi.contexts[pc.id] = pc
	_, _, err := pi.run(ctx, c, exportContextCreate, uint64(pc.id), rootContext)
	return err
}

// callback runs the callback of Phase ph for pc and returns its action. size are the
// bytes of the body, and last tells a headers callback that no body follows.
func (pi *pwInstance) callback(ctx context.Context, c *call, pc *pwContext, ph phase.Phase, size int, last bool) (action int32, err error) {
	name, id := filterCallback(ph), uint64(pc.id)
	switch name {
	case exportLog:
		// Nothing follows onLog, so the filter forgets the request in the same call.
		if err = pi.finish(ctx, c, pc); err != nil {
			return 0, err
		}
		if _, _, err = pi.run(ctx, c, name, id); err != nil {
			return 0, err
		}
		return 0, pi.forget(ctx, c, pc)
	case exportRequestBody, exportResponseBody:
		// The body is there as a whole, so this is its only and its last part.
		action, _, err = pi.run(ctx, c, name, id, uint64(size), 1) //nolint:gosec // G115: a length is not negative.
		return action, err
	default:
		// The number of entries is that of its own request.
		c.act(ctx, pc)
		args := []uint64{id, uint64(c.entries(headerMap{response: name == exportResponseHeaders}))} //nolint:gosec // G115: a count is not negative.
		if pi.version != proxywasm.Version010 {
			end := uint64(0)
			if last {
				end = 1
			}
			args = append(args, end)
		}
		action, _, err = pi.run(ctx, c, name, args...)
		return action, err
	}
}

// finish runs proxy_on_done for pc, once. A filter that returns false asks for more
// time, and the host does not wait: nothing that the filter could wait for is served.
func (pi *pwInstance) finish(ctx context.Context, c *call, pc *pwContext) error {
	if pc.done {
		return nil
	}
	pc.done = true
	result, known, err := pi.run(ctx, c, exportDone, uint64(pc.id))
	pc.deferred = known && err == nil && result == 0
	return err
}

// forget ends pc in the filter: proxy_on_done, unless onLog ran it, and
// proxy_on_delete.
func (pi *pwInstance) forget(ctx context.Context, c *call, pc *pwContext) error {
	if err := pi.finish(ctx, c, pc); err != nil {
		return err
	}
	_, _, err := pi.run(ctx, c, exportDelete, uint64(pc.id))
	delete(pi.contexts, pc.id)
	return err
}

// setPeriod changes the period of the timer; the same one again does not start it
// anew.
func (pi *pwInstance) setPeriod(d time.Duration) {
	if pi.period.Swap(int64(d)) == int64(d) {
		return
	}
	select {
	case pi.retimed <- struct{}{}:
	default:
	}
}

// abandon ends the wait of every request that waits for the filter, once the filter
// has no timer any more by which it could go on with one.
func (pi *pwInstance) abandon() {
	if !pi.paused || pi.period.Load() > 0 {
		return
	}
	pi.paused = false
	for _, pc := range pi.contexts {
		pc.mu.Lock()
		if pc.waiting {
			pc.abandoned = true
			pc.awake()
		}
		pc.mu.Unlock()
	}
}

// startFilter starts the filter of a new instance
// (docs/architecture/05-wasm-plugin-system.md "proxy-wasm adapter", Start): the
// module's own start, the root context, proxy_on_vm_start with an empty
// configuration, and proxy_on_configure with that of the Policy. A filter that
// returns false refuses it, and so does one that used a Capability that the Plugin
// does not have.
func (i *instance) startFilter(ctx context.Context, c *call) error {
	err := i.pw.start(ctx, c, len(i.p.config))
	switch {
	case c.sticky != 0 && !c.timer.fired.Load():
		// An SDK may trap on an answer that it does not know: why it got the answer says
		// more than the trap.
		return errors.New(c.stickyWhy)
	case err != nil:
		return c.startError(err)
	default:
		return nil
	}
}

// start runs the start of the filter, whose configuration has size bytes.
func (pi *pwInstance) start(ctx context.Context, c *call, size int) error {
	mod := pi.inst.mod
	exports := func(name string) bool { return mod.ExportedFunction(name) != nil }
	for _, name := range filterCallbacks() {
		if exports(name) {
			pi.callbacks[name] = mod.ExportedFunction(name)
		}
	}
	pi.allocator = mod.ExportedFunction(filterAllocator(exports))
	for _, name := range filterStart(exports) {
		var args []uint64
		if name == exportMain {
			args = []uint64{0, 0}
		}
		if _, err := mod.ExportedFunction(name).Call(ctx, args...); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	if _, _, err := pi.run(ctx, c, exportContextCreate, rootContext, 0); err != nil {
		return fmt.Errorf("%s: %w", exportContextCreate, err)
	}
	for _, step := range []struct {
		name string
		size int
	}{{exportVMStart, 0}, {exportFilterConfigure, size}} {
		c.pw.starting = step.name == exportVMStart
		result, known, err := pi.run(ctx, c, step.name, rootContext, uint64(step.size)) //nolint:gosec // G115: a length is not negative.
		if err != nil {
			return fmt.Errorf("%s: %w", step.name, err)
		}
		if known && result == 0 {
			return fmt.Errorf("%s returned false", step.name)
		}
	}
	return nil
}

// end runs the last callbacks of an instance that leaves its pool in good health: those
// of the requests that are over, and then those of the root context.
func (pi *pwInstance) end(ctx context.Context, c *call, ended []*pwContext) error {
	for _, pc := range ended {
		c.serve(ctx, pc)
		if err := pi.forget(ctx, c, pc); err != nil {
			return err
		}
	}
	c.serve(ctx, nil)
	if _, _, err := pi.run(ctx, c, exportDone, rootContext); err != nil {
		return err
	}
	_, _, err := pi.run(ctx, c, exportDelete, rootContext)
	return err
}
