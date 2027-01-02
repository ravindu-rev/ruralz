// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package gateway

import (
	"context"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/gateway/setting"
)

// lateSignalEnv names the signal that the test binary runs as the helper process of
// TestLateSignals for.
const lateSignalEnv = "RURALZ_TEST_LATE_SIGNAL"

// TestLateSignals: a signal that comes once the Drain is over, while the Node closes what
// it opened, does nothing. The process ends with the exit code of its Drain, not by the
// signal (docs/operations/02-zero-downtime-upgrades-and-hot-reload.md "Drain timeline
// (defaults)").
func TestLateSignals(t *testing.T) {
	signals := map[string]syscall.Signal{"SIGTERM": syscall.SIGTERM, "SIGINT": syscall.SIGINT, "SIGHUP": syscall.SIGHUP}
	if sig, ok := signals[os.Getenv(lateSignalEnv)]; ok {
		closeUnder(t, sig)
		return
	}
	for name := range signals {
		t.Run(name, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestLateSignals$", "-test.count=1") //nolint:gosec // G204: the test binary itself, with fixed arguments.
			cmd.Env = append(os.Environ(), lateSignalEnv+"="+name)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Errorf("a Node that gets %s while it closes ends with %v\n%s", name, err, out)
			}
		})
	}
}

// closeUnder runs a Node with the signals of the ruralzd binary and stops it, and sends
// sig to the process as the first of the Node's closers.
func closeUnder(t *testing.T, sig syscall.Signal) {
	t.Helper()
	clk, logs := clocktest.New(epoch()), &syncBuffer{}
	p := testProcess(clk, newFixture(t, "127.0.0.1:9").env(nil))
	p.signals = osProcess().signals
	s, err := setting.Load(t.Context(), nil, p.lookupEnv)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	n, code := start(ctx, p, clk, s, p.variables(), logs, logs)
	if n == nil {
		t.Fatalf("the Node refused to start with %d\n%s", code, logs)
	}
	n.onClose("signal", func() {
		if err := syscall.Kill(os.Getpid(), sig); err != nil {
			t.Error(err)
		}
	})
	cancel()
	ended := make(chan int, 1)
	go func() { ended <- n.serve(ctx) }()
	for {
		select {
		case code := <-ended:
			if code != ExitOK {
				t.Errorf("the Node ended with %d, want %d\n%s", code, ExitOK, logs)
			}
			return
		case <-time.After(5 * time.Millisecond):
			clk.Advance(250 * time.Millisecond)
		}
	}
}
