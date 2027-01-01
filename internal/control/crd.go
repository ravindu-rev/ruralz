// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"strings"

	"github.com/ravindu-rev/ruralz/internal/control/config"
	"github.com/ravindu-rev/ruralz/internal/control/crd"
	"github.com/ravindu-rev/ruralz/internal/kube"
)

// crdService is the CRD source: the leader builds the objects of each
// Kubernetes namespace crd.bindings[] names as a Bundle, applies what
// Environment and Cluster objects define once crd.controlKinds enables
// them, both with what builds and defines for the Git source, and writes
// the objects' conditions, for which r.live tells what Nodes refuse. While
// process configuration sets neither it opens no connection
// (docs/architecture/04-control-plane-and-gitops.md "CRD sources").
func (r *replica) crdService() (service, error) {
	w := crd.New(crd.Options{
		Store: r.store, Active: r.definesBy,
		Settings: func() config.CRD { return r.cfg.Load().CRD },
		Connect:  func() (crd.API, error) { return r.objects() },
		Builder:  crd.NewRevisions(r.store, r.sources.builder), Definer: r.sources.definitions,
		Live: r.live, Clock: r.clk, Logger: r.rt.Logger(componentCRD),
	})
	return service{name: componentCRD, lead: w.Lead}, nil
}

// objects returns the ruralz.io objects of the Kubernetes cluster the replica
// runs in, read in the version that the API server stores or in another one
// that the replica converts: whatever version the Control Store has, the
// definitions of the release before and of this one are both there while an
// upgrade runs, and after it is taken back.
func (r *replica) objects() (*kube.Objects, error) {
	c, err := r.kubeClient()
	if err != nil {
		return nil, err
	}
	versions := r.o.ObjectVersions
	if versions == nil {
		for _, v := range r.converters().Served() {
			_, version, _ := strings.Cut(v, "/")
			versions = append(versions, version)
		}
	}
	return c.Objects(crd.Group, versions...)
}
