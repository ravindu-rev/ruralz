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
	"time"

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
// missing fails the Job, which shows the operator what to do. Where no replica
// joins, such a pod already runs a new replica, and the Job only removes the
// member that was there before it.
func (p *program) replace(ctx context.Context, args []string) error {
	var o jobOptions
	var peers string
	if err := parse(args, func(fs *flag.FlagSet) {
		o.define(fs)
		fs.StringVar(&peers, "peers", "", "host name of the headless Service")
	}, flagJoinSecret); err != nil {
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
	switch {
	case r.o.joinSecret == "":
		errs = append(errs, r.removeSuperseded(ctx, api, pods))
	case len(needy) > 0:
		errs = append(errs, r.renew(ctx, api))
	}
	return errors.Join(errs...)
}

// needy returns the pods that wait and cannot join with the token they
// have, and the join Secret that says so. Where no replica joins it returns
// none.
func (r *replaceRun) needy(ctx context.Context, pods []replicaPod) ([]replicaPod, kube.DataObject, error) {
	waiting := slices.DeleteFunc(slices.Clone(pods), func(p replicaPod) bool { return !p.waits() })
	if len(waiting) == 0 || r.o.joinSecret == "" {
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
		for _, m := range r.at(pod, members) {
			if m.alive(pod.since, now) {
				return fmt.Errorf("pod %s waits for a join token, but replica %s runs at its address and is not removed", pod.Name, m.ServerID)
			}
			if err := r.remove(ctx, api, pod, m); err != nil {
				return err
			}
		}
	}
	return r.giveToken(ctx, api, secret, pod)
}

// removeSuperseded removes, for each pod, the members at its address that went
// silent while another one reports from there: a pod that lost its volume
// starts as a new replica, which the deployment takes in by itself, and the one
// before it stays a member until it is removed. While none reports from there,
// the silent one may be the replica that the pod runs.
func (r *replaceRun) removeSuperseded(ctx context.Context, api *restAPI, pods []replicaPod) error {
	members, err := api.members(ctx)
	if err != nil {
		return err
	}
	now := r.p.clock.Now()
	runs := func(m member) bool { return m.alive(time.Time{}, now) }
	var errs []error
	for _, pod := range pods {
		at := r.at(pod, members)
		if !slices.ContainsFunc(at, runs) {
			continue
		}
		for _, m := range at {
			if !runs(m) {
				errs = append(errs, r.remove(ctx, api, pod, m))
			}
		}
	}
	return errors.Join(errs...)
}

// at returns the members at the address of a pod.
func (r *replaceRun) at(pod replicaPod, members []member) []member {
	address := net.JoinHostPort(pod.Name+"."+r.peers, portPeer)
	return slices.DeleteFunc(slices.Clone(members), func(m member) bool { return m.Address != address })
}

// remove removes the member m, which is not the replica of its pod any more.
func (r *replaceRun) remove(ctx context.Context, api *restAPI, pod replicaPod, m member) error {
	if err := api.remove(ctx, m.ServerID); err != nil {
		return fmt.Errorf("pod %s: %w", pod.Name, err)
	}
	r.p.log.InfoContext(ctx, "replica removed", slog.String(catalog.KeyServerID, m.ServerID), slog.String(catalog.KeyAddress, m.Address))
	return nil
}

// names lists the pods' names.
func names(pods []replicaPod) string {
	out := make([]string, len(pods))
	for i, p := range pods {
		out[i] = "pod " + p.Name
	}
	return strings.Join(out, ", ")
}
