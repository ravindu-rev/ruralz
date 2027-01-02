// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

// Package fdlimit warns where a process may have fewer files open than its
// connections need (docs/architecture/03-data-plane.md "Bounded resources",
// docs/architecture/04-control-plane-and-gitops.md "Port limits").
package fdlimit

import (
	"context"
	"log/slog"
	"strconv"
)

// Reserve is the file descriptors beyond those of its connections that a
// process keeps for its own files, sockets and pipes (target).
const Reserve = 1024

// Check logs a warning when the process may have fewer files open than need.
// limit returns how many it may have, false where nothing limits them; nil is
// Limit.
func Check(ctx context.Context, log *slog.Logger, limit func() (uint64, bool), need uint64) {
	if limit == nil {
		limit = Limit
	}
	have, ok := limit()
	if !ok || have >= need {
		return
	}
	log.WarnContext(ctx, "file descriptor limit is below the connection ceilings",
		"limit", strconv.FormatUint(have, 10), "needed", strconv.FormatUint(need, 10))
}
