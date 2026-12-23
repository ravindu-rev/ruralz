// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package chart

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/kube"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// replace is the replacement Job, run every minute. Before the install
// marker exists it has nothing to do. With its standing credential, an API
// token an admin issued, it writes the fingerprints Ruralz Control reports
// to the fingerprint ConfigMap when they differ, as after a rebuild, and
// gives each pod that waits on an empty volume a join token it can use,
// after removing the member that still holds the pod's address, the
// replica whose volume is gone. A pod that waits while the credential is
// missing fails the Job, which shows the operator what to do.
func (p *program) replace(ctx context.Context, args []string) error {
	var o jobOptions
	var peers string
	if err := parse(args, func(fs *flag.FlagSet) {
		o.define(fs)
		fs.StringVar(&peers, "peers", "", "host name of the headless Service")
	}); err != nil {
		return err
	}
	j, err := p.newJob(o)
	if err != nil {
		return err
	}
	return (&replaceRun{job: j, peers: peers}).run(ctx)
}

// replaceRun is one run of replace.
type replaceRun struct {
	*job
	peers string
}

// run does what one minute's run finds to do. A failure of one part does
// not keep it from the others.
func (r *replaceRun) run(ctx context.Context) error {
	marker, err := r.k.Get(ctx, kube.KindConfigMap, r.o.marker)
	if err != nil {
		return err
	}
	if !marker.Exists() {
		r.p.log.InfoContext(ctx, "nothing to do before the install marker exists")
		return nil
	}
	pods, err := r.replicas(ctx)
	if err != nil {
		return err
	}
	needy, _, err := r.needy(ctx, pods)
	if err != nil {
		return err
	}
	credential, err := r.credential()
	if err != nil {
		return err
	}
	if credential == "" {
		if len(needy) == 0 {
			return nil
		}
		return fmt.Errorf("%s waits for a join token, which takes an API token of an admin in the Secret %s", names(needy), r.o.standing)
	}
	pins, err := r.k.Get(ctx, kube.KindConfigMap, r.o.pins)
	if err != nil {
		return err
	}
	api := r.api(credential, pins, joinedOf(pods))
	var errs []error
	if t, err := api.trust(ctx); err != nil {
		errs = append(errs, err)
	} else if err := r.writePins(ctx, pins, t); err != nil {
		errs = append(errs, err)
	}
	if len(needy) > 0 {
		errs = append(errs, r.renew(ctx, api))
	}
	return errors.Join(errs...)
}

// needy returns the pods that wait and cannot join with the token they
// have, and the join Secret that says so.
func (r *replaceRun) needy(ctx context.Context, pods []replicaPod) ([]replicaPod, kube.DataObject, error) {
	waiting := slices.DeleteFunc(slices.Clone(pods), func(p replicaPod) bool { return !p.waits() })
	if len(waiting) == 0 {
		return nil, kube.DataObject{}, nil
	}
	secret, err := r.k.Get(ctx, kube.KindSecret, r.o.joinSecret)
	if err != nil {
		return nil, kube.DataObject{}, err
	}
	now := r.p.clock.Now()
	return slices.DeleteFunc(waiting, func(p replicaPod) bool { return judge(secret.Data[p.Name], p, now) == verdictKeep }), secret, nil
}

// renew gives the needy pods tokens they can use. It lists the members
// first and only then looks at the pods and their tokens again: while a
// listed member holds a pod's address, the leader refuses every token for
// it, so a pod that still waits on a token it cannot use has not joined as
// that member.
func (r *replaceRun) renew(ctx context.Context, api *restAPI) error {
	members, err := api.members(ctx)
	if err != nil {
		return err
	}
	pods, err := r.replicas(ctx)
	if err != nil {
		return err
	}
	needy, secret, err := r.needy(ctx, pods)
	if err != nil {
		return err
	}
	var errs []error
	for _, pod := range needy {
		if err := r.renewOne(ctx, api, members, secret, pod); err != nil {
			errs = append(errs, err)
			continue
		}
		if secret, err = r.k.Get(ctx, kube.KindSecret, r.o.joinSecret); err != nil {
			return errors.Join(append(errs, err)...)
		}
	}
	return errors.Join(errs...)
}

// renewOne gives the needy pod a token. Unless only its container started
// again, it first removes the member that held the pod's address.
func (r *replaceRun) renewOne(ctx context.Context, api *restAPI, members []member, secret kube.DataObject, pod replicaPod) error {
	now := r.p.clock.Now()
	if judge(secret.Data[pod.Name], pod, now) == verdictReplace {
		address := net.JoinHostPort(pod.Name+"."+r.peers, portPeer)
		for _, m := range members {
			if m.Address != address {
				continue
			}
			if m.alive(pod.since, now) {
				return fmt.Errorf("pod %s waits for a join token, but replica %s runs at its address and is not removed", pod.Name, m.ServerID)
			}
			if err := api.remove(ctx, m.ServerID); err != nil {
				return fmt.Errorf("pod %s: %w", pod.Name, err)
			}
			r.p.log.InfoContext(ctx, "replica removed", slog.String(catalog.KeyServerID, m.ServerID), slog.String(catalog.KeyAddress, m.Address))
		}
	}
	return r.giveToken(ctx, api, secret, pod)
}

// names lists the pods' names.
func names(pods []replicaPod) string {
	out := make([]string, len(pods))
	for i, p := range pods {
		out[i] = "pod " + p.Name
	}
	return strings.Join(out, ", ")
}
