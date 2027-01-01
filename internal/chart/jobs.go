// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package chart

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/kube"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// Names of the init containers of a ruralz-control pod.
const (
	containerVolume = "volume"
	containerJoin   = "join"
)

// Keys of the ConfigMaps the Jobs write.
const (
	// pinServerCA and pinTrustRoot are the fingerprint ConfigMap's keys,
	// which a Node reads as files beside its Enrollment token.
	pinServerCA  = "serverCaSha256"
	pinTrustRoot = "trustRootSha256"
	// markerInstalled is the install marker's time; markerJoined says that
	// every replica of the install joined.
	markerInstalled = "installedAt"
	markerJoined    = "joined"
)

const (
	// conflictTries is how often a write that lost to another writer is
	// made again on the object as it is then.
	conflictTries = 5
	// expiryMargin is how long after its expiry a token counts as expired
	// for the Jobs: join stopped using it minValidity before, and the pod's
	// status has said since whether it joined.
	expiryMargin = time.Minute
	// maxCredential bounds a credential file.
	maxCredential = 4 << 10
)

// jobOptions are the flags that the bootstrap Job and the replacement Job of
// either role take, and the marker, which a release of relays does not have.
type jobOptions struct {
	statefulSet string
	selector    string
	labels      string
	// joinSecret is empty where no replica joins, with the Control Store in
	// PostgreSQL.
	joinSecret string
	pins       string
	marker     string
	credential string
	standing   string
}

// flagJoinSecret is the one flag of the Jobs that may be left out.
const flagJoinSecret = "join-secret"

// withoutJoins is the optional flag of a Job of replicas.
func withoutJoins() []string { return []string{flagJoinSecret} }

// define declares the flags of every Job.
func (o *jobOptions) define(fs *flag.FlagSet) {
	fs.StringVar(&o.statefulSet, "statefulset", "", "name of the ruralz-control StatefulSet")
	fs.StringVar(&o.selector, "selector", "", "label selector of its pods")
	fs.StringVar(&o.labels, "labels", "", "labels of the objects the Job creates, KEY=VALUE separated by commas")
	fs.StringVar(&o.joinSecret, flagJoinSecret, "", "name of the Secret of the pods' join tokens; none where no replica joins")
	fs.StringVar(&o.pins, "pins", "", "name of the ConfigMap of the fingerprints that pin the Nodes' first dial")
	fs.StringVar(&o.credential, "credential", "", "file of the credential for the REST API")
	fs.StringVar(&o.standing, "replacement-secret", "", "name of the Secret of the replacement Job's API token")
}

// defineMarker declares the flag of the Jobs of replicas alone.
func (o *jobOptions) defineMarker(fs *flag.FlagSet) {
	fs.StringVar(&o.marker, "marker", "", "name of the install marker ConfigMap")
}

// job is one run of the bootstrap Job or of a replacement Job.
type job struct {
	p *program
	o jobOptions
	k *kube.Chart
}

// newJob returns the run of a Job in its pod.
func (p *program) newJob(o jobOptions) (*job, error) {
	labels := map[string]string{}
	for term := range strings.SplitSeq(o.labels, ",") {
		k, v, ok := strings.Cut(term, "=")
		if !ok || k == "" {
			return nil, usagef("--labels: %q is not KEY=VALUE", term)
		}
		labels[k] = v
	}
	client, err := p.inCluster()
	if err != nil {
		return nil, err
	}
	k, err := client.Chart(labels)
	if err != nil {
		return nil, err
	}
	return &job{p: p, o: o, k: k}, nil
}

// replicaPod is one ruralz-control pod as the Jobs see it.
type replicaPod struct {
	kube.Pod
	ordinal int
	// report is what its volume container reported, and since is when; its
	// Outcome is empty before that ended.
	report volumeReport
	since  time.Time
	// join is its join container.
	join kube.InitContainer
	// refused is the hash of the join token its join container reported
	// refused last.
	refused string
	// relay is the server ID of the relay on its volume, as the container that
	// found or joined it reported; a replica has none.
	relay string
}

// waits reports whether the pod waits for a join token.
func (r replicaPod) waits() bool {
	return r.report.Outcome == outcomeJoin && !r.join.Done && !r.Deleting
}

// joined reports whether the pod's replica needs no join token any more.
func (r replicaPod) joined() bool {
	return (r.report.Outcome == outcomeServe || (r.report.Outcome == outcomeJoin && r.join.Done)) && !r.Deleting
}

// replicas lists the StatefulSet's pods, the ready ones first.
func (j *job) replicas(ctx context.Context) ([]replicaPod, error) {
	pods, err := j.k.Pods(ctx, j.o.selector)
	if err != nil {
		return nil, err
	}
	var out []replicaPod
	for _, p := range pods {
		ordinal, err := ordinalOf(p.Name)
		if err != nil || p.Name != j.podName(ordinal) {
			continue
		}
		r := replicaPod{Pod: p, ordinal: ordinal, join: p.Init[containerJoin]}
		if v := p.Init[containerVolume]; v.Done {
			// A message that is no report, as of a container whose record the
			// kubelet lost, leaves the pod without one.
			var rep volumeReport
			if json.Unmarshal([]byte(v.Message), &rep) == nil {
				r.report, r.since = rep, v.Finished
			}
		}
		var jr joinReport
		if json.Unmarshal([]byte(r.join.Message), &jr) == nil {
			r.refused = jr.Refused
		}
		if id := cmp.Or(r.report.ServerID, jr.ServerID); r.joined() && controlstore.ServerID(id).Validate() == nil {
			r.relay = id
		}
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b replicaPod) int {
		if a.Ready != b.Ready {
			if a.Ready {
				return -1
			}
			return 1
		}
		return cmp.Compare(a.ordinal, b.ordinal)
	})
	return out, nil
}

// podName returns the name of the StatefulSet's pod ordinal.
func (j *job) podName(ordinal int) string { return fmt.Sprintf("%s-%d", j.o.statefulSet, ordinal) }

// joinedOf returns the pods whose replica serves or is about to, which can
// answer the REST API.
func joinedOf(pods []replicaPod) []replicaPod {
	return slices.DeleteFunc(slices.Clone(pods), func(p replicaPod) bool { return !p.joined() })
}

// credential reads the credential for the REST API; "" when the file does
// not exist, as of a Secret the operator has not created.
func (j *job) credential() (string, error) {
	b, err := os.ReadFile(j.o.credential)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("the credential: %w", err)
	}
	s := strings.TrimSpace(string(b))
	if len(s) > maxCredential || strings.ContainsFunc(s, func(r rune) bool { return r <= ' ' || r > '~' }) {
		return "", fmt.Errorf("the credential: %s holds no single token", j.o.credential)
	}
	return s, nil
}

// api returns the REST API of pods under the credential, trusting the
// server CA the fingerprint ConfigMap pins.
func (j *job) api(credential string, pins kube.DataObject, pods []replicaPod) *restAPI {
	return &restAPI{p: j.p, credential: credential, serverCA: pins.Data[pinServerCA], pods: pods}
}

// writePins makes the fingerprint ConfigMap hold t.
func (j *job) writePins(ctx context.Context, pins kube.DataObject, t trust) error {
	want := map[string]string{pinServerCA: t.ServerCA, pinTrustRoot: t.TrustRoot}
	return j.write(ctx, pins, func(o *kube.DataObject) bool {
		changed := false
		for k, v := range want {
			changed = changed || o.Data[k] != v
			o.Data[k] = v
		}
		return changed
	})
}

// write changes o and writes it, starting over from the object as it is
// when another writer came first; change reports whether there is
// something to write.
func (j *job) write(ctx context.Context, o kube.DataObject, change func(*kube.DataObject) bool) error {
	for try := 1; ; try++ {
		if !change(&o) {
			return nil
		}
		_, err := j.k.Put(ctx, o)
		if err == nil {
			j.p.log.InfoContext(ctx, "object written", slog.String(catalog.KeyResourceKind, string(o.Kind)), slog.String(catalog.KeyResourceName, o.Name))
			return nil
		}
		if !errors.Is(err, kube.ErrConflict) || try == conflictTries {
			return err
		}
		if o, err = j.k.Get(ctx, o.Kind, o.Name); err != nil {
			return err
		}
	}
}

// verdict is what a waiting pod's value in the join Secret calls for.
type verdict int

const (
	// verdictKeep: the pod can still join with the token it has.
	verdictKeep verdict = iota
	// verdictRenew: the run of the join container the token was for ended,
	// so the token may be used: the pod gets another one. The member at the
	// pod's address stays, since that run may have completed the join.
	verdictRenew
	// verdictReplace: the pod did not join with the token and never will. A
	// member at the pod's address, for which the leader refuses any token,
	// is not this pod's: it is removed before another token is minted.
	verdictReplace
)

// judge returns the verdict on value, a waiting pod's in the join Secret,
// "" when it has none.
func judge(value string, pod replicaPod, now time.Time) verdict {
	rec, err := parseRecord(value)
	if err != nil || rec.Token == "" {
		return verdictReplace
	}
	switch {
	case rec.PodUID != "" && rec.PodUID != pod.UID,
		!now.Before(rec.Expires.Add(expiryMargin)),
		pod.refused == fingerprint([]byte(rec.Token)):
		return verdictReplace
	case rec.JoinRestarts != pod.join.Run:
		return verdictRenew
	default:
		return verdictKeep
	}
}

// needy returns the pods that wait and cannot join with the token they have by
// verdict, and the join Secret that says so. Where no replica joins it returns
// none.
func (j *job) needy(ctx context.Context, pods []replicaPod, judge func(value string, pod replicaPod, now time.Time) verdict) ([]replicaPod, kube.DataObject, error) {
	waiting := slices.DeleteFunc(slices.Clone(pods), func(p replicaPod) bool { return !p.waits() })
	if len(waiting) == 0 || j.o.joinSecret == "" {
		return nil, kube.DataObject{}, nil
	}
	secret, err := j.k.Get(ctx, kube.KindSecret, j.o.joinSecret)
	if err != nil {
		return nil, kube.DataObject{}, err
	}
	now := j.p.clock.Now()
	return slices.DeleteFunc(waiting, func(p replicaPod) bool { return judge(secret.Data[p.Name], p, now) == verdictKeep }), secret, nil
}

// names lists the pods' names.
func names(pods []replicaPod) string {
	out := make([]string, len(pods))
	for i, p := range pods {
		out[i] = "pod " + p.Name
	}
	return strings.Join(out, ", ")
}

// giveToken mints a join token for pod and stores it in the join Secret.
func (j *job) giveToken(ctx context.Context, api *restAPI, secret kube.DataObject, pod replicaPod) error {
	rec, err := api.mint(ctx, pod)
	if err != nil {
		return err
	}
	return j.storeToken(ctx, secret, pod, rec)
}

// storeToken stores pod's join token in the join Secret.
func (j *job) storeToken(ctx context.Context, secret kube.DataObject, pod replicaPod, rec joinRecord) error {
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	j.p.log.InfoContext(ctx, "join token minted", slog.String(catalog.KeyResourceName, pod.Name), slog.Time(catalog.KeyNotAfter, rec.Expires))
	return j.write(ctx, secret, func(o *kube.DataObject) bool {
		o.Data[pod.Name] = string(b)
		return true
	})
}
