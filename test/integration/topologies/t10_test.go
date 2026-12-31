// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && linux

package topologies_test

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/adminapi"
	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/testkit/faultproxy"
	"github.com/ravindu-rev/ruralz/internal/testkit/topology"
)

// TestT10 is a managed Ruralz Control with self-hosted Nodes
// (docs/operations/01-deployment-topologies.md "T10: hybrid managed Ruralz
// Control with self-hosted Nodes"): the managed side's replicas in one
// network, the customer's Nodes and State Store in another, and a path by
// which Nodes dial port 8091 as all that joins the two. The customer's forge
// and registry are in a third one, which the replicas reach and the Nodes do
// not. The customer holds the trust root, and leaves with a backup for a T3
// of its own while clients send requests.
func TestT10(t *testing.T) {
	set, ok := scenario(t, 14*time.Minute)
	if !ok {
		return
	}
	r := newRig(t, set, 16*time.Minute)
	managed, cell, tools := r.network(t, "managed"), r.network(t, "cell"), r.network(t, "tools")
	up := r.upstream(t, cell, "shop")
	f, g := newForge(t, r, tools.Addr()), newRegistry(t, r, tools)
	settings := f.settings(t, "shop.git") + g.settings(t)
	d := newDeployment(t, r, "managed", managed, settings)
	d.tools = tools
	repo := f.repository(d, "shop.git", "main")
	image := g.plugin(t)

	key, lost := r.Canary(), r.Canary()
	// releases commits a release and returns its Revision, which the
	// deployment that the forge tells has built.
	releases := func(t *testing.T, version, plan string) string {
		t.Helper()
		v := release{upstream: up.Addr(), key: key, second: lost, version: version, plugin: image}
		return repo.d.revision(t, prod, repo.push(t, "Release "+version, map[string]string{
			"bundle/ruralz.yaml":        v.bundle(),
			"control/environments.yaml": environment(prod, "{}"),
			"control/clusters.yaml":     cluster(euWest, prod, plan),
		}))
	}

	var (
		nodes []*topology.Node
		path  *faultproxy.Proxy
		// own is the customer's deployment, which takes the place of d.
		own  *deployment
		left export
		// second is the Revision the Nodes run when the customer leaves.
		first, second, third string
	)
	control := net.JoinHostPort(cell.Addr(), strconv.Itoa(topology.PortStream))
	enrolls := func(t *testing.T) {
		t.Helper()
		nodes = append(nodes, d.node(t, place{
			cluster: euWest, net: cell, store: "cell", control: control, env: []string{"GOMEMLIMIT=11981MiB"},
		}))
	}
	// leads has the address that the Nodes dial lead to other replicas.
	leads := func(t *testing.T, to ...*topology.Replica) {
		t.Helper()
		addrs := make([]string, 0, len(to))
		for _, c := range to {
			addrs = append(addrs, c.StreamAddr())
		}
		path.SetUpstreams(addrs[0], addrs[1:]...)
		goes(t, true, path)
		goes(t, false, path)
	}

	step(t, "the managed side", func(t *testing.T) {
		d.bootstrap(t, 2) // the customer signs its anchor set
		var err error
		if path, err = cell.StartBalancer(topology.PortStream, d.replicas[0].StreamAddr(), d.replicas[1].StreamAddr()); err != nil {
			t.Fatal(err)
		}
	})

	step(t, "a Node dials out", func(t *testing.T) {
		r.StartStateStore("cell", topology.StateStoreOptions{})
		first = releases(t, "1", atOnce)
		enrolls(t)
		r.serves(t, realTime, first, nodes...)
		r.answers(t, key, "1", nodes...)
		r.counts(t, key, nodes...)
		// Its Plugin came through Ruralz Control: it does not reach the
		// registry.
		r.blocks(t, key, nodes...)

		node, replica := nodes[0].Host(), d.replicas[0].Host()
		forge, err := url.Parse(f.URL("shop.git"))
		if err != nil {
			t.Fatal(err)
		}
		store, ok := nodes[0].StateStoreProxy("cell")
		if !ok {
			t.Fatal("the Node has no State Store")
		}
		for _, c := range []struct {
			name   string
			from   *topology.Host
			to     string
			joined bool
		}{
			{"a Node to what it dials", node, control, true},
			{"a Node to its State Store", node, store[0].Addr(), true},
			{"a Node to port 8091 of a replica", node, replica.Port(topology.PortStream), false},
			{"a Node to port 8090 of a replica", node, replica.Port(topology.PortAPI), false},
			{"a Node to the registry", node, g.Host(), false},
			{"a Node to the forge", node, forge.Host, false},
			{"a replica to the registry", replica, g.Host(), true},
			{"a replica to the forge", replica, forge.Host, true},
			{"a replica to the listener of a Node", replica, node.Port(httpPort), false},
			{"a replica to the admin port of a Node", replica, node.Port(9901), false},
			{"a replica to the State Store", replica, store[0].Addr(), false},
		} {
			conn, err := c.from.Dial(t.Context(), c.to)
			if err == nil {
				_ = conn.Close()
			}
			if c.joined && err != nil || !c.joined && !errors.Is(err, syscall.ENETUNREACH) {
				t.Errorf("%s: %v, want it joined: %t", c.name, err, c.joined)
			}
		}
	})

	// The customer has its backups encrypted to a key that it alone holds.
	private, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	reads := newKeyPair(t, r, "customer/backup", private)

	step(t, "a backup", func(t *testing.T) {
		job := d.invite(t, call{as: d.admin, stepUp: true}, "backup-job", everywhere(access.RoleAdmin))
		d.token(t, d.admin, job, "backup.create", "backup.revocation-list")

		// Without a key to encrypt it to there is none.
		file := filepath.Join(filepath.Dir(job.tokenFile), "unread.bak")
		res := job.ruralz(t, command{args: []string{"control", "backup", "--output-file", file}, want: 2})
		contains(t, "a backup without a recipient", res.Stderr, "RZ-CP-015")
		if _, err := os.Stat(file); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("a backup that was refused left %s: %v", file, err)
		}
		d.reconfigure(t, d.config+"backup:\n  recipientFiles: ["+reads.publicFile+"]\n")
		left = d.backup(t, job)

		// The token of the job is good for nothing else.
		res = job.ruralz(t, command{args: []string{"node", "list"}, want: 2})
		contains(t, "another command with the job's token", res.Stderr, "RZ-CP-007")
	})

	step(t, "what the backup does not hold", func(t *testing.T) {
		enrolls(t)
		r.serves(t, realTime, first, nodes...)
		second = releases(t, "2", atOnce)
		d.reaches(t, brisk, euWest, second, complete)
		r.serves(t, realTime, second, nodes...)
		d.revokes(t, lost, "a till was stolen", euWest)
		r.revoked(t, lost, nodes...)
		d.publishes(t, 2, nodes...)
	})

	l := r.startLoad(t, key, nodes...)

	step(t, "the customer restores the backup", func(t *testing.T) {
		r.catchesUp(t)
		own = &deployment{r: r, name: "own", net: cell, tools: tools, root: d.root}
		// The key-encryption key of the managed side opens the backup, and
		// one of the customer's own takes its place.
		own.configured(t, "previousKeyEncryptionKeyFile: "+d.kek+"\n"+settings)
		c := own.replica(t, false)
		restores := func(want int, args ...string) topology.CommandResult {
			t.Helper()
			return own.on(t, c, want, slices.Concat([]string{
				"control", "restore", left.file, "--data-dir", c.DataDir(), "--backup-key-file", reads.privateFile,
			}, args)...)
		}

		res := restores(0, "--prepare")
		var prepared struct {
			OnlineKey struct {
				ID string `json:"keyId"`
			} `json:"onlineKey"`
			AnchorSet        json.RawMessage `json:"anchorSet"`
			RetirementRecord json.RawMessage `json:"retirementRecord"`
		}
		if err := json.Unmarshal([]byte(res.Stdout), &prepared); err != nil {
			t.Fatalf("%v: %v", res, err)
		}
		contains(t, "ruralz control restore --prepare", res.Stderr, "prepared online key "+prepared.OnlineKey.ID, left.id)
		contains(t, "the anchor set to sign", string(prepared.AnchorSet), prepared.OnlineKey.ID)

		// No replica serves what is not restored yet.
		if err := c.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		<-c.Process().Done()
		stdout, stderr := c.Process().Output()
		if code := c.Process().State().ExitCode(); code != 2 {
			t.Fatalf("ruralz control serve before the restore exits with %d, want 2: %s%s", code, stdout, stderr)
		}
		contains(t, "ruralz control serve before the restore", string(stderr), "unfinished restore")

		// The holder of the trust root decides what takes the place of what,
		// and nobody else.
		completes := func(want int, by *trustRoot, name string) topology.CommandResult {
			t.Helper()
			return restores(want, "--advertise", c.PeerAddr(), "--revocation-list", left.revocations,
				"--anchor-set", by.sign(t, r, name+"/anchor-set", prepared.AnchorSet),
				"--retirement-record", by.sign(t, r, name+"/retirement-record", prepared.RetirementRecord))
		}
		res = completes(2, newTrustRoot(t, r, "stranger"), "stranger")
		contains(t, "a restore that somebody else signed", res.Stderr, "RZ-CP-015", "trust root")
		res = completes(0, own.root, "own")
		contains(t, "ruralz control restore", res.Stdout, "restored backup "+left.id, "with the Node revocation list, in the restore hold")
		own.serve(t, c)

		// The accounts of the backup stand with what their people know, and
		// none of their credentials does.
		token, err := os.ReadFile(d.admin.tokenFile)
		if err != nil {
			t.Fatal(err)
		}
		own.refused(t, call{method: http.MethodGet, path: "/api/v1/nodes", bearer: strings.TrimSpace(string(token))}, "RZ-CP-026")
		own.refused(t, call{method: http.MethodGet, path: "/api/v1/nodes", as: d.admin}, "RZ-CP-026")
		own.admin, own.security = own.returns(t, d.admin), own.returns(t, d.security)
		own.token(t, own.admin, own.admin)
		own.token(t, own.admin, own.security)

		s, err := own.store(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if s.Hold == nil || s.Hold.Reason != "restore" || s.Restore == nil || s.Restore.Backup != left.id || !s.Restore.RevocationList ||
			len(s.Retired) != 1 || s.Retired[0].StoreEpoch != s.Restore.RetiredStoreEpoch {
			t.Errorf("the restored Control Store is %+v, want one restored from %s that retires its deployment", s, left.id)
		}
	})

	step(t, "the Nodes move to it", func(t *testing.T) {
		before := []string{nodeID(t, nodes[0]), nodeID(t, nodes[1])}
		leads(t, own.replicas...)
		// The backup is older than the second Node, which has to enroll
		// again, and serves meanwhile.
		r.asksForToken(t, nodes[1])
		r.degradedFor(t, realTime, []string{detached}, nodes[1])
		r.serves(t, realTime, second, nodes...)
		if err := nodes[1].SetEnrollmentToken(own.nodeToken(t, euWest)); err != nil {
			t.Fatal(err)
		}
		own.adopts(t, adoption{Cluster: euWest, Adopted: second, Reported: []reported{{Digest: second, Nodes: 2, Recorded: true}}})
		if id := nodeID(t, nodes[0]); id != before[0] {
			t.Errorf("%s, which the backup knows, enrolled again as %s, want it still %s", nodes[0].Name(), id, before[0])
		}
		if id := nodeID(t, nodes[1]); id == before[1] {
			t.Errorf("%s enrolled again under its old node.id %s", nodes[1].Name(), id)
		}
	})

	step(t, "the restore hold", func(t *testing.T) {
		repo.d = own // which the forge tells from now on
		third = releases(t, "3", withCanary)
		own.promotes(t, prod, third, queued)
		own.revokes(t, lost, "a till was stolen", euWest) // after the backup, so once more
		r.stays(t, 2*time.Minute, "every Node runs what it ran before", func() error {
			for _, n := range nodes {
				doc, status, err := n.Readyz(t.Context())
				if err != nil || status != http.StatusOK || doc.Revision != topology.DisplayRevision(second) {
					return fmt.Errorf("%s answers %d %+v, %w", n.Name(), status, doc, err)
				}
			}
			list, err := own.rollouts(t.Context(), euWest)
			if err == nil && slices.ContainsFunc(list, func(o rollout) bool { return o.Digest == third }) {
				err = fmt.Errorf("a Rollout began in the hold: %+v", list)
			}
			return err
		})
		r.refuses(t, lost, revokedCode, nodes...)

		// Its code comes first, for which the clock may run fast: what waits for
		// the end of the hold is planned as soon as that is confirmed.
		confirms := func() string {
			code, err := own.admin.code()
			if err != nil {
				t.Fatal(err)
			}
			own.knows(t, realTime, euWest, nodes...)
			typed := topology.Answer{Prompt: codePrompt, Type: func() (string, error) { return code, nil }}
			return own.admin.ruralz(t, command{args: []string{"control", "confirm"}, typed: []topology.Answer{typed}}).Stdout
		}
		contains(t, "ruralz control confirm", confirms(),
			"confirmed: the restore hold of ", " ended, deliveries resume\n", euWest+": 2 Nodes on "+second+", adopted\n")
		// The Cluster goes on from what its Nodes run, a canary first.
		own.reaches(t, realTime, euWest, third, canary)
		if o := own.reaches(t, brisk, euWest, third, complete); o.Previous != second || o.Batches != 2 {
			t.Errorf("the first Rollout after the restore is %+v, want it from %s in two batches", o, second)
		}
		r.serves(t, realTime, third, nodes...)
		r.answers(t, key, "3", nodes...)
		r.refuses(t, lost, revokedCode, nodes...)
		contains(t, "ruralz control confirm once more", confirms(), "no restore hold: nothing to confirm")
	})

	step(t, "the managed side retires", func(t *testing.T) {
		// Something still leads Nodes to a replica of the old deployment,
		// one that does not lead it. They present the record that retires
		// it, and take nothing from it.
		leader := d.voters(t, 2)
		follower := d.replicas[slices.IndexFunc(d.replicas, func(c *topology.Replica) bool { return c != leader })]
		leads(t, follower)
		for _, c := range d.replicas {
			r.until(t, fast, c.Name()+" is retired", func() error {
				doc, status, err := c.Readyz(t.Context())
				if err == nil && (status != http.StatusServiceUnavailable || !slices.ContainsFunc(doc.Reasons, func(x adminapi.ReadyReason) bool {
					return x.Reason == adminapi.ReasonListenersUnbound && strings.Contains(x.Detail, "retire")
				})) {
					err = fmt.Errorf("it answers %d %+v", status, doc)
				}
				return err
			})
			m, err := metrics(t.Context(), c)
			if err != nil {
				t.Fatal(err)
			}
			if v, err := gauge(m, "ruralz_control_retired_info"); err != nil || v != 1 {
				t.Errorf("ruralz_control_retired_info of %s is %v, %v; want 1", c.Name(), v, err)
			}
			for _, port := range []int{topology.PortAPI, topology.PortStream} {
				if conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", c.Host().Port(port)); !errors.Is(err, syscall.ECONNREFUSED) {
					if err == nil {
						_ = conn.Close()
					}
					t.Errorf("port %d of %s, which is retired: %v, want it closed", port, c.Name(), err)
				}
			}
		}
		if _, err := os.Stat(filepath.Join(follower.DataDir(), "retirement-record.json")); err != nil {
			t.Error(err)
		}
		r.serves(t, realTime, third, nodes...)
		leads(t, own.replicas...)
		r.attached(t, fast, nodes...)
		for _, c := range d.replicas {
			ends(t, func() (int, error) { return c.Stop(t.Context()) })
		}
	})

	step(t, "a T3 of the customer's own", func(t *testing.T) {
		// Its first leader wrapped every key again under the customer's
		// key-encryption key, so nothing needs that of the managed side.
		own.config = strings.Replace(own.config, "previousKeyEncryptionKeyFile: "+d.kek+"\n", "", 1)
		own.join(t)
		own.join(t)
		leads(t, own.replicas...)
		c := own.voters(t, 3)
		if c != own.replicas[0] {
			t.Errorf("%s leads, want the replica that the backup was restored to", c.Name())
		}
		ends(t, func() (int, error) { return c.Stop(t.Context()) })
		if err := c.SetConfig([]byte(own.config)); err != nil {
			t.Fatal(err)
		}
		own.voters(t, 3) // one of the others leads
		fourth := releases(t, "4", withCanary)
		own.serve(t, c)
		own.voters(t, 3)
		own.reaches(t, brisk, euWest, fourth, complete)
		r.serves(t, realTime, fourth, nodes...)
		l.stop(t)
		r.answers(t, key, "4", nodes...)
	})
}

// export is what a deployment hands to the one that takes its place: a
// backup, by its ID, and the Node revocation list that goes with it.
type export struct{ id, file, revocations string }

// backup has by take a backup of the deployment and its Node revocation
// list.
func (d *deployment) backup(t *testing.T, by *person) export {
	t.Helper()
	dir := filepath.Dir(by.tokenFile)
	e := export{file: filepath.Join(dir, "control.bak"), revocations: filepath.Join(dir, "control.revoked")}
	out := by.runs(t, "control", "backup", "--output-file", e.file, "--revocation-list-file", e.revocations)
	m := regexp.MustCompile(`^backup (\S+) at index \d+, \d+ bytes, encrypted to 1 keys and signed by sha256:[0-9a-f]{64}, written to (\S+)\n` +
		`Node revocation list at index \d+, .*, written to (\S+)\n$`).FindStringSubmatch(out)
	if m == nil || m[2] != e.file || m[3] != e.revocations {
		t.Fatalf("ruralz control backup prints %s", out)
	}
	e.id = m[1]
	for _, file := range []string{e.file, e.revocations} {
		info, err := os.Stat(file)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Errorf("ruralz control backup wrote %s with mode %v, want one for its owner alone", file, info.Mode())
		}
	}
	return e
}

// controlStore is what GET /api/v1/control-store says of an upgrade and of a
// restore.
type controlStore struct {
	Version  string `json:"version"`
	Replicas []struct {
		BinaryVersion string `json:"binaryVersion"`
	} `json:"replicas"`
	// Ready reports whether the version may be finalized, else Blockers says
	// what stands in the way.
	Ready    bool     `json:"ready"`
	Blockers []string `json:"blockers"`
	Hold     *struct {
		Reason   string     `json:"reason"`
		Clusters []adoption `json:"clusters"`
	} `json:"hold"`
	Restore *struct {
		Backup            string `json:"backup"`
		RetiredStoreEpoch string `json:"retiredStoreEpoch"`
		RevocationList    bool   `json:"revocationList"`
	} `json:"restore"`
	Retired []struct {
		StoreEpoch string `json:"storeEpoch"`
	} `json:"retired"`
}

// adoption is what the Nodes of a Cluster run while the restore hold
// stands, and the Revision the Cluster goes on from.
type adoption struct {
	Cluster  string     `json:"cluster"`
	Adopted  string     `json:"adopted"`
	Reported []reported `json:"reported"`
	Idle     int        `json:"idle"`
}

// reported is a Revision that Nodes of a Cluster run.
type reported struct {
	Digest   string `json:"digest"`
	Nodes    int    `json:"nodes"`
	Recorded bool   `json:"recorded"`
}

// store returns the state of the deployment's Control Store.
func (d *deployment) store(ctx context.Context) (controlStore, error) {
	var s controlStore
	_, err := d.ask(ctx, call{method: http.MethodGet, path: "/api/v1/control-store", as: d.admin}, &s)
	return s, err
}

// adopts waits until the restore hold shows exactly want for its Clusters.
func (d *deployment) adopts(t *testing.T, want ...adoption) {
	t.Helper()
	d.r.until(t, fast, fmt.Sprintf("the restore hold shows %+v", want), func() error {
		s, err := d.store(t.Context())
		if err == nil && (s.Hold == nil || !reflect.DeepEqual(s.Hold.Clusters, want)) {
			err = fmt.Errorf("it shows %+v", s.Hold)
		}
		return err
	})
}
