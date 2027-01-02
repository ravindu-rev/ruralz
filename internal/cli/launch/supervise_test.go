// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package launch

import (
	"context"
	"errors"
	"net/http"
	"os"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/adminapi"
	"github.com/ravindu-rev/ruralz/internal/cli/adminclient"
	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/launch/launchtest"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
)

// epoch is the time at which the clock of the CLI starts.
func epoch() time.Time { return time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC) }

// starting is a Supervisor of a ruralzd that no test launched, on a loopback of
// the test's own.
type starting struct {
	*Supervisor
	clk  *clocktest.Fake
	lo   *launchtest.Loopback
	node *launchtest.Node
	// first is the test render that it was given.
	first *Render
}

const (
	// startingVersion is the release of the CLI and of the ruralzd.
	startingVersion = "0.4.0"
	// startingPort is the admin port of the test render first.
	startingPort = 9901
)

// newStarting returns a Supervisor whose ruralzd has done nothing yet.
func newStarting(t *testing.T) *starting {
	t.Helper()
	ws := newTestWorkspace(t)
	s := &starting{clk: clocktest.New(epoch()), lo: launchtest.NewLoopback(t), first: given("first", startingPort)}
	s.node = launchtest.NewNode(t, s.lo, ws.DataDir())
	s.Supervisor = NewSupervisor(ws, "ruralzd", Options{Clock: s.clk, Version: startingVersion, Dial: s.lo.Dial}, nil, nil)
	s.Admin.follow(s.first)
	return s
}

// hold has the ruralzd hold its data directory.
func (s *starting) hold(t *testing.T) {
	t.Helper()
	launchtest.Hold(t, s.ws.DataDir(), startingVersion)
}

// up has the ruralzd hold its data directory and take its admin port; it serves
// nothing yet.
func (s *starting) up(t *testing.T) {
	t.Helper()
	s.hold(t)
	s.node.Move(startingPort)
}

// await runs AwaitReady to its end and returns how often it polled and its
// error. The clock moves only while it waits for the next poll, whose number,
// from 1, before gets first.
func (s *starting) await(ctx context.Context, t *testing.T, timeout time.Duration, before func(poll int)) (int, error) {
	t.Helper()
	done := make(chan error, 1)
	waits, end := context.WithTimeout(t.Context(), time.Minute)
	defer end()
	go func() {
		defer end()
		done <- s.AwaitReady(ctx, timeout)
	}()
	polls := 0
	for s.clk.BlockUntilDue(waits, s.clk.Now().Add(ReadyInterval)) == nil { //nolint:contextcheck // the wait is the test's, whatever ends ctx.
		polls++
		before(polls)
		s.clk.Advance(ReadyInterval)
	}
	select {
	case err := <-done:
		return polls, err
	default:
		t.Fatalf("AwaitReady neither polls nor ends after %d polls", polls)
		return 0, nil
	}
}

// rejection is what the ruralzd says of a load of digest, "" for one without,
// that it tries again when again is set.
func rejection(digest, code, message string, again bool) *adminapi.Rejection {
	rej := &adminapi.Rejection{Code: code, Message: message, At: "2026-12-01T00:00:00Z"}
	if digest != "" {
		rej.Digest = &digest
	}
	if again {
		at := "2026-12-01T00:00:01Z"
		rej.RetryAt = &at
	}
	return rej
}

// TestAwaitReadyRefused: the wait ends at the first poll that finds the Bundle
// refused for good, with exit 2 and the code and the message of the load. It
// goes on while the ruralzd tries the Bundle again, tells of another load or
// tells nothing, and names the cause of the last try once the timeout passes.
func TestAwaitReadyRefused(t *testing.T) {
	const timeout = 5 * time.Second
	const all = int(timeout / ReadyInterval)
	first, other := given("first", 0).TestDigest.String(), given("other", 0).TestDigest.String()
	const kafka = `protocol "kafka" is not served by this release (Planned (M4: Event publishing))`
	refused := rejection(first, "RZ-CFG-040", kafka, false)
	for _, tc := range []struct {
		name string
		// before happens before each poll, whose number it gets.
		before func(s *starting, poll int)
		polls  int
		// want is the error, "" for a ruralzd that became ready, and cause the
		// load that it is about, nil for a wait that the timeout ended.
		want  string
		cause *adminapi.Rejection
	}{
		{
			name: "at once", before: func(s *starting, _ int) { s.node.Reject(refused) },
			polls: 1, want: "ruralzd refused the Bundle: RZ-CFG-040 " + kafka, cause: refused,
		},
		{
			name: "before it had a digest", before: func(s *starting, _ int) { s.node.Reject(rejection("", "RZ-CFG-005", "not one of the values", false)) },
			polls: 1, want: "ruralzd refused the Bundle: RZ-CFG-005 not one of the values", cause: rejection("", "RZ-CFG-005", "not one of the values", false),
		},
		{
			name: "with a text that would drive a terminal", before: func(s *starting, _ int) { s.node.Reject(rejection(first, "RZ-CFG-019", "one\n\x1b[2Jtwo", false)) },
			polls: 1, want: "ruralzd refused the Bundle: RZ-CFG-019 one\ufffd\ufffd[2Jtwo", cause: rejection(first, "RZ-CFG-019", "one\n\x1b[2Jtwo", false),
		},
		{
			name: "after a while", before: func(s *starting, poll int) {
				if poll == 4 {
					s.node.Reject(refused)
				}
			},
			polls: 4, want: "ruralzd refused the Bundle: RZ-CFG-040 " + kafka, cause: refused,
		},
		{
			name: "at another try", before: func(s *starting, poll int) {
				s.node.Reject(rejection(first, "RZ-CFG-028", "the registry does not answer", true))
				if poll == 3 {
					s.node.Reject(refused)
				}
			},
			polls: 3, want: "ruralzd refused the Bundle: RZ-CFG-040 " + kafka, cause: refused,
		},
		{
			name: "ready at another try", before: func(s *starting, poll int) {
				s.node.Reject(rejection(first, "RZ-CFG-028", "the registry does not answer", true))
				if poll == 3 {
					s.node.Name(s.first.TestDigest.Short())
				}
			},
			polls: 3,
		},
		{
			name: "tried again all the time", before: func(s *starting, _ int) {
				s.node.Reject(rejection(first, "RZ-CFG-042", "the State Store URL is refused", true))
			},
			polls: all, want: "ruralzd is not ready after 5s: no_revision; RZ-CFG-042 the State Store URL is refused",
		},
		{
			name: "tried again, with the cause among the reasons", before: func(s *starting, _ int) {
				s.node.Lack(adminapi.ReadyReason{Reason: adminapi.ReasonNoRevision},
					adminapi.ReadyReason{Reason: adminapi.ReasonSecretsUnresolved, Code: "RZ-CFG-026", Detail: "the file is missing"})
				s.node.Reject(rejection(first, "RZ-CFG-026", "the file is missing", true))
			},
			polls: all, want: "ruralzd is not ready after 5s: no_revision; secrets_unresolved RZ-CFG-026: the file is missing",
		},
		{
			name: "another load", before: func(s *starting, _ int) { s.node.Reject(rejection(other, "RZ-CFG-040", kafka, false)) },
			polls: all, want: "ruralzd is not ready after 5s: no_revision",
		},
		{
			name: "none", before: func(*starting, int) {},
			polls: all, want: "ruralzd is not ready after 5s: no_revision",
		},
		{
			name: "told only later", before: func(s *starting, poll int) {
				s.node.Reject(refused)
				s.node.Break(poll < 5)
			},
			polls: 5, want: "ruralzd refused the Bundle: RZ-CFG-040 " + kafka, cause: refused,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newStarting(t)
			s.up(t)
			polls, err := s.await(t.Context(), t, timeout, func(poll int) { tc.before(s, poll) })
			var got *RefusedError
			switch {
			case tc.want == "":
				if err != nil {
					t.Errorf("AwaitReady = %v, want none", err)
				}
			case err == nil || err.Error() != tc.want || command.Code(t.Context(), err) != command.ExitNoResult:
				t.Errorf("AwaitReady = %v, want exit 2 with %q", err, tc.want)
			case errors.As(err, &got) != (tc.cause != nil) || got != nil && !reflect.DeepEqual(got.Rejection, *tc.cause):
				t.Errorf("AwaitReady is about %+v, want %+v", got, tc.cause)
			}
			if polls != tc.polls {
				t.Errorf("AwaitReady ended after %d polls, want %d", polls, tc.polls)
			}
		})
	}
}

// TestAwaitReadyVersionFirst: a ruralzd is asked for its last rejected load, for
// the operator token, only once its holder.json names the release of the CLI. Of
// one of another release the user learns that, and not what it refused.
func TestAwaitReadyVersionFirst(t *testing.T) {
	const held = 4
	for _, tc := range []struct {
		version, want string
		tokens        int
	}{
		{startingVersion, "ruralzd refused the Bundle: RZ-CFG-005 not one of the values", 1},
		{"0.3.0", "ruralzd is version 0.3.0, but this ruralz is 0.4.0; launch the ruralzd of the same release with --ruralzd PATH", 0},
	} {
		t.Run(tc.version, func(t *testing.T) {
			s := newStarting(t)
			s.node.Move(startingPort)
			s.node.Reject(rejection("", "RZ-CFG-005", "not one of the values", false))
			polls, err := s.await(t.Context(), t, DefaultReadyTimeout, func(poll int) {
				if poll != held {
					return
				}
				calls := s.lo.Calls()
				if len(calls) != held-1 || slices.ContainsFunc(calls, func(c launchtest.Call) bool { return c.Token || c.Path != adminclient.PathReadyz }) {
					t.Errorf("without holder.json the calls were %+v, want %d of %s without a token", calls, held-1, adminclient.PathReadyz)
				}
				launchtest.Hold(t, s.ws.DataDir(), tc.version)
			})
			if err == nil || err.Error() != tc.want || command.Code(t.Context(), err) != command.ExitNoResult || polls != held {
				t.Errorf("AwaitReady = %v after %d polls, want exit 2 with %q after %d", err, polls, tc.want, held)
			}
			calls := slices.DeleteFunc(s.lo.Calls(), func(c launchtest.Call) bool { return !c.Token })
			if len(calls) != tc.tokens {
				t.Errorf("with holder.json the calls with the token were %+v, want %d", calls, tc.tokens)
			}
		})
	}
}

// others are the answers of another process to /readyz: those of a ruralzd that is
// not ready, and of one that serves the test render first.
func others(first *Render) map[string]http.Handler {
	return map[string]http.Handler{
		"not ready": answering(http.StatusServiceUnavailable, `{"status":"not_ready","reasons":[{"reason":"no_revision"}]}`),
		"ready":     answering(http.StatusOK, `{"status":"ready","revision":"`+first.TestDigest.Short()+`"}`),
	}
}

// TestAwaitReadyPortOfAnotherProcess: another process has the admin port and
// answers as a ruralzd does. It is sent nothing, the operator token least of all,
// neither before the ruralzd has written its holder.json nor after, and is not
// taken for the ruralzd: the wait ends at the timeout and says what is missing.
func TestAwaitReadyPortOfAnotherProcess(t *testing.T) {
	const timeout = 5 * time.Second
	for name := range others(given("first", startingPort)) {
		t.Run(name, func(t *testing.T) {
			s := newStarting(t)
			s.lo.Listen(startingPort, others(s.first)[name])
			polls, err := s.await(t.Context(), t, timeout, func(poll int) {
				if poll == 5 {
					s.hold(t)
				}
			})
			calls := s.lo.Calls()
			if slices.ContainsFunc(calls, func(c launchtest.Call) bool { return c.Token }) {
				t.Errorf("another process got the operator token: %+v", calls)
			}
			if len(calls) != 0 {
				t.Errorf("another process was asked %d times", len(calls))
			}
			want := "ruralzd is not ready after 5s: " + errNotListening.Error()
			if err == nil || err.Error() != want || command.Code(t.Context(), err) != command.ExitNoResult || polls != int(timeout/ReadyInterval) {
				t.Errorf("AwaitReady = %v after %d polls, want exit 2 with %q at the timeout", err, polls, want)
			}
		})
	}
}

// TestAwaitReadyPortTakenLate: another process has the admin port first, and the
// ruralzd takes it later and refuses the Bundle: the wait ends at the first poll
// after that with the refusal, for which only the ruralzd got the operator token.
func TestAwaitReadyPortTakenLate(t *testing.T) {
	const taken = 4
	for name := range others(given("first", startingPort)) {
		t.Run(name, func(t *testing.T) {
			s := newStarting(t)
			s.lo.Listen(startingPort, others(s.first)[name])
			s.node.Reject(rejection("", "RZ-CFG-005", "not one of the values", false))
			polls, err := s.await(t.Context(), t, DefaultReadyTimeout, func(poll int) {
				switch poll {
				case taken - 1:
					s.hold(t)
				case taken:
					if calls := s.lo.Calls(); len(calls) != 0 {
						t.Errorf("another process was asked: %+v", calls)
					}
					s.node.Move(startingPort)
				}
			})
			var refused *RefusedError
			if !errors.As(err, &refused) || polls != taken {
				t.Errorf("AwaitReady = %v after %d polls, want the refusal after %d", err, polls, taken)
			}
			want := []launchtest.Call{{Port: startingPort, Path: adminclient.PathReadyz}, {Port: startingPort, Path: adminclient.PathSnapshots, Token: true}}
			if calls := s.lo.Calls(); !slices.Equal(calls, want) {
				t.Errorf("the ruralzd was asked %+v, want %+v", calls, want)
			}
		})
	}
}

// TestAwaitReadyInterrupted: a stop request that comes while the ruralzd is
// asked for its last rejected load ends the wait as one between two polls does.
func TestAwaitReadyInterrupted(t *testing.T) {
	s := newStarting(t)
	s.up(t)
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	s.lo.Listen(startingPort, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == adminclient.PathSnapshots {
			cancel(command.Interrupted{Signal: os.Interrupt})
		}
		s.node.ServeHTTP(w, r)
	}))
	// The clock can move once more, for the next poll, before the wait sees the request.
	_, err := s.await(ctx, t, DefaultReadyTimeout, func(int) {})
	calls := s.lo.Calls()
	polls := len(slices.DeleteFunc(calls, func(c launchtest.Call) bool { return c.Path != adminclient.PathReadyz }))
	if code := command.Code(ctx, err); code != command.ExitInterrupted || polls != 1 {
		t.Errorf("AwaitReady = exit %d (%v) after %d polls, want %d after 1", code, err, polls, command.ExitInterrupted)
	}
}
