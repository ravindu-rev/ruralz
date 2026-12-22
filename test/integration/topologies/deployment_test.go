// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && linux

package topologies_test

import (
	"cmp"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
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
	// config is the process configuration every replica carries.
	config   string
	replicas []*topology.Replica
	root     *trustRoot
	// admin and security are the first people: a global admin and a global
	// security-admin.
	admin, security *person
}

// trustRoot is the offline key that signs what a deployment may sign with.
type trustRoot struct{ publicFile, privateFile string }

// newTrustRoot makes a trust root, as its holder does with openssl.
func newTrustRoot(t *testing.T, r *rig, name string) *trustRoot {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	private, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	public, err := x509.MarshalPKIXPublicKey(key.Public())
	if err != nil {
		t.Fatal(err)
	}
	return &trustRoot{
		privateFile: r.file(t, name+"/offline/trust-root.key", r.WithCanary(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: private}))),
		publicFile:  r.file(t, name+"/trust-root.pem", pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: public})),
	}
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
	kek := make([]byte, 16)
	if _, err := rand.Read(kek); err != nil {
		t.Fatal(err)
	}
	text := hex.EncodeToString(kek) // the 32 bytes the key is
	r.Secret(name+"'s key-encryption key", text)
	d.config = fmt.Sprintf("keyEncryptionKeyFile: %s\ntrust:\n  rootKeyFile: %s\n%s", r.file(t, name+"/key-encryption-key", []byte(text)), d.root.publicFile, settings)
	return d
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
	r, err := d.r.AddReplica(topology.ReplicaOptions{Host: h, Config: []byte(d.config), Advertise: first})
	if err != nil {
		t.Fatal(err)
	}
	d.replicas = append(d.replicas, r)
	return r
}

// serve starts a replica and waits until it is ready.
func (d *deployment) serve(t *testing.T, r *topology.Replica) {
	t.Helper()
	if err := r.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := r.WaitReady(t.Context()); err != nil {
		t.Fatal(err)
	}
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
	signed := d.root.sign(t, d.r, d.name+"/anchor-set", trust.Next)
	d.do(t, call{method: http.MethodPost, path: "/api/v1/trust/anchor-sets", as: d.security, stepUp: true, in: signed, want: http.StatusCreated}, nil)
}

// sign has the holder of the trust root sign the object, and returns the
// file with what ruralz trust sign wrote.
func (k *trustRoot) sign(t *testing.T, r *rig, name string, object []byte) []byte {
	t.Helper()
	unsigned := r.file(t, name+".json", object)
	signed := unsigned + ".signed"
	res, err := r.Ruralz(t.Context(), topology.Command{Args: []string{"trust", "sign", unsigned, "--root-key-file", k.privateFile, "--output-file", signed}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Code != 0 {
		t.Fatal(res)
	}
	b, err := os.ReadFile(signed) //nolint:gosec // G304: what the command just wrote.
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// join adds a replica: the admin gets it a join token, ruralz control join
// redeems that on the new host, and ruralz control serve starts it.
func (d *deployment) join(t *testing.T) *topology.Replica {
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
	res, err := d.r.Ruralz(t.Context(), topology.Command{
		Args: []string{"control", "join", "--data-dir", r.DataDir(), "--peer", minted.Peer, "--advertise", r.PeerAddr(), "--join-token-file", token},
		Host: r.Host(), Env: r.Env(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Code != 0 {
		t.Fatal(res)
	}
	contains(t, "ruralz control join", res.Stdout, "joined as")
	d.serve(t, r)
	return r
}

// member is a replica as GET /api/v1/replicas shows it.
type member struct {
	ServerID   string `json:"serverId"`
	Address    string `json:"address"`
	Membership string `json:"membership"`
	Leader     bool   `json:"leader"`
}

// members returns the members of the deployment.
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

// ready waits until every Node is ready.
func (r *rig) ready(t *testing.T, nodes ...*topology.Node) {
	t.Helper()
	for _, n := range nodes {
		r.until(t, realTime, n.Name()+" is ready", func() error {
			if p := n.Process(); p.State() != nil {
				_, stderr := p.Output()
				t.Fatalf("%s ended with %v: %s", n.Name(), p.State(), stderr)
			}
			doc, status, err := n.Readyz(t.Context())
			if err == nil && status != http.StatusOK {
				err = fmt.Errorf("%d %+v", status, doc)
			}
			return err
		})
	}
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
