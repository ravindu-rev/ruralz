// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"context"

	"github.com/ravindu-rev/ruralz/internal/cgroup"
)

// limitMemory has the Go runtime keep to its share of the memory limit of the
// process's cgroups, unless GOMEMLIMIT is set (cgroup.SetGoLimit).
func (n *node) limitMemory(ctx context.Context) {
	getenv := func(name string) string {
		v, _ := n.p.lookupEnv(name)
		return v
	}
	cgroup.SetGoLimit(ctx, n.log, n.p.files, getenv, n.p.setMemoryLimit)
}

// cgroupMemory returns the memory limit of the process's cgroups, false when they set
// none.
func (n *node) cgroupMemory() (int64, bool, error) { return cgroup.MemoryLimit(n.p.files) }
