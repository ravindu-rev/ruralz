// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"crypto/x509"
	"errors"

	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/control/pki"
	"github.com/ravindu-rev/ruralz/internal/control/revocation"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/signed"
)

// revocationService builds the revocation feeds
// (docs/architecture/08-security-and-identity.md "Revocation"): a copy on
// every replica and regional relay, from which its Control Stream servers
// deliver, and the work of the leader, which alone writes and signs them.
func (r *replica) revocationService() (service, error) {
	s, err := revocation.New(revocation.Options{
		Store: r.store, ServerID: r.id, Signer: r.onlineSigner,
		NodeCA:     func() (*x509.Certificate, error) { return r.ca.CA(pki.KindNode) },
		SendStatus: r.store.SendStatus,
		Live:       func() fleet.Live { return r.live },
		Meter:      r.rt.Meter(), Clock: r.clk, Logger: r.rt.Logger(componentControl),
	})
	if err != nil {
		return service{}, err
	}
	r.revocations = s
	return service{
		name: "revocations", run: s.Run, lead: s.Lead,
		status: map[string]controlstore.StatusKind{revocation.StatusMarks: {Answer: s.Marks, Relays: true}},
	}, nil
}

// onlineSigner returns the signer of the active online key, which a relay never
// has.
func (r *replica) onlineSigner() (signed.Signer, error) {
	if r.isRelay() {
		return nil, errors.New("a regional relay signs nothing")
	}
	return r.keys.Signer()
}
