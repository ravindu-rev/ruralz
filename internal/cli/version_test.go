// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/milestone"
)

// Tests of the configuration apiVersions a build serves in every command that
// renders a Bundle.

// newerBundle is a Bundle written in ruralz/v1beta1 whose Route names an
// Upstream it does not declare: only a build that serves the apiVersion gets
// to that finding.
const newerBundle = `apiVersion: ruralz/v1beta1
kind: Gateway
metadata: {name: edge}
spec: {listeners: [{name: http, protocol: http, port: 8080}]}
---
apiVersion: ruralz/v1beta1
kind: Route
metadata: {name: orders}
spec: {match: {path: {prefix: /orders}}, upstreams: [{name: shop}]}
`

// finding is a writer that keeps what a command prints and calls found at the
// first finding of a Bundle, which ruralz dev run watches on after.
type finding struct {
	mu    sync.Mutex
	buf   bytes.Buffer
	found func()
}

func (f *finding) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n, err := f.buf.Write(p)
	if bytes.Contains(f.buf.Bytes(), []byte(" error RZ-CFG-")) && bytes.HasSuffix(f.buf.Bytes(), []byte("\n")) {
		f.found()
	}
	return n, err
}

func (f *finding) String() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.buf.String()
}

// TestCommandsServeTheVersionsOfTheBuild runs every command that renders a
// Bundle on one written in ruralz/v1beta1. A release before milestone M3 exits
// refuses its documents with RZ-CFG-007 and names what it serves, and a build
// that serves the whole milestone renders them.
func TestCommandsServeTheVersionsOfTheBuild(t *testing.T) {
	dir := t.TempDir()
	bundle := filepath.Join(dir, "bundle")
	if err := os.Mkdir(bundle, 0o750); err != nil {
		t.Fatal(err)
	}
	cases := filepath.Join(dir, "cases.yaml")
	for path, content := range map[string]string{
		filepath.Join(bundle, "ruralz.yaml"): newerBundle,
		cases:                                "format: ruralz.test.v1\nname: any\ncases:\n  - {name: a, request: {method: GET, path: /}, expect: {status: 200}}\n",
	} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", t.TempDir())
	unserved := []string{
		`ruralz.yaml:1:13 error RZ-CFG-007 Gateway/edge apiVersion: apiVersion "ruralz/v1beta1" is not served by this release (served apiVersions: ruralz/v1alpha1)`,
		`ruralz.yaml:6:13 error RZ-CFG-007 Route/orders apiVersion: apiVersion "ruralz/v1beta1" is not served by this release (served apiVersions: ruralz/v1alpha1)`,
	}
	rendered := []string{`ruralz.yaml:9:61 error RZ-CFG-009 Route/orders spec.upstreams[name=shop].name: Upstream "shop" not found`}
	lines := regexp.MustCompile(`(?m)^.* error RZ-CFG-.*$`)
	for _, tc := range []struct {
		args []string
		code int
		m3   bool // the command itself is Planned (M3)
	}{
		{args: []string{"bundle", "validate", bundle}, code: ExitNegative},
		{args: []string{"bundle", "build", "--offline", bundle}, code: ExitNegative},
		{args: []string{"bundle", "render", bundle}, code: ExitNegative},
		{args: []string{"bundle", "diff", bundle, bundle}, code: ExitNoResult},
		{args: []string{"test", "run", "--bundle", bundle, "--ruralzd", exe, cases}, code: ExitNegative},
		{args: []string{"dev", "run", bundle, "--ruralzd", exe}, code: command.ExitInterrupted},
		{args: []string{"ai", "models", bundle}, code: ExitNoResult, m3: true},
		{args: []string{"ai", "calibrate", bundle}, code: ExitNoResult, m3: true},
	} {
		for _, b := range builds(t) {
			if tc.m3 && !b.serving.Serves(milestone.Item{Milestone: 3}) {
				continue
			}
			ctx, cancel := context.WithCancelCause(t.Context())
			out := &finding{found: func() { cancel(command.Interrupted{Signal: os.Interrupt}) }}
			if tc.code != command.ExitInterrupted {
				out.found = func() {}
			}
			code := command.Execute(ctx, command.NewIO(out, out, nil, epoch, "linux"), Program, registry(testOptions(), b.serving), tc.args)
			cancel(nil)
			want := rendered
			if _, ok := b.levels["ruralz/v1beta1"]; !ok {
				want = unserved
			}
			got := lines.FindAllString(out.String(), -1)
			for i := range got {
				got[i] = got[i][max(0, strings.Index(got[i], "ruralz.yaml:")):]
			}
			slices.Sort(got)
			if code != tc.code || !slices.Equal(slices.Compact(got), want) {
				t.Errorf("ruralz %s in %s = exit %d\n%s\nwant %d and\n%s", strings.Join(tc.args[:2], " "), b.name, code, out, tc.code, strings.Join(want, "\n"))
			}
		}
	}
}
