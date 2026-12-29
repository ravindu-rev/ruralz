// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package cgroup reads the memory limit that the cgroups of Linux, version 1 or
// version 2, set for the process, and gives the share of it that the Go runtime
// keeps to (docs/operations/03-capacity-planning.md "Formulas").
//
// What a process takes counts in its own cgroup and in every one above it, so the
// lowest limit up to the root is the one that ends the process. A container sees
// this way only up to a root of its own. Version 1 tells the lowest limit itself,
// also when a cgroup that the container does not see has set it.
package cgroup

import (
	"errors"
	"fmt"
	"io/fs"
	"math"
	"path"
	"slices"
	"strconv"
	"strings"
)

// GoPercent is the share of a memory limit, in percent, that the Go runtime keeps
// to (target). The rest is for memory that the runtime does not count, such as what
// the kernel holds for the connections.
const GoPercent = 90

// GoShare returns GoPercent of limit, rounded down.
func GoShare(limit int64) int64 {
	return limit/100*GoPercent + limit%100*GoPercent/100
}

// noLimit is more than any limit that is set. Version 1 has no word for none: it
// writes the largest int64 that is a multiple of the page size.
const noLimit = math.MaxInt64 - 1<<20

// MemoryLimit returns the lowest memory limit of the process's cgroup and of those
// above it, in bytes, and false when none has a limit or the system has no cgroups.
// root is the root directory of the process, os.DirFS("/").
func MemoryLimit(root fs.FS) (int64, bool, error) {
	groups, err := read(root, "/proc/self/cgroup")
	if err != nil {
		return 0, false, err
	}
	mounts, err := read(root, "/proc/self/mountinfo")
	if err != nil {
		return 0, false, err
	}
	low := int64(noLimit)
	for _, m := range memoryMounts(mounts) {
		dir, ok := m.dir(memoryGroup(groups, m.v2))
		if !ok {
			continue
		}
		limit, err := m.lowest(root, dir)
		if err != nil {
			return 0, false, err
		}
		low = min(low, limit)
	}
	if low >= noLimit {
		return 0, false, nil
	}
	return low, true, nil
}

// memoryGroup returns the path of the process's cgroup in /proc/self/cgroup, of
// version 2 or of the memory controller of version 1; "" when it is in none. A line
// is the number of a hierarchy, its controllers and the path, between colons, and
// version 2 has the number 0 and no controllers.
func memoryGroup(groups string, v2 bool) string {
	for line := range strings.Lines(groups) {
		f := strings.SplitN(strings.TrimSuffix(line, "\n"), ":", 3)
		if len(f) != 3 {
			continue
		}
		if v2 && f[0] == "0" && f[1] == "" || !v2 && slices.Contains(strings.Split(f[1], ","), "memory") {
			return f[2]
		}
	}
	return ""
}

// mount is a mounted cgroup file system: the directory point shows the cgroup root
// and those below it.
type mount struct {
	v2          bool
	root, point string
}

// memoryMounts returns the mounts in /proc/self/mountinfo that show cgroups of
// version 2 or of the memory controller of version 1. A line has the cgroup root and
// the directory as its fourth and fifth field, and after a lone hyphen the type of
// the file system first and its options, which name the controllers, last.
func memoryMounts(mounts string) []mount {
	// The kernel writes these bytes of a path in octal.
	plain := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
	var out []mount
	for line := range strings.Lines(mounts) {
		head, tail, _ := strings.Cut(line, " - ")
		where, what := strings.Fields(head), strings.Fields(tail)
		if len(where) < 5 || len(what) == 0 {
			continue
		}
		m := mount{v2: what[0] == "cgroup2", root: plain.Replace(where[3]), point: path.Clean(plain.Replace(where[4]))}
		if m.v2 || what[0] == "cgroup" && slices.Contains(strings.Split(what[len(what)-1], ","), "memory") {
			out = append(out, m)
		}
	}
	return out
}

// dir returns the directory of a cgroup, and false when the mount does not show it:
// one beside or above its root, or outside the cgroup namespace of the process, whose
// path goes up from the root of that namespace.
func (m mount) dir(group string) (string, bool) {
	below, ok := strings.CutPrefix(group, strings.TrimSuffix(m.root, "/"))
	if !ok || !strings.HasPrefix(group, "/") || below != "" && below[0] != '/' || slices.Contains(strings.Split(group, "/"), "..") {
		return "", false
	}
	return path.Join(m.point, below), true
}

// lowest returns the lowest limit from the cgroup in dir up to the root of the
// mount, noLimit for none.
func (m mount) lowest(root fs.FS, dir string) (int64, error) {
	name := "memory.max"
	if !m.v2 {
		name = "memory.limit_in_bytes"
		file := path.Join(dir, "memory.stat")
		stat, err := read(root, file)
		if err != nil {
			return 0, err
		}
		for line := range strings.Lines(stat) {
			if text, ok := strings.CutPrefix(line, "hierarchical_memory_limit "); ok {
				return parse(text, file)
			}
		}
	}
	low := int64(noLimit)
	for {
		file := path.Join(dir, name)
		text, err := read(root, file)
		if err != nil {
			return 0, err
		}
		limit, err := parse(text, file)
		if err != nil {
			return 0, err
		}
		low = min(low, limit)
		if dir == m.point {
			return low, nil
		}
		dir = path.Dir(dir)
	}
}

// parse returns the limit that a file holds: noLimit for "max", and for no text,
// since the root cgroup of version 2 has no such file.
func parse(text, file string) (int64, error) {
	text = strings.TrimSpace(text)
	if text == "" || text == "max" {
		return noLimit, nil
	}
	n, err := strconv.ParseInt(text, 10, 64)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("cgroup: %s holds %q, not a number of bytes", file, text)
	}
	return n, nil
}

// read returns the text of a file, "" when there is none.
func read(root fs.FS, name string) (string, error) {
	b, err := fs.ReadFile(root, strings.TrimPrefix(name, "/"))
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("cgroup: %w", err)
	}
	return string(b), nil
}
