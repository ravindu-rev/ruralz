// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package control

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
)

// envFake makes the test binary act as ruralz-control: it prints its
// arguments and data directory, reports each SIGHUP, and exits at its
// first SIGTERM, with the code a "term=N" argument names or 0, or at once
// with the code an "exit=N" argument names.
const envFake = "RURALZ_TEST_FAKE_CONTROL"

func TestMain(m *testing.M) {
	if os.Getenv(envFake) == "1" {
		os.Exit(fakeControl())
	}
	os.Exit(m.Run())
}

// fakeControl is the fake replica.
func fakeControl() int {
	fmt.Printf("args=%s\ndata=%s\n", strings.Join(os.Args[1:], ","), os.Getenv(EnvDataDir))
	stopped := 0
	for _, a := range os.Args[1:] {
		if n, ok := strings.CutPrefix(a, "exit="); ok {
			code, _ := strconv.Atoi(n)
			return code
		}
		if n, ok := strings.CutPrefix(a, "term="); ok {
			stopped, _ = strconv.Atoi(n)
		}
	}
	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGHUP)
	fmt.Println("ready")
	for s := range sigs {
		if s == syscall.SIGHUP {
			fmt.Println("hup")
			continue
		}
		fmt.Println("term")
		return stopped
	}
	return 1
}

// lockedBuffer is a concurrency-safe output buffer.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// fakeOptions puts a ruralz-control linked to the test binary beside a
// ruralz in a temporary directory, and captures the forwarded signals'
// channel.
func fakeOptions(t *testing.T) (Options, func() chan<- os.Signal) {
	t.Helper()
	dir := t.TempDir()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(self, filepath.Join(dir, binary)); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var ch chan<- os.Signal
	o := Options{
		Executable: func() (string, error) { return filepath.Join(dir, "ruralz"), nil },
		Notify: func(c chan<- os.Signal, _ ...os.Signal) {
			mu.Lock()
			defer mu.Unlock()
			ch = c
		},
		StopNotify: func(chan<- os.Signal) {},
	}
	return o, func() chan<- os.Signal {
		mu.Lock()
		defer mu.Unlock()
		return ch
	}
}

// waitOutput waits until out holds want.
func waitOutput(t *testing.T, out *lockedBuffer, want string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !strings.Contains(out.String(), want) {
		if time.Now().After(deadline) {
			t.Fatalf("output %q never held %q", out.String(), want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestServe launches ruralz-control with the data directory and the
// arguments after --, forwards SIGHUP and SIGTERM, and exits with the
// replica's code.
func TestServe(t *testing.T) {
	o, signals := fakeOptions(t)
	out := &lockedBuffer{}
	var errOut bytes.Buffer
	dir := t.TempDir()
	sio := command.NewIO(out, &errOut, []string{envFake + "=1", EnvDataDir + "=/elsewhere"}, time.Now, "linux")
	done := make(chan int, 1)
	go func() {
		done <- command.Execute(t.Context(), sio, "ruralz", Specs(o), []string{"control", "serve", "--data-dir", dir, "--", "a", "b"})
	}()
	waitOutput(t, out, "ready")
	if !strings.Contains(out.String(), "args=a,b\ndata="+dir+"\n") {
		t.Errorf("the replica saw %q", out.String())
	}
	signals() <- syscall.SIGHUP
	waitOutput(t, out, "hup")
	signals() <- syscall.SIGINT
	select {
	case code := <-done:
		if code != command.ExitOK || !strings.Contains(out.String(), "term") {
			t.Errorf("serve = %d, output %q, stderr %q", code, out.String(), errOut.String())
		}
	case <-time.After(30 * time.Second):
		t.Fatal("serve did not end after SIGINT")
	}
}

// TestServeStopped stops ruralz as a process manager does, with a signal
// that ends the invocation's context too (cli.Run): the exit code stays the
// replica's, so a clean stop is a success.
func TestServeStopped(t *testing.T) {
	for _, tt := range []struct {
		name string
		sig  syscall.Signal
		args []string
		want int
	}{
		{"SIGTERM and a clean stop", syscall.SIGTERM, nil, command.ExitOK},
		{"SIGINT and a clean stop", syscall.SIGINT, nil, command.ExitOK},
		{"SIGTERM and a failed stop", syscall.SIGTERM, []string{"--", "term=1"}, command.ExitNegative},
	} {
		t.Run(tt.name, func(t *testing.T) {
			o, signals := fakeOptions(t)
			out := &lockedBuffer{}
			var errOut bytes.Buffer
			// A replica built for coverage has a place for its counters, without
			// which it warns on standard error.
			env := []string{envFake + "=1", "GOCOVERDIR=" + t.TempDir()}
			sio := command.NewIO(out, &errOut, env, time.Now, "linux")
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			done := make(chan int, 1)
			go func() {
				done <- command.Execute(ctx, sio, "ruralz", Specs(o), append([]string{"control", "serve", "--data-dir", t.TempDir()}, tt.args...))
			}()
			waitOutput(t, out, "ready")
			cancel(command.Interrupted{Signal: tt.sig})
			signals() <- tt.sig
			select {
			case code := <-done:
				if code != tt.want || errOut.Len() > 0 {
					t.Errorf("serve = %d with stderr %q, want %d and none", code, errOut.String(), tt.want)
				}
			case <-time.After(30 * time.Second):
				t.Fatalf("serve did not end after %v", tt.sig)
			}
		})
	}
}

// TestServeExitCode passes the replica's exit code through, and a missing
// ruralz-control exits 2 naming where it looked.
func TestServeExitCode(t *testing.T) {
	o, _ := fakeOptions(t)
	var out, errOut bytes.Buffer
	sio := command.NewIO(&out, &errOut, []string{envFake + "=1"}, time.Now, "linux")
	if code := command.Execute(t.Context(), sio, "ruralz", Specs(o), []string{"control", "serve", "--data-dir", t.TempDir(), "--", "exit=7"}); code != 7 {
		t.Errorf("serve = %d, want the replica's 7; stderr %q", code, errOut.String())
	}
	empty := t.TempDir()
	o.Executable = func() (string, error) { return filepath.Join(empty, "ruralz"), nil }
	errOut.Reset()
	sio = command.NewIO(&out, &errOut, []string{"PATH=" + empty}, time.Now, "linux")
	if code := command.Execute(t.Context(), sio, "ruralz", Specs(o), []string{"control", "serve"}); code != command.ExitNoResult || !strings.Contains(errOut.String(), "no ruralz-control beside ruralz") {
		t.Errorf("serve without ruralz-control = %d, %q", code, errOut.String())
	}
}
