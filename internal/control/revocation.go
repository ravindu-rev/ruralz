// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"crypto/x509"

	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/control/pki"
	"github.com/ravindu-rev/ruralz/internal/control/revocation"
)

// revocationService builds the revocation feeds
// (docs/architecture/08-security-and-identity.md "Revocation"): a copy on
// every replica, from which its Control Stream servers deliver, and the
// work of the leader, which alone writes and signs them.
func (r *replica) revocationService() (service, error) {
	s, err := revocation.New(revocation.Options{
		Store: r.store, ServerID: r.id, Signer: r.keys.Signer,
		NodeCA:     func() (*x509.Certificate, error) { return r.ca.CA(pki.KindNode) },
		SendStatus: r.store.SendStatus,
		Live:       func() fleet.Live { return r.live },
		Meter:      r.rt.Meter(), Clock: r.clk, Logger: r.rt.Logger(componentControl),
	})
	if err != nil {
		return service{}, err
	}
	r.revocations = s
	return service{name: "revocations", run: s.Run, lead: s.Lead, status: map[string]statusHandler{revocation.StatusMarks: s.Marks}}, nil
}
