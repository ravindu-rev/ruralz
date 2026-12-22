// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rollout

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"time"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/restclient"
)

// statusHelp is ruralz rollout status's help.
const statusHelp = `Prints where a Rollout stands through GET /api/v1/rollouts/{id}: the
Revision with its source, the state and why, each batch with its ACKs and
gate, and the Nodes that refused the Revision, lag, are quarantined or
did not answer. A Cluster stands for its active Rollout, or else its
latest one. It needs the viewer role.

--wait follows that Rollout, printing one line on standard error whenever
it changes, and prints it once it ended or stopped for a person. It asks
every 5 seconds, less often while nothing changes, up to every 30
seconds, and goes on through a leader change. The exit code is 0 for
complete, 1 for rolled-back or failed, 3 for paused, unless the Rollout
is returning to the previous Revision, and 2 once --timeout has passed.`

// Polling of status --wait: the first interval, which doubles up to the
// longest one while nothing changes (target).
const (
	pollFirst = 5 * time.Second
	pollMost  = 30 * time.Second
)

// defaultWait is the default --timeout of status --wait (target).
const defaultWait = 60 * time.Minute

// statusCommand is ruralz rollout status.
type statusCommand struct {
	opts    Options
	flags   *command.Flags
	api     restclient.Flags
	wait    bool
	timeout time.Duration
	output  string
}

// Flags binds the flags.
func (c *statusCommand) Flags(f *command.Flags) {
	c.flags = f
	c.api.Bind(f)
	f.Bool(&c.wait, "wait", "Follow the Rollout until it ends or is paused")
	f.Duration(&c.timeout, "timeout", defaultWait, "How long --wait follows it")
	f.Output(&c.output, outputText, outputText, outputJSON)
}

// Run prints the Rollout, after following it with --wait.
func (c *statusCommand) Run(ctx context.Context, sio command.IO, args []string) error {
	if !c.wait && c.flags.IsSet("timeout") {
		return command.Usagef("--timeout serves --wait")
	}
	client, err := c.api.Client(c.opts.api(sio))
	if err != nil {
		return err
	}
	if c.wait {
		return c.follow(ctx, sio, client, args[0])
	}
	id, err := rolloutOf(ctx, client, args[0])
	if err != nil {
		return err
	}
	var r rollout
	raw, err := get(ctx, client, rolloutsPath, id, &r)
	if err != nil {
		return err
	}
	return c.print(sio, &r, raw)
}

// rolloutOf returns the ID of the Rollout that arg means: itself, or the
// active one of the Cluster it names, or else the Cluster's latest. An
// active Rollout keeps another one from starting, so it is on the first
// page.
func rolloutOf(ctx context.Context, client *restclient.Client, arg string) (string, error) {
	if isID(arg) {
		return arg, nil
	}
	var page struct {
		Rollouts []rollout `json:"rollouts"`
	}
	if err := client.Call(ctx, http.MethodGet, rolloutsPath+"?"+url.Values{"cluster": {arg}}.Encode(), nil, &page); err != nil {
		return "", err
	}
	if len(page.Rollouts) == 0 {
		return "", command.NoResultf("Cluster %s has no Rollout that this token may read", arg)
	}
	active := slices.IndexFunc(page.Rollouts, func(r rollout) bool { return !r.ended() })
	return page.Rollouts[max(active, 0)].ID, nil
}

// print prints the Rollout as text or as it was received.
func (c *statusCommand) print(sio command.IO, r *rollout, raw json.RawMessage) error {
	if c.output == outputJSON {
		return writeJSON(sio, raw)
	}
	if err := r.write(sio.Stdout); err != nil {
		return command.NoResult(err)
	}
	return nil
}

// errWaited ends a wait whose --timeout has passed.
var errWaited = errors.New("--timeout has passed")

// follow asks for the Rollout that arg means until it ended, is paused or
// --timeout has passed, prints it and maps its state to the exit code.
func (c *statusCommand) follow(ctx context.Context, sio command.IO, client *restclient.Client, arg string) error {
	clk := c.opts.timer()
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	timeout := clk.AfterFunc(c.timeout, func() { cancel(errWaited) })
	defer timeout.Stop()

	var (
		id   string
		last rollout
		raw  json.RawMessage
		told string
	)
	tell := func(line string) {
		if line != told {
			told = line
			_, _ = fmt.Fprintln(sio.Stderr, line)
		}
	}
	for next := pollFirst; ; next = min(2*next, pollMost) {
		pause := next
		now, got, err := rollout{}, json.RawMessage(nil), error(nil)
		if id == "" {
			id, err = rolloutOf(ctx, client, arg)
		}
		if err == nil {
			got, err = get(ctx, client, rolloutsPath, id, &now)
		}
		switch {
		case err == nil:
			line := now.line()
			if line != last.line() {
				next, pause = pollFirst, pollFirst
			}
			last, raw = now, got
			tell(line)
			if last.settled() {
				if err := c.print(sio, &last, raw); err != nil {
					return err
				}
				return last.outcome()
			}
		case ctx.Err() != nil:
		case last.awaits() && status(err) == http.StatusNotFound:
			return command.NoResultf("rollout %s was rejected before it had its approvals", id)
		case !passes(err, raw != nil):
			return err
		default:
			pe, _ := errors.AsType[*restclient.ProblemError](err)
			if pe != nil {
				pause = max(pause, pe.RetryAfter)
			}
			tell(command.Printable("asking again: " + err.Error()))
		}
		if ctx.Err() == nil {
			_ = clk.Sleep(ctx, pause)
		}
		if ctx.Err() == nil {
			continue
		}
		if !errors.Is(context.Cause(ctx), errWaited) {
			return command.NoResult(ctx.Err())
		}
		if raw == nil {
			return command.NoResultf("--timeout of %s has passed without an answer", command.FormatDuration(c.timeout))
		}
		if err := c.print(sio, &last, raw); err != nil {
			return err
		}
		return command.NoResultf("--timeout of %s has passed and rollout %s is still %s", command.FormatDuration(c.timeout), id, last.State)
	}
}

// passes reports whether a failed request is worth repeating: a replica
// without a leader or under load says so itself, and one that gives no
// answer is asked again once one did answer, so a wrong --control fails at
// once.
func passes(err error, answered bool) bool {
	_, problem := errors.AsType[*restclient.ProblemError](err)
	return restclient.Temporary(err) && (answered || problem)
}

// status returns the HTTP status of a problem document, zero for another
// error.
func status(err error) int {
	if pe, ok := errors.AsType[*restclient.ProblemError](err); ok {
		return pe.Status
	}
	return 0
}

// settled reports a Rollout that waiting does not bring any further: one
// that ended, and one paused for a person, which one on its way back to the
// previous Revision is not.
func (r *rollout) settled() bool {
	return r.ended() || r.State == statePaused && !r.returning()
}

// outcome maps the state of a settled Rollout to the exit code, whose
// reason is printed already.
func (r *rollout) outcome() error {
	switch r.State {
	case stateComplete:
		return nil
	case statePaused:
		return command.Exit(command.ExitWaiting)
	default:
		return command.Negative()
	}
}
