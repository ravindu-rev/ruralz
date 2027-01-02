// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && linux

package chart

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"

	"github.com/ravindu-rev/ruralz/internal/testkit/binaries"
)

// earlier is the release before this commit, as make released leaves it.
type earlier struct {
	// chart is the directory of its Helm chart, and doc its
	// docs/operations/01-deployment-topologies.md.
	chart, doc string
	// version is its version, and next that of the minor release after it.
	version, next string
	bins          binaries.Set
}

// releasedRelays returns the release before this commit, and skips t where there is none
// at hand, or where it has no relays.
func releasedRelays(t *testing.T) earlier {
	t.Helper()
	before := os.Getenv(binaries.EnvReleasedDir)
	if before == "" {
		t.Skipf("%s names no release before this commit, which make released leaves there", binaries.EnvReleasedDir)
	}
	dir, err := filepath.Abs(before)
	if err != nil {
		t.Fatal(err)
	}
	was := earlier{chart: filepath.Join(dir, "chart"), doc: filepath.Join(dir, "topologies.md")}
	file := filepath.Join(dir, "values", relayValues+".yaml")
	if _, err := os.Stat(file); errors.Is(err, fs.ErrNotExist) { //nolint:gosec // G703: a file of make released.
		t.Skip("the chart of the release before knows no relays")
	}
	if _, errs, err := helm(t, "", arguments("template", was.chart, "", "--values", file)...); err != nil {
		if !strings.Contains(errs, notServed) {
			t.Fatalf("the chart of the release before refuses its own values: %v: %s", err, errs)
		}
		t.Skipf("the release before serves no relays: %s", errs)
	}
	if was.bins, err = binaries.FromDir(dir, regionsBuild().Commands...); err != nil {
		t.Fatal(err)
	}
	out, errs, err := output(exec.CommandContext(t.Context(), was.bins.Ruralz, "version", "--output", "json")) //nolint:gosec // G204: the ruralz of make released.
	var v struct {
		Version string `json:"version"`
	}
	if err = errors.Join(err, json.Unmarshal([]byte(out), &v)); err != nil {
		t.Fatalf("%v: %s", err, errs)
	}
	var major, minor, patch int
	if _, err := fmt.Sscanf(v.Version, "%d.%d.%d", &major, &minor, &patch); err != nil {
		t.Fatalf("the release before has the version %q: %v", v.Version, err)
	}
	was.version, was.next = v.Version, fmt.Sprintf("%d.%d.0", major, minor+1)
	return was
}

// TestUpgradeTwoRegions takes the releases of two Regions from the chart and the programs
// of the release before this commit to its own, in the order of "Operating a release" in
// docs/operations/01-deployment-topologies.md: the replicas of the home Region one at a
// time, then the relays. The Nodes stay on their version until somebody finalizes, which
// takes another day, so the programs of both releases work together: the Nodes serve all
// the while, and take each new Revision.
func TestUpgradeTwoRegions(t *testing.T) {
	o := regionsBuild()
	o.Version = releasedRelays(t).next
	inNetworks(t, variants(t)[1:], o, upgradeTwoRegions)
}

func upgradeTwoRegions(t *testing.T, v variant, bins binaries.Set) {
	was := releasedRelays(t)
	r := newRegions(t, v, bins)
	now := r.chart
	r.chart, r.doc = was.chart, was.doc
	for _, k := range []*kubelet{r.home, r.other} {
		maps.Copy(k.images, map[string][]string{
			binaries.RuralzControl + ":" + was.version: {was.bins.RuralzControl, was.bins.RuralzControlKube, was.bins.Ruralz},
			binaries.Ruralzd + ":" + was.version:       {was.bins.Ruralzd},
		})
		k.commanded = map[string]bool{was.bins.RuralzControl: was.bins.TestClock, was.bins.Ruralzd: was.bins.TestClock}
	}
	// image is the values file with the images of the release before for a part of the chart.
	image := func(part string) string {
		return values(t, map[string]any{part: map[string]any{"image": map[string]string{"tag": was.version}}})
	}
	control, nodes := image("control"), image("nodes")
	without := func(files []string) []string {
		return slices.DeleteFunc(slices.Clone(files), func(f string) bool { return f == control })
	}

	step(t, "two Regions of the release before", func(t *testing.T) {
		r.installHome(r.ownCertificate(), nodes, control)
		r.commit("1", homeCluster)
		r.addRegion(t, nil, nodes, control)
		r.serves("1", r.nodes...)
		// The relays joined after the first run, so the next one writes them down.
		r.replaceRelays(t)
	})
	ids, visitor := r.written(), visit(t, r.nodes...)
	step(t, "the replicas of the home Region first", func(t *testing.T) {
		r.chart = now
		r.homeValues = without(r.homeValues)
		r.installed = r.rolls(t, r.home, r.homeValues, r.replicas, was.next)
		var waits []string
		for _, id := range slices.Sorted(maps.Values(ids)) {
			waits = append(waits, fmt.Sprintf("relay %s reports %s, not %s", id, was.version, strings.TrimSuffix(was.next, ".0")))
		}
		equal(t, "what a finalize waits for", r.waitsFor(t), waits)
		r.commit("2", homeCluster, otherCluster)
		r.serves("2", r.nodes...)
	})
	step(t, "then the relays", func(t *testing.T) {
		r.otherValues = without(r.otherValues)
		r.region = r.rolls(t, r.other, r.otherValues, r.relays, was.next)
		if waits := r.waitsFor(t); len(waits) != 1 || !strings.HasPrefix(waits[0], "the soak ends at ") {
			t.Errorf("a finalize waits for %q, want the end of the soak alone", waits)
		}
		r.commit("3", homeCluster, otherCluster)
		r.serves("3", r.nodes...)
		visitor.leaves(t)
		r.replaceRelays(t)
		equal(t, "the relays that the Job wrote down", r.written(), ids)
		equal(t, "the relays on record", keys(r.onRecord()), slices.Sorted(maps.Values(ids)))
	})
	step(t, "a Node of the release before in a pod of this chart", func(t *testing.T) {
		set := get[*appsv1.StatefulSet](t, r.region, edgeNodes)
		r.nodes[0].kill()
		r.nodes[0] = r.other.replica(set, 0)
		ready(t, "the Node is ready again", r.nodes[:1])
		r.serves("3", r.nodes[0])
	})
}

// rolls upgrades the release in k to r.chart and values files as "Operating a release"
// has it: with control.partition at the number of the pods, which leaves each as it is,
// and then lower by one at a time, which replaces the one of that ordinal, once the
// pod before it is ready and the leader has the version of its program. It returns the
// release after the last of them.
func (r *regions) rolls(t *testing.T, k *kubelet, files []string, pods []*podRun, version string) manifest {
	t.Helper()
	var m manifest
	for i := len(pods); i >= 0; i-- {
		m = k.upgrade(r.chart, "", append(withFiles(files...), "--set", fmt.Sprintf("control.partition=%d", i))...)
		set := get[*appsv1.StatefulSet](t, m, edgeControl)
		equal(t, "the partition", *set.Spec.UpdateStrategy.RollingUpdate.Partition, int32(i)) //nolint:gosec // G115: a small number.
		if i == len(pods) {
			continue
		}
		had := r.reported()[version]
		pods[i].stop()
		pods[i] = k.replica(set, i)
		ready(t, pods[i].name+" is ready again", pods[i:i+1])
		eventually(t, pods[i].name+" reports "+version, func() bool { return r.reported()[version] == had+1 })
	}
	return m
}

// controlStore is what GET /api/v1/control-store answers of an upgrade.
type controlStore struct {
	Replicas []reporting `json:"replicas"`
	Relays   []reporting `json:"relays"`
	// Blockers is what a finalize waits for.
	Blockers []string `json:"blockers"`
}

// reporting is a replica or a relay with the version that it reported.
type reporting struct {
	BinaryVersion string `json:"binaryVersion"`
}

// reported returns how many replicas and relays reported each version, which is none
// while no replica leads.
func (r *regions) reported() map[string]int {
	var s controlStore
	out := map[string]int{}
	if _, err := r.op.do(http.MethodGet, "/api/v1/control-store", r.admin.session, nil, http.StatusOK, &s); err != nil {
		return out
	}
	for _, p := range slices.Concat(s.Replicas, s.Relays) {
		out[p.BinaryVersion]++
	}
	return out
}

// waitsFor returns what a finalize waits for.
func (r *regions) waitsFor(t *testing.T) []string {
	t.Helper()
	var s controlStore
	r.get("/api/v1/control-store", &s)
	return s.Blockers
}

// TestUpgradeOrder holds the one order of an upgrade where operators read it: in the
// notes of a release of relays, in those of the home Region's release, in the steps of
// "Operating a release", and in the order of the release document.
func TestUpgradeOrder(t *testing.T) {
	flat := func(text string) string { return strings.Join(strings.Fields(text), " ") }
	_, row, _ := strings.Cut(documented(t, topologiesDoc, "#### Operating a release"), "\n| Upgrade | ")
	row, _, _ = strings.Cut(row, "\n")
	for where, c := range map[string]struct {
		text string
		// says are phrases in the order in which the text has them.
		says []string
	}{
		"the notes of the relays": {
			flat(section(notes(t, relayValues), "UPGRADES")),
			[]string{"The replicas of the home Region go first, these relays next and the Nodes last", "until the home Region has finalized the upgrade", "waits until each relay runs the new version"},
		},
		"the notes of the home Region": {
			flat(section(notesOf(t, multiRegionChart(t, true), "defaults"), "OTHER REGIONS")),
			[]string{"Upgrade these replicas before the relays of any Region, and finalize after them."},
		},
		"Operating a release": {
			row,
			[]string{"A release of relays", "follows once every replica of the home Region runs the new version, by the same `control.partition`", "Finalize waits for its relays, and its Nodes wait for finalize, so it pins its own `nodes.image.tag` until then"},
		},
		"Upgrade order": {
			documented(t, "../engineering/04-release-versioning-and-compatibility.md", "### Upgrade order"),
			[]string{"Once every replica reports N, relays move to N one at a time, before finalize, and their Nodes stay on N-1 until after it."},
		},
	} {
		rest := c.text
		for _, phrase := range c.says {
			var found bool
			if _, rest, found = strings.Cut(rest, phrase); !found {
				t.Errorf("%s does not say %q where it belongs:\n%s", where, phrase, c.text)
				break
			}
		}
	}
}
