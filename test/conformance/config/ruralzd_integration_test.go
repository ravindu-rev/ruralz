// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package config

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/convert"
	"github.com/ravindu-rev/ruralz/internal/testkit/binaries"
	"github.com/ravindu-rev/ruralz/internal/testkit/corpus"
	"github.com/ravindu-rev/ruralz/internal/testkit/proc"
)

// nodeBootTimeout bounds one boot attempt of the built ruralzd, which on
// the controllable clock never waits on a timer; it only stops a hung run.
const nodeBootTimeout = time.Minute

// nodeOutputBytes bounds what the harness keeps of ruralzd's output, far
// above what one boot attempt writes.
const nodeOutputBytes = 16 << 20

// fetchAllowLoopback keeps a Node that activates a corpus Bundle from
// fetching anything outside the test machine (RURALZ_FETCH_ALLOW).
const fetchAllowLoopback = "127.0.0.0/8,::1"

// ruralzdBinary is the built ruralzd in file mode
// (docs/engineering/03-testing-and-quality-strategy.md "Conformance
// suites"): one process per run, over an empty environment but for its
// settings, so the Bundle's ${VAR} take only their defaults, with fresh
// data and secret directories, every listener and the admin port on
// loopback, and the controllable-clock build's clock started at the
// CLI's epoch and never moved. Its outcome comes from the records of the
// process's first boot attempt (nodeOutcome), whose rejection and
// activation-warning records carry every diagnostic in its JSON form; the
// process is killed once the attempt ended. A file-mode Node reads no
// environments file and links no stand-in.
type ruralzdBinary struct {
	set binaries.Set
	// env is added to the environment of each process.
	env []string
}

func (ruralzdBinary) binary() string  { return binaryNode }
func (ruralzdBinary) inProcess() bool { return false }

func (b ruralzdBinary) validate(ctx context.Context, r run) (outcome, error) {
	switch {
	case r.standIns:
		return outcome{}, errBuiltStandIns
	case r.environments != "":
		return outcome{}, errNodeEnvironments
	}
	stdout, err := b.boot(ctx, r.bundle)
	if err != nil {
		return outcome{}, err
	}
	o, err := nodeOutcome(stdout)
	if err != nil {
		return outcome{}, fmt.Errorf("ruralzd on %s: %w", r.bundle, err)
	}
	return o, nil
}

// boot runs ruralzd on bundle and returns its standard output up to the
// record that ends its first boot attempt (bootEnded).
func (b ruralzdBinary) boot(ctx context.Context, bundle string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, nodeBootTimeout)
	defer cancel()
	dir, err := os.MkdirTemp("", "ruralz-conformance-node-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	data, secrets := filepath.Join(dir, "data"), filepath.Join(dir, "secrets")
	for _, d := range []string{data, secrets} {
		if err := os.Mkdir(d, 0o700); err != nil {
			return nil, err
		}
	}
	spec := proc.Spec{
		Name: binaryNode, Path: b.set.Ruralzd, RingBytes: nodeOutputBytes,
		Env: append([]string{
			"RURALZ_CONFIG=" + bundle,
			"RURALZ_DATA_DIR=" + data,
			"RURALZ_SECRET_ROOT=" + secrets,
			"RURALZ_LOG_LEVEL=debug",
			"RURALZ_BIND_LOOPBACK=true",
			"RURALZ_FETCH_ALLOW=" + fetchAllowLoopback,
		}, b.env...),
	}
	p, clk, err := startServer(ctx, func(s proc.Spec) (*proc.Process, error) { return proc.Start(ctx, s) }, spec, cliEpoch())
	if p == nil {
		return nil, err
	}
	defer func() {
		_ = p.Kill()
		<-p.Done()
	}()
	if err != nil {
		return nil, fmt.Errorf("ruralzd on %s: %w%s", bundle, err, outputTail(p))
	}
	if clk != nil {
		defer clk.close()
	}
	if _, err := p.WaitOutput(ctx, regexp.MustCompile(bootEnded())); err != nil {
		return nil, fmt.Errorf("ruralzd on %s: %w%s", bundle, err, outputTail(p))
	}
	stdout, _ := p.Output()
	return stdout, nil
}

// TestBuiltRuralzdRunner checks that the built ruralzd runs the corpus
// where it can start, and that its outcome comes losslessly from its
// records, as the in-process Node path's does: a fixture with more
// diagnostics than one rejection record holds; a fixture whose only
// diagnostic is a warning, which the Node's load reports however its
// activation ends; and a Bundle that the Node refuses after the digest, whose
// digest and serve-check finding the rejection carries. That one is HTTP/3 in
// FIPS 140-3 mode, which every release refuses.
func TestBuiltRuralzdRunner(t *testing.T) {
	s := mustSuite(t)
	var node runner
	for _, p := range binaryRunners(t, s) {
		if p.binary() == binaryNode {
			node = p
		}
	}
	if node == nil {
		skipUnstartable(t)
		t.Fatal("the built ruralzd is not among the runners")
	}
	for _, name := range []string{"RZ-CFG-003-alias-expansion", "RZ-CFG-043-hot-key"} {
		e := entryNamed(s, corpus.NegativeDir+"/"+name)
		if e == nil {
			t.Fatalf("the corpus holds no %s", name)
		}
		r := fixtureRun(s, e)
		o, err := node.validate(t.Context(), r)
		if err != nil {
			t.Fatal(err)
		}
		if own := s.pinned(t, s.reads(r), r, o); !bytes.Equal(own.text, e.ExpectedText) || !bytes.Equal(own.json, e.Expected) {
			t.Errorf("%s: ruralzd reports\n%s\nexpected.txt holds\n%s", name, own.text, e.ExpectedText)
		}
	}
	if e := entryNamed(s, corpus.NegativeDir+"/RZ-CFG-003-alias-expansion"); bytes.Count(e.ExpectedText, []byte("\n")) <= maxRecordFindings {
		t.Errorf("RZ-CFG-003-alias-expansion holds %d diagnostics, want more than one rejection record holds", bytes.Count(e.ExpectedText, []byte("\n")))
	}
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{corpus.BundleDir + "/" + bundleRoot: strings.ReplaceAll(http3Bundle, "VERSION", convert.Default().Newest())})
	r := run{bundle: filepath.Join(dir, corpus.BundleDir)}
	want, err := nodePath{s}.validate(t.Context(), r)
	if err != nil {
		t.Fatal(err)
	}
	if want.digest == "" || len(want.after) > 0 {
		t.Fatalf("the Node path reports digest %q after %q\n%s\nwant a Revision that this release serves", want.digest, want.after, want.text)
	}
	want.after = []string{"ruralz.yaml:17:16 error RZ-CFG-040 Upstream/orders spec.httpVersion: HTTP/3 is not served in FIPS 140-3 mode"}
	got, err := ruralzdBinary{set: builtBinaries, env: []string{"GODEBUG=fips140=on"}}.validate(t.Context(), r)
	if err != nil {
		t.Fatal(err)
	}
	if got.digest != want.digest || !bytes.Equal(got.text, want.text) || !slices.Equal(got.after, want.after) {
		t.Errorf("ruralzd reports %q after %q\n%s\nwant %q after %q\n%s", got.digest, got.after, got.text, want.digest, want.after, want.text)
	}
}

// http3Bundle has an Upstream that speaks HTTP/3.
const http3Bundle = `apiVersion: VERSION
kind: Gateway
metadata:
  name: edge
spec:
  listeners:
    - name: http
      protocol: http
      port: 8080
---
apiVersion: VERSION
kind: Upstream
metadata:
  name: orders
spec:
  protocol: http
  httpVersion: http3
  tls: {}
  endpoints:
    - address: "127.0.0.1:9443"
`

// maxRecordFindings is how many diagnostics a rejection record holds
// before the rest go to debug records (internal/gateway/reload).
const maxRecordFindings = 10

// outputTail returns the end of p's output for an error message.
func outputTail(p *proc.Process) string {
	const keep = 4 << 10
	stdout, stderr := p.Output()
	tail := func(b []byte) []byte { return b[max(0, len(b)-keep):] }
	return fmt.Sprintf("\nstdout:\n%s\nstderr:\n%s", tail(stdout), tail(stderr))
}
