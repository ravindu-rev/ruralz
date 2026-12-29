// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package pluginhost

import (
	"math"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"

	ht "github.com/ravindu-rev/ruralz/internal/pluginhost/pluginhosttest"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// idlePlugin is a Plugin that does nothing, on a Gateway whose
// limits.maxPluginMemoryBytes is capBytes, 0 for none.
func idlePlugin(capBytes int64) pluginOpts {
	p := headersPlugin(simple(nil, nil, func(*ht.Guest) [][]byte { return [][]byte{ht.I32Const(resultContinue)} }))
	p.capBytes = capBytes
	return p
}

// TestMemLimitWarning: plugin_memlimit is raised while a Plugin is active and the
// Go runtime has no memory limit, or one below the Plugin memory cap plus the
// 1,258 MiB that the Node takes beside its Plugins.
func TestMemLimitWarning(t *testing.T) {
	const (
		mib    = 1 << 20
		beside = 1258 * mib
	)
	for _, tt := range []struct {
		name     string
		limit    int64
		capBytes int64
		want     bool
	}{
		{name: "no limit", limit: math.MaxInt64, want: true},
		{name: "a limit of nothing", limit: 0, want: true},
		{name: "one byte short", limit: DefaultNodeCap + beside - 1, want: true},
		{name: "enough", limit: DefaultNodeCap + beside},
		{name: "one byte short of a lower cap", limit: 512*mib + beside - 1, capBytes: 512 * mib, want: true},
		{name: "enough for a lower cap", limit: 512*mib + beside, capBytes: 512 * mib},
		{name: "one byte short of a higher cap", limit: 4096*mib + beside - 1, capBytes: 4096 * mib, want: true},
		{name: "enough for a higher cap", limit: 4096*mib + beside, capBytes: 4096 * mib},
		// deploy/helm/values.yaml: 4 GiB, of which the Go runtime gets 90%.
		{name: "the container of the Helm chart", limit: 4096 * mib / 10 * 9},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarnessWith(t, func(o *Options) { o.MemLimit = func() int64 { return tt.limit } })
			if h.status.raised(catalog.ReasonPluginMemlimit) {
				t.Error("plugin_memlimit is raised without a Plugin")
			}
			f := h.one(idlePlugin(tt.capBytes), buildOpts{})
			if got := h.status.raised(catalog.ReasonPluginMemlimit); got != tt.want {
				t.Errorf("with a limit of %d bytes plugin_memlimit is raised: %v, want %v", tt.limit, got, tt.want)
			}
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
			if h.status.raised(catalog.ReasonPluginMemlimit) {
				t.Error("plugin_memlimit is raised after the last Plugin is gone")
			}
		})
	}
}

// TestMemLimitDuringAHandover: a Plugin that activates while a handover holds the
// memory limit down is measured by the limit that the Node has of its own, which
// it gets back with no activation after that.
func TestMemLimitDuringAHandover(t *testing.T) {
	limit := int64(16 << 30)
	h := newHarnessWith(t, func(o *Options) { o.MemLimit = func() int64 { return limit } })
	limit = 1 << 30
	h.one(idlePlugin(0), buildOpts{})
	if h.status.raised(catalog.ReasonPluginMemlimit) {
		t.Error("plugin_memlimit is raised for the limit of a handover")
	}
}

// TestFixedMemoryMatchesDocument: what the check counts beside the Plugins is M_fix
// of the capacity planning document, the sum of the parts that its row names.
func TestFixedMemoryMatchesDocument(t *testing.T) {
	b, err := os.ReadFile("../../docs/operations/03-capacity-planning.md")
	if err != nil {
		t.Fatal(err)
	}
	row := regexp.MustCompile(`(?m)^\| K-5 \| M_fix: [^|]* \| ([0-9,+ ]+) = ([0-9,]+) MiB;`).FindSubmatch(b)
	if row == nil {
		t.Fatal("the document has no row K-5 with M_fix in MiB")
	}
	mib := func(s string) int64 {
		n, err := strconv.ParseInt(strings.ReplaceAll(strings.TrimSpace(s), ",", ""), 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	var sum int64
	for _, part := range strings.Split(string(row[1]), "+") {
		sum += mib(part)
	}
	total := mib(string(row[2]))
	if sum != total {
		t.Errorf("the parts of M_fix in K-5 are %d MiB, its total %d", sum, total)
	}
	if fixedMemory != total<<20 {
		t.Errorf("fixedMemory is %d MiB, M_fix in K-5 %d", fixedMemory>>20, total)
	}
}
