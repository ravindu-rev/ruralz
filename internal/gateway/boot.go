// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/admin"
	"github.com/ravindu-rev/ruralz/internal/gateway/drain"
	"github.com/ravindu-rev/ruralz/internal/gateway/handover"
	"github.com/ravindu-rev/ruralz/internal/gateway/lkg"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/nodedir"
	"github.com/ravindu-rev/ruralz/internal/sdnotify"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// Where the admin port bound before the first activation came from
// (docs/architecture/03-data-plane.md "Admin endpoints").
const (
	portFromSource    = "source"
	portFromCandidate = "candidate"
	portFromLKG       = "last_known_good"
	portFromDefault   = "default"
)

// Where the watchdog's interval came from
// (docs/operations/02-zero-downtime-upgrades-and-hot-reload.md "Handover
// under systemd"): the process's environment, or a handover successor's
// holder, whose accepted message carried it.
const (
	watchdogFromEnvironment = "environment"
	watchdogFromHolder      = "holder"
)

// serve runs the Node: the Drain first, so a stop signal during the boot
// drains at once, then the boot, then the wait for the Drain's end. It
// returns the Drain's exit code once every goroutine the Node started
// has ended, or exit 1 when a step after the Drain panicked.
func (n *node) serve(ctx context.Context) (code int) {
	defer func() {
		if !n.close(ctx) {
			code = ExitRuntime
		}
	}()
	var draining goroutine.Group
	draining.Go(func() { code = n.drainer.Run(context.WithoutCancel(ctx)) })
	// The end of ctx counts as a stop signal.
	stopCtx := context.AfterFunc(ctx, n.drainer.Signal)
	defer stopCtx()
	if n.p.signals != nil {
		n.p.signals(n.drainer, n.watcher, n.loops.faulted("signals"))
	}
	n.loops.do("boot", func() { n.boot(ctx) })
	draining.Wait()
	if !n.end(ctx, "background parts", func() { n.shutdown(ctx) }) {
		return ExitRuntime
	}
	return code
}

// boot starts the background parts, binds the admin port, starts the
// activation loop and, once the first boot attempt ended, sends READY=1
// (a lock holder) or runs the handover gate (a successor). A process that
// took the lock at start starts its watchdog here, a successor only once
// it takes the lock. A boot that cannot bind its admin port fails the
// Node, exit 1; one that a stop finds before that ends there, since the
// Drain already decides the exit.
func (n *node) boot(ctx context.Context) {
	n.loops.goRun("telemetry", n.rt.Run)
	n.loops.goRun("state stores", n.stores.Run)
	n.loops.goRun("listeners", n.set.Run)
	n.loops.goRun("retirer", n.retirer.Run)
	n.loops.goRun("upstream manager", n.ups.Run)
	n.loops.goRun("mirror legs", n.mirrors.Run)
	n.loops.goRun("event sources", n.sources.Run)
	n.loops.goRun("devices", n.devices.Run)
	n.loops.goRun("secret resolver", n.res.Run)
	if n.revocations != nil {
		n.loops.goRun(n.revocations.Name(), n.revocations.Run)
	}
	for _, c := range n.filters.Components() {
		n.components.goRun(c.Name(), c.Run)
	}
	if n.control != nil {
		n.loops.goRun("control stream", n.serveControl)
		if !n.successor {
			// A successor's session starts once it took the lock, which its
			// node.id's one stream belongs to.
			n.control.session.Start()
		}
	}
	port, from := n.bootAdminPort(ctx)
	if n.stopping(ctx) {
		// Such as a stop signal while a Control-mode Node waited for its
		// first delivery.
		return
	}
	if err := n.adminSock.Bind(ctx, port); err != nil {
		if n.stopping(ctx) {
			return
		}
		n.log.ErrorContext(ctx, "admin port cannot be bound", "port", port, "from", from, catalog.KeyError, err.Error())
		n.failed(fmt.Errorf("admin port %d: %w", port, err))
		return
	}
	n.log.InfoContext(ctx, "admin port bound", "port", port, "from", from, "addresses", addrList(n.adminSock.Addrs()))
	if !n.successor {
		n.startHolder(ctx, n.interval.env.Watchdog)
	}
	n.loops.goRun("activation loop", n.loader.Run)
	if !n.successor {
		if r := n.startWatchdog(ctx, n.interval.env.Watchdog, watchdogFromEnvironment); r != nil {
			n.failed(r)
		}
	}
	n.loops.goFunc("boot", func(ctx context.Context) {
		select {
		case <-n.loader.Booted():
		case <-n.drainer.Started():
			return
		case <-ctx.Done():
			return
		}
		if n.successor {
			n.handover(ctx)
			return
		}
		n.ready(ctx)
	})
}

// stopping reports whether the Node drains, or will at once because Run's
// context ended.
func (n *node) stopping(ctx context.Context) bool {
	select {
	case <-n.drainer.Started():
		return true
	default:
		return ctx.Err() != nil
	}
}

// ready sends READY=1 with the current STATUS= once the lock holder's first
// boot attempt ended, ready or not, so a start never waits on usable
// configuration; a Drain that started first sends no READY=1.
func (n *node) ready(ctx context.Context) {
	select {
	case <-n.drainer.Started():
		return
	default:
	}
	if err := n.notifier.Ready(ctx); err != nil {
		n.log.WarnContext(ctx, "READY=1 not delivered", catalog.KeyError, err.Error())
	}
}

// bootAdminPort returns the admin port to bind before the first activation
// and where it came from: the admin.port of the Bundle the Node boots when
// its Gateway parses (the source for a lock holder, the holder's candidate
// for a handover successor, or the source when the holder has none), else
// Last-Known-Good's, else 9901.
func (n *node) bootAdminPort(ctx context.Context) (int, string) {
	switch {
	case n.successor:
		e, err := n.store.Candidate()
		if err == nil {
			if p, ok := e.AdminPort(); ok {
				return p, portFromCandidate
			}
		} else if errors.Is(err, lkg.ErrAbsent) {
			if p, ok := n.watcher.AdminPort(ctx); ok {
				return p, portFromSource
			}
		}
	default:
		if p, ok := n.watcher.AdminPort(ctx); ok {
			return p, portFromSource
		}
	}
	if e, err := n.store.LastKnownGood(); err == nil {
		if p, ok := e.AdminPort(); ok {
			return p, portFromLKG
		}
	}
	return admin.DefaultPort, portFromDefault
}

// recordAdmin writes where the admin API listens now into admin.json, while the
// process holds the data-directory lock. The admin sockets call it whenever they
// came to listen elsewhere, before the former ones close, and a handover
// successor does once it holds the lock. A record that cannot be written leaves
// none (nodedir.Lock.WriteAdmin), and the Node serves on.
func (n *node) recordAdmin(ctx context.Context) {
	n.recording.Lock()
	defer n.recording.Unlock()
	nl := n.lock.Held()
	if nl == nil {
		return
	}
	rec := nodedir.Admin{Addresses: tcpAddrs(n.adminSock.Addrs()), Since: n.clk.Now()}
	if err := nl.WriteAdmin(rec); err != nil && !errors.Is(err, nodedir.ErrReleased) {
		n.log.WarnContext(ctx, "admin.json does not say where the admin API listens", catalog.KeyError, err.Error())
	}
}

// startHolder serves the handover socket of the process holding the
// data-directory lock, so a new process on the same data directory can
// take over; its accepted message carries watchdog, the interval the
// process's watchdog runs with, 0 for none, and in Control mode the
// published Node count. A socket that cannot serve leaves the Node serving
// without in-place upgrades, logged at error.
func (n *node) startHolder(ctx context.Context, watchdog time.Duration) {
	var count func() *handover.NodeCount
	var absence func() *handover.ControlAbsence
	if n.control != nil {
		count, absence = n.handedCount, n.handedAbsence
	}
	h, err := handover.StartHolder(n.loopCtx, handover.HolderConfig{ //nolint:contextcheck // the holder serves until shutdown ends the loops' context, not this call's.
		Dir: n.dir, Lock: n.lock, Activations: n.loader, Drain: n.drainer,
		Sockets: []handover.Sockets{n.set, n.adminSock}, Admin: n.adminSrv,
		Meter:   handover.Meter{Conns: n.conns, Units: n.units, Budget: n.budget, PluginMemory: n.plugins.Reserved},
		Plugins: n.plugins, Watchdog: watchdog, NodeCount: count, ControlAbsence: absence, Clock: n.clk, Logger: n.rt.Logger(componentHandover),
	})
	if err != nil {
		n.log.ErrorContext(ctx, "handover socket not served: in-place upgrades are off", catalog.KeyError, err.Error())
		return
	}
	n.mu.Lock()
	n.holderSrv = h
	n.mu.Unlock()
	n.loops.goRun("handover socket", h.Run)
}

// handover runs a successor's handover gate once its boot ended: taking
// the lock makes it the holder, which records its admin port, starts its
// watchdog, watches the source and serves the handover socket in its turn; a
// refused or lost handover fails the Node, exit 1; a Drain that started first
// decides the exit.
func (n *node) handover(ctx context.Context) {
	rec, err := nodedir.NewHolder(n.id(), n.version)
	if err != nil {
		n.log.WarnContext(ctx, "holder.json record incomplete", catalog.KeyError, err.Error())
	}
	var count func(handover.NodeCount)
	var absence func(handover.ControlAbsence)
	if n.control != nil {
		count, absence = n.adoptCount, n.adoptAbsence
	}
	succ, err := handover.NewSuccessor(handover.SuccessorConfig{
		Dir: n.dir, Lock: n.lock, Drain: n.drainer, Start: n.p.start, Version: n.version, PID: n.p.pid,
		Active: n.loader.Active, Reload: n.loader.Reload, Bound: n.loader.Bound(),
		Pinners: []handover.Pinner{n.set, n.adminSock}, Record: rec, Notifier: n.notifier,
		Clock: n.clk, Logger: n.rt.Logger(componentHandover),
		Ceilings: handover.Ceilings{
			Conns: n.conns, Units: n.units, Budget: n.budget, PluginMemory: n.plugins,
			SetMemoryLimit: n.p.setMemoryLimit, MemoryMax: n.cgroupMemory,
		},
		NodeCount: count, ControlAbsence: absence,
	})
	if err != nil {
		n.failed(fmt.Errorf("handover: %w", err))
		return
	}
	n.mu.Lock()
	n.succ = succ
	n.mu.Unlock()
	out, err := succ.Run(ctx)
	switch out {
	case handover.OutcomeHolder:
		n.recordAdmin(ctx)
		n.loader.TookLock()
		// Run returns once MAINPID=, READY=1 and STATUS= were sent, so the
		// watchdog's first ping follows them.
		watchdog, from := successorWatchdog(n.interval.env.Watchdog, succ.HolderWatchdog())
		if r := n.startWatchdog(ctx, watchdog, from); r != nil {
			n.failed(r)
		}
		n.startHolder(ctx, watchdog)
		if err != nil {
			n.failed(err)
		}
	case handover.OutcomeRefused, handover.OutcomeLost:
		n.failed(fmt.Errorf("handover %s: %w", out, err))
	default:
		// The Drain started first and decides the exit.
	}
}

// successorWatchdog returns the interval a handover successor's watchdog
// runs with once it took the lock, and where it came from: its own when
// its environment enables one, as sd_watchdog_enabled(3) reads it, else
// the one its holder's accepted message carried, which systemd's
// ExecReload= helper leaves it to (WATCHDOG_USEC goes to the ExecStart=
// process only); 0, no watchdog, when neither gives one, as from a holder
// that runs none (docs/operations/02-zero-downtime-upgrades-and-hot-reload.md
// "Handover under systemd").
func successorWatchdog(own, holder time.Duration) (time.Duration, string) {
	if own > 0 {
		return own, watchdogFromEnvironment
	}
	return holder, watchdogFromHolder
}

// startWatchdog starts the watchdog with the interval iv, which came from
// from, when iv is set: WATCHDOG=1 as soon as the admin server, the
// retirer and the activation loop each answered its probe, then every
// half interval while each answered within the interval.
func (n *node) startWatchdog(ctx context.Context, iv time.Duration, from string) error {
	if iv <= 0 {
		return nil
	}
	wd, err := sdnotify.NewWatchdog(sdnotify.WatchdogOptions{
		Notifier: n.notifier, Interval: iv, Clock: n.clk, Logger: n.rt.Logger(componentWatchdog),
		Parts: []sdnotify.Part{
			{Name: "admin server", Probe: n.adminProbe()},
			{Name: "retirer", Probe: n.retirer.Ping},
			{Name: "activation loop", Probe: n.loader.Probe},
		},
	})
	if err != nil {
		return fmt.Errorf("watchdog: %w", err)
	}
	n.log.InfoContext(ctx, "watchdog enabled", "interval", iv.String(), "from", from)
	n.loops.goRun("watchdog", wd.Run)
	return nil
}

// shutdown stops what the Drain left running: the background loops, the
// handover socket and a successor's follower, each awaited within the
// Drain's flush bound.
func (n *node) shutdown(ctx context.Context) {
	n.stop()
	n.stopComps()
	n.mu.Lock()
	h, succ := n.holderSrv, n.succ
	n.mu.Unlock()
	if h != nil {
		_ = h.Close()
	}
	if succ != nil {
		_ = succ.Close()
	}
	wctx, cancel := n.bounded(context.WithoutCancel(ctx), drain.FlushBound)
	defer cancel()
	for name, s := range map[string]*supervisor{"background parts": n.loops, "filter components": n.components} {
		if err := s.wait(wctx); err != nil {
			n.log.WarnContext(ctx, "goroutines still running at exit", "parts", name, catalog.KeyError, err.Error())
		}
	}
}

// bounded returns a context that ends with parent or d later on the
// process clock.
func (n *node) bounded(parent context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	t := n.clk.AfterFunc(d, cancel)
	return ctx, func() {
		t.Stop()
		cancel()
	}
}

// tcpAddrs returns the addresses of TCP sockets, IPv4 ones in their own form.
func tcpAddrs(as []net.Addr) []netip.AddrPort {
	out := make([]netip.AddrPort, 0, len(as))
	for _, a := range as {
		if t, ok := a.(*net.TCPAddr); ok {
			at := t.AddrPort()
			out = append(out, netip.AddrPortFrom(at.Addr().Unmap(), at.Port()))
		}
	}
	return out
}

// addrList returns the addresses as strings, for a log record.
func addrList(as []net.Addr) []string {
	out := make([]string, len(as))
	for i, a := range as {
		out[i] = a.String()
	}
	return out
}
