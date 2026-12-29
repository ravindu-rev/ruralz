// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"log/slog"
	"testing"
	"testing/fstest"
)

// cgroupFiles returns the files of a process whose cgroup, of version 2, holds limit
// in memory.max.
func cgroupFiles(limit string) fstest.MapFS {
	return fstest.MapFS{
		"proc/self/cgroup":                         {Data: []byte("0::/ruralzd.service\n")},
		"proc/self/mountinfo":                      {Data: []byte("30 24 0:26 / /sys/fs/cgroup rw,nosuid shared:4 - cgroup2 cgroup2 rw\n")},
		"sys/fs/cgroup/ruralzd.service/memory.max": {Data: []byte(limit + "\n")},
	}
}

// TestLimitMemory: a Node gives the Go runtime the share of its own cgroups' limit,
// unless its environment sets GOMEMLIMIT.
func TestLimitMemory(t *testing.T) {
	for name, tt := range map[string]struct {
		env  map[string]string
		want int64 // 0: the runtime is left alone
	}{
		"unset": {want: 966367641},
		"set":   {env: map[string]string{"GOMEMLIMIT": "2GiB"}},
	} {
		t.Run(name, func(t *testing.T) {
			var got int64
			n := &node{p: testProcess(nil, tt.env), log: slog.New(slog.DiscardHandler)}
			n.p.files = cgroupFiles("1073741824")
			n.p.setMemoryLimit = func(limit int64) int64 {
				got = limit
				return 0
			}
			n.limitMemory(t.Context())
			if got != tt.want {
				t.Errorf("the Go memory limit was set to %d, want %d", got, tt.want)
			}
		})
	}
}
