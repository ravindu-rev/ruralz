// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"context"

	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/reload"
	"github.com/ravindu-rev/ruralz/internal/sdnotify"
)

// budgetPart is the Node buffer budget as an activation switches it: right
// after the swap the budget takes the Revision's limits.maxBufferedBytes
// for new reservations and keeps the outstanding ones, so the budget is
// carried across Hot Reloads (body.Budget.SetTotal;
// docs/architecture/03-data-plane.md "Bounded resources").
type budgetPart struct{ budget *body.Budget }

// Prepare reads the Revision's limits.maxBufferedBytes; nothing can fail.
func (p budgetPart) Prepare(_ context.Context, next reload.Compiled) (reload.Switch, error) {
	return budgetSwitch{budget: p.budget, total: next.Snapshot().Gateway.Limits.MaxBufferedBytes}, nil
}

// budgetSwitch applies one Revision's total.
type budgetSwitch struct {
	budget *body.Budget
	total  int64
}

// Commit sets the total.
func (s budgetSwitch) Commit(context.Context) error {
	s.budget.SetTotal(s.total)
	return nil
}

// Abort keeps the running total.
func (budgetSwitch) Abort() {}

// adminProbe returns the admin server's watchdog probe over the admin
// socket the Node serves, which pins the admin TLS certificate when the
// Node has one (docs/operations/02-zero-downtime-upgrades-and-hot-reload.md
// "Handover under systemd").
func (n *node) adminProbe() sdnotify.Probe {
	return sdnotify.HealthzProbe(n.adminSock.Addr, n.adminTLS)
}
