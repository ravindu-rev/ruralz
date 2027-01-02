// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && linux

package control_test

import (
	"cmp"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control"
	"github.com/ravindu-rev/ruralz/internal/control/keys"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/signing/signingtest"
	"github.com/ravindu-rev/ruralz/internal/testkit/gitserver"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockup"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
	"github.com/ravindu-rev/ruralz/internal/testkit/proc"
	"github.com/ravindu-rev/ruralz/internal/testkit/promtext"
)

// site is what a deployment of Ruralz Control finds and what outlives it:
// the clock, the forge, the trust root's offline host, the operators'
// certificate authority, the Upstreams, and the ports of the Nodes.
type site struct {
	// owner is the test the site is of. Its end takes away the files and
	// listeners of what is set up here, which the end of a subtest would take
	// from the next one.
	owner *testing.T
	clk   *driver
	tap   *tap

	forge *gitserver.Server
	repo  *gitserver.Repo
	root  trustRoot
	// apiCA issued the certificate of every replica's 8090.
	apiCA              *pki.CA
	apiCAFile          string
	apiCert, apiKey    string
	webhookSecret      string
	webhookSecretFile  string
	adminToken         string
	webPort, adminPort int
	// orders answers every request with 200, and broken with 503.
	orders, broken *mockup.Server
	// registryCAs verify the registries of registries[], and nodeCAs what the
	// Nodes call.
	registryCAs, nodeCAs *x509.CertPool
	// nodeEnv are variables of every Node beside those of its own, and
	// listeners is a listener of the Bundle's Gateway beside the first.
	nodeEnv   map[string]string
	listeners string
	// serving is what every Node serves of the roadmap; nil is what this
	// build serves.
	serving *milestone.Serving
	// runs is the release of Ruralz Control that a replica is from its next
	// start on, and kubernetes the cluster that the deployment is in; nil for
	// replicas on hosts of their own.
	runs       product
	kubernetes *kubernetes
	// database holds the Control Store of the deployment that is set up next;
	// nil has its replicas keep it on their own disks, over Raft.
	database *database
	// deployments are those of Ruralz Control that were set up here, and
	// nodes the Nodes.
	deployments []*deployment
	nodes       []*node
}

// trustRoot is the trust root on its offline host: the files of its private
// and public halves.
type trustRoot struct{ private, public string }

// newTrustRoot makes a trust root.
func newTrustRoot(t *testing.T) trustRoot {
	t.Helper()
	dir, key := t.TempDir(), signingtest.NewKey(t)
	r := trustRoot{private: filepath.Join(dir, "root.key"), public: filepath.Join(dir, "root.pub")}
	writeFile(t, r.private, string(key.PKCS8PEM(t)))
	writeFile(t, r.public, string(key.PublicKeyPEM(t)))
	return r
}

// newSite prepares a site.
func newSite(t *testing.T) *site {
	t.Helper()
	dir := t.TempDir()
	s := &site{
		owner: t, clk: newDriver(t), forge: gitserver.Start(t, gitserver.Options{User: "ci", Token: "t0ken"}),
		apiCAFile: filepath.Join(dir, "api-ca.pem"), webhookSecret: "It's a Secret to Everybody",
		webhookSecretFile: filepath.Join(dir, "webhook-secret"), adminToken: filepath.Join(dir, "admin-token"), root: newTrustRoot(t),
		webPort: proc.FreePort(t), adminPort: proc.FreePort(t),
		orders: upstream(t, "orders", http.StatusOK), broken: upstream(t, "broken", http.StatusServiceUnavailable),
	}
	s.tap = &tap{clk: s.clk}
	s.clk.led, s.clk.waits = s.led, s.waits
	s.repo = s.forge.Create("shop")
	writeFile(t, s.webhookSecretFile, s.webhookSecret+"\n")
	writeFile(t, s.adminToken, operatorToken+"\n")
	from, until := epoch().Add(-time.Hour), epoch().AddDate(1, 0, 0)
	ca, err := pki.NewCA(pki.CAOptions{CommonName: "The operators' CA", NotBefore: from, NotAfter: until})
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := ca.Issue(pki.LeafOptions{CommonName: "ruralz-control", IPAddresses: loopback(), Server: true, NotBefore: from, NotAfter: until})
	if err != nil {
		t.Fatal(err)
	}
	s.apiCA = ca
	if err := ca.WriteFile(s.apiCAFile); err != nil {
		t.Fatal(err)
	}
	if s.apiCert, s.apiKey, err = leaf.WriteFiles(dir, "api"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.close(t) })
	return s
}

// close ends every process, the Nodes first, checks what holds for every
// Control Stream there was, and prints the end of each log of a failed
// test.
func (s *site) close(t *testing.T) {
	t.Helper()
	for _, n := range s.nodes {
		if n.exit != nil {
			n.cancel()
		}
	}
	for _, n := range s.nodes {
		n.ended(t)
	}
	for _, d := range s.deployments {
		for _, r := range d.instances() {
			if r.running.Load() {
				r.kill()
			}
		}
		for _, r := range d.instances() {
			r.ended(t)
		}
	}
	if s.kubernetes != nil {
		s.kubernetes.Close()
	}
	s.tap.checkAnswers(t)
	if !t.Failed() {
		return
	}
	for _, d := range s.deployments {
		for _, r := range d.instances() {
			t.Logf("the end of the log of %s:\n%s", r.name, tail(r.log.String(), logTail))
		}
	}
	for _, n := range s.nodes {
		t.Logf("the end of the log of Node %s:\n%s", n.name, tail(n.log.String(), logTail))
	}
}

// instances returns every ruralz-control of the deployment, the relays first.
func (d *deployment) instances() []*replica { return slices.Concat(d.relays, d.replicas) }

// led reports whether every deployment has a leader that can have one: with
// more than half of its members running, or, where the Control Store is in a
// database, with that and one of them.
func (s *site) led() bool {
	return !slices.ContainsFunc(s.deployments, func(d *deployment) bool {
		members, running, elected := 0, 0, false
		for _, r := range d.replicas {
			if r.member {
				members++
			}
			if r.running.Load() {
				running++
				elected = elected || r.elected.Load()
			}
		}
		if d.database != nil {
			return running > 0 && !d.database.away.Load() && !elected
		}
		return running > members/2 && !elected
	})
}

// waits reports whether a deployment waits for its database.
func (s *site) waits() bool {
	return slices.ContainsFunc(s.deployments, func(d *deployment) bool { return d.database != nil && d.database.works() })
}

// loopback is the address the replicas serve on.
func loopback() []net.IP { return []net.IP{net.IPv4(127, 0, 0, 1)} }

// upstream starts an Upstream that answers every request with status.
func upstream(t *testing.T, name string, status int) *mockup.Server {
	t.Helper()
	u, err := mockup.Start(t.Context(), mockup.Config{Name: name, Behavior: mockup.Behavior{Status: status, Body: []byte(name)}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = u.Close() })
	return u
}

// peersAddress is how the site's network knows the 8092 of the replicas as one
// address, which the certificate of none of them names.
const peersAddress = "control.home.test:8092"

// deployment is one Ruralz Control deployment: its replicas, its accounts
// and its settings.
type deployment struct {
	*site
	name     string
	replicas []*replica
	// relays are its regional relays, and peers is the load balancer at
	// peersAddress: each connection goes to the next replica that runs.
	relays []*replica
	peers  *front
	staff  staff
	// turn picks the replica the next call of the REST API goes to.
	turn int
	// more are lines of the process configuration beside those every
	// deployment has, bundles the git.bundles[] of it.
	more    string
	bundles []binding
	// kekFile holds the key-encryption key, under which the Control Store
	// keeps the deployment's other keys.
	kekFile string
	// database holds the Control Store, nil over Raft.
	database *database
}

// binding binds an Environment to a directory of the repository that holds
// its Bundle, in place of bundle/.
type binding struct{ directory, environment string }

// newDeployment returns a deployment of three replicas, none started.
func (s *site) newDeployment(t *testing.T, name, more string, bundles ...binding) *deployment {
	t.Helper()
	d := &deployment{site: s, name: name, more: more, bundles: bundles, kekFile: filepath.Join(s.owner.TempDir(), "kek"), database: s.database}
	s.database = nil
	for i := range 3 {
		r := d.instance(fmt.Sprintf("%s-%d", name, i+1), control.PortAPI, control.PortStream, control.PortPeer, control.PortWebhook, control.PortAdmin)
		if s.kubernetes != nil {
			maps.Copy(r.env, s.kubernetes.Env())
		}
		if d.database != nil {
			d.database.connect(t, r)
		}
		d.replicas = append(d.replicas, r)
	}
	d.peers = newFront(s.owner, 0, func() []string {
		var out []string
		for _, r := range d.replicas {
			if r.running.Load() {
				out = append(out, r.address(control.PortPeer))
			}
		}
		return out
	})
	if s.kubernetes != nil {
		s.kubernetes.d = d
	}
	kek := make([]byte, keys.KEKSize)
	_, _ = rand.Read(kek)
	writeFile(t, d.kekFile, string(kek))
	d.configure(t)
	s.deployments = append(s.deployments, d)
	return d
}

// instance returns a ruralz-control that has ports, with an empty data
// directory and not started.
func (d *deployment) instance(name string, ports ...int) *replica {
	dir := d.owner.TempDir()
	r := &replica{
		d: d, name: name, dir: filepath.Join(dir, "data"), config: filepath.Join(dir, "ruralz-control.yaml"),
		log: &logBuffer{}, link: newLink(), ports: map[int]int{},
	}
	for _, p := range ports {
		r.ports[p] = proc.FreePort(d.owner)
	}
	r.env = map[string]string{control.EnvConfig: r.config, control.EnvDataDir: r.dir, "RURALZ_ADMIN_TOKEN_FILE": d.adminToken}
	return r
}

// configure writes the process configuration of every replica.
func (d *deployment) configure(t *testing.T) {
	t.Helper()
	repository := fmt.Sprintf("url: %q, credentialsFile: %s, caFile: %s", d.forge.URL("shop"), d.forge.CredentialsFile(d.owner), d.forge.CAFile(d.owner))
	bound := []string{}
	for _, b := range d.bundles {
		bound = append(bound, fmt.Sprintf("{%s, directory: %s, environments: [%s]}", repository, b.directory, b.environment))
	}
	body := strings.Join([]string{
		"keyEncryptionKeyFile: " + d.kekFile,
		"trust: {rootKeyFile: " + d.root.public + "}",
		"api: {tlsCertFile: " + d.apiCert + ", tlsKeyFile: " + d.apiKey + "}",
		"git: {" + repository + ", bundles: [" + strings.Join(bound, ", ") + "]}",
		fmt.Sprintf("webhooks: [{source: %q, secretFile: %s}]", d.forge.URL("shop"), d.webhookSecretFile),
		d.more,
	}, "\n")
	for _, r := range d.replicas {
		own := ""
		if r.urlFile != "" {
			own = "\ncontrolStore: {driver: postgres, postgres: {urlFile: " + r.urlFile + "}}"
		}
		writeFile(t, r.config, body+own)
	}
}

// bringUp brings a deployment up as "Control-mode bootstrap" of
// docs/operations/01-deployment-topologies.md has an operator do it: the
// first replica serves an empty Control Store, the first administrators
// enroll with its bootstrap credential, the holder of the offline trust root
// signs the first anchor set, and two more replicas join.
func (s *site) bringUp(t *testing.T, name, more string, bundles ...binding) *deployment {
	t.Helper()
	d := s.newDeployment(t, name, more, bundles...)
	first := d.replicas[0]
	first.env[control.EnvAdvertise] = first.advertise()
	first.start(t)
	d.hire(t)
	d.anchor(t)
	for _, r := range d.replicas[1:] {
		d.join(t, r)
	}
	return d
}

// trustView is what the suite reads of GET /api/v1/trust.
type trustView struct {
	StoreEpoch time.Time `json:"storeEpoch"`
	AnchorSet  struct {
		Version time.Time `json:"version"`
	} `json:"anchorSet"`
	NextAnchorSet json.RawMessage `json:"nextAnchorSet"`
	ActiveKeyID   string          `json:"activeKeyId"`
	OnlineKeys    []struct {
		signed.OnlineKey
		State string `json:"state"`
	} `json:"onlineKeys"`
}

// trust reads the deployment's trust.
func (d *deployment) trust(t *testing.T) trustView {
	t.Helper()
	var v trustView
	d.staff.sec.call(t, http.MethodGet, "/api/v1/trust", nil, &v)
	return v
}

// anchor has the holder of the trust root sign the anchor set the
// deployment asks for, with the changes they make to it, and a
// security-admin upload it.
func (d *deployment) anchor(t *testing.T, changes ...func(*signed.UnsignedAnchorSet)) {
	t.Helper()
	var next []byte
	d.clk.until(t, "an anchor set to sign", 0, func() bool {
		v := d.trust(t)
		next = v.NextAnchorSet
		return len(next) > 0 && len(v.OnlineKeys) > 0
	})
	d.clk.walk(time.Second)
	d.staff.sec.call(t, http.MethodPost, "/api/v1/trust/anchor-sets", readFile(t, d.rootSigns(t, amend(t, next, changes...))), nil)
}

// amend makes changes to an anchor set that waits for its signature; without
// any, the root signs the file as it is.
func amend(t *testing.T, unsigned []byte, changes ...func(*signed.UnsignedAnchorSet)) []byte {
	t.Helper()
	if len(changes) == 0 {
		return unsigned
	}
	var set signed.UnsignedAnchorSet
	if err := json.Unmarshal(unsigned, &set); err != nil {
		t.Fatal(err)
	}
	for _, change := range changes {
		change(&set)
	}
	amended, err := json.Marshal(set)
	if err != nil {
		t.Fatal(err)
	}
	return amended
}

// rootSigns has the holder of the trust root sign an object on its offline
// host with ruralz trust sign, and returns the file of its Signed form.
func (d *deployment) rootSigns(t *testing.T, unsigned []byte) string {
	t.Helper()
	dir := t.TempDir()
	in, out := filepath.Join(dir, "unsigned.json"), filepath.Join(dir, "signed.json")
	writeFile(t, in, string(unsigned))
	d.must(t, nil, nil, "trust", "sign", in, "--root-key-file", d.root.private, "--output-file", out)
	return out
}

// retires waits until the deployment no longer holds an online key.
func (d *deployment) retires(t *testing.T, key string) {
	t.Helper()
	d.clk.until(t, "the online key "+key+" to retire", 0, func() bool {
		for _, k := range d.trust(t).OnlineKeys {
			if k.KeyID == key {
				return false
			}
		}
		return true
	})
}

// member is a replica as GET /api/v1/replicas lists it.
type member struct {
	ServerID   string `json:"serverId"`
	Address    string `json:"address"`
	Membership string `json:"membership"`
	Leader     bool   `json:"leader"`
	// AppliedIndex is that of its Control Store at LastReport.
	AppliedIndex uint64    `json:"appliedIndex"`
	LastReport   time.Time `json:"lastReport"`
}

// members lists the replicas of the membership.
func (d *deployment) members(t *testing.T) []member {
	t.Helper()
	var v struct {
		Replicas []member `json:"replicas"`
	}
	d.staff.root.call(t, http.MethodGet, "/api/v1/replicas", nil, &v)
	return v.Replicas
}

// join joins a replica and waits until it votes and serves: with a one-time
// token of an admin, or, where the Control Store is in a database, by its start
// alone.
func (d *deployment) join(t *testing.T, r *replica) {
	t.Helper()
	if d.database != nil {
		r.env[control.EnvAdvertise] = r.advertise()
	} else {
		var minted struct {
			Token string `json:"token"`
		}
		d.staff.root.call(t, http.MethodPost, "/api/v1/replicas", nil, &minted)
		token := filepath.Join(t.TempDir(), "join-token")
		writeFile(t, token, minted.Token+"\n")
		d.must(t, nil, nil, "control", "join", "--data-dir", r.dir, "--peer", d.leader(t).advertise(),
			"--advertise", r.advertise(), "--join-token-file", token)
	}
	r.start(t)
	d.clk.until(t, "replica "+r.name+" to vote and serve", 0, func() bool {
		return r.ready() && slices.ContainsFunc(d.members(t), func(m member) bool {
			return m.Address == r.advertise() && m.Membership == "voter"
		})
	})
}

// restart starts a replica again and waits until it is ready and has caught up
// with the others, as an operator does before the next one.
func (d *deployment) restart(t *testing.T, r *replica) {
	t.Helper()
	began, reached := d.clk.Now(), uint64(0)
	r.start(t)
	d.clk.until(t, "replica "+r.name+" to be ready and to catch up", 0, func() bool {
		if !r.ready() {
			return false
		}
		all := d.members(t)
		if slices.ContainsFunc(all, func(m member) bool { return !m.LastReport.After(began) }) {
			return false
		}
		if reached == 0 {
			reached = slices.MaxFunc(all, func(a, b member) int { return cmp.Compare(a.AppliedIndex, b.AppliedIndex) }).AppliedIndex
		}
		return slices.ContainsFunc(all, func(m member) bool { return m.Address == r.advertise() && m.AppliedIndex >= reached })
	})
}

// leader returns the replica that leads, waiting while there is none.
func (d *deployment) leader(t *testing.T) *replica {
	t.Helper()
	var leader *replica
	d.clk.pace(t, "a leader of "+d.name, func() bool {
		for _, r := range d.replicas {
			if r.running.Load() && r.leads() {
				leader = r
			}
		}
		return leader != nil
	})
	return leader
}

// counter returns a counter of the deployment as it is now, the sum over its
// replicas: what a leader counted stays with it when another one takes over.
func (d *deployment) counter(name string, match promtext.Labels) float64 {
	d.clk.fresh()
	sum := 0.0
	for _, r := range d.replicas {
		if r.running.Load() {
			sum += r.metrics().Sum(name, match)
		}
	}
	return sum
}

// follower returns a running replica that does not lead.
func (d *deployment) follower(t *testing.T) *replica {
	t.Helper()
	leader := d.leader(t)
	for _, r := range d.replicas {
		if r.running.Load() && r != leader {
			return r
		}
	}
	t.Fatalf("%s has no follower", d.name)
	return nil
}

// streams returns the addresses of the 8091 of the ready replicas, which is
// where a load balancer sends the Nodes.
func (d *deployment) streams() []string {
	var out []string
	for _, r := range d.replicas {
		if r.running.Load() && r.ready() {
			out = append(out, r.address(control.PortStream))
		}
	}
	return out
}
