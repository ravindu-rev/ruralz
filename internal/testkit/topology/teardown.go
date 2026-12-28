// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package topology

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/testkit/canary"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockup"
	"github.com/ravindu-rev/ruralz/internal/testkit/otlpsink"
	"github.com/ravindu-rev/ruralz/internal/testkit/proc"
)

// teardown ends everything the topology started (package documentation,
// Teardown); registered as several cleanups, it runs once, at the first.
func (t *Topology) teardown() { t.teardownOnce.Do(t.tearDown) }

func (t *Topology) tearDown() {
	t.mu.Lock()
	t.torn = true
	nodes, replicas, programs := slices.Clone(t.nodes), slices.Clone(t.replicas), slices.Clone(t.programs)
	places, networks, balancers := slices.Clone(t.places), slices.Clone(t.networks), slices.Clone(t.balancers)
	stores := make([]*StateStore, 0, len(t.stores))
	for _, s := range t.stores {
		stores = append(stores, s)
	}
	slices.SortFunc(stores, func(a, b *StateStore) int { return strings.Compare(a.name, b.name) })
	mocks, idps, sinks := slices.Clone(t.mocks), slices.Clone(t.idps), slices.Clone(t.sinks)
	transports := slices.Clone(t.transports)
	held := slices.Clone(t.held)
	t.mu.Unlock()
	ctx := t.ctx

	// The evidence of a failure includes each Node's /debug/snapshots,
	// which only a running Node answers.
	for _, n := range nodes {
		if p := n.Process(); p != nil && p.State() == nil {
			if resp, err := n.Admin(ctx, "/debug/snapshots"); err == nil {
				n.mu.Lock()
				n.snapshots = resp.Body
				n.mu.Unlock()
			}
		}
	}
	// The Nodes stop first: a replica that stops before them would leave
	// them reconnecting while they Drain.
	running := slices.DeleteFunc(programs, func(p *proc.Process) bool { return p.State() != nil })
	for _, n := range nodes {
		running = append(running, n.running()...)
	}
	t.drain(ctx, running)
	running = nil
	for _, r := range replicas {
		running = append(running, r.running()...)
	}
	t.drain(ctx, running)

	for _, err := range t.dumpCaptures(ctx, stores, mocks, sinks) {
		t.t.Errorf("%v", err)
	}
	findings, errs := t.scan(places)
	for _, err := range errs {
		t.t.Errorf("%v", err)
	}
	for _, f := range findings {
		t.t.Errorf("topology: secret leak: %s", f)
	}
	if t.t.Failed() {
		artifacts := os.Getenv(ArtifactDirEnv)
		if artifacts == "" {
			t.t.Logf("topology: %s is unset: no failure evidence kept", ArtifactDirEnv)
		} else if dir, err := t.writeEvidence(artifacts, places, nodes, sinks); err != nil {
			t.t.Errorf("topology: failure evidence: %v", err)
		} else {
			t.t.Logf("topology: failure evidence in %s", dir)
		}
	}

	for _, s := range stores {
		s.closeLinks()
	}
	closeAll(balancers)
	closeAll(mocks)
	closeAll(idps)
	closeAll(sinks)
	for _, tr := range transports {
		tr.CloseIdleConnections()
	}
	t.clock.close()
	t.cancel()
	t.watchers.Wait()
	// Every process has exited: nothing binds the held ports or runs on the
	// networks' hosts any more.
	closeAll(held)
	for _, n := range networks {
		n.close()
	}
	if err := os.RemoveAll(t.root); err != nil {
		t.t.Errorf("topology: %v", err)
	}
	t.letGoOfRender()
}

// dumpCaptures writes what the dependencies recorded into the capture
// store for the scan: the OTLP sinks' requests as sent, the mock
// Upstreams' request logs and the State Stores' keyspaces.
func (t *Topology) dumpCaptures(ctx context.Context, stores []*StateStore, mocks []*mockup.Server, sinks []*otlpsink.Sink) []error {
	var errs []error
	for i, s := range sinks {
		var b bytes.Buffer
		for _, r := range s.Requests() {
			b.Write(r.Raw)
			b.WriteByte('\n')
		}
		if err := t.captures.add("otlp-"+strconv.Itoa(i+1), b.Bytes()); err != nil {
			errs = append(errs, err)
		}
	}
	for i, m := range mocks {
		data, err := dumpMock(m)
		if err != nil {
			errs = append(errs, err)
		}
		if err := t.captures.add("mock-upstream-"+strconv.Itoa(i+1)+"-"+m.Name(), data); err != nil {
			errs = append(errs, err)
		}
	}
	for _, s := range stores {
		var b bytes.Buffer
		if err := s.dumpKeyspace(ctx, &b); err != nil {
			errs = append(errs, err)
		}
		if err := t.captures.add("statestore-"+s.name, b.Bytes()); err != nil {
			errs = append(errs, err)
		}
	}
	return errs
}

// place is where a process of the topology leaves files, which the teardown
// scans and a failed test keeps.
type place struct {
	name            string
	logDir, dataDir string // "" for none
}

// Keep has the teardown scan the logs in logDir and the data directory
// dataDir of the process name, one that Start started, and keep them as
// evidence of a failed test. Either may be empty.
func (t *Topology) Keep(name, logDir, dataDir string) error {
	return t.keep(place{name: fileName(name), logDir: logDir, dataDir: dataDir})
}

func (t *Topology) keep(p place) error {
	if !t.track(func() { t.places = append(t.places, p) }) {
		return errTorn
	}
	return nil
}

// scan looks for every canary and secret in the capture store and in each
// place's logs and data directory. A finding's Source is its file's slash
// path below the topology's directory, such as "node-1/logs/node-1.out" or
// "captures/capture-cli".
func (t *Topology) scan(places []place) ([]canary.Finding, []error) {
	roots := []string{t.captures.dir}
	for _, p := range places {
		roots = append(roots, p.logDir, p.dataDir)
	}
	var findings []canary.Finding
	var errs []error
	all := t.canaries.list()
	for _, root := range roots {
		if root == "" {
			continue
		}
		f, err := canary.ScanDir(root, all)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, fmt.Errorf("topology: leak scan of %s: %w", root, err))
		}
		rel, rerr := filepath.Rel(t.root, root)
		for _, x := range f {
			if designated(x) {
				continue
			}
			if rerr == nil {
				x.Source = filepath.ToSlash(filepath.Join(rel, x.Source))
			}
			findings = append(findings, x)
		}
	}
	return findings, errs
}

// designated reports whether f is a secret where it belongs: the bootstrap
// credential in the file of the data directory that the first serve writes
// it to.
func designated(f canary.Finding) bool {
	return f.Name == bootstrapSecret && f.Source == bootstrapFile
}

// maxKeptData bounds the bytes of one data directory that the evidence of a
// failed test keeps.
const maxKeptData = 64 << 20

// writeEvidence copies a failed test's evidence into a directory named
// after the test under dir and returns it: what the test and the commands
// captured, each process's logs, a listing of each RURALZ_DATA_DIR and up to
// maxKeptData of its files, each Node's /debug/snapshots and the OTLP records.
func (t *Topology) writeEvidence(dir string, places []place, nodes []*Node, sinks []*otlpsink.Sink) (string, error) {
	base := filepath.Join(dir, fileName(t.t.Name()))
	if err := os.MkdirAll(base, 0o750); err != nil { //nolint:gosec // G703: the artifact directory the test run names
		return "", err
	}
	errs := []error{copyDir(t.captures.dir, filepath.Join(base, "captures"))}
	for _, p := range places {
		pd := filepath.Join(base, p.name)
		if p.logDir != "" {
			errs = append(errs, copyDir(p.logDir, filepath.Join(pd, "logs")))
		}
		if p.dataDir != "" {
			listing, err := listDir(p.dataDir)
			errs = append(errs, err, writeEvidenceFile(filepath.Join(pd, "data-dir.txt"), listing), copyData(p.dataDir, filepath.Join(pd, "data")))
		}
	}
	for _, n := range nodes {
		n.mu.Lock()
		snap := n.snapshots
		n.mu.Unlock()
		if snap != nil {
			errs = append(errs, writeEvidenceFile(filepath.Join(base, n.name, "debug-snapshots.json"), snap))
		}
	}
	for i, s := range sinks {
		sd := filepath.Join(base, "otlp-"+strconv.Itoa(i+1))
		var summary bytes.Buffer
		for _, r := range s.Requests() {
			name := fmt.Sprintf("%06d-%s.pb", r.Seq, r.Signal)
			errs = append(errs, writeEvidenceFile(filepath.Join(sd, name), r.Raw))
			fmt.Fprintf(&summary, "%d %s from %s at %s, %d bytes\n", r.Seq, r.Signal, r.Peer, r.Received.Format("15:04:05.000000"), len(r.Raw))
		}
		for _, id := range s.TraceIDs() {
			fmt.Fprintf(&summary, "\ntrace %s\n%s", id, s.FormatTree(id))
		}
		for _, l := range s.Logs() {
			fmt.Fprintf(&summary, "log %s\n", l.Body())
		}
		for _, name := range s.MetricNames() {
			fmt.Fprintf(&summary, "metric %s\n", name)
		}
		errs = append(errs, writeEvidenceFile(filepath.Join(sd, "summary.txt"), summary.Bytes()))
	}
	return base, errors.Join(errs...)
}

// copyDir copies the regular files of src into dst.
func copyDir(src, dst string) error {
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !e.Type().IsRegular() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(src, e.Name())) //nolint:gosec // G304: a log file the harness wrote
		if err != nil {
			return err
		}
		if err := writeEvidenceFile(filepath.Join(dst, e.Name()), data); err != nil {
			return err
		}
	}
	return nil
}

// copyData copies the regular files below src into dst, smaller ones first,
// until maxKeptData: the listing beside them shows what is missing.
func copyData(src, dst string) error {
	type file struct {
		path string
		size int64
	}
	var files []file
	err := filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		files = append(files, file{path, info.Size()})
		return nil
	})
	if err != nil {
		return err
	}
	slices.SortStableFunc(files, func(a, b file) int { return cmp.Compare(a.size, b.size) })
	left := int64(maxKeptData)
	for _, f := range files {
		if left -= f.size; left < 0 {
			break
		}
		data, err := os.ReadFile(f.path)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, f.path)
		if err != nil {
			return err
		}
		if err := writeEvidenceFile(filepath.Join(dst, rel), data); err != nil {
			return err
		}
	}
	return nil
}

// listDir lists every entry under root: mode, size and slash path.
func listDir(root string) ([]byte, error) {
	var b bytes.Buffer
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			fmt.Fprintf(&b, "error %s: %v\n", path, err)
			return nil
		}
		info, err := d.Info()
		if err != nil {
			fmt.Fprintf(&b, "error %s: %v\n", path, err)
			return nil
		}
		rel, _ := filepath.Rel(root, path)
		fmt.Fprintf(&b, "%v %d %s\n", info.Mode(), info.Size(), filepath.ToSlash(rel))
		return nil
	})
	return b.Bytes(), err
}

// writeEvidenceFile writes one evidence file, creating its directory.
func writeEvidenceFile(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil { //nolint:gosec // G703: a path under the artifact directory the test run names
		return err
	}
	return os.WriteFile(path, data, 0o600) //nolint:gosec // G703: a path under the artifact directory; the data are the harness's own captures
}
