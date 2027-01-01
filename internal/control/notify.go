// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"context"
	"errors"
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

// notifyReady tells the service manager that the replica serves its
// ports: READY=1 with the readiness as STATUS=, whether or not the Control
// Store loaded, so a start never waits for a quorum or a database. STATUS=
// follows until the replica was ready, and WATCHDOG=1 every half interval while
// the admin server and the Control Store answer.
func (r *replica) notifyReady(ctx context.Context, watchdog time.Duration) error {
	if !r.notifier.Enabled() {
		return nil
	}
	wd, err := sdnotify.NewWatchdog(sdnotify.WatchdogOptions{
		Notifier: r.notifier, Interval: watchdog, Clock: r.clk, Logger: r.rt.Logger(componentWatchdog),
		Parts: []sdnotify.Part{
			{Name: "admin server", Probe: sdnotify.HealthzProbe(r.lns[PortAdmin].Addr, r.adminTLS)},
			{Name: "Control Store", Probe: r.probeStore},
		},
	})
	if err != nil {
		return fmt.Errorf("watchdog: %w", err)
	}
	r.deliver(ctx, "READY=1", r.notifier.Ready)
	r.run("readiness status", func() { r.followStart(r.ctx) })
	r.run(componentWatchdog, func() { _ = wd.Run(r.ctx) })
	return nil
}

// followStart keeps STATUS= at what the replica waits for, looking every
// ReportInterval, until the Control Store loaded, the replica serves from it and
// its ports have their certificates.
func (r *replica) followStart(ctx context.Context) {
	t := r.clk.NewTimer(controlstore.ReportInterval)
	defer t.Stop()
	waitFor := []<-chan struct{}{r.begun, r.store.Ready()}
	for _, cred := range r.creds.needed() {
		waitFor = append(waitFor, cred.issued)
	}
	for _, done := range waitFor {
		for waits := true; waits; r.syncStatus(ctx) {
			select {
			case <-done:
				waits = false
			case <-t.C():
				t.Reset(controlstore.ReportInterval)
			case <-ctx.Done():
				return
			}
		}
	}
}

// syncStatus sends the readiness as STATUS= when it changed.
func (r *replica) syncStatus(ctx context.Context) { r.deliver(ctx, "STATUS=", r.notifier.SyncStatus) }

// deliver sends one notification within notifyBound, also when ctx ended:
// one that fails is logged, since the replica serves without it.
func (r *replica) deliver(ctx context.Context, what string, send func(context.Context) error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), notifyBound)
	defer cancel()
	r.guarded("service manager", func() {
		if err := send(ctx); err != nil {
			r.log.WarnContext(ctx, "service manager notification not delivered", slog.String(catalog.KeyReason, what), slog.String(catalog.KeyError, err.Error()))
		}
	})
}

// probeStore is the Control Store's watchdog probe: one read of the
// committed state, which waits behind an entry whose application hangs. A
// replica that loads, waits for its database or lost its quorum answers it, so
// none of them counts as hung. A read that hangs also holds a stop, as the
// Control Store's own shutdown then does, until the service manager kills the
// process.
func (r *replica) probeStore(context.Context) error {
	if err := r.store.View(func(controlstore.View) {}); err != nil && !errors.Is(err, controlstore.ErrLoading) {
		return err
	}
	return nil
}
