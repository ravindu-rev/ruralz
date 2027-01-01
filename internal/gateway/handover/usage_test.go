// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handover

import (
	"errors"
	"math"
	"slices"
	"sync"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
)

// fakeCeiling records the external usage set on a ceiling.
type fakeCeiling struct {
	mu     sync.Mutex
	set    []int64
	broken bool
}

func (c *fakeCeiling) SetExternal(n int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.broken {
		c.broken = false
		goroutinetest.Panic()
	}
	c.set = append(c.set, n)
}

// breakNext has the next SetExternal panic.
func (c *fakeCeiling) breakNext() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.broken = true
}

// last returns the last value set, or -1.
func (c *fakeCeiling) last() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.set) == 0 {
		return -1
	}
	return c.set[len(c.set)-1]
}

// fakeMemory is a soft memory limit and the memory limit of a cgroup.
type fakeMemory struct {
	mu        sync.Mutex
	limit     int64 // the current limit
	sets      []int64
	cgroupMax int64
	hasCgroup bool
	cgroupErr error
}

func (m *fakeMemory) SetMemoryLimit(n int64) int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	prev := m.limit
	if n >= 0 {
		m.limit = n
		m.sets = append(m.sets, n)
	}
	return prev
}

func (m *fakeMemory) MemoryMax() (int64, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cgroupMax, m.hasCgroup, m.cgroupErr
}

func (m *fakeMemory) current() int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.limit
}

func (m *fakeMemory) setCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.sets)
}

type constReader int64

func (c constReader) Open() int64  { return int64(c) }
func (c constReader) InUse() int64 { return int64(c) }
func (c constReader) Used() int64  { return int64(c) }

// TestMeterUsage checks the usage the holder reports: each reader's value,
// 0 for a missing one, and RSSBytes 0 with the error when the resident set
// is unreadable.
func TestMeterUsage(t *testing.T) {
	m := Meter{
		Conns:        constReader(3),
		Units:        constReader(4),
		Budget:       constReader(5),
		PluginMemory: func() int64 { return 6 },
		RSS:          func() (int64, error) { return 7, nil },
	}
	u, err := m.Usage()
	if want := (Usage{Connections: 3, InflightUnits: 4, BufferedBytes: 5, PluginMemoryBytes: 6, RSSBytes: 7}); err != nil || u != want {
		t.Errorf("Usage() = %+v, %v, want %+v", u, err, want)
	}
	boom := errors.New("boom")
	u, err = Meter{RSS: func() (int64, error) { return 9, boom }}.Usage()
	if !errors.Is(err, boom) || u != (Usage{}) {
		t.Errorf("Usage() with an unreadable resident set = %+v, %v, want zero usage and the error", u, err)
	}
}

// TestSharedCeilings checks the new process's shared ceilings: each
// ceiling lowered by the holder's usage, never below 0; the soft memory
// limit at 90% of the cgroup's memory limit minus the holder's resident
// set, else GOMEMLIMIT minus it, else unchanged, never below 0; and on
// restore every ceiling and the process's own limit back.
func TestSharedCeilings(t *testing.T) {
	const gib = 1 << 30
	tests := []struct {
		name      string
		own       int64 // the process's own limit; math.MaxInt64 means none
		cgroupMax int64
		hasCgroup bool
		cgroupErr error
		rss       int64
		want      int64 // -1: the limit is left alone
	}{
		{name: "cgroup limit", own: math.MaxInt64, cgroupMax: 10 * gib, hasCgroup: true, rss: 2 * gib, want: 9*gib - 2*gib},
		{name: "cgroup limit beside GOMEMLIMIT", own: 4 * gib, cgroupMax: 10 * gib, hasCgroup: true, rss: 2 * gib, want: 9*gib - 2*gib},
		{name: "GOMEMLIMIT", own: 8 * gib, rss: 3 * gib, want: 5 * gib},
		{name: "unreadable cgroup counts as none", own: 8 * gib, cgroupErr: errors.New("boom"), rss: 3 * gib, want: 5 * gib},
		{name: "neither", own: math.MaxInt64, rss: 3 * gib, want: -1},
		{name: "resident set above the share", own: math.MaxInt64, cgroupMax: gib, hasCgroup: true, rss: 2 * gib, want: 0},
		{name: "negative resident set", own: 8 * gib, rss: -5, want: 8 * gib},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mem := &fakeMemory{limit: tt.own, cgroupMax: tt.cgroupMax, hasCgroup: tt.hasCgroup, cgroupErr: tt.cgroupErr}
			conns, units, budget, plugins := &fakeCeiling{}, &fakeCeiling{}, &fakeCeiling{}, &fakeCeiling{}
			s := newShared(Ceilings{Conns: conns, Units: units, Budget: budget, PluginMemory: plugins, SetMemoryLimit: mem.SetMemoryLimit, MemoryMax: mem.MemoryMax})
			err := s.apply(Usage{Connections: 10, InflightUnits: 20, BufferedBytes: 30, PluginMemoryBytes: -1, RSSBytes: tt.rss})
			if !errors.Is(err, tt.cgroupErr) {
				t.Errorf("apply error = %v, want %v", err, tt.cgroupErr)
			}
			for name, c := range map[string]*fakeCeiling{"connections": conns, "units": units, "budget": budget, "plugin memory": plugins} {
				want := map[string]int64{"connections": 10, "units": 20, "budget": 30, "plugin memory": 0}[name]
				if got := c.last(); got != want {
					t.Errorf("%s external = %d, want %d", name, got, want)
				}
			}
			switch got := mem.current(); {
			case tt.want < 0 && mem.setCount() != 0:
				t.Errorf("memory limit set to %d, want it left alone", got)
			case tt.want >= 0 && got != tt.want:
				t.Errorf("memory limit = %d, want %d", got, tt.want)
			}
			s.restore()
			for name, c := range map[string]*fakeCeiling{"connections": conns, "units": units, "budget": budget, "plugin memory": plugins} {
				if got := c.last(); got != 0 {
					t.Errorf("%s external after restore = %d, want 0", name, got)
				}
			}
			if got := mem.current(); got != tt.own {
				t.Errorf("memory limit after restore = %d, want the own %d", got, tt.own)
			}
		})
	}
}

// TestSharedRestoreWithoutUsage checks that restore changes nothing
// before a usage report, and that a second report keeps the process's
// own limit from before the first.
func TestSharedRestoreWithoutUsage(t *testing.T) {
	mem := &fakeMemory{limit: 1000}
	conns := &fakeCeiling{}
	s := newShared(Ceilings{Conns: conns, SetMemoryLimit: mem.SetMemoryLimit, MemoryMax: mem.MemoryMax})
	s.restore()
	if conns.last() != -1 || mem.setCount() != 0 {
		t.Fatalf("restore before any usage changed something: ceiling %v, limits %v", conns.set, mem.sets)
	}
	_ = s.apply(Usage{RSSBytes: 100})
	_ = s.apply(Usage{RSSBytes: 300})
	if got := mem.current(); got != 700 {
		t.Errorf("limit after two reports = %d, want 1000 - 300", got)
	}
	s.restore()
	if got := mem.current(); got != 1000 {
		t.Errorf("limit after restore = %d, want 1000", got)
	}
	if want := []int64{900, 700, 1000}; !slices.Equal(mem.sets, want) {
		t.Errorf("limits set = %v, want %v", mem.sets, want)
	}
}

// TestSharedWithoutAMemoryLimit checks a process that leaves the soft memory
// limit alone: the ceilings are lowered and restored all the same, and what its
// cgroup says is not read.
func TestSharedWithoutAMemoryLimit(t *testing.T) {
	conns := &fakeCeiling{}
	s := newShared(Ceilings{Conns: conns, MemoryMax: func() (int64, bool, error) { return 0, false, errors.New("boom") }})
	if err := s.apply(Usage{Connections: 7, RSSBytes: 100}); err != nil {
		t.Errorf("apply error = %v, want none", err)
	}
	s.restore()
	if want := []int64{7, 0}; !slices.Equal(conns.set, want) {
		t.Errorf("the connection ceiling was lowered by %v, want %v", conns.set, want)
	}
}

// TestParseStatm checks the resident set read from /proc/self/statm.
func TestParseStatm(t *testing.T) {
	if got, err := parseStatm([]byte("1000 250 30 4 0 60 0\n"), 4096); err != nil || got != 250*4096 {
		t.Errorf("parseStatm = %d, %v, want %d", got, err, 250*4096)
	}
	for _, bad := range []string{"", "1000", "1000 x", "1000 -1"} {
		if _, err := parseStatm([]byte(bad), 4096); err == nil {
			t.Errorf("parseStatm(%q) succeeded", bad)
		}
	}
}
