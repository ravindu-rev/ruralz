// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"context"

	"github.com/ravindu-rev/ruralz/internal/cgroup"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// envGoMemoryLimit is the variable from which the Go runtime takes its memory limit
// before the Node starts. To the runtime an empty value is none.
const envGoMemoryLimit = "GOMEMLIMIT"

// limitMemory has the Go runtime keep to its share of the memory limit of the
// process's cgroups, so that it collects garbage before the kernel ends the process
// (docs/operations/03-capacity-planning.md "Formulas"). It leaves the runtime alone
// where GOMEMLIMIT is set, also to off, and where the cgroups set no limit.
func (n *node) limitMemory(ctx context.Context) {
	if n.p.setMemoryLimit == nil {
		return
	}
	if v, _ := n.p.lookupEnv(envGoMemoryLimit); v != "" {
		return
	}
	limit, ok, err := n.cgroupMemory()
	if err != nil {
		n.log.WarnContext(ctx, "no Go memory limit: that of the cgroup does not read", catalog.KeyError, err.Error())
		return
	}
	if !ok {
		return
	}
	share := cgroup.GoShare(limit)
	n.p.setMemoryLimit(share)
	n.log.InfoContext(ctx, "Go memory limit set from the cgroup", catalog.KeyBytes, share, "cgroup_bytes", limit)
}

// cgroupMemory returns the memory limit of the process's cgroups, false when they set
// none.
func (n *node) cgroupMemory() (int64, bool, error) { return cgroup.MemoryLimit(n.p.files) }
