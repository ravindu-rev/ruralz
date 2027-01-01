// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && linux

package topologies_test

import (
	"cmp"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/testkit/topology"
)

// deployment is a deployment of Ruralz Control: its replicas, the
// configuration they share, the trust root its holder keeps offline, and
// the people who run it.
type deployment struct {
	r    *rig
	name string
	net  *topology.Network
	// tools is the network of the forge and the registry, where its replicas
	// reach them, nil for their own.
	tools *topology.Network
	// config is the process configuration every replica carries, and kek the
	// file with the key-encryption key that it names.
	config, kek string
	replicas    []*topology.Replica
	root        *trustRoot
	// admin and security are the first people: a global admin and a global
	// security-admin.
	admin, security *person
}

// keyPair is a key in the files that openssl writes: the private half, which
// its holder keeps to themself, and the public one.
type keyPair struct{ publicFile, privateFile string }

// newKeyPair writes the files of a key under name.
func newKeyPair(t *testing.T, r *rig, name string, key interface{ Public() crypto.PublicKey }) keyPair {
	t.Helper()
	private, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	public, err := x509.MarshalPKIXPublicKey(key.Public())
	if err != nil {
		t.Fatal(err)
	}
	return keyPair{
		privateFile: r.file(t, name+".key", r.WithCanary(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: private}))),
		publicFile:  r.file(t, name+".pem", pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: public})),
	}
}

// trustRoot is the offline key that signs what a deployment may sign with.
type trustRoot struct{ keyPair }

// newTrustRoot makes a trust root, as its holder does.
func newTrustRoot(t *testing.T, r *rig, name string) *trustRoot {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return &trustRoot{newKeyPair(t, r, name+"/trust-root", key)}
}

// file writes a file that a process or a command reads.
func (r *rig) file(t *testing.T, name string, data []byte) string {
	t.Helper()
	path, err := r.File(name, data)
	if err != nil {
		t.Fatal(err)
	}
	return path
}

// newDeployment returns the deployment name in network n, without a replica
// yet. settings is its process configuration beyond the keys every
// deployment has.
func newDeployment(t *testing.T, r *rig, name string, n *topology.Network, settings string) *deployment {
	t.Helper()
	d := &deployment{r: r, name: name, net: n, root: newTrustRoot(t, r, name)}
	d.configured(t, settings)
	return d
}

// configured gives the deployment a key-encryption key and its process
// configuration: the keys every deployment has, and settings.
func (d *deployment) configured(t *testing.T, settings string) {
	t.Helper()
	key := make([]byte, 16)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	text := hex.EncodeToString(key) // the 32 bytes the key is
	d.r.Secret(d.name+"'s key-encryption key", text)
	d.kek = d.r.file(t, d.name+"/key-encryption-key", []byte(text))
	d.config = fmt.Sprintf("keyEncryptionKeyFile: %s\ntrust:\n  rootKeyFile: %s\n%s", d.kek, d.root.publicFile, settings)
}

// serving returns a replica that runs, the first one when none does.
func (d *deployment) serving() *topology.Replica {
	for _, r := range d.replicas {
		if p := r.Process(); p != nil && p.State() == nil {
			return r
		}
	}
	return d.replicas[0]
}

// replica adds a host with a replica that does not run yet. first is the
// one that starts the deployment.
func (d *deployment) replica(t *testing.T, first bool) *topology.Replica {
	t.Helper()
	h, err := d.net.AddHost(fmt.Sprintf("%s-%d", d.name, len(d.replicas)+1))
	if err != nil {
		t.Fatal(err)
	}
	if d.tools != nil {
		if err := h.Reach(d.tools); err != nil {
			t.Fatal(err)
		}
	}
	r, err := d.r.AddReplica(topology.ReplicaOptions{Host: h, Config: []byte(d.config), Advertise: first})
	if err != nil {
		t.Fatal(err)
	}
	d.replicas = append(d.replicas, r)
	return r
}

// serve starts replicas and waits until each is ready, and has the
// certificate that a leader issues it for its REST API. Those of a
// deployment that all stopped start together, since one alone has no leader.
func (d *deployment) serve(t *testing.T, replicas ...*topology.Replica) {
	t.Helper()
	for _, r := range replicas {
		if err := r.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	for _, r := range replicas {
		if err := r.WaitReady(t.Context()); err != nil {
			t.Fatal(err)
		}
		d.r.until(t, realTime, r.Name()+" serves its REST API", func() error {
			_, err := d.ask(t.Context(), call{method: http.MethodGet, path: "/api/v1/nodes", want: http.StatusUnauthorized, from: r}, nil)
			return err
		})
	}
}

// reconfigure gives the deployment another process configuration, which each
// replica that runs applies by itself.
func (d *deployment) reconfigure(t *testing.T, config string) {
	t.Helper()
	d.config = config
	for _, r := range d.replicas {
		if err := r.SetConfig([]byte(config)); err != nil {
			t.Fatal(err)
		}
		d.r.applies(t, r, config)
	}
}

// applies waits until a replica runs on the process configuration config.
func (r *rig) applies(t *testing.T, replica adminPort, config string) {
	t.Helper()
	r.until(t, realTime, "the replica applies its changed process configuration", func() error {
		m, err := metrics(t.Context(), replica)
		if err == nil {
			_, err = gauge(m, "ruralz_control_config_info", "digest", digestOf(config))
		}
		return err
	})
}

// digestOf returns the digest by which a replica names the process
// configuration config.
func digestOf(config string) string {
	sum := sha256.Sum256([]byte(config))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// on runs a ruralz command on the host of a replica, with the settings of
// its process, and fails the test unless it exits with want.
func (d *deployment) on(t *testing.T, r *topology.Replica, want int, args ...string) topology.CommandResult {
	t.Helper()
	res, err := d.r.Ruralz(t.Context(), topology.Command{Args: args, Host: r.Host(), Env: r.Env()})
	if err != nil {
		t.Fatal(err)
	}
	if res.Code != want {
		t.Fatalf("%v; want exit code %d", res, want)
	}
	return res
}

// first starts the deployment: ruralz control serve on an empty Control
// Store.
func (d *deployment) first(t *testing.T) {
	t.Helper()
	d.serve(t, d.replica(t, true))
}

// administrators creates the first admin and security-admin with the
// bootstrap credential, and has the admin issue the API tokens of their
// commands.
func (d *deployment) administrators(t *testing.T) {
	t.Helper()
	// The first serve writes the credential, then makes its CAs and with
	// them the certificate of 8090.
	var credential string
	d.r.until(t, realTime, "the first replica takes its bootstrap credential", func() (err error) {
		if credential, err = d.replicas[0].BootstrapCredential(); err != nil {
			return err
		}
		_, err = d.ask(t.Context(), call{method: http.MethodGet, path: "/api/v1/trust", bearer: credential}, nil)
		return err
	})
	d.admin = d.invite(t, call{bearer: credential}, d.name+"-admin", everywhere(access.RoleAdmin))
	d.security = d.invite(t, call{bearer: credential}, d.name+"-security", everywhere(access.RoleSecurityAdmin))
	d.token(t, d.admin, d.admin)
	d.token(t, d.admin, d.security)
}

// person creates an account with grants, a session and an API token.
func (d *deployment) person(t *testing.T, name string, grants ...access.Grant) *person {
	t.Helper()
	p := d.invite(t, call{as: d.admin, stepUp: true}, name, grants...)
	d.token(t, d.admin, p)
	return p
}

// anchor has the trust root's holder sign the next anchor set, offline, and
// the security-admin upload it.
func (d *deployment) anchor(t *testing.T) {
	t.Helper()
	var trust struct {
		Next json.RawMessage `json:"nextAnchorSet"`
	}
	d.do(t, call{method: http.MethodGet, path: "/api/v1/trust", as: d.security}, &trust)
	b, err := os.ReadFile(d.root.sign(t, d.r, d.name+"/anchor-set", trust.Next))
	if err != nil {
		t.Fatal(err)
	}
	d.do(t, call{method: http.MethodPost, path: "/api/v1/trust/anchor-sets", as: d.security, stepUp: true, in: b, want: http.StatusCreated}, nil)
}

// sign has the holder of the trust root sign the object, and returns the
// file that ruralz trust sign wrote.
func (k *trustRoot) sign(t *testing.T, r *rig, name string, object []byte) string {
	t.Helper()
	unsigned := r.file(t, name+".json", object)
	signed := strings.TrimSuffix(unsigned, ".json") + ".signed"
	res, err := r.Ruralz(t.Context(), topology.Command{Args: []string{"trust", "sign", unsigned, "--root-key-file", k.privateFile, "--output-file", signed}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Code != 0 {
		t.Fatal(res)
	}
	return signed
}

// join adds a replica: the admin gets it a join token, ruralz control join
// redeems that on the new host, and ruralz control serve starts it.
func (d *deployment) join(t *testing.T) {
	t.Helper()
	var minted struct {
		Token string `json:"token"`
		Peer  string `json:"peer"`
	}
	d.do(t, call{
		method: http.MethodPost, path: "/api/v1/replicas", as: d.admin, in: struct{}{}, want: http.StatusCreated,
		issues: map[string]string{"token": "a join token"},
	}, &minted)
	r := d.replica(t, false)
	token := d.r.file(t, fmt.Sprintf("%s/%s-join-token", d.name, r.Name()), []byte(minted.Token+"\n"))
	res := d.on(t, r, 0, "control", "join", "--data-dir", r.DataDir(), "--peer", minted.Peer, "--advertise", r.PeerAddr(), "--join-token-file", token)
	contains(t, "ruralz control join", res.Stdout, "joined as")
	d.serve(t, r)
}

// member is a replica as GET /api/v1/replicas shows it.
type member struct {
	ServerID   string `json:"serverId"`
	Address    string `json:"address"`
	Membership string `json:"membership"`
	Leader     bool   `json:"leader"`
	// Clusters are those of a regional relay.
	Clusters []string `json:"clusters"`
}

// members returns the members of the deployment, and its regional relays.
func (d *deployment) members(ctx context.Context) ([]member, error) {
	var list struct {
		Replicas []member `json:"replicas"`
	}
	_, err := d.ask(ctx, call{method: http.MethodGet, path: "/api/v1/replicas", as: d.admin}, &list)
	return list.Replicas, err
}

// voters waits until the deployment has n voters and a leader, and returns
// the replica that leads.
func (d *deployment) voters(t *testing.T, n int) *topology.Replica {
	t.Helper()
	var leader *topology.Replica
	d.r.until(t, realTime, fmt.Sprintf("%d voters, one of them the leader", n), func() error {
		list, err := d.members(t.Context())
		if err != nil {
			return err
		}
		voters := 0
		leader = nil
		for _, m := range list {
			if m.Membership == "voter" {
				voters++
			}
			if m.Leader {
				i := slices.IndexFunc(d.replicas, func(r *topology.Replica) bool { return r.PeerAddr() == m.Address })
				if i >= 0 {
					leader = d.replicas[i]
				}
			}
		}
		if voters != n || leader == nil {
			return fmt.Errorf("the members are %+v", list)
		}
		return nil
	})
	return leader
}

// bootstrap brings the deployment up with n replicas, by the first four
// steps of the documented order.
func (d *deployment) bootstrap(t *testing.T, n int) {
	t.Helper()
	d.first(t)
	d.administrators(t)
	d.anchor(t)
	for len(d.replicas) < n {
		d.join(t)
	}
	d.voters(t, n)
}

// nodeToken has the security-admin mint an Enrollment token for cluster.
func (d *deployment) nodeToken(t *testing.T, cluster string) string {
	t.Helper()
	file := filepath.Join(filepath.Dir(d.security.tokenFile), fmt.Sprintf("node-token-%s-%d", cluster, d.r.Now().UnixNano()))
	d.security.runs(t, "node", "token", "--cluster", cluster, "--output-file", file)
	info, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("ruralz node token wrote a file with mode %v, want one for its owner alone", info.Mode())
	}
	b, err := os.ReadFile(file) //nolint:gosec // G304: what the command just wrote.
	if err != nil {
		t.Fatal(err)
	}
	token := strings.TrimSpace(string(b))
	d.r.Secret("an Enrollment token of "+cluster, token)
	return token
}

// place is where a Node runs and what it is started with.
type place struct {
	cluster string
	net     *topology.Network
	// control is the address the Node dials, that of one replica unless it
	// says otherwise.
	control string
	// store is the State Store of its Cell, "" for none.
	store string
	env   []string
	// token is an Enrollment token minted before, "" for a fresh one.
	token string
}

// node starts a Node on a host of its own with an Enrollment token, and does
// not wait for it.
func (d *deployment) node(t *testing.T, p place) *topology.Node {
	t.Helper()
	nodes := len(d.r.nodes)
	h, err := p.net.AddHost(fmt.Sprintf("%s-node-%d", p.cluster, nodes+1))
	if err != nil {
		t.Fatal(err)
	}
	if p.token == "" {
		p.token = d.nodeToken(t, p.cluster)
	}
	list, err := d.r.AddNodes(t.Context(), 1, topology.NodeOptions{
		Source: "ruralz-control://" + cmp.Or(p.control, d.replicas[0].StreamAddr()), Host: h,
		EnrollmentToken: p.token, StateStore: p.store, Env: p.env, NoWait: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	d.r.nodes = append(d.r.nodes, list[0])
	return list[0]
}

// oneServes waits until one of nodes serves the Revision digest, as a canary
// does once it activated it. A Rollout that is rolled back earlier ends at
// once, since no Node has to return from the Revision, while the canary may
// be about to activate it.
func (r *rig) oneServes(t *testing.T, factor time.Duration, digest string, nodes ...*topology.Node) {
	t.Helper()
	want := topology.DisplayRevision(digest)
	r.until(t, factor, "a Node serves "+want, func() error {
		var got []string
		for _, n := range nodes {
			doc, status, err := n.Readyz(t.Context())
			if err == nil && status == http.StatusOK && doc.Revision == want {
				return nil
			}
			got = append(got, fmt.Sprintf("%s: %d %+v %v", n.Name(), status, doc, err))
		}
		return fmt.Errorf("none does: %q", got)
	})
}

// serves waits until every Node of nodes serves the Revision digest.
func (r *rig) serves(t *testing.T, factor time.Duration, digest string, nodes ...*topology.Node) {
	t.Helper()
	want := topology.DisplayRevision(digest)
	for _, n := range nodes {
		r.until(t, factor, fmt.Sprintf("%s serves %s", n.Name(), want), func() error {
			doc, status, err := n.Readyz(t.Context())
			if err == nil && (status != http.StatusOK || doc.Revision != want) {
				err = fmt.Errorf("%d %+v", status, doc)
			}
			return err
		})
	}
}
