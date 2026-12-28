// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import "github.com/ravindu-rev/ruralz/internal/ai/modelcall"

// modelUsage leaves the usage records of an AI Route for the access record and the
// server span (docs/architecture/10-observability.md "Usage in the access log"): one
// for each model call of the request, and one for each call that a Policy has made
// itself. It comes behind onLog, when every attempt is settled and no Policy adds to
// a record any more.
func (st *state) modelUsage() {
	x := st.x.Exchange()
	calls := modelcall.Of(x)
	if calls == nil {
		return
	}
	for _, r := range calls.Records() {
		x.AddUsage(r)
	}
}
