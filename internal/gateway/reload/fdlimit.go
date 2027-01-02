// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package reload

import (
	"context"

	"github.com/ravindu-rev/ruralz/internal/fdlimit"
	"github.com/ravindu-rev/ruralz/internal/gateway/admission"
)

// FileDescriptorsNeeded returns the file descriptors a Node needs: the
// client and admin connection ceilings, 20,256 (target), plus the active
// Revision's summed circuitBreaker.maxConnections and a 1,024 reserve
// (docs/architecture/03-data-plane.md "Bounded resources").
func FileDescriptorsNeeded(upstreamConnections int) uint64 {
	return uint64(admission.DefaultConnections+admission.AdminConnections+fdlimit.Reserve) + uint64(max(upstreamConnections, 0))
}

// checkFileLimit logs a warning when the process may have fewer files open
// than FileDescriptorsNeeded: at start and at each activation.
func (l *Loader) checkFileLimit(ctx context.Context, upstreamConnections int) {
	fdlimit.Check(ctx, l.log, l.cfg.FileLimit, FileDescriptorsNeeded(upstreamConnections))
}
