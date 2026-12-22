// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"github.com/ravindu-rev/ruralz/internal/control/config"
	"github.com/ravindu-rev/ruralz/internal/control/crd"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
)

// crdService is the CRD source: the leader hands b the objects of each
// Kubernetes namespace crd.bindings[] names as a Bundle to build, hands d
// what Environment and Cluster objects define once crd.controlKinds
// enables them, and writes the objects' conditions, for which live tells
// what Nodes refuse. While process configuration sets neither it opens no
// connection (docs/architecture/04-control-plane-and-gitops.md "CRD
// sources").
func (r *replica) crdService(b crd.Builder, d crd.Definer, live fleet.Live) service {
	w := crd.New(crd.Options{
		Store:    r.store,
		Settings: func() config.CRD { return r.cfg.Load().CRD },
		Connect: func() (crd.API, error) {
			c, err := r.kubeClient()
			if err != nil {
				return nil, err
			}
			return c.Objects()
		},
		Builder: b, Definer: d, Live: live, Clock: r.clk, Logger: r.rt.Logger(componentCRD),
	})
	return service{name: componentCRD, lead: w.Lead}
}
