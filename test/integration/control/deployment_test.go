// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && linux

package control_test

import (
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control"
	"github.com/ravindu-rev/ruralz/internal/control/keys"
	"github.com/ravindu-rev/ruralz/internal/signing/signingtest"
	"github.com/ravindu-rev/ruralz/internal/testkit/gitserver"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockup"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
	"github.com/ravindu-rev/ruralz/internal/testkit/proc"
)

// site is what a deployment of Ruralz Control finds and what outlives it:
// the clock, the forge, the trust root's offline host, the operators'
// certificate authority, the Upstreams, and the ports of the Nodes.
type site struct {
	clk *driver
	tap *tap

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
	// deployments are those of Ruralz Control that were set up here, and
	// nodes the Nodes.
	deployments []*deployment
	nodes       []*node
}

// trustRoot is the trust root on its offline host: the files of its private
// and public halves.
type trustRoot struct{ private, public string }

// newSite prepares a site.
func newSite(t *testing.T) *site {
	t.Helper()
	dir := t.TempDir()
	s := &site{
		clk: newDriver(t), forge: gitserver.Start(t, gitserver.Options{User: "ci", Token: "t0ken"}),
		apiCAFile: filepath.Join(dir, "api-ca.pem"), webhookSecret: "It's a Secret to Everybody",
		webhookSecretFile: filepath.Join(dir, "webhook-secret"), adminToken: filepath.Join(dir, "admin-token"),
		root:    trustRoot{private: filepath.Join(dir, "root.key"), public: filepath.Join(dir, "root.pub")},
		webPort: proc.FreePort(t), adminPort: proc.FreePort(t),
		orders: upstream(t, "orders", http.StatusOK), broken: upstream(t, "broken", http.StatusServiceUnavailable),
	}
	s.tap = &tap{clk: s.clk}
	s.repo = s.forge.Create("shop")
	key := signingtest.NewKey(t)
	writeFile(t, s.root.private, string(key.PKCS8PEM(t)))
	writeFile(t, s.root.public, string(key.PublicKeyPEM(t)))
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
		for _, r := range d.replicas {
			if r.running.Load() {
				r.kill()
			}
		}
		for _, r := range d.replicas {
			r.ended(t)
		}
	}
	s.tap.checkAnswers(t)
	if !t.Failed() {
		return
	}
	for _, d := range s.deployments {
		for _, r := range d.replicas {
			t.Logf("the end of the log of replica %s:\n%s", r.name, tail(r.log.String(), logTail))
		}
	}
	for _, n := range s.nodes {
		t.Logf("the end of the log of Node %s:\n%s", n.name, tail(n.log.String(), logTail))
	}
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

// deployment is one Ruralz Control deployment: its replicas, its accounts
// and its settings.
type deployment struct {
	*site
	name     string
	replicas []*replica
	staff    staff
	// turn picks the replica the next call of the REST API goes to.
	turn int
	// registryCAs verify the registries of registries[].
	registryCAs *x509.CertPool
	// more are lines of the process configuration beside those every
	// deployment has, bundles the git.bundles[] of it.
	more    string
	bundles []binding
}

// binding binds an Environment to a directory of the repository that holds
// its Bundle, in place of bundle/.
type binding struct{ directory, environment string }

// newDeployment returns a deployment of three replicas, none started.
func (s *site) newDeployment(t *testing.T, name, more string, bundles ...binding) *deployment {
	t.Helper()
	d := &deployment{site: s, name: name, more: more, bundles: bundles}
	for i := range 3 {
		dir := t.TempDir()
		r := &replica{
			d: d, name: fmt.Sprintf("%s-%d", name, i+1), dir: filepath.Join(dir, "data"), config: filepath.Join(dir, "ruralz-control.yaml"),
			log: &logBuffer{}, link: newLink(), ports: map[int]int{},
		}
		for _, p := range []int{control.PortAPI, control.PortStream, control.PortPeer, control.PortAdmin} {
			r.ports[p] = proc.FreePort(t)
		}
		r.env = map[string]string{control.EnvConfig: r.config, control.EnvDataDir: r.dir, "RURALZ_ADMIN_TOKEN_FILE": s.adminToken}
		d.replicas = append(d.replicas, r)
	}
	kek := make([]byte, keys.KEKSize)
	_, _ = rand.Read(kek)
	kekFile := filepath.Join(t.TempDir(), "kek")
	writeFile(t, kekFile, string(kek))
	d.configure(t, kekFile)
	s.deployments = append(s.deployments, d)
	return d
}

// configure writes the process configuration of every replica.
func (d *deployment) configure(t *testing.T, kekFile string) {
	t.Helper()
	repository := fmt.Sprintf("url: %q, credentialsFile: %s, caFile: %s", d.forge.URL("shop"), d.forge.CredentialsFile(t), d.forge.CAFile(t))
	bound := []string{}
	for _, b := range d.bundles {
		bound = append(bound, fmt.Sprintf("{%s, directory: %s, environments: [%s]}", repository, b.directory, b.environment))
	}
	body := strings.Join([]string{
		"keyEncryptionKeyFile: " + kekFile,
		"trust: {rootKeyFile: " + d.root.public + "}",
		"api: {tlsCertFile: " + d.apiCert + ", tlsKeyFile: " + d.apiKey + "}",
		"git: {" + repository + ", bundles: [" + strings.Join(bound, ", ") + "]}",
		fmt.Sprintf("webhooks: [{source: %q, secretFile: %s}]", d.forge.URL("shop"), d.webhookSecretFile),
		d.more,
	}, "\n")
	for _, r := range d.replicas {
		writeFile(t, r.config, body)
	}
}

// bringUp brings a deployment up as "Control-mode bootstrap" of
// docs/operations/01-deployment-topologies.md has an operator do it: the
// first replica serves an empty Control Store, the first administrators
// enroll with its bootstrap credential, the holder of the offline trust root
// signs the first anchor set, and two more replicas join with a join token
// each.
func (s *site) bringUp(t *testing.T, name, more string, bundles ...binding) *deployment {
	t.Helper()
	d := s.newDeployment(t, name, more, bundles...)
	first := d.replicas[0]
	first.env[control.EnvAdvertise] = first.address(control.PortPeer)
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
	StoreEpoch    time.Time       `json:"storeEpoch"`
	NextAnchorSet json.RawMessage `json:"nextAnchorSet"`
	ActiveKeyID   string          `json:"activeKeyId"`
	OnlineKeys    []struct {
		KeyID string `json:"keyId"`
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
// deployment asks for, and a security-admin upload it.
func (d *deployment) anchor(t *testing.T) {
	t.Helper()
	var next json.RawMessage
	d.clk.until(t, "an anchor set to sign", 0, func() bool {
		v := d.trust(t)
		next = v.NextAnchorSet
		return len(next) > 0 && len(v.OnlineKeys) > 0
	})
	d.clk.walk(time.Second)
	dir := t.TempDir()
	unsigned, signed := filepath.Join(dir, "anchor-set.json"), filepath.Join(dir, "anchor-set.signed.json")
	writeFile(t, unsigned, string(next))
	d.must(t, nil, nil, "trust", "sign", unsigned, "--root-key-file", d.root.private, "--output-file", signed)
	b, err := os.ReadFile(signed) //nolint:gosec // G304: a file of the test.
	if err != nil {
		t.Fatal(err)
	}
	d.staff.sec.call(t, http.MethodPost, "/api/v1/trust/anchor-sets", b, nil)
}

// member is a replica as GET /api/v1/replicas lists it.
type member struct {
	ServerID   string `json:"serverId"`
	Address    string `json:"address"`
	Membership string `json:"membership"`
	Leader     bool   `json:"leader"`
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

// join joins a replica with a one-time token of an admin and waits until it
// votes and serves.
func (d *deployment) join(t *testing.T, r *replica) {
	t.Helper()
	var minted struct {
		Token string `json:"token"`
	}
	d.staff.root.call(t, http.MethodPost, "/api/v1/replicas", nil, &minted)
	token := filepath.Join(t.TempDir(), "join-token")
	writeFile(t, token, minted.Token+"\n")
	d.must(t, nil, nil, "control", "join", "--data-dir", r.dir, "--peer", d.leader(t).address(control.PortPeer),
		"--advertise", r.address(control.PortPeer), "--join-token-file", token)
	r.start(t)
	d.clk.until(t, "replica "+r.name+" to vote and serve", 0, func() bool {
		return r.ready() && slices.ContainsFunc(d.members(t), func(m member) bool {
			return m.Address == r.address(control.PortPeer) && m.Membership == "voter"
		})
	})
}

// leader returns the replica that leads, waiting while there is none.
func (d *deployment) leader(t *testing.T) *replica {
	t.Helper()
	var leader *replica
	d.clk.still(t, "a leader of "+d.name, func() bool {
		for _, r := range d.replicas {
			if r.running.Load() && r.leads() {
				leader = r
			}
		}
		return leader != nil
	})
	return leader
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
