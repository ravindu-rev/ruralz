// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package cgroup

import (
	"bytes"
	"log/slog"
	"math"
	"testing"
	"testing/fstest"
)

// TestSetGoLimit checks the memory limit that a process gives its Go runtime: 90% of
// that of its cgroup where GOMEMLIMIT is unset, or empty, which the runtime takes for
// unset, and logged; and none where GOMEMLIMIT is set, also to off, where the cgroup
// has no limit, where the system has no cgroups, where the process is not its own, or
// where the limit does not read, which it warns of.
func TestSetGoLimit(t *testing.T) {
	const set = `level=INFO msg="Go memory limit set from the cgroup" bytes=966367641 cgroup_bytes=1073741824` + "\n"
	limited := func(limit string) fstest.MapFS {
		return fstest.MapFS{
			"proc/self/cgroup":                         {Data: []byte("0::/ruralzd.service\n")},
			"proc/self/mountinfo":                      {Data: []byte(mountinfo(unified))},
			"sys/fs/cgroup/ruralzd.service/memory.max": {Data: []byte(limit + "\n")},
		}
	}
	for _, tt := range []struct {
		name  string
		env   map[string]string
		files fstest.MapFS
		// shared is a process that is not the caller's own.
		shared bool
		want   int64 // 0: the runtime is left alone
		log    string
	}{
		{name: "unset", files: limited("1073741824"), want: 966367641, log: set},
		{name: "empty", env: map[string]string{"GOMEMLIMIT": ""}, files: limited("1073741824"), want: 966367641, log: set},
		{name: "set", env: map[string]string{"GOMEMLIMIT": "2GiB"}, files: limited("1073741824")},
		{name: "off", env: map[string]string{"GOMEMLIMIT": "off"}, files: limited("1073741824")},
		{name: "no limit", files: limited("max")},
		{name: "no cgroups", files: fstest.MapFS{}},
		{name: "a process that is not its own", files: limited("1073741824"), shared: true},
		{
			name: "unreadable", files: limited("much"),
			log: `level=WARN msg="no Go memory limit: that of the cgroup does not read" error="cgroup: /sys/fs/cgroup/ruralzd.service/memory.max holds \"much\", not a number of bytes"` + "\n",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var logs bytes.Buffer
			log := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{
				ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
					if a.Key == slog.TimeKey {
						return slog.Attr{}
					}
					return a
				},
			}))
			var got int64
			setLimit := func(limit int64) int64 {
				got = limit
				return math.MaxInt64
			}
			if tt.shared {
				setLimit = nil
			}
			SetGoLimit(t.Context(), log, tt.files, func(name string) string { return tt.env[name] }, setLimit)
			if got != tt.want {
				t.Errorf("the Go memory limit was set to %d, want %d", got, tt.want)
			}
			if logs.String() != tt.log {
				t.Errorf("logged:\n%swant:\n%s", logs.String(), tt.log)
			}
		})
	}
}
