// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package pluginhost

import (
	"context"
	"errors"
	"fmt"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/experimental"

	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/phase"
)

// instance is one wazero module instance of a pool, which serves one
// Phase call at a time: api.Function.Call is not goroutine-safe.
type instance struct {
	p   *pool
	mod api.Module
	// mem backs the instance's linear memory.
	mem *linearMemory
	// phases holds the Phase exports by Phase.
	phases [phase.Count]api.Function
	// calls counts the calls served, for recycling, and use is that of the Policy
	// whose call it serves, under the mutex of the pool.
	calls int
	use   *poolUse
	// pw is set for an instance of a filter of the proxy-wasm ABI.
	pw *pwInstance
}

// errConfigRejected is rz_configure returning non-zero.
var errConfigRejected = errors.New("rz_configure refused the Policy config")

// errABIVersion is rz_abi_version returning another version.
var errABIVersion = errors.New("rz_abi_version did not return 1")

// newInstance instantiates the pool's compiled code, its linear memory
// holding the pool's whole page limit, and starts the guest with the
// Policy's config, all within the instantiate limit: 100 ms, and 10 s for a
// filter of the proxy-wasm ABI. One that ctx ends fails with ctx's error.
func (p *pool) newInstance(ctx context.Context) (*instance, error) {
	limit := instantiateTimeout
	if p.pw != nil {
		limit = startTimeout
	}
	ictx, cancel := context.WithCancel(ctx)
	defer cancel()
	timer := startTimer(p.e.clk, limit, cancel)
	defer timer.stop()
	inst, started := &instance{p: p, mem: newLinearMemory(uint64(p.pages) * pageBytes)}, false
	defer func() {
		if !started && inst.mod != nil {
			inst.close(ctx)
		}
	}()
	c := &call{e: p.e, b: p.configurer(), configuring: true, reqCtx: ictx, timer: timer, inst: inst}
	start := inst.startGuest
	if p.pw != nil {
		inst.pw = newPWInstance(inst, p.pw.version)
		c.pw = &pwCall{pi: inst.pw, root: c.b}
		defer c.endLines(ctx)
		start = inst.startFilter
	}
	cctx := context.WithValue(ictx, callKey{}, c)
	mctx := experimental.WithMemoryAllocator(cctx, inst.mem.allocator())
	mod, err := p.rt.rt.InstantiateModule(mctx, p.rt.compiled, wazero.NewModuleConfig().WithName("").WithStartFunctions())
	if err != nil {
		err = c.startError(err)
	} else {
		inst.mod = mod
		err = start(cctx, c)
	}
	switch {
	case ctx.Err() != nil:
		err = ctx.Err()
	case err == nil && timer.fired.Load():
		// The runtime closes an instance whose time ends with its last call.
		err = c.startError(errOverdue)
	}
	if err != nil {
		return nil, err
	}
	started = true
	return inst, nil
}

// startInstance is newInstance for the pool manager, for whom a panic is one more way in
// which an instance does not start.
func (p *pool) startInstance(ctx context.Context) (inst *instance, err error) {
	err = goroutine.Try(func() (err error) {
		inst, err = p.newInstance(ctx)
		return err
	})
	return inst, err
}

// startGuest starts a guest of Plugin ABI v1 and configures it: a WASI
// reactor's _initialize, when the guest exports one, runs first, as its
// runtime and package initializers need; then the guest's rz_abi_version
// must return 1, and rz_configure receives the Policy's canonical config,
// rz_alloc giving the buffer and rz_free taking it back. _initialize and
// rz_configure may call only log, clock, random and crypto.
func (i *instance) startGuest(ctx context.Context, c *call) error {
	for _, ph := range i.p.phases.Phases() {
		i.phases[ph] = i.mod.ExportedFunction(phaseExport(ph))
	}
	if init := i.mod.ExportedFunction(exportInitialize); init != nil {
		if _, err := init.Call(ctx); err != nil {
			return c.startError(err)
		}
	}
	res, err := i.mod.ExportedFunction(exportABIVersion).Call(ctx)
	if err != nil {
		return c.startError(err)
	}
	if int32(uint32(res[0])) != abiVersion { //nolint:gosec // G115: an i32 result is its low 32 bits.
		return errABIVersion
	}
	if err := configure(ctx, i.mod, i.p.config); err != nil {
		return c.startError(err)
	}
	if c.sticky != 0 {
		return fmt.Errorf("%w: %s", errConfigRejected, c.stickyWhy)
	}
	return nil
}

// errInstantiateDeadline is a start of an instance past the instantiate
// limit, and errStartDeadline that of a filter of the proxy-wasm ABI.
var (
	errInstantiateDeadline = errors.New("the instance did not start and take the config within 100 ms")
	errStartDeadline       = errors.New("the filter did not start and take its configuration within 10 s")
)

// startError names a timeout of a start.
func (c *call) startError(err error) error {
	switch {
	case !c.timer.fired.Load():
		return err
	case c.pw != nil:
		return errStartDeadline
	default:
		return errInstantiateDeadline
	}
}

// configure passes config to rz_configure through a buffer from rz_alloc,
// which rz_free takes back after the call.
func configure(ctx context.Context, mod api.Module, config []byte) error {
	n := uint32(len(config)) //nolint:gosec // G115: a config is far below 4 GiB.
	res, err := mod.ExportedFunction(exportAlloc).Call(ctx, uint64(n))
	if err != nil {
		return err
	}
	ptr := uint32(res[0]) //nolint:gosec // G115: an i32 pointer is its low 32 bits.
	if n > 0 && !mod.Memory().Write(ptr, config) {
		return fmt.Errorf("%w: rz_alloc returned a buffer outside memory", errConfigRejected)
	}
	res, err = mod.ExportedFunction(exportConfigure).Call(ctx, uint64(ptr), uint64(n))
	if err != nil {
		return err
	}
	if int32(uint32(res[0])) != 0 { //nolint:gosec // G115: an i32 result is its low 32 bits.
		return errConfigRejected
	}
	if _, err := mod.ExportedFunction(exportFree).Call(ctx, uint64(ptr)); err != nil {
		return err
	}
	return nil
}

// close closes the instance's module, whether or not ctx is done.
func (i *instance) close(ctx context.Context) { _ = i.mod.Close(context.WithoutCancel(ctx)) }
