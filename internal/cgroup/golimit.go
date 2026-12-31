// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package cgroup

import (
	"context"
	"io/fs"
	"log/slog"

	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// envGoLimit is the variable from which the Go runtime takes its memory limit
// before the process starts. To the runtime an empty value is none.
const envGoLimit = "GOMEMLIMIT"

// SetGoLimit has the Go runtime keep to GoShare of the memory limit of the
// process's cgroups, so that it collects garbage before the kernel ends the process
// (docs/operations/03-capacity-planning.md "Formulas"), and logs the value. It leaves
// the runtime alone where GOMEMLIMIT is set, also to off, and where the cgroups set
// no limit. root is as for MemoryLimit, getenv reads the environment of the process
// and set is debug.SetMemoryLimit; nil also leaves the runtime alone, in a process
// that is not the caller's own.
func SetGoLimit(ctx context.Context, log *slog.Logger, root fs.FS, getenv func(string) string, set func(int64) int64) {
	if set == nil || getenv(envGoLimit) != "" {
		return
	}
	limit, ok, err := MemoryLimit(root)
	switch {
	case err != nil:
		log.WarnContext(ctx, "no Go memory limit: that of the cgroup does not read", catalog.KeyError, err.Error())
	case ok:
		share := GoShare(limit)
		set(share)
		log.InfoContext(ctx, "Go memory limit set from the cgroup", catalog.KeyBytes, share, "cgroup_bytes", limit)
	}
}
