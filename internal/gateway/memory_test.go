// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"bytes"
	"log/slog"
	"math"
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

// TestLimitMemory checks the memory limit that a Node gives the Go runtime: 90% of
// that of its cgroup where GOMEMLIMIT is unset, or empty, which the runtime takes for
// unset, and logged; and none of its own where GOMEMLIMIT is set, also to off, where
// the cgroup has no limit, where the system has no cgroups, or where the limit does
// not read, which it warns of.
func TestLimitMemory(t *testing.T) {
	const set = `level=INFO msg="Go memory limit set from the cgroup" bytes=966367641 cgroup_bytes=1073741824` + "\n"
	limited := cgroupFiles("1073741824")
	tests := []struct {
		name  string
		env   map[string]string
		files fstest.MapFS
		want  int64 // 0: the runtime is left alone
		log   string
	}{
		{name: "unset", files: limited, want: 966367641, log: set},
		{name: "empty", env: map[string]string{"GOMEMLIMIT": ""}, files: limited, want: 966367641, log: set},
		{name: "set", env: map[string]string{"GOMEMLIMIT": "2GiB"}, files: limited},
		{name: "off", env: map[string]string{"GOMEMLIMIT": "off"}, files: limited},
		{name: "no limit", files: cgroupFiles("max")},
		{name: "no cgroups", files: fstest.MapFS{}},
		{
			name: "unreadable", files: cgroupFiles("much"),
			log: `level=WARN msg="no Go memory limit: that of the cgroup does not read" error="cgroup: /sys/fs/cgroup/ruralzd.service/memory.max holds \"much\", not a number of bytes"` + "\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var logs bytes.Buffer
			var got int64
			n := &node{p: testProcess(nil, tt.env), log: slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{
				ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
					if a.Key == slog.TimeKey {
						return slog.Attr{}
					}
					return a
				},
			}))}
			n.p.files = tt.files
			n.p.setMemoryLimit = func(limit int64) int64 {
				got = limit
				return math.MaxInt64
			}
			n.limitMemory(t.Context())
			if got != tt.want {
				t.Errorf("the Go memory limit was set to %d, want %d", got, tt.want)
			}
			if logs.String() != tt.log {
				t.Errorf("logged:\n%swant:\n%s", logs.String(), tt.log)
			}
		})
	}
}
