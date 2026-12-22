// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"errors"

	"github.com/ravindu-rev/ruralz/internal/control/config"
	"github.com/ravindu-rev/ruralz/internal/control/satoken"
	"github.com/ravindu-rev/ruralz/internal/kube"
)

// kubeAgent names Ruralz Control to the Kubernetes API server, which
// records it as the field manager of the conditions it writes.
const kubeAgent = "ruralz-control"

// kubeClient returns the client of the Kubernetes cluster the replica runs
// in, kube.ErrNotInCluster outside a Pod. It is made when something needs
// it first, as many replicas need no cluster, and shared from then on; one
// that could not be made is tried again by the next call.
func (r *replica) kubeClient() (*kube.Client, error) {
	r.kubeMu.Lock()
	defer r.kubeMu.Unlock()
	if r.kube != nil {
		return r.kube, nil
	}
	getenv := r.o.getenv()
	c, err := kube.NewInCluster(kube.Options{
		LookupEnv: func(name string) (string, bool) {
			v := getenv(name)
			return v, v != ""
		},
		ServiceAccountDir: r.o.ServiceAccountDir, UserAgent: kubeAgent, Clock: r.clk, Logger: r.rt.Logger(componentKube),
	})
	if err != nil {
		return nil, err
	}
	r.kube = c
	return c, nil
}

// serviceAccounts returns the verifier of the Kubernetes service account
// tokens with which Nodes enroll, against the enrollment.serviceAccounts[]
// entries in force at each Enrollment. In a Pod, the replica asks its own
// cluster for its keys as its service account
// (docs/architecture/04-control-plane-and-gitops.md "Enrollment and mTLS").
func (r *replica) serviceAccounts() (*satoken.Verifier, error) {
	o := satoken.Options{
		Entries: func() []config.ServiceAccount { return r.cfg.Load().Enrollment.ServiceAccounts },
		Clock:   r.clk, Logger: r.rt.Logger(componentKube),
	}
	c, err := r.kubeClient()
	if errors.Is(err, kube.ErrNotInCluster) {
		return satoken.New(o), nil
	}
	if err != nil {
		return nil, err
	}
	if o.Local, err = c.TokenIssuer(); err != nil {
		return nil, err
	}
	return satoken.New(o), nil
}
