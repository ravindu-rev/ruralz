// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package chart

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/kube"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/ulid"
)

const (
	// maxLost bounds the lost relays kept for one pod, the newest ones: as many
	// as a deployment has relays.
	maxLost = 64
	// strangerAge is how long after its join a silent relay that no pod reports
	// is worth a word: the pod that joined as it has reported it by then.
	strangerAge = 2 * time.Minute
)

// replaceRelays is the replacement Job of a release of relays, run every
// minute. At the home Region's REST API, with the API token and the certificate
// authority of one Secret, it keeps the fingerprint ConfigMap current, removes
// the relays whose volume is gone, and gives each pod that waits on an empty
// volume a join token for the release's Clusters. A pod that waits while the
// Secret is missing fails the Job, which shows the operator what to do.
//
// The release's relays advertise one address together, and relays of other
// releases are on record beside them, so the Job goes by server IDs alone: it
// writes down which relay each pod's volume holds, and removes one only once the
// pod reports that its volume does not hold it any more. A silent relay at the
// release's address that it never wrote down stays: its log names it, and the
// operator decides.
func (p *program) replaceRelays(ctx context.Context, args []string) error {
	var o jobOptions
	var r relaysRun
	var home, clusters string
	if err := parse(args, func(fs *flag.FlagSet) {
		o.define(fs)
		fs.StringVar(&home, "home", "", "address of the home Region's REST API, https://HOST:PORT")
		fs.StringVar(&r.caFile, "ca-file", "", "file of the certificate authority of that address")
		fs.StringVar(&clusters, "clusters", "", "Clusters that the join tokens name, separated by commas")
		fs.StringVar(&r.advertise, "advertise", "", "address that the release's relays advertise, HOST:8091")
		fs.StringVar(&r.record, "record", "", "name of the ConfigMap that says which relay each pod's volume holds")
	}, nil); err != nil {
		return err
	}
	r.clusters = strings.Split(clusters, ",")
	var err error
	if r.base, err = homeAddress(home); err != nil {
		return err
	}
	if r.job, err = p.newJob(o); err != nil {
		return err
	}
	return r.run(ctx)
}

// relaysRun is one run of replace-relays.
type relaysRun struct {
	*job
	// base is the address of the home Region's REST API, and caFile holds its
	// certificate authority.
	base, caFile string
	clusters     []string
	advertise    string
	record       string
}

// run does what one minute's run finds to do. Once the home Region has taken the
// credential, a failure of one part does not keep it from the others.
func (r *relaysRun) run(ctx context.Context) error {
	pods, err := r.replicas(ctx)
	if err != nil {
		return err
	}
	// First, whatever else is missing: a pod's status is the only place that says
	// which relay its volume holds.
	volumes, err := r.writeDown(ctx, pods)
	if err != nil {
		return err
	}
	needy, secret, err := r.needy(ctx, pods, r.judge)
	if err != nil {
		return err
	}
	api, exists, err := r.home(r.base, r.caFile)
	if err != nil {
		return err
	}
	if !exists {
		if len(needy) == 0 {
			return nil
		}
		return fmt.Errorf("%s waits for a join token, which takes the Secret %s with the key %s, an API token of an admin of the home Region, and the key %s, the certificate authority of its REST API", names(needy), r.o.standing, secretToken, secretCA)
	}
	t, err := api.trust(ctx)
	if pointless(err) {
		return err
	}
	if err == nil {
		err = r.keepPins(ctx, t)
	}
	return errors.Join(err, r.removeLost(ctx, api, pods, volumes), r.renew(ctx, api, needy, secret))
}

// pointless reports whether each further call of the run would fail as err did:
// nothing answered, or what did is no REST API or does not take the credential.
func pointless(err error) bool {
	var answer *problemError
	return err != nil && (!errors.As(err, &answer) || answer.status < http.StatusBadRequest || answer.status == http.StatusUnauthorized)
}

// judge is judge for the token of a relay: one that admits a replica, or that
// does not name each of the release's Clusters, is as good as none.
func (r *relaysRun) judge(value string, pod replicaPod, now time.Time) verdict {
	if v := judge(value, pod, now); v != verdictKeep {
		return v
	}
	rec, err := parseRecord(value)
	if err != nil {
		return verdictReplace
	}
	if t, err := readToken(rec.Token); err != nil || t.Role != roleRelay || t.lacks(r.clusters) != "" {
		return verdictReplace
	}
	return verdictKeep
}

// keepPins makes the fingerprint ConfigMap hold t.
func (r *relaysRun) keepPins(ctx context.Context, t trust) error {
	pins, err := r.k.Get(ctx, kube.KindConfigMap, r.o.pins)
	if err != nil {
		return err
	}
	return r.writePins(ctx, pins, t)
}

// renew gives the needy pods join tokens.
func (r *relaysRun) renew(ctx context.Context, api *homeAPI, needy []replicaPod, secret kube.DataObject) error {
	var errs []error
	for _, pod := range needy {
		rec, err := api.mint(ctx, pod, r.clusters)
		if err == nil {
			err = r.storeToken(ctx, secret, pod, rec)
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if secret, err = r.k.Get(ctx, kube.KindSecret, r.o.joinSecret); err != nil {
			return errors.Join(append(errs, err)...)
		}
	}
	return errors.Join(errs...)
}

// removeLost removes at the home Region the relays whose volume is gone, and
// names in the log each silent one at the release's address that is neither on a
// volume of the release nor known to have been on one.
func (r *relaysRun) removeLost(ctx context.Context, api *homeAPI, pods []replicaPod, volumes map[string]volumeRecord) error {
	relays, err := api.relays(ctx)
	if err != nil {
		return err
	}
	now := r.p.clock.Now()
	onRecord := make(map[string]member, len(relays))
	for _, relay := range relays {
		onRecord[relay.ServerID] = relay
	}
	// since is when a pod reported its volume, zero for one that is away.
	since := make(map[string]time.Time, len(pods))
	for _, pod := range pods {
		since[pod.Name] = pod.since
	}
	known := map[string]bool{}
	var gone []string
	var errs []error
	for _, name := range slices.Sorted(maps.Keys(volumes)) {
		known[volumes[name].ServerID] = true
		for _, id := range volumes[name].Lost {
			known[id] = true
			// Only what the home Region has on record as a relay: the ConfigMap
			// alone gives no right over a replica.
			if relay, ok := onRecord[id]; ok {
				if relay.alive(since[name], now) {
					errs = append(errs, fmt.Errorf("relay %s, which the volume of pod %s held before, still reports to the home Region and is not removed", id, name))
					continue
				}
				if err := api.remove(ctx, id); err != nil {
					errs = append(errs, fmt.Errorf("pod %s: %w", name, err))
					continue
				}
				r.p.log.InfoContext(ctx, "relay removed", slog.String(catalog.KeyServerID, id), slog.String(catalog.KeyAddress, relay.Address), slog.String(catalog.KeyResourceName, name))
			}
			gone = append(gone, id)
		}
	}
	for _, relay := range relays {
		if !known[relay.ServerID] && relay.Address == r.advertise && !relay.alive(time.Time{}, now) && now.Sub(joinedAt(relay.ServerID)) >= strangerAge {
			r.p.log.WarnContext(ctx, "a silent relay at this release's address was on none of its volumes as far as they were written down; if no release runs it, DELETE /api/v1/replicas/SERVER_ID at the home Region removes it",
				slog.String(catalog.KeyServerID, relay.ServerID), slog.String(catalog.KeyAddress, relay.Address))
		}
	}
	if len(gone) > 0 {
		errs = append(errs, r.forget(ctx, gone))
	}
	return errors.Join(errs...)
}

// joinedAt returns when a relay joined: the leader makes its server ID, a ULID,
// as it takes the relay in. An ID of any other form tells no time, and the zero
// one stands for long ago.
func joinedAt(serverID string) time.Time {
	id, err := ulid.Parse(serverID)
	if err != nil {
		return time.Time{}
	}
	return id.Time()
}

// volumeRecord is what the Job wrote down of one pod's volume.
type volumeRecord struct {
	// ServerID is the relay on it, empty before one joined.
	ServerID string `json:"serverId,omitempty"`
	// Lost are the relays that were on it and are not any more, the newest last,
	// until the home Region has removed them.
	Lost []string `json:"lost,omitempty"`
}

// readVolumes reads the ConfigMap's records by pod name. A text that is no
// record or no server ID counts as none.
func readVolumes(data map[string]string) map[string]volumeRecord {
	invalid := func(id string) bool { return controlstore.ServerID(id).Validate() != nil }
	out := make(map[string]volumeRecord, len(data))
	for name, text := range data {
		var v volumeRecord
		if json.Unmarshal([]byte(text), &v) != nil {
			v = volumeRecord{}
		}
		if invalid(v.ServerID) {
			v.ServerID = ""
		}
		v.Lost = slices.DeleteFunc(v.Lost, invalid)
		out[name] = v
	}
	return out
}

// storeVolumes writes the records into the ConfigMap's data, none for a volume
// of which nothing is known, and reports whether that changed it.
func storeVolumes(data map[string]string, volumes map[string]volumeRecord) bool {
	before := maps.Clone(data)
	clear(data)
	for name, v := range volumes {
		if v.ServerID == "" && len(v.Lost) == 0 {
			continue
		}
		b, _ := json.Marshal(v) // strings alone
		data[name] = string(b)
	}
	return !maps.Equal(before, data)
}

// note enters what the pods report. A volume holds one relay, which the pod
// that mounts it names, so the one written down before is lost when the pod
// names another one or finds the volume empty. A pod that has reported nothing,
// or that is being deleted, proves nothing.
func note(volumes map[string]volumeRecord, pods []replicaPod) {
	for _, pod := range pods {
		if pod.relay == "" && !pod.waits() {
			continue
		}
		v := volumes[pod.Name]
		if v.ServerID != "" && v.ServerID != pod.relay {
			v.Lost = append(v.Lost, v.ServerID)
		}
		v.ServerID = pod.relay
		volumes[pod.Name] = v
	}
	held := make(map[string]bool, len(volumes))
	for _, v := range volumes {
		held[v.ServerID] = true
	}
	for name, v := range volumes {
		// One that is on a volume again is not lost, such as that of another pod.
		v.Lost = slices.DeleteFunc(v.Lost, func(id string) bool { return held[id] })
		v.Lost = v.Lost[max(0, len(v.Lost)-maxLost):]
		volumes[name] = v
	}
}

// writeDown brings the ConfigMap up to date with what the pods report and
// returns its records.
func (r *relaysRun) writeDown(ctx context.Context, pods []replicaPod) (map[string]volumeRecord, error) {
	var volumes map[string]volumeRecord
	err := r.change(ctx, func(v map[string]volumeRecord) {
		note(v, pods)
		volumes = v
	})
	return volumes, err
}

// forget takes relays that the home Region does not have any more out of the
// records of lost ones.
func (r *relaysRun) forget(ctx context.Context, gone []string) error {
	return r.change(ctx, func(volumes map[string]volumeRecord) {
		for name, v := range volumes {
			v.Lost = slices.DeleteFunc(v.Lost, func(id string) bool { return slices.Contains(gone, id) })
			volumes[name] = v
		}
	})
}

// change changes the records of the ConfigMap as it is.
func (r *relaysRun) change(ctx context.Context, edit func(map[string]volumeRecord)) error {
	o, err := r.k.Get(ctx, kube.KindConfigMap, r.record)
	if err != nil {
		return err
	}
	return r.write(ctx, o, func(o *kube.DataObject) bool {
		volumes := readVolumes(o.Data)
		edit(volumes)
		return storeVolumes(o.Data, volumes)
	})
}
