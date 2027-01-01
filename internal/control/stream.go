// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"crypto/x509"
	"net/http"

	"github.com/ravindu-rev/ruralz/internal/control/stream"
)

// componentStream logs the Control Stream and what else 8091 serves.
const componentStream = "stream"

// streamService is the Control Stream: what 8091 serves the Nodes, what the
// leader does for them, and what they report. It comes after the
// revocation feeds, which it delivers, and before the services that read
// the Nodes, or whether it serves them, from the replica.
func (r *replica) streamService() (service, error) {
	s, err := stream.New(stream.Options{
		Store: r.store, CA: r.ca, Limits: func() stream.Limits { return r.cfg.Load() },
		Revocations: r.revocations, Accounts: r.serviceAccounts(), OnRetired: r.onRetired, Kept: r.retirement.kept,
		Clock: r.clk, Logger: r.rt.Logger(componentStream), Meter: r.rt.Meter(), Tracer: r.rt.Tracer(),
	})
	if err != nil {
		return service{}, err
	}
	r.nodes, r.live, r.serving = s, s, s.Serving
	status := map[string]statusHandler{}
	for kind, h := range s.Status() {
		status[kind] = statusHandler(h)
	}
	prefix, h := s.Handler()
	return service{
		name: "control stream", run: s.Run, lead: s.Lead, status: status,
		stream: map[string]http.Handler{prefix: h}, drain: s.Drain,
	}, nil
}

// nodeCAs returns the pool that verifies the Nodes' certificates on 8091. A
// replica takes the Node CA from its Control Store when it starts and when
// it renews its own certificates; one whose Control Store received the CA
// after its start, as every joined replica's does, takes it here, so it
// refuses no Node until its next renewal.
func (r *replica) nodeCAs() *x509.CertPool {
	if r.creds.nodePool.Load() == nil {
		r.creds.refreshPools(r.ca)
	}
	return pool(&r.creds.nodePool)
}
