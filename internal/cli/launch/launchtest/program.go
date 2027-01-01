// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package launchtest

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Program is a ruralzd for tests of what the CLI starts, on every platform. It is the
// test binary itself, which acts as one when its environment says so (Act). It refuses an
// argument with its usage text and exit 2, as every release of ruralzd does, and without one
// it exits 1, as a ruralzd that cannot start. It keeps a record of each start.
type Program struct {
	// Usage is its usage text.
	Usage string
	// Hangs has it write that text without an end, until something stops it.
	Hangs bool
	// Leaves names a file for which a process waits that it leaves behind and that holds its
	// standard error; "" leaves none.
	Leaves string
	// Path is the binary, for --ruralzd.
	Path string

	starts, covered string
}

// Start is one start of a Program.
type Start struct {
	Args    []string `json:"args"`
	Environ []string `json:"environ"`
}

// The variables that make a test binary a Program, with the file of its records, its usage
// text and how it behaves, and the process that a Program leaves behind.
const (
	envStarts = "LAUNCHTEST_STARTS"
	envUsage  = "LAUNCHTEST_USAGE"
	envHangs  = "LAUNCHTEST_HANGS"
	envLeaves = "LAUNCHTEST_LEAVES"
	envLeft   = "LAUNCHTEST_LEFT"
)

// leftFor bounds the life of a process that a Program left behind, whose test failed.
const leftFor = time.Minute

// NewProgram returns a Program whose usage text has a line for each of settings. The tests
// of a package that uses one have a TestMain, which calls Act first.
func NewProgram(t testing.TB, settings ...string) *Program {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	usage := "usage: ruralzd\n\nIt reads these environment settings once at start:\n\n"
	for _, name := range settings {
		usage += fmt.Sprintf("  %-32s what it is for,\n%-35sin two lines\n", name, "")
	}
	return &Program{Usage: usage, Path: self, starts: filepath.Join(t.TempDir(), "starts"), covered: t.TempDir()}
}

// Environ returns what the environment of the CLI needs for the Program.
func (p *Program) Environ() []string {
	// A binary built for coverage has a place for its counters, without which it warns on
	// standard error.
	env := []string{envStarts + "=" + p.starts, envUsage + "=" + p.Usage, "GOCOVERDIR=" + p.covered}
	if p.Hangs {
		env = append(env, envHangs+"=true")
	}
	if p.Leaves != "" {
		env = append(env, envLeaves+"="+p.Leaves)
	}
	return env
}

// Starts returns the starts of the Program so far, in their order.
func (p *Program) Starts(t testing.TB) []Start {
	t.Helper()
	b, err := os.ReadFile(p.starts)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var starts []Start
	for dec := json.NewDecoder(bytes.NewReader(b)); ; {
		var s Start
		err := dec.Decode(&s)
		if errors.Is(err, io.EOF) {
			return starts
		}
		if err != nil {
			t.Fatal(err)
		}
		starts = append(starts, s)
	}
}

// Has returns the value of the variable name that s was started with, and whether it has one.
func (s Start) Has(name string) (string, bool) {
	for _, kv := range s.Environ {
		if v, ok := strings.CutPrefix(kv, name+"="); ok {
			return v, true
		}
	}
	return "", false
}

// Act acts as the Program that the environment describes, and returns its exit code; ok is
// false in a process that is none.
func Act() (code int, ok bool) {
	if file := os.Getenv(envLeft); file != "" {
		for end := time.Now().Add(leftFor); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
			if _, err := os.Stat(file); err == nil { //nolint:gosec // G703: a file of the test's own directory.
				break
			}
		}
		return 0, true
	}
	starts := os.Getenv(envStarts)
	if starts == "" {
		return 0, false
	}
	if err := record(starts, Start{Args: os.Args[1:], Environ: os.Environ()}); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)
		return 3, true
	}
	if len(os.Args) == 1 {
		return 1, true
	}
	if file := os.Getenv(envLeaves); file != "" {
		left := exec.Command(os.Args[0]) //nolint:gosec,noctx // G204: this binary again, which ends by itself.
		left.Env, left.Stderr = []string{envLeft + "=" + file, "GOCOVERDIR=" + os.Getenv("GOCOVERDIR")}, os.Stderr
		if err := left.Start(); err != nil {
			_, _ = fmt.Fprintln(os.Stderr, err)
			return 3, true
		}
	}
	for {
		_, _ = fmt.Fprintf(os.Stderr, "ruralzd: ruralzd accepts no arguments or flags (got %q)\n%s", os.Args[1], os.Getenv(envUsage))
		if os.Getenv(envHangs) == "" {
			return 2, true
		}
		time.Sleep(time.Millisecond)
	}
}

// record appends s to the file path.
func record(path string, s Start) error {
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600) //nolint:gosec // G304: a file that the test names.
	if err != nil {
		return err
	}
	_, err = f.Write(append(b, '\n'))
	return errors.Join(err, f.Close())
}
