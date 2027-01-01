// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package chart

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"time"

	"github.com/ravindu-rev/ruralz/internal/kube"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// bootstrap brings up an install, once: with the bootstrap credential it
// reads the fingerprints of the trust root and the server CA from ordinal
// 0 and writes them to the fingerprint ConfigMap, mints a join token for
// each further ordinal into the join Secret and writes the install marker.
// Then it stays until every ordinal joined, minting again for a pod whose
// token expired, was refused or was used by a join that did not complete,
// and records in the marker that all joined. With that record it has
// nothing to do; without it, a run that starts again continues. Where no
// replica joins it reads the fingerprints from any of them, mints nothing and
// waits for none.
func (p *program) bootstrap(ctx context.Context, args []string) error {
	var o jobOptions
	var n int
	if err := parse(args, func(fs *flag.FlagSet) {
		o.define(fs)
		o.defineMarker(fs)
		fs.IntVar(&n, "replicas", 0, "number of ruralz-control replicas")
	}, withoutJoins); err != nil {
		return err
	}
	if n < 1 {
		return usagef("--replicas must be at least 1")
	}
	j, err := p.newJob(o)
	if err != nil {
		return err
	}
	return (&bootstrapRun{job: j, n: n}).run(ctx)
}

// bootstrapRun is one run of bootstrap for an install of n replicas.
type bootstrapRun struct {
	*job
	n     int
	waits condition
}

// errCredential reports a bootstrap credential Ruralz Control refused.
var errCredential = errors.New("the bootstrap credential is refused")

// run retries each step until it succeeds: the replicas start beside the
// Job, so at first none answers.
func (b *bootstrapRun) run(ctx context.Context) error {
	retry := backoff{}
	for {
		done, err := b.step(ctx)
		switch {
		case done:
			return nil
		case ctx.Err() != nil:
			return errors.Join(ctx.Err(), err)
		case errors.Is(err, errCredential):
			return err
		case err != nil:
			if b.waits.changed(err.Error()) {
				b.p.log.WarnContext(ctx, "the install is not complete yet", slog.String(catalog.KeyReason, err.Error()))
			}
			if err := retry.wait(ctx, b.p.clock); err != nil {
				return err
			}
		default:
			retry = backoff{}
			if err := b.p.clock.Sleep(ctx, watchInterval); err != nil {
				return err
			}
		}
	}
}

// step takes the install as far as it can go now and reports whether it is
// complete. It derives what to do from the objects, so it may stop and
// start again anywhere.
func (b *bootstrapRun) step(ctx context.Context) (bool, error) {
	marker, err := b.k.Get(ctx, kube.KindConfigMap, b.o.marker)
	if err != nil {
		return false, err
	}
	if marker.Data[markerJoined] == "true" {
		b.p.log.InfoContext(ctx, "the install is complete")
		return true, nil
	}
	pods, err := b.replicas(ctx)
	if err != nil {
		return false, err
	}
	pins, err := b.k.Get(ctx, kube.KindConfigMap, b.o.pins)
	if err != nil {
		return false, err
	}
	credential, err := b.credential()
	if err != nil {
		return false, err
	}
	if credential == "" {
		return false, fmt.Errorf("the bootstrap credential file %s does not exist", b.o.credential)
	}
	api := b.api(credential, pins, joinedOf(pods))
	waiting := b.waiting(pods)
	if !marker.Exists() {
		t, err := api.trust(ctx)
		if err != nil {
			return false, b.refusal(err, waiting)
		}
		if err := b.writePins(ctx, pins, t); err != nil {
			return false, err
		}
	}
	for _, pod := range waiting {
		if pod.ordinal == 0 {
			continue
		}
		secret, err := b.k.Get(ctx, kube.KindSecret, b.o.joinSecret)
		if err != nil {
			return false, err
		}
		if judge(secret.Data[pod.Name], pod, b.p.clock.Now()) == verdictKeep {
			continue
		}
		if err := b.giveToken(ctx, api, secret, pod); err != nil {
			return false, b.refusal(err, waiting)
		}
	}
	joined := len(waiting) == 0
	if !joined && b.waits.changed(names(waiting)) {
		b.p.log.InfoContext(ctx, "waiting for the replicas to join", slog.String(catalog.KeyResourceName, names(waiting)))
	}
	if joined || !marker.Exists() {
		if err := b.write(ctx, marker, func(o *kube.DataObject) bool {
			if o.Data[markerInstalled] == "" {
				o.Data[markerInstalled] = b.p.clock.Now().UTC().Format(time.RFC3339)
			}
			if joined {
				o.Data[markerJoined] = "true"
			}
			return true
		}); err != nil {
			return false, err
		}
	}
	if joined {
		b.p.log.InfoContext(ctx, "the install is complete")
	}
	return joined, nil
}

// waiting returns the install's replicas that have not joined, by ordinal.
// One whose pod does not exist yet has no UID: any pod of its name may use
// a token minted for it. Where no replica joins it returns none.
func (b *bootstrapRun) waiting(pods []replicaPod) []replicaPod {
	if b.o.joinSecret == "" {
		return nil
	}
	var out []replicaPod
	for ordinal := range b.n {
		pod := replicaPod{Pod: kube.Pod{Name: b.podName(ordinal)}, ordinal: ordinal}
		if i := slices.IndexFunc(pods, func(p replicaPod) bool { return p.ordinal == ordinal }); i >= 0 {
			pod = pods[i]
		}
		if !pod.joined() {
			out = append(out, pod)
		}
	}
	return out
}

// refusal returns err, or errCredential when Ruralz Control answered that
// the credential is not valid: it expired, served its purpose, or the
// deployment is not the one it was made for. No later try succeeds then.
func (b *bootstrapRun) refusal(err error, waiting []replicaPod) error {
	if !hasStatus(err, http.StatusUnauthorized) {
		return err
	}
	if len(waiting) == 0 {
		return fmt.Errorf("%w: %w", errCredential, err)
	}
	return fmt.Errorf("%w while %s waits to join, which the replacement Job completes with an API token in the Secret %s: %w", errCredential, names(waiting), b.o.standing, err)
}
