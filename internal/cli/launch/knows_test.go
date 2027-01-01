// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package launch

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/launch/launchtest"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
)

// newProgramSupervisor returns a Supervisor of the ruralzd at bin on clk that receives sigs.
func newProgramSupervisor(t *testing.T, bin string, clk *clocktest.Fake, sigs <-chan os.Signal) *Supervisor {
	t.Helper()
	return NewSupervisor(newTestWorkspace(t), bin, Options{Clock: clk}, sigs, func(err error) { t.Errorf("warning: %v", err) })
}

// TestStartKeepsAChildFromItsBrokers: a child whose event sources must connect to no broker has
// RURALZ_TEST_MESSAGES=true, and it is started only once the same binary has named the setting
// in its usage text. One that does not name it would ignore it, so nothing is started on the
// Bundle. The question has no RURALZ_CONFIG, so it starts no Node either way. Every other
// child starts at once and without the setting, which it does not inherit.
func TestStartKeepsAChildFromItsBrokers(t *testing.T) {
	const own = "RURALZ_TEST_MESSAGES=false"
	for _, tc := range []struct {
		name     string
		usage    []string
		more     string
		settings Settings
		asked    bool
		started  bool
		value    string
	}{
		{"one that knows the setting", []string{envConfig, envTestMessages}, "", Settings{TestMessages: true}, true, true, "true"},
		{"one that knows the setting, with secret overrides", []string{envTestMessages}, "", Settings{TestMessages: true, SecretRoot: true}, true, true, "true"},
		{"one that does not know the setting", []string{envConfig, envBindLoopback}, "", Settings{TestMessages: true}, true, false, ""},
		{"one without a usage text", nil, "", Settings{TestMessages: true}, true, false, ""},
		{"one that has the name within a line", []string{envConfig}, "  other than " + envTestMessages + "\n", Settings{TestMessages: true}, true, false, ""},
		{"one that has a longer name", []string{envTestMessages + "_NOT"}, "", Settings{TestMessages: true}, true, false, ""},
		{"a child that reads its brokers", []string{envConfig}, "", Settings{}, false, true, ""},
		{"a child that reads its brokers, with a trust policy", []string{envConfig, envTestMessages}, "", Settings{TrustPolicy: "/run/trust.json"}, false, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := launchtest.NewProgram(t, tc.usage...)
			p.Usage += tc.more
			sup := newProgramSupervisor(t, p.Path, clocktest.New(epoch()), nil)
			environ := append(p.Environ(), own, envConfig+"=/elsewhere")
			err := sup.Start(t.Context(), StartOptions{Environ: environ, Settings: tc.settings, Logs: &strings.Builder{}})
			if (err == nil) != tc.started || (sup.Child != nil) != tc.started {
				t.Fatalf("Start = %v with the child %v, want one started %v", err, sup.Child, tc.started)
			}
			if tc.started {
				<-sup.Child.Done()
				if got := sup.Child.Status(); got != "exit status 1" {
					t.Errorf("the child ended with %s, want exit status 1", got)
				}
			} else if want := p.Path + " does not know RURALZ_TEST_MESSAGES, so it would read the topics of the Bundle's event sources from their brokers; launch the ruralzd of the same release with --ruralzd PATH"; err.Error() != want || command.Code(t.Context(), err) != command.ExitNoResult {
				t.Errorf("Start = %v with exit %d, want\n%s\nwith exit 2", err, command.Code(t.Context(), err), want)
			}
			starts := p.Starts(t)
			if tc.asked {
				if len(starts) == 0 || !slices.Equal(starts[0].Args, []string{"--help"}) {
					t.Fatalf("the ruralzd was started with %v, want the question first", starts)
				}
				if v, ok := starts[0].Has(envConfig); ok {
					t.Errorf("the question has RURALZ_CONFIG=%s", v)
				}
				starts = starts[1:]
			}
			if !tc.started {
				if len(starts) != 0 {
					t.Errorf("the ruralzd was started on the Bundle: %v", starts)
				}
				return
			}
			if len(starts) != 1 || len(starts[0].Args) != 0 {
				t.Fatalf("the ruralzd was started with %v, want once on the Bundle", starts)
			}
			if v, _ := starts[0].Has(envConfig); v != sup.ws.Config() {
				t.Errorf("the child has RURALZ_CONFIG=%s, want the test render %s", v, sup.ws.Config())
			}
			if v, _ := starts[0].Has(envTestMessages); v != tc.value {
				t.Errorf("the child has RURALZ_TEST_MESSAGES=%q, want %q", v, tc.value)
			}
		})
	}
}

// TestStartOfAProgramThatDoesNotAnswer: a ruralzd that goes on writing in place of an end has
// UsageBound, and a stop request ends the question at once. Either way it is stopped, and
// nothing is started on the Bundle.
func TestStartOfAProgramThatDoesNotAnswer(t *testing.T) {
	stopped := errors.New("the command is over")
	for _, tc := range []struct {
		name string
		stop func(t *testing.T, clk *clocktest.Fake, sigs chan<- os.Signal, cancel context.CancelCauseFunc)
		code int
		want string
	}{
		{"the bound", func(t *testing.T, clk *clocktest.Fake, _ chan<- os.Signal, _ context.CancelCauseFunc) {
			wait, end := context.WithTimeout(t.Context(), time.Minute)
			defer end()
			if err := clk.BlockUntilDue(wait, clk.Now().Add(UsageBound)); err != nil {
				t.Errorf("the question has no bound of %v: %v", UsageBound, err)
			}
			clk.Advance(UsageBound)
		}, command.ExitNoResult, " --help is still running after 10s"},
		{"a signal", func(_ *testing.T, _ *clocktest.Fake, sigs chan<- os.Signal, _ context.CancelCauseFunc) {
			sigs <- os.Interrupt
		}, command.ExitInterrupted, ""},
		{"the end of the command", func(_ *testing.T, _ *clocktest.Fake, _ chan<- os.Signal, cancel context.CancelCauseFunc) {
			cancel(stopped)
		}, command.ExitNoResult, stopped.Error()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, clk, sigs := launchtest.NewProgram(t, envTestMessages), clocktest.New(epoch()), make(chan os.Signal, 1)
			p.Hangs = true
			sup := newProgramSupervisor(t, p.Path, clk, sigs)
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			ended := make(chan error, 1)
			go func() {
				ended <- sup.Start(ctx, StartOptions{Environ: p.Environ(), Settings: Settings{TestMessages: true}, Logs: &strings.Builder{}})
			}()
			tc.stop(t, clk, sigs, cancel)
			select {
			case err := <-ended:
				if err == nil || !strings.HasSuffix(err.Error(), tc.want) || command.Code(t.Context(), err) != tc.code {
					t.Errorf("Start = %v with exit %d, want %q with exit %d", err, command.Code(t.Context(), err), tc.want, tc.code)
				}
			case <-time.After(time.Minute):
				t.Fatal("the question did not end")
			}
			if sup.Child != nil {
				t.Error("there is a child")
			}
			if starts := p.Starts(t); slices.ContainsFunc(starts, func(s launchtest.Start) bool { return len(s.Args) == 0 }) {
				t.Errorf("the ruralzd was started on the Bundle: %v", starts)
			}
		})
	}
}

// TestStartOfAProgramThatLeavesAProcess: a process that a script in place of the ruralzd left
// behind, and that still holds its output, does not keep the answer.
func TestStartOfAProgramThatLeavesAProcess(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the process that is left behind is the test binary, which Windows then does not let go remove")
	}
	p, gone := launchtest.NewProgram(t, envTestMessages), filepath.Join(t.TempDir(), "gone")
	p.Leaves = gone
	sup := newProgramSupervisor(t, p.Path, clocktest.New(epoch()), nil)
	defer func() {
		if err := os.WriteFile(gone, nil, 0o600); err != nil {
			t.Error(err)
		}
	}()
	if err := sup.Start(t.Context(), StartOptions{Environ: p.Environ(), Settings: Settings{TestMessages: true}, Logs: &strings.Builder{}}); err != nil {
		t.Fatalf("Start = %v, want the child started", err)
	}
	<-sup.Child.Done()
	if starts := p.Starts(t); len(starts) != 2 {
		t.Errorf("the ruralzd was started with %v, want the question and the child", starts)
	}
}

// TestStartOfNoProgram: a file that is no program ends the command with exit 2, whether the
// launcher asks it first or not.
func TestStartOfNoProgram(t *testing.T) {
	file := filepath.Join(t.TempDir(), "ruralzd")
	if err := os.WriteFile(file, []byte("no program\n"), 0o700); err != nil { //nolint:gosec // G306: it has to look like a program.
		t.Fatal(err)
	}
	for _, messages := range []bool{true, false} {
		sup := newProgramSupervisor(t, file, clocktest.New(epoch()), nil)
		err := sup.Start(t.Context(), StartOptions{Settings: Settings{TestMessages: messages}, Logs: &strings.Builder{}})
		if err == nil || !strings.HasPrefix(err.Error(), "start "+file+": ") || command.Code(t.Context(), err) != command.ExitNoResult || sup.Child != nil {
			t.Errorf("with TestMessages %v: Start = %v with the child %v, want one that cannot start, exit 2", messages, err, sup.Child)
		}
	}
}
