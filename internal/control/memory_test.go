// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"os"
	"runtime/debug"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/ravindu-rev/ruralz/internal/controlstore/raft"
)

// TestStartSetsTheGoMemoryLimit: a replica gives the Go runtime 90% of the memory limit
// of its cgroup, before it opens the Control Store, and logs the value. It leaves the
// runtime alone where GOMEMLIMIT is set, and where it shares its process.
func TestStartSetsTheGoMemoryLimit(t *testing.T) {
	const record = `"msg":"Go memory limit set from the cgroup"`
	for name, tc := range map[string]struct {
		limit    string
		embedded bool
		want     []int64
		log      string
	}{
		"GOMEMLIMIT unset": {want: []int64{966367641}, log: `"bytes":966367641,"cgroup_bytes":1073741824`},
		"GOMEMLIMIT set":   {limit: "2GiB"},
		"a shared process": {embedded: true},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			var set, atStore []int64
			h.tweak = func(o *Options) {
				o.Embedded = tc.embedded
				o.files = fstest.MapFS{
					"proc/self/cgroup":         {Data: []byte("0::/\n")},
					"proc/self/mountinfo":      {Data: []byte("30 24 0:26 / /sys/fs/cgroup rw,nosuid shared:4 - cgroup2 cgroup2 rw\n")},
					"sys/fs/cgroup/memory.max": {Data: []byte("1073741824\n")},
				}
				o.setMemoryLimit = func(limit int64) int64 {
					set = append(set, limit)
					return 0
				}
				configure := o.Raft
				o.Raft = func(c *raft.Config) {
					atStore = slices.Clone(set)
					configure(c)
				}
			}
			n := h.newNode("")
			n.env[EnvAdvertise], n.env["GOMEMLIMIT"] = n.advertise(), tc.limit
			n.start()
			n.stop()
			if !slices.Equal(set, tc.want) || !slices.Equal(atStore, tc.want) {
				t.Errorf("the Go memory limit was set to %v, and to %v as the Control Store opened, want %v", set, atStore, tc.want)
			}
			lines := slices.DeleteFunc(strings.Split(n.out.String(), "\n"), func(l string) bool { return !strings.Contains(l, record) })
			if len(lines) != len(tc.want) || tc.log != "" && !strings.Contains(lines[0], tc.log) {
				t.Errorf("the records of the memory limit are %q, want %d with %s", lines, len(tc.want), tc.log)
			}
		})
	}
}

// TestOptionsMemory: without a replacement a replica reads the cgroups of the process
// and sets the limit of its Go runtime; one that shares the process sets none.
func TestOptionsMemory(t *testing.T) {
	files, set := Options{}.memory()
	if files != os.DirFS("/") {
		t.Errorf("the files are %v, want the root directory", files)
	}
	// A negative limit changes nothing and returns the one that is set.
	if set == nil || set(-1) != debug.SetMemoryLimit(-1) {
		t.Error("the zero Options do not set the memory limit of the Go runtime")
	}
	if _, set := (Options{Embedded: true}).memory(); set != nil {
		t.Error("an embedded replica sets the memory limit of the Go runtime")
	}
}
