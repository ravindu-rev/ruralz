// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package cgroup

import (
	"io/fs"
	"math"
	"os"
	"strings"
	"testing"
	"testing/fstest"
)

// mountinfo returns the text of /proc/self/mountinfo with mounts among others.
func mountinfo(mounts ...string) string {
	return "22 1 8:1 / / rw,relatime shared:1 - ext4 /dev/sda1 rw\n" + strings.Join(mounts, "\n") + "\n" +
		"40 22 0:36 / /tmp rw,nosuid - tmpfs tmpfs rw,size=1024k\n"
}

// Mounts of cgroups as /proc/self/mountinfo has them: of version 2, whole or as a
// container sees it, and of the controllers of version 1.
const (
	unified   = "30 22 0:26 / /sys/fs/cgroup rw,nosuid,nodev,noexec,relatime shared:4 - cgroup2 cgroup2 rw,nsdelegate"
	hybrid    = "31 30 0:27 / /sys/fs/cgroup/unified rw,nosuid shared:5 master:2 - cgroup2 cgroup2 rw"
	cpuV1     = "33 30 0:29 / /sys/fs/cgroup/cpu,cpuacct rw,nosuid - cgroup cgroup rw,cpu,cpuacct"
	memoryV1  = "34 30 0:30 / /sys/fs/cgroup/memory rw,nosuid - cgroup cgroup rw,memory"
	insideV1  = "34 30 0:30 /docker/abc /sys/fs/cgroup/memory ro,nosuid - cgroup cgroup rw,memory"
	besideV1  = "34 30 0:30 /docker/ab /sys/fs/cgroup/memory ro,nosuid - cgroup cgroup rw,memory"
	noLimitV1 = "9223372036854771712\n"
)

// TestMemoryLimit: the lowest limit of the process's cgroup and of those above it, in
// version 2 and version 1, on the host and in a container.
func TestMemoryLimit(t *testing.T) {
	type files map[string]string
	tests := []struct {
		name string
		// files are those below the root directory.
		files files
		// want is the limit, 0 for none; fails says that there is an error.
		want  int64
		fails bool
	}{
		{"version 2 in a container", files{
			"proc/self/cgroup": "0::/\n", "proc/self/mountinfo": mountinfo(unified),
			"sys/fs/cgroup/memory.max": "1073741824\n",
		}, 1 << 30, false},
		{"version 2 on a host, the own limit is the lowest", files{
			"proc/self/cgroup": "0::/system.slice/ruralzd.service\n", "proc/self/mountinfo": mountinfo(unified),
			"sys/fs/cgroup/system.slice/ruralzd.service/memory.max": "4096000\n", "sys/fs/cgroup/system.slice/memory.max": "8192000\n",
		}, 4096000, false},
		{"version 2 on a host, a limit above is the lowest", files{
			"proc/self/cgroup": "0::/a/b/c\n", "proc/self/mountinfo": mountinfo(unified),
			"sys/fs/cgroup/a/b/c/memory.max": "8192000\n", "sys/fs/cgroup/a/b/memory.max": "max\n", "sys/fs/cgroup/a/memory.max": "4096000\n",
		}, 4096000, false},
		{"version 2 with no limit of its own", files{
			"proc/self/cgroup": "0::/a/b\n", "proc/self/mountinfo": mountinfo(unified),
			"sys/fs/cgroup/a/b/memory.max": "max\n", "sys/fs/cgroup/a/memory.max": "4096000\n",
		}, 4096000, false},
		{"version 2 without a limit", files{
			"proc/self/cgroup": "0::/a/b\n", "proc/self/mountinfo": mountinfo(unified),
			"sys/fs/cgroup/a/b/memory.max": "max\n", "sys/fs/cgroup/a/memory.max": "max\n",
		}, 0, false},
		{"version 2 without the memory controller", files{
			"proc/self/cgroup": "0::/a\n", "proc/self/mountinfo": mountinfo(unified), "sys/fs/cgroup/a/cgroup.procs": "1\n",
		}, 0, false},
		{"a limit beside the way up", files{
			"proc/self/cgroup": "0::/a/b\n", "proc/self/mountinfo": mountinfo(unified),
			"sys/fs/cgroup/a/b/memory.max": "8192000\n", "sys/fs/cgroup/a/c/memory.max": "4096\n", "sys/fs/cgroup/a/b/d/memory.max": "4096\n",
		}, 8192000, false},
		{"a name with bytes that the kernel escapes", files{
			"proc/self/cgroup":                "0::/system-ruralzd\\x2dnode.slice/a:b c\n",
			"proc/self/mountinfo":             mountinfo(`30 22 0:26 /system-ruralzd\134x2dnode.slice /sys/fs/c\040group rw - cgroup2 cgroup2 rw`),
			"sys/fs/c group/a:b c/memory.max": "4096000\n",
		}, 4096000, false},
		{"version 1 in a container, a limit above it is the lowest", files{
			"proc/self/cgroup": "5:cpu,cpuacct:/docker/abc\n4:memory:/docker/abc\n", "proc/self/mountinfo": mountinfo(cpuV1, insideV1),
			"sys/fs/cgroup/memory/memory.limit_in_bytes": "8192000\n",
			"sys/fs/cgroup/memory/memory.stat":           "cache 0\nrss 4096\nhierarchical_memory_limit 4096000\nhierarchical_memsw_limit 1\n",
		}, 4096000, false},
		{"version 1 whose cgroups do not add up", files{
			"proc/self/cgroup": "4:memory:/a/b\n", "proc/self/mountinfo": mountinfo(memoryV1),
			"sys/fs/cgroup/memory/a/memory.limit_in_bytes": "4096\n", "sys/fs/cgroup/memory/a/b/memory.limit_in_bytes": "8192000\n",
			"sys/fs/cgroup/memory/a/b/memory.stat": "hierarchical_memory_limit 8192000\n",
		}, 8192000, false},
		{"version 1 that does not tell the lowest limit", files{
			"proc/self/cgroup": "4:cpuset,memory:/a/b\n", "proc/self/mountinfo": mountinfo(memoryV1),
			"sys/fs/cgroup/memory/a/b/memory.limit_in_bytes": "8192000\n", "sys/fs/cgroup/memory/a/memory.limit_in_bytes": "4096000\n",
			"sys/fs/cgroup/memory/memory.limit_in_bytes": noLimitV1,
		}, 4096000, false},
		{"version 1 without a limit", files{
			"proc/self/cgroup": "4:memory:/a\n", "proc/self/mountinfo": mountinfo(memoryV1),
			"sys/fs/cgroup/memory/a/memory.stat": "hierarchical_memory_limit " + noLimitV1,
		}, 0, false},
		{"both versions, the memory controller in version 1", files{
			"proc/self/cgroup": "4:memory:/a\n0::/a\n", "proc/self/mountinfo": mountinfo(hybrid, cpuV1, memoryV1),
			"sys/fs/cgroup/unified/a/cgroup.procs": "1\n", "sys/fs/cgroup/memory/a/memory.limit_in_bytes": "4096000\n",
		}, 4096000, false},
		{"two mounts, one shows more of the way up", files{
			"proc/self/cgroup": "4:memory:/docker/abc\n", "proc/self/mountinfo": mountinfo(insideV1, "50 22 0:30 / /host/memory ro - cgroup cgroup rw,memory"),
			"sys/fs/cgroup/memory/memory.limit_in_bytes":   "8192000\n",
			"host/memory/docker/abc/memory.limit_in_bytes": "8192000\n", "host/memory/docker/memory.limit_in_bytes": "4096000\n",
		}, 4096000, false},
		{"a mount of another cgroup", files{
			"proc/self/cgroup": "4:memory:/docker/abc\n", "proc/self/mountinfo": mountinfo(besideV1),
			"sys/fs/cgroup/memory/memory.limit_in_bytes": "4096\n", "sys/fs/cgroup/memory/c/memory.limit_in_bytes": "4096\n",
		}, 0, false},
		{"a cgroup outside the namespace of the process", files{
			"proc/self/cgroup": "0::/../abc\n", "proc/self/mountinfo": mountinfo(unified),
			"sys/fs/abc/memory.max": "4096\n", "sys/fs/cgroup/memory.max": "4096\n",
		}, 0, false},
		{"no mounted cgroups", files{
			"proc/self/cgroup": "0::/a\n", "proc/self/mountinfo": mountinfo(), "sys/fs/cgroup/a/memory.max": "4096\n",
		}, 0, false},
		{"no cgroup of the process", files{
			"proc/self/cgroup": "", "proc/self/mountinfo": mountinfo(unified, memoryV1), "sys/fs/cgroup/memory.max": "4096\n",
		}, 0, false},
		{"a system without cgroups", files{}, 0, false},
		{"no number", files{
			"proc/self/cgroup": "0::/a\n", "proc/self/mountinfo": mountinfo(unified),
			"sys/fs/cgroup/a/memory.max": "4096\n", "sys/fs/cgroup/memory.max": "lots\n",
		}, 0, true},
		{"a negative number", files{
			"proc/self/cgroup": "4:memory:/\n", "proc/self/mountinfo": mountinfo(memoryV1),
			"sys/fs/cgroup/memory/memory.stat": "hierarchical_memory_limit -1\n",
		}, 0, true},
		{"a limit that does not read", files{
			"proc/self/cgroup": "0::/\n", "proc/self/mountinfo": mountinfo(unified), "sys/fs/cgroup/memory.max/file": "",
		}, 0, true},
		{"cgroups that do not read", files{"proc/self/cgroup/file": ""}, 0, true},
		{"mounts that do not read", files{"proc/self/cgroup": "0::/\n", "proc/self/mountinfo/file": ""}, 0, true},
		{"statistics that do not read", files{
			"proc/self/cgroup": "4:memory:/\n", "proc/self/mountinfo": mountinfo(memoryV1), "sys/fs/cgroup/memory/memory.stat/file": "",
		}, 0, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := fstest.MapFS{}
			for name, text := range tt.files {
				root[name] = &fstest.MapFile{Data: []byte(text), Mode: fs.ModePerm}
			}
			got, ok, err := MemoryLimit(root)
			if got != tt.want || ok != (tt.want != 0) || (err != nil) != tt.fails {
				t.Errorf("MemoryLimit = %d, %t, %v, want %d and an error %t", got, ok, err, tt.want, tt.fails)
			}
		})
	}
}

// TestMemoryLimitOfThisProcess: the files of the system that runs the test read, with
// a limit or without one.
func TestMemoryLimitOfThisProcess(t *testing.T) {
	if got, ok, err := MemoryLimit(os.DirFS("/")); err != nil || ok != (got > 0) {
		t.Errorf("MemoryLimit = %d, %t, %v", got, ok, err)
	}
}

// TestGoShare: 90%, rounded down, of any limit.
func TestGoShare(t *testing.T) {
	for limit, want := range map[int64]int64{
		0: 0, 1: 0, 9: 8, 10: 9, 101: 90, 1 << 30: 966367641, math.MaxInt64: 8301034833169298226,
	} {
		if got := GoShare(limit); got != want {
			t.Errorf("GoShare(%d) = %d, want %d", limit, got, want)
		}
	}
}
