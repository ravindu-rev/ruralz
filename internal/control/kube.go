// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"context"
	"errors"
	"net/http"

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
func (r *replica) serviceAccounts() *satoken.Verifier {
	return satoken.New(satoken.Options{
		Entries: func() []config.ServiceAccount { return r.cfg.Load().Enrollment.ServiceAccounts },
		Local:   ownCluster{r}, Clock: r.clk, Logger: r.rt.Logger(componentKube),
	})
}

// ownCluster is the Kubernetes cluster the replica runs in, as the issuer of
// its service accounts' tokens. It is looked up with each fetch of keys, so
// a replica starts without it, and one whose own service account cannot be
// read finds it once it can.
type ownCluster struct{ r *replica }

// Issuer returns the issuer of the replica's own service account token, ""
// outside a Pod.
func (c ownCluster) Issuer() (string, error) {
	i, err := c.issuer()
	if errors.Is(err, kube.ErrNotInCluster) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return i.Issuer()
}

// Keys asks the API server for its issuer's key set.
func (c ownCluster) Keys(ctx context.Context) (*http.Response, error) {
	i, err := c.issuer()
	if err != nil {
		return nil, err
	}
	return i.Keys(ctx)
}

func (c ownCluster) issuer() (*kube.TokenIssuer, error) {
	k, err := c.r.kubeClient()
	if err != nil {
		return nil, err
	}
	return k.TokenIssuer()
}
