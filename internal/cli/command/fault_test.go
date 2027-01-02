// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package command_test

import (
	"context"
	"strings"
	"syscall"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
)

// TestExecuteFault: a command that panics, on its own goroutine or on one that it
// waits for, ends with the message of an internal error and the stack of the place on
// standard error, and with the exit code of no result. What it deferred runs before.
func TestExecuteFault(t *testing.T) {
	own := func(context.Context) { goroutinetest.Panic() }
	for _, tc := range []struct {
		name string
		args []string
		path string
		run  func(ctx context.Context)
		// flags has the flags of the command panic, before it runs.
		flags bool
		// interrupted has a signal end the invocation first.
		interrupted bool
	}{
		{name: "on the command's own goroutine", args: []string{"version"}, path: "ruralz version", run: own},
		{name: "on a goroutine of a group", args: []string{"bundle", "validate", "."}, path: "ruralz bundle validate", run: func(ctx context.Context) {
			g, ctx := goroutine.NewGroup(ctx)
			defer g.Wait()
			g.Go(func() { <-ctx.Done() })
			g.Go(goroutinetest.Panic)
		}},
		{name: "with JSON output", args: []string{"version", "--output", "json"}, path: "ruralz version", run: own},
		{name: "after a signal", args: []string{"version"}, path: "ruralz version", run: own, interrupted: true},
		{name: "before the command runs", args: []string{"version"}, path: "ruralz version", flags: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cleaned := false
			newCommand := newFixture(func(f *command.Flags, v *values) {
				if tc.flags {
					goroutinetest.Panic()
				}
				f.Output(v.str("output"), "text", "text", "json")
			}, func(ctx context.Context, _ command.IO, _ []string, _ *values) error {
				defer func() { cleaned = true }()
				tc.run(ctx)
				return nil
			})
			specs := []command.Spec{
				{Path: []string{"bundle"}, Summary: "Bundles"},
				{Path: []string{"bundle", "validate"}, Summary: "Validate", Args: []command.Arg{dirArg()}, New: newCommand},
				{Path: []string{"version"}, Summary: "Version", New: newCommand},
			}
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			if tc.interrupted {
				cancel(command.Interrupted{Signal: syscall.SIGTERM})
			}
			code, stdout, stderr := executeCtx(ctx, specs, "linux", tc.args...)
			if code != command.ExitNoResult || stdout != "" {
				t.Errorf("exit code %d with %q on stdout, want %d and nothing", code, stdout, command.ExitNoResult)
			}
			first, stack, _ := strings.Cut(stderr, "\n")
			if want := tc.path + ": internal error: " + goroutinetest.Value; first != want || !strings.Contains(stack, goroutinetest.Place) {
				t.Errorf("stderr is\n%s\nwant %q and the stack of the panic", stderr, want)
			}
			if cleaned == tc.flags {
				t.Errorf("what the command deferred ran: %t, want %t", cleaned, !tc.flags)
			}
		})
	}
}

// TestInternalErrorText: the value of a panic is one line, which cannot drive the
// terminal, and the stack follows it.
func TestInternalErrorText(t *testing.T) {
	var stderr strings.Builder
	sio := command.NewIO(&strings.Builder{}, &stderr, nil, fixedNow, "linux")
	code := command.InternalError(sio, "ruralz dev run", goroutine.Fault{Value: "two\nlines\x1b[2J", Stack: []byte("the stack\n")})
	if want := "ruralz dev run: internal error: two; lines\ufffd[2J\nthe stack\n"; code != command.ExitNoResult || stderr.String() != want {
		t.Errorf("InternalError = %d, stderr %q; want %d, %q", code, stderr.String(), command.ExitNoResult, want)
	}
}
