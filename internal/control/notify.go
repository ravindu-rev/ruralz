// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/sdnotify"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// notifyBound bounds the delivery of one notification, on real time as
// every socket deadline is.
const notifyBound = 5 * time.Second

// openNotifier connects the replica to the service manager that started
// it (docs/architecture/04-control-plane-and-gitops.md "Readiness on port
// 9902"). Settings it cannot use are logged and leave the replica without
// notifications, or without a watchdog; without NOTIFY_SOCKET it sends
// nothing. It returns the watchdog interval, 0 for none.
func (r *replica) openNotifier(ctx context.Context) time.Duration {
	env, err := sdnotify.ReadEnv(r.o.getenv(), os.Getpid())
	if err != nil {
		r.log.WarnContext(ctx, "watchdog settings unreadable: no watchdog", slog.String(catalog.KeyError, err.Error()))
	}
	if r.notifier, err = sdnotify.New(sdnotify.Options{Socket: env.Socket, Readiness: r.readiness}); err != nil {
		r.log.WarnContext(ctx, "service manager socket unusable: no notifications", slog.String(catalog.KeyError, err.Error()))
		r.notifier, _ = sdnotify.New(sdnotify.Options{})
	}
	if !r.notifier.Enabled() {
		return 0
	}
	return env.Watchdog
}

// notifyReady tells the service manager that the replica serves its four
// ports: READY=1 with the readiness as STATUS=, whether or not the Control
// Store loaded, so a start never waits for a quorum. STATUS= follows once
// it loaded, and WATCHDOG=1 every half interval while the admin server and
// the Control Store answer.
func (r *replica) notifyReady(ctx context.Context, watchdog time.Duration) error {
	if !r.notifier.Enabled() {
		return nil
	}
	wd, err := sdnotify.NewWatchdog(sdnotify.WatchdogOptions{
		Notifier: r.notifier, Interval: watchdog, Clock: r.clk, Logger: r.rt.Logger(componentWatchdog),
		Parts: []sdnotify.Part{
			{Name: "admin server", Probe: sdnotify.HealthzProbe(r.lns[2].Addr, r.adminTLS)},
			{Name: "Control Store", Probe: r.probeStore},
		},
	})
	if err != nil {
		return fmt.Errorf("watchdog: %w", err)
	}
	r.deliver(ctx, "READY=1", r.notifier.Ready)
	r.wg.Go(func() {
		select {
		case <-r.store.Ready():
			r.syncStatus(r.ctx)
		case <-r.ctx.Done():
		}
	})
	r.wg.Go(func() { _ = wd.Run(r.ctx) })
	return nil
}

// syncStatus sends the readiness as STATUS= when it changed.
func (r *replica) syncStatus(ctx context.Context) { r.deliver(ctx, "STATUS=", r.notifier.SyncStatus) }

// deliver sends one notification within notifyBound, also when ctx ended:
// one that fails is logged, since the replica serves without it.
func (r *replica) deliver(ctx context.Context, what string, send func(context.Context) error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), notifyBound)
	defer cancel()
	if err := send(ctx); err != nil {
		r.log.WarnContext(ctx, "service manager notification not delivered", slog.String(catalog.KeyReason, what), slog.String(catalog.KeyError, err.Error()))
	}
}

// probeStore is the Control Store's watchdog probe: one read of the
// committed state, which waits behind an entry whose application hangs. A
// replica that loads or lost its quorum answers it, so neither counts as
// hung. A read that hangs also holds a stop, as the Control Store's own
// shutdown then does, until the service manager kills the process.
func (r *replica) probeStore(context.Context) error { return r.store.View(func(controlstore.View) {}) }
