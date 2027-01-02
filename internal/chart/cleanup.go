// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package chart

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/kube"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// cleanupTime is how long one run of cleanup tries (target).
const cleanupTime = time.Minute

// cleanup is the clean-up Job, which Helm runs once it has deleted the
// release. The CustomResourceDefinitions stay, and so does the name of the
// release's conversion webhook in them, which nobody serves any more: the API
// server could then read an object in no version but the one it is stored in,
// which is not the same for all of them. The Job takes that webhook out. A
// definition that names another webhook stays as it is, since any release of
// Ruralz Control converts for the whole cluster.
func (p *program) cleanup(ctx context.Context, args []string) error {
	var service, definitions string
	if err := parse(args, func(fs *flag.FlagSet) {
		fs.StringVar(&service, "service", "", "Service of the release's conversion webhook, as NAMESPACE/NAME")
		fs.StringVar(&definitions, "definitions", "", "names of the CustomResourceDefinitions, separated by commas")
	}, nil); err != nil {
		return err
	}
	namespace, name, ok := strings.Cut(service, "/")
	if !ok || namespace == "" || name == "" {
		return usagef("--service: %q is not NAMESPACE/NAME", service)
	}
	client, err := p.inCluster()
	if err != nil {
		return err
	}
	api, err := client.Definitions()
	if err != nil {
		return err
	}
	c := &cleanupRun{p: p, api: api, namespace: namespace, service: name, definitions: strings.Split(definitions, ",")}
	return c.run(ctx)
}

// cleanupRun is one run of cleanup.
type cleanupRun struct {
	p   *program
	api *kube.Definitions
	// namespace and service name the Service of the release's webhook.
	namespace, service string
	definitions        []string
}

// run tries until no definition names the webhook, for cleanupTime. Then the
// failure is the operator's, whom Helm tells of it.
func (c *cleanupRun) run(ctx context.Context) error {
	last := c.p.clock.Now().Add(cleanupTime)
	retry := backoff{}
	var said condition
	for {
		err := c.look(ctx)
		if err == nil {
			return nil
		}
		if ctx.Err() == nil && c.p.clock.Now().Before(last) {
			if said.changed(err.Error()) {
				c.p.log.WarnContext(ctx, "the definitions are not clean yet", slog.String(catalog.KeyReason, err.Error()))
			}
			if retry.wait(ctx, c.p.clock) == nil {
				continue
			}
		}
		return fmt.Errorf("a definition may still name the conversion webhook %s/%s, which kubectl replace of ruralz-crds.yaml takes out: %w", c.namespace, c.service, err)
	}
}

// look takes the webhook out of each definition that names it, and returns
// what kept it from one.
func (c *cleanupRun) look(ctx context.Context) error {
	var errs []error
	for _, name := range c.definitions {
		def, err := c.api.Get(ctx, name)
		if errors.Is(err, kube.ErrNoDefinition) || err == nil && !def.Webhook.LeadsTo(c.namespace, c.service) {
			continue
		}
		if err == nil {
			_, err = c.api.Convert(ctx, kube.ConversionManager, def, nil)
		}
		if errors.Is(err, kube.ErrChanged) {
			// The next look reads it again before it writes.
			err = fmt.Errorf("the CustomResourceDefinition %s: %w", name, err)
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		c.p.log.InfoContext(ctx, "conversion webhook taken out", slog.String(catalog.KeyResourceName, name))
	}
	return errors.Join(errs...)
}
