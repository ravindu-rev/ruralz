// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"context"
	"encoding/pem"
	"net"
	"net/http"

	"github.com/ravindu-rev/ruralz/internal/config/convert"
	"github.com/ravindu-rev/ruralz/internal/control/config"
	"github.com/ravindu-rev/ruralz/internal/control/conversion"
	"github.com/ravindu-rev/ruralz/internal/control/deployment"
	"github.com/ravindu-rev/ruralz/internal/control/pki"
	"github.com/ravindu-rev/ruralz/internal/kube"
)

// webhook is the conversion webhook of a replica, which the Kubernetes API
// server calls on 8093 (docs/architecture/04-control-plane-and-gitops.md
// "Conversion webhook"). Each method takes a nil receiver, a replica that
// serves none.
type webhook struct {
	// service is the Service of the deployment's webhook, by which the API
	// server reaches the replicas.
	service deployment.Service
	ln      net.Listener
	srv     *http.Server
}

// converters returns the converters of every apiVersion the replica serves,
// whatever version the Control Store has: an object that is stored must stay
// readable.
func (r *replica) converters() *convert.Registry { return convert.DefaultFor(r.o.serving()) }

// converts reports whether there is anything to convert: a release that serves
// one apiVersion opens no port for it and looks at no definition.
func (r *replica) converts() bool { return len(r.converters().Served()) > 1 }

// newWebhook returns the conversion webhook of this replica, nil for a release
// that converts nothing and for a replica whose address is none of the Helm
// chart's, as no Service leads an API server to it.
func (r *replica) newWebhook() *webhook {
	d, ok := deployment.Of(r.advertise)
	if !ok || !r.converts() {
		return nil
	}
	return &webhook{service: d.Webhook()}
}

// host returns the name that the certificate of 8093 is to have.
func (w *webhook) host() string {
	if w == nil {
		return ""
	}
	return w.service.Host()
}

// serveWebhook serves 8093 on its bound listener. It does so before the
// Control Store opens, as a conversion needs nothing of it; until the replica
// holds the certificate, every handshake fails.
func (r *replica) serveWebhook() {
	if r.webhook == nil {
		return
	}
	h := conversion.NewWebhook(conversion.WebhookOptions{
		Converters: r.converters(), Clock: r.clk, Logger: r.rt.Logger(componentConversion), Metrics: r.met.conversions,
	})
	r.webhook.srv, r.webhook.ln = h.Server(r.webhook.ln, r.creds.webhook.get, r.rt.ErrorLog(componentConversion))
	r.serveOn(componentConversion, r.webhook.srv, r.webhook.ln, true)
}

// shutdown closes 8093 once the conversions under way have ended, or with ctx.
func (w *webhook) shutdown(ctx context.Context) {
	if w == nil {
		return
	}
	if w.srv != nil {
		_ = w.srv.Shutdown(ctx)
	}
	if w.ln != nil {
		_ = w.ln.Close()
	}
}

// conversionService is what has the definitions of the Kubernetes cluster name
// the conversion webhook of this deployment while this replica leads, and what
// takes it out of them once the deployment is retired. It does nothing for a
// release that converts nothing, and comes after the sources, whose builder
// knows the apiVersions in force.
func (r *replica) conversionService() (service, error) {
	if !r.converts() {
		return service{name: componentConversion}, nil
	}
	o := conversion.KeeperOptions{
		Settings: func() config.CRD { return r.cfg.Load().CRD }, Changed: r.store.Changed,
		Versions: func() ([]string, error) {
			conv, err := r.sources.builder.Converters()
			if err != nil {
				return nil, err
			}
			return conv.Served(), nil
		},
		CAs: func() ([]byte, error) {
			ca, err := r.ca.CA(pki.KindServer)
			if err != nil {
				return nil, err
			}
			return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.Raw}), nil
		},
		Connect: r.definitionsAPI, Converters: r.converters(), Dial: r.o.Dial, Clock: r.clk, Logger: r.rt.Logger(componentConversion),
	}
	if r.webhook != nil {
		o.Service = r.webhook.service
	}
	r.definitions = conversion.NewKeeper(o)
	return service{
		name: componentConversion, leave: r.definitions.Leave,
		lead: func(ctx context.Context) {
			r.awaitWebhook(ctx)
			r.definitions.Lead(ctx)
		},
	}, nil
}

// awaitWebhook waits until this replica holds the certificate of 8093, for no
// longer than the leader waits before it looks at the definitions again: the
// first serve of a deployment leads before there is a CA, and its webhook could
// not answer yet.
func (r *replica) awaitWebhook(ctx context.Context) {
	if r.webhook == nil {
		return
	}
	t := r.clk.NewTimer(conversion.RetryInterval)
	defer t.Stop()
	select {
	case <-r.creds.webhook.issued:
	case <-t.C():
	case <-ctx.Done():
	}
}

// definitionsAPI returns the definitions and the objects of the Kubernetes
// cluster the replica runs in.
func (r *replica) definitionsAPI() (conversion.API, error) {
	c, err := r.kubeClient()
	if err != nil {
		return nil, err
	}
	definitions, err := c.Definitions()
	if err != nil {
		return nil, err
	}
	objects, err := r.objects()
	if err != nil {
		return nil, err
	}
	return struct {
		*kube.Definitions
		*kube.Objects
	}{definitions, objects}, nil
}
