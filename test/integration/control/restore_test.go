// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && linux

package control_test

import (
	"crypto/ecdh"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
	"github.com/ravindu-rev/ruralz/internal/testkit/promtext"
)

// TestRestore takes two Clusters through the loss of their deployment and
// what an operator puts in its place by "Region loss" and "Ruralz Control
// rebuild from Git" of
// docs/operations/04-high-availability-and-disaster-recovery.md: a
// deployment restored with the Node revocation list, which is lost in turn
// and replaced by one restored without, and in the end, without any backup,
// one rebuilt from Git. No request through a Node fails from the first loss
// to the end.
func TestRestore(t *testing.T) {
	s := newSite(t)
	public, private := recipient(t)
	first := s.bringUp(t, "first", "backup: {recipientFiles: ["+public+"]}\n"+escrowed(t))
	few := guard("few", "ratelimit", "key: request.path, limits: [{requests: 30, window: 1h}]", "web")
	s.commit(t, map[string]string{"bundle/ruralz.yaml": s.bundle(few, apiKeys(leakedKey, lateKey, goodKey))}, "Add the Bundle")

	// eu has three Nodes, one of which is lost with the deployment, and us
	// two, one of which is revoked after the backup.
	eu, us := first.newCluster("eu", ""), first.newCluster("us", "")
	ran := map[*cluster]string{}
	for _, c := range []*cluster{eu, us} {
		ran[c] = c.release(t, "r1")
		c.reaches(t, ran[c], "complete")
	}
	eu.start(t, 3)
	us.start(t, 2)
	ousted := us.nodes[1]
	first.revoke(t, eu.name, apiKey(leakedKey))
	s.clk.until(t, "the Nodes to know how many they are", 20*time.Minute, func() bool { return eu.counts(t, 3) && us.counts(t, 2) })
	backup, _ := first.backup(t)

	// What the backup does not know: a release, a Node, a revoked Node and a
	// revoked key.
	ran[eu] = eu.release(t, "r2")
	eu.reaches(t, ran[eu], "complete")
	late := us.start(t, 1)[0]
	first.revoke(t, eu.name, apiKey(lateKey))
	s.clk.until(t, "the Nodes to refuse the revoked keys", 0, func() bool { return eu.refuse(leakedKey, lateKey) })
	first.must(t, first.staff.sec, nil, append([]string{"node", "revoke", ousted.id()}, first.staff.sec.as(t)...)...)
	list := first.revocationList(t)
	first.lose()
	eu.nodes[2].stop(t)
	ousted.stop(t)
	eu.nodes, us.nodes = eu.nodes[:2], []*node{us.nodes[0], late}
	l := s.load(t, 2, slices.Concat(eu.nodes, us.nodes)...)

	second := s.restore(t, "second", first, private, backup, list)
	r := &recovery{deployment: second, reason: "restore", eu: eu, us: us, ran: ran, mark: s.tap.mark()}
	var next string
	t.Run("the restore hold", func(t *testing.T) { next = r.hold(t, ousted, late) })
	t.Run("the confirmed hold", func(t *testing.T) { r.confirmed(t, next) })
	t.Run("the Node count", r.counted)
	t.Run("an assignment of the lost deployment", func(t *testing.T) {
		// The anchor set of the restore leaves out the key that signed it.
		n := eu.nodes[0]
		second.refuses(t, n, s.tap.since(0, of(n.id(), isSnapshot))[0], controlv1.NackClass_NACK_CLASS_DETERMINISTIC)
		if !serve(eu.nodes, "r3") {
			t.Error("a Node does not serve what the restored deployment delivered")
		}
	})
	t.Run("the lost deployment comes back", func(t *testing.T) { r.outlives(t, first) })
	var third *recovery
	t.Run("without the revocation list", func(t *testing.T) { third = r.listless(t, private) })
	if third == nil {
		return // that case failed before its end
	}
	t.Run("a rebuild from Git", third.rebuilt)
	l.stop()
	for _, n := range slices.Concat(eu.nodes, us.nodes) {
		if bad := l.refused(n); bad != 0 {
			t.Errorf("Node %s failed %d requests: %v", n.name, bad, l.of(n))
		}
	}
}

// lateKey is an API key that is revoked after the backup.
const lateKey = "late-key"

// recipient makes the key pair of backup.recipientFiles[], and returns the
// files of its halves.
func recipient(t *testing.T) (public, private string) {
	t.Helper()
	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	public, private = filepath.Join(dir, "backup.pub"), filepath.Join(dir, "backup.key")
	der, err := x509.MarshalPKIXPublicKey(key.PublicKey())
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, public, string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})))
	writePrivateKey(t, private, key)
	return public, private
}

// writePrivateKey writes a private key as PKCS #8.
func writePrivateKey(t *testing.T, file string, key any) {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, file, string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})))
}

// escrowed makes the CA of the Nodes and that of 8091, which the operator
// keeps apart from the deployment, and returns the line of the process
// configuration that a first serve loads them by.
func escrowed(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	var cas []string
	for _, kind := range []string{"node", "server"} {
		ca, err := pki.NewCA(pki.CAOptions{CommonName: "The operators' " + kind + " CA", NotBefore: epoch().Add(-time.Hour), NotAfter: epoch().AddDate(10, 0, 0)})
		if err != nil {
			t.Fatal(err)
		}
		cert, key := filepath.Join(dir, kind+".crt"), filepath.Join(dir, kind+".key")
		if err := ca.WriteFile(cert); err != nil {
			t.Fatal(err)
		}
		writePrivateKey(t, key, ca.Key)
		cas = append(cas, kind+": {certFile: "+cert+", keyFile: "+key+"}")
	}
	return "ca: {" + strings.Join(cas, ", ") + "}"
}

// backup has an admin take a backup and the Node revocation list with it.
func (d *deployment) backup(t *testing.T) (file, list string) {
	t.Helper()
	dir := d.owner.TempDir()
	file, list = filepath.Join(dir, "control.bak"), filepath.Join(dir, "control.revoked")
	d.must(t, nil, nil, append([]string{"control", "backup", "--output-file", file, "--revocation-list-file", list}, d.staff.root.as(t)...)...)
	return file, list
}

// revocationList has an admin download the Node revocation list as it is
// now.
func (d *deployment) revocationList(t *testing.T) string {
	t.Helper()
	var list json.RawMessage
	d.staff.root.call(t, http.MethodGet, "/api/v1/backup/revocation-list", nil, &list)
	file := filepath.Join(d.owner.TempDir(), "newer.revoked")
	writeFile(t, file, string(list))
	return file
}

// lose ends every replica at once.
func (d *deployment) lose() {
	for _, r := range d.replicas {
		r.kill()
	}
}

// restore puts a deployment in the place of a lost one, from a backup of it
// and, with a list, its Node revocation list: the restore is prepared on the
// host of the first replica, the holder of the trust root signs the anchor
// set, with the changes they make to it, and the retirement record, and after
// the restore two more replicas join. The accounts stay and get new API
// tokens.
func (s *site) restore(t *testing.T, name string, lost *deployment, backupKey, file, list string, changes ...func(*signed.UnsignedAnchorSet)) *deployment {
	t.Helper()
	d := s.newDeployment(t, name, lost.more, lost.bundles...)
	d.kekFile = lost.kekFile
	d.configure(t)
	first := d.replicas[0]
	host := []string{control.EnvConfig + "=" + first.config, control.EnvDataDir + "=" + first.dir}
	var prepared struct {
		AnchorSet        json.RawMessage `json:"anchorSet"`
		RetirementRecord json.RawMessage `json:"retirementRecord"`
	}
	out := d.must(t, nil, host, "control", "restore", file, "--prepare", "--backup-key-file", backupKey)
	if err := json.Unmarshal([]byte(out), &prepared); err != nil {
		t.Fatalf("ruralz control restore --prepare printed %s: %v", out, err)
	}
	args := []string{
		"control", "restore", file, "--backup-key-file", backupKey, "--advertise", first.address(control.PortPeer),
		"--anchor-set", d.rootSigns(t, amend(t, prepared.AnchorSet, changes...)), "--retirement-record", d.rootSigns(t, prepared.RetirementRecord),
	}
	if list != "" {
		args = append(args, "--revocation-list", list)
	}
	d.must(t, nil, host, args...)
	first.start(t)
	d.leader(t)
	d.clk.until(t, "the restored replica to serve", 0, first.ready)
	d.staff = lost.staff.of(d)
	d.equip(t)
	for _, r := range d.replicas[1:] {
		d.join(t, r)
	}
	return d
}

// of returns the accounts as another deployment holds them, with the
// passwords and the TOTP enrollments of before and no API token.
func (s staff) of(d *deployment) staff {
	person := func(p *person) *person {
		q := *p
		q.d, q.tokenFile = d, ""
		return &q
	}
	return staff{root: person(s.root), sec: person(s.sec), lead: person(s.lead), ops: person(s.ops), appr: person(s.appr)}
}

// storeView is what the suite reads of GET /api/v1/control-store.
type storeView struct {
	Hold *struct {
		Reason   string     `json:"reason"`
		Clusters []adoption `json:"clusters"`
	} `json:"hold"`
	Restore *struct {
		RevocationList bool `json:"revocationList"`
	} `json:"restore"`
	Retired []struct {
		StoreEpoch time.Time `json:"storeEpoch"`
	} `json:"retired"`
}

// adoption is what the restore hold shows of a Cluster.
type adoption struct {
	Cluster  string `json:"cluster"`
	Adopted  string `json:"adopted"`
	Reported []struct {
		Digest   string `json:"digest"`
		Nodes    int    `json:"nodes"`
		Recorded bool   `json:"recorded"`
	} `json:"reported"`
	Idle int `json:"idle"`
}

// store reads the state of the Control Store.
func (d *deployment) store(t *testing.T) storeView {
	t.Helper()
	var v storeView
	d.staff.root.call(t, http.MethodGet, "/api/v1/control-store", nil, &v)
	return v
}

// counts reports whether every Node of the Cluster keeps a Node count.
func (c *cluster) counts(t *testing.T, want uint32) bool {
	t.Helper()
	return !slices.ContainsFunc(c.nodes, func(n *node) bool {
		file := filepath.Join(n.dir, "node-count.json")
		if !exists(file) {
			return true
		}
		var v struct {
			Count uint32 `json:"count"`
		}
		if err := json.Unmarshal(readFile(t, file), &v); err != nil {
			t.Fatal(err)
		}
		return v.Count != want
	})
}

// refuse reports whether every Node of the Cluster refuses API keys as
// revoked.
func (c *cluster) refuse(keys ...string) bool {
	return !slices.ContainsFunc(c.nodes, func(n *node) bool {
		return slices.ContainsFunc(keys, func(k string) bool { return n.request("/key", "X-Api-Key", k).code != codeRevoked })
	})
}

// admits returns how many requests of a path of its own a Node takes before
// its Rate Limit of 30 an hour refuses one: with N Nodes in the Cluster and
// no State Store, 60 / N and at least 10, but at most the limit.
func (n *node) admits(path string) int {
	for i := range 31 {
		if n.request("/few/"+path).status != http.StatusOK {
			return i
		}
	}
	return 31
}

// recovery is a deployment that took the place of a lost one, the reason of
// its hold, and the two Clusters it took over, each with the digest it ran
// then.
type recovery struct {
	*deployment
	reason string
	eu, us *cluster
	ran    map[*cluster]string
	// mark is where the messages of the deployment begin.
	mark int
}

// takeOver sends the Nodes to the deployment, as the name in their
// RURALZ_CONFIG does once it resolves to the restored replicas.
func (r *recovery) takeOver() {
	for _, c := range []*cluster{r.eu, r.us} {
		c.d = r.deployment
		for _, n := range c.nodes {
			n.back(r.deployment)
		}
	}
}

// delivers picks what a deployment in the restore hold sends no Node: a
// Revision, a promotion, a revocation or its mark, and a Node count.
func delivers(m message) bool {
	reply := m.down.GetHeartbeatReply()
	return isRevision(m) || isRevocation(m) || reply.GetPromotion() != nil || reply != nil && reply.ClusterNodeCount != nil
}

// adopts waits until the hold shows each Cluster with the digest that all
// its Nodes run, which the deployment holds, and checks that until now the
// deployment delivered nothing.
func (r *recovery) adopts(t *testing.T) {
	t.Helper()
	r.clk.until(t, "the restore hold to adopt what the Nodes run", 0, func() bool {
		v := r.store(t)
		if v.Hold == nil || v.Hold.Reason != r.reason {
			t.Fatalf("the deployment reads %+v, want it in the restore hold for a %s", v, r.reason)
		}
		return !slices.ContainsFunc([]*cluster{r.eu, r.us}, func(c *cluster) bool {
			i := slices.IndexFunc(v.Hold.Clusters, func(a adoption) bool { return a.Cluster == c.name })
			if i < 0 {
				return true
			}
			a := v.Hold.Clusters[i]
			return a.Adopted != r.ran[c] || len(a.Reported) != 1 || a.Reported[0].Nodes != len(c.nodes) || !a.Reported[0].Recorded || a.Idle != 0
		})
	})
	if sent := r.tap.since(r.mark, delivers); len(sent) != 0 {
		t.Errorf("the deployment sent %v in the restore hold, want nothing", sent)
	}
}

// refusedBy reports whether the deployment ended a stream of a node.id with
// RZ-CP-003.
func (d *deployment) refusedBy(id string) bool {
	return slices.ContainsFunc(d.tap.streamsOf(id), func(s stream) bool {
		return strings.HasPrefix(s.status, refusedIdentity) && slices.ContainsFunc(d.replicas, func(r *replica) bool { return r.name == s.replica })
	})
}

// hold: with the Node revocation list the Nodes the backup knows keep their
// certificates, but for the one the list names; the one that enrolled since
// is refused and enrolls again while it serves. The deployment adopts what
// the Nodes run and delivers nothing: not the next commit, no revocation and
// no Node count, so each Node keeps the ones it has. It returns the digest
// of that commit.
func (r *recovery) hold(t *testing.T, ousted, late *node) string {
	if v := r.store(t); v.Restore == nil || !v.Restore.RevocationList || len(v.Retired) != 1 || !v.Retired[0].StoreEpoch.Before(r.trust(t).StoreEpoch) {
		t.Errorf("the restore reads %+v, want one with the revocation list that retires an earlier storeEpoch", v)
	}
	known, enrolled := []*node{r.eu.nodes[0], r.eu.nodes[1], r.us.nodes[0]}, late.id()
	identities := func() (ids []string) {
		for _, n := range known {
			ids = append(ids, n.id()+" "+serial(n.certificate(t)))
		}
		return ids
	}
	before := identities()
	r.takeOver()
	r.clk.until(t, "the Nodes that the backup knows to be attached", 0, func() bool {
		return !slices.ContainsFunc(known, func(n *node) bool { return n.degraded("detached") })
	})
	if now := identities(); !slices.Equal(now, before) {
		t.Errorf("the Nodes hold the identities %v, want %v as before", now, before)
	}
	r.clk.until(t, "the Node that enrolled after the backup to be refused", 0, func() bool { return r.refusedBy(enrolled) })
	r.us.mint(t, late.tokenFile)
	r.clk.until(t, "that Node to enroll again", 0, func() bool { return late.id() != enrolled && !late.degraded("detached") })
	if code := r.knock(t, ousted, ousted.certificate(t)); code != controlstream.CodeIdentity {
		t.Errorf("a stream of the Node the revocation list names ended with %q, want %s", code, controlstream.CodeIdentity)
	}

	next := r.eu.release(t, "r3")
	// The operator adds what was revoked after the backup again.
	r.revoke(t, r.eu.name, apiKey(lateKey))
	r.clk.walk(2 * time.Minute)
	r.adopts(t)
	if !serve(r.eu.nodes, "r2") || !serve(r.us.nodes, "r1") || !r.eu.refuse(leakedKey, lateKey) || r.eu.nodes[0].request("/key", "X-Api-Key", goodKey).status != http.StatusOK {
		t.Error("a Node does not go on in the restore hold with the Revision and the revocations it had")
	}
	if got := r.eu.nodes[0].admits("hold"); got != 20 || !r.eu.counts(t, 3) {
		t.Errorf("a Node admits %d requests of its Rate Limit in the restore hold, want 20 as one of the 3 Nodes there were", got)
	}
	if v, err := r.leader(t).metrics().Value(catalog.ControlClusterNodes, promtext.L("cluster", r.eu.name)); err == nil {
		t.Errorf("%s = %v in the restore hold, want none", catalog.ControlClusterNodes, v)
	}
	return next
}

// confirm has an admin confirm the restore hold.
func (r *recovery) confirm(t *testing.T) {
	t.Helper()
	root := r.staff.root
	out := r.must(t, root, nil, append([]string{"control", "confirm"}, root.as(t)...)...)
	for _, c := range []*cluster{r.eu, r.us} {
		if want := c.name + ": 2 Nodes on " + r.ran[c] + ", adopted\n"; !strings.Contains(out, want) {
			t.Errorf("ruralz control confirm printed %s, want %s", out, want)
		}
	}
	if v := r.store(t); v.Hold != nil {
		t.Errorf("the deployment is still in the restore hold: %+v", v.Hold)
	}
}

// confirmed: once an admin confirmed the hold, each Cluster continues with
// what it ran. The commit of the hold then goes out in a Rollout of its own;
// a Cluster without one gets the new signatures of what it runs and
// activates nothing. What the operator added again stays revoked.
func (r *recovery) confirmed(t *testing.T, next string) {
	r.clk.fresh()
	activated := func() (sum float64) {
		for _, n := range r.us.nodes {
			sum += n.metrics().Sum(catalog.ConfigActivationsTotal, nil)
		}
		return sum
	}
	before := activated()
	r.confirm(t)
	if v := r.eu.reaches(t, next, "complete"); v.Previous != r.ran[r.eu] || v.Nodes != 2 {
		t.Errorf("the Rollout of the next commit went to %d Nodes from %s, want 2 from the adopted %s", v.Nodes, v.Previous, r.ran[r.eu])
	}
	if all := r.eu.rollouts(t); len(all) < 2 || all[1].Digest != r.ran[r.eu] || all[1].State != "complete" {
		t.Errorf("the Cluster has the Rollouts %+v, want the adopted Revision complete before the last", all)
	}
	epoch := r.trust(t).StoreEpoch
	r.clk.until(t, "the other Cluster to hold what the restored deployment signed", 0, func() bool {
		return !slices.ContainsFunc(r.us.nodes, func(n *node) bool { return !r.view(t, n.id()).Status.Acked.StoreEpoch.Equal(epoch) })
	})
	r.us.resigned(t, r.mark, r.trust(t).ActiveKeyID)
	r.clk.fresh()
	if now := activated(); now != before || !serve(r.us.nodes, "r1") || !serve(r.eu.nodes, "r3") {
		t.Errorf("%s of the Cluster that kept its Revision went from %v to %v", catalog.ConfigActivationsTotal, before, now)
	}
	r.clk.until(t, "the revocations of the restored deployment to reach the Nodes", 0, func() bool {
		return len(r.tap.since(r.mark, of(r.eu.nodes[0].id(), brings(keyHash(lateKey), "")))) > 0 && r.eu.refuse(leakedKey, lateKey)
	})
}

// counted: a restored deployment publishes no Node count before its Nodes
// were connected to it for 10 minutes. The next one counts the Nodes that
// came back.
func (r *recovery) counted(t *testing.T) {
	n := r.eu.nodes[0]
	r.clk.until(t, "the Nodes to know how many came back", 20*time.Minute, func() bool { return r.eu.counts(t, 2) && r.us.counts(t, 2) })
	published := r.tap.since(r.mark, of(n.id(), func(m message) bool {
		reply := m.down.GetHeartbeatReply()
		return reply != nil && reply.ClusterNodeCount != nil
	}))
	attached := r.tap.since(r.mark, of(n.id(), isHello))[0].at
	if waited := published[0].at.Sub(attached); waited < 10*time.Minute || published[0].down.GetHeartbeatReply().GetClusterNodeCount() != 2 {
		t.Errorf("the first Node count came %s after the Node was back: %v, want 2 after 10m or more", waited, published[0].down)
	}
	if got := n.admits("counted"); got != 30 {
		t.Errorf("a Node admits %d requests of its Rate Limit, want the 30 of one of 2 Nodes", got)
	}
}

// outlives: the lost deployment comes back. A Node that finds one of its
// replicas presents the retirement record that the restored deployment gave
// it; with that every replica of the lost one, not only the one it found,
// closes 8090 and 8091 for good and delivers nothing.
func (r *recovery) outlives(t *testing.T, lost *deployment) {
	n := r.us.nodes[0]
	for _, old := range lost.replicas {
		old.start(t)
	}
	lost.leader(t)
	mark := r.tap.mark()
	n.front.aim(lost.streams)
	n.front.hangUp()
	over := func(old *replica) bool {
		code, body := old.admin("/readyz")
		return code == http.StatusServiceUnavailable && strings.Contains(body, "a retirement record names this deployment")
	}
	for _, old := range lost.replicas {
		r.clk.until(t, "replica "+old.name+" to be retired", 0, func() bool { return over(old) })
	}
	// One that starts again stays retired.
	lost.replicas[0].stop(t)
	lost.replicas[0].start(t)
	r.clk.until(t, "the replica that started again to be retired", 0, func() bool { return over(lost.replicas[0]) })
	r.clk.fresh()
	for _, old := range lost.replicas {
		if got := old.metrics().Sum(catalog.ControlRetiredInfo, nil); got != 1 {
			t.Errorf("%s of replica %s = %v, want 1", catalog.ControlRetiredInfo, old.name, got)
		}
		for _, port := range []int{control.PortAPI, control.PortStream} {
			var dialer net.Dialer
			if c, err := dialer.DialContext(t.Context(), "tcp", old.address(port)); err == nil {
				_ = c.Close()
				t.Errorf("replica %s of the retired deployment serves %d", old.name, port)
			}
		}
	}
	if sent := r.tap.since(mark, of(n.id(), isRevision)); len(sent) != 0 {
		t.Errorf("the retired deployment sent the Node %v", sent)
	}
	n.back(r.deployment)
	r.clk.until(t, "the Node to be back", 0, func() bool { return !n.degraded("detached") })
	r.ran[r.us] = r.us.release(t, "r2")
	r.us.reaches(t, r.ran[r.us], "complete")
	if !serve(r.us.nodes, "r2") {
		t.Error("a Node does not serve what the restored deployment delivered next")
	}
}

// listless: a deployment restored without the Node revocation list refuses
// every certificate of before, so every Node enrolls again; then it adopts
// what they run, and delivers the next commit once an admin confirmed the
// hold. Its anchor set keeps the online key of the deployment before; what
// that key signed is over all the same, by its storeEpoch, and a Node leaves
// whoever sends it without an answer.
func (r *recovery) listless(t *testing.T, backupKey string) *recovery {
	r.ran[r.eu] = r.eu.rollouts(t)[0].Digest
	keys := r.trust(t).OnlineKeys
	backup, _ := r.backup(t)
	r.lose()
	restored := r.restore(t, "third", r.deployment, backupKey, backup, "", func(set *signed.UnsignedAnchorSet) {
		for _, k := range keys {
			set.OnlineKeys = append(set.OnlineKeys, k.OnlineKey)
		}
	})
	third := &recovery{deployment: restored, reason: "restore", eu: r.eu, us: r.us, ran: r.ran, mark: r.tap.mark()}
	if v := third.store(t); v.Restore == nil || v.Restore.RevocationList || len(v.Retired) != 2 {
		t.Errorf("the restore reads %+v, want one without a revocation list that knows both deployments before", v)
	}
	n, before := r.eu.nodes[0], r.eu.nodes[0].id()
	third.reenroll(t)
	third.adopts(t)
	third.confirm(t)
	r.ran[r.eu] = r.eu.release(t, "r4")
	if v := r.eu.reaches(t, r.ran[r.eu], "complete"); v.Nodes != 2 {
		t.Errorf("the next Rollout went to %d Nodes, want 2", v.Nodes)
	}
	earlier := last(r.tap.since(r.mark, of(before, isRevision)))
	if answer := third.replay(t, n, earlier); answer.up != nil {
		t.Errorf("Node %s answered %v of the deployment before with %v, want the end of its stream", n.name, earlier, answer)
	}
	r.clk.until(t, "the Node to be back", 0, func() bool { return last(r.tap.streamsOf(n.id())).ended.IsZero() && !n.degraded("detached") })
	if !serve(r.eu.nodes, "r4") || !serve(r.us.nodes, "r2") {
		t.Error("a Node does not serve what the restored deployment delivered")
	}
	return third
}

// reenroll sends the Nodes to a deployment that refuses what they hold. They
// go on serving, detached, and each enrolls under another node.id once its
// file holds a fresh token.
func (r *recovery) reenroll(t *testing.T) {
	t.Helper()
	nodes := slices.Concat(r.eu.nodes, r.us.nodes)
	ids := map[*node]string{}
	for _, n := range nodes {
		ids[n] = n.id()
	}
	r.takeOver()
	for _, n := range nodes {
		r.clk.until(t, "Node "+n.name+" to be refused", 0, func() bool { return r.refusedBy(ids[n]) })
	}
	r.clk.holds(t, "the refused Nodes to serve on, detached", time.Minute, func() bool {
		return ready(nodes) && !slices.ContainsFunc(nodes, func(n *node) bool { return !n.degraded("detached") || n.id() != ids[n] })
	})
	for _, c := range []*cluster{r.eu, r.us} {
		for _, n := range c.nodes {
			c.mint(t, n.tokenFile)
		}
	}
	r.clk.until(t, "every Node to enroll again", 0, func() bool {
		return !slices.ContainsFunc(nodes, func(n *node) bool { return n.id() == ids[n] || n.degraded("detached") })
	})
}

// rebuilt: the deployment is lost with every backup, and an operator starts
// over from Git, the CAs that were kept apart and the offline root. The next
// deployment has no record of a Node, so every one enrolls again; it adopts
// what they run, which the branch renders, and delivers nothing before an
// admin confirmed the hold. Its feed of revocations begins empty: a Node
// drops those it held, but for what the operator added again.
func (r *recovery) rebuilt(t *testing.T) {
	r.lose()
	fourth := &recovery{
		deployment: r.bringUp(t, "fourth", r.more+"\nbootstrap: {restoreHold: true}"),
		reason:     "rebuild", eu: r.eu, us: r.us, ran: r.ran, mark: r.tap.mark(),
	}
	if v := fourth.store(t); v.Restore != nil || len(v.Retired) != 0 {
		t.Errorf("the rebuilt deployment reads %+v, want no restore in it", v)
	}
	fourth.reenroll(t)
	fourth.revoke(t, r.eu.name, apiKey(leakedKey))
	r.clk.walk(time.Minute)
	fourth.adopts(t)
	if !r.eu.refuse(leakedKey, lateKey) || !r.eu.counts(t, 2) {
		t.Error("a Node does not go on in the restore hold with the revocations and the Node count it had")
	}
	fourth.confirm(t)
	r.clk.until(t, "the Nodes to enforce what the rebuilt deployment revoked and no more", 0, func() bool {
		return r.eu.refuse(leakedKey) && !slices.ContainsFunc(r.eu.nodes, func(n *node) bool {
			return n.request("/key", "X-Api-Key", lateKey).status != http.StatusOK
		})
	})
	next := r.eu.release(t, "r5")
	if v := r.eu.reaches(t, next, "complete"); v.Previous != r.ran[r.eu] || !serve(r.eu.nodes, "r5") || !serve(r.us.nodes, "r2") {
		t.Errorf("the next Rollout went out from %s, want every Node of the Cluster to serve it after the adopted %s", v.Previous, r.ran[r.eu])
	}
}
