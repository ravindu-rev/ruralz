// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package proc

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"syscall"

	"golang.org/x/sys/unix"
)

// sysProcAttr puts the child in its own process group (so Kill reaches
// its children and a terminal's signals do not) and kills it if the test
// process dies first.
func sysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
}

// killTree sends SIGKILL to the process group led by pid and to every
// descendant of pid that left it for a group of its own. It leaves pid
// itself to the caller when it leads no group.
func killTree(pid int) {
	if pid <= 0 {
		return
	}
	below := descendants(pid)
	_ = syscall.Kill(-pid, syscall.SIGKILL)
	for _, d := range below {
		_ = syscall.Kill(d, syscall.SIGKILL)
	}
}

// Children returns the running processes that p started, in PID order: the
// ruralz-control of a ruralz control serve, for one.
func (p *Process) Children() ([]int, error) {
	parents, err := parentsOf()
	if err != nil {
		return nil, fmt.Errorf("proc: children of %s: %w", p.name, err)
	}
	return parents.children(p.PID()), nil
}

// descendants returns the processes below pid, parents first.
func descendants(pid int) []int {
	parents, err := parentsOf()
	if err != nil {
		return nil
	}
	var out []int
	for next := []int{pid}; len(next) > 0; {
		below := parents.children(next[0])
		out = append(out, below...)
		next = append(next[1:], below...)
	}
	return out
}

// parentage maps each process to its parent.
type parentage map[int]int

// children returns the processes whose parent is pid, in PID order.
func (p parentage) children(pid int) []int {
	var out []int
	for child, parent := range p {
		if parent == pid {
			out = append(out, child)
		}
	}
	slices.Sort(out)
	return out
}

// parentsOf reads the parent of every process that has not exited from
// /proc/PID/stat, whose fourth field follows the last parenthesis of the
// command name and the state.
func parentsOf() (parentage, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	out := parentage{}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		stat, err := os.ReadFile("/proc/" + e.Name() + "/stat")
		if err != nil {
			continue // it exited since the listing
		}
		f := bytes.Fields(stat[bytes.LastIndexByte(stat, ')')+1:])
		if len(f) < 2 || f[0][0] == 'Z' {
			continue
		}
		if parent, err := strconv.Atoi(string(f[1])); err == nil {
			out[pid] = parent
		}
	}
	return out, nil
}

// checkChild fails unless pid is a child of this process that has not been
// waited for.
func checkChild(pid int) error {
	if err := unix.Waitid(unix.P_PID, pid, nil, unix.WEXITED|unix.WNOHANG|unix.WNOWAIT, nil); err != nil {
		if errors.Is(err, unix.ECHILD) {
			return errors.New("no child of this process")
		}
		return err
	}
	return nil
}

// Signaled returns the signal that ended the process, once Done is closed.
func (p *Process) Signaled() (os.Signal, bool) {
	st := p.State()
	if st == nil {
		return nil, false
	}
	ws, ok := st.Sys().(syscall.WaitStatus)
	if !ok || !ws.Signaled() {
		return nil, false
	}
	return ws.Signal(), true
}
