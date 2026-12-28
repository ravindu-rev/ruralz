// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"io"
	"math/big"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/config"
	"github.com/ravindu-rev/ruralz/internal/control/join"
	"github.com/ravindu-rev/ruralz/internal/control/pki"
	"github.com/ravindu-rev/ruralz/internal/control/replicadir"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/raft"
)

// testServerID is the server ID of the directories these tests write.
const testServerID = "01JRBPNC0000000000000000AA"

// dropPeerCertificate removes a stopped replica's peer certificate.
func (n *node) dropPeerCertificate() {
	n.h.t.Helper()
	if err := os.RemoveAll(filepath.Join(n.dir, string(replicadir.Peer))); err != nil {
		n.h.t.Fatal(err)
	}
}

// TestFirstServeStartsAgain: a first serve that stopped at any point
// before it held its own peer certificate starts again as the first serve
// of the same server ID and ends with its CAs, its certificates and one
// bootstrap credential.
func TestFirstServeStartsAgain(t *testing.T) {
	for _, tc := range []struct {
		name string
		stop func(t *testing.T, n *node)
	}{
		{name: "stopped after its identity", stop: func(t *testing.T, n *node) {
			if err := (replicadir.Dir{Root: n.dir}).Init(testServerID, n.advertise()); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "stopped after its Control Store was written", stop: func(t *testing.T, n *node) {
			d := replicadir.Dir{Root: n.dir}
			if err := d.Init(testServerID, n.advertise()); err != nil {
				t.Fatal(err)
			}
			creds, err := loadCredentials(d, &config.Config{}, "")
			if err != nil {
				t.Fatal(err)
			}
			rc := raft.Config{
				DataDir: n.dir, ServerID: testServerID, Address: n.advertise(), Listener: listen(t.Context(), t, ""),
				TLS: creds.peerSource(), Bootstrap: true, BinaryVersion: "0.2.0", Clock: n.h.clk,
			}
			n.options().Raft(&rc)
			store, err := raft.Open(rc)
			if err != nil {
				t.Fatal(err)
			}
			if err := store.Shutdown(t.Context()); err != nil {
				t.Fatal(err)
			}
			if has, err := d.HasControlStore(); !has || err != nil {
				t.Fatalf("the interrupted serve left no Control Store: %v", err)
			}
		}},
		{name: "stopped after its CAs were committed", stop: func(t *testing.T, n *node) {
			n.start()
			waitFor(t, "the first serve's CAs and bootstrap credential", func() bool {
				has, err := n.r.access.HasBootstrap()
				return n.leads() && n.issued() && has && err == nil
			})
			n.stop()
			n.dropPeerCertificate()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			n := h.newNode("")
			n.env[EnvAdvertise] = n.advertise()
			tc.stop(t, n)
			d := replicadir.Dir{Root: n.dir}
			id, _, err := d.ServerID()
			if err != nil {
				t.Fatal(err)
			}
			before, _ := os.ReadFile(filepath.Join(n.dir, bootstrapCredentialFile))
			n.start()
			waitFor(t, "the first serve to finish", func() bool {
				has, err := n.r.access.HasBootstrap()
				return n.leads() && n.issued() && has && err == nil
			})
			if n.r.id != id {
				t.Errorf("the serve runs as %s, want %s", n.r.id, id)
			}
			for _, kind := range pki.Kinds() {
				if _, err := n.r.ca.CA(kind); err != nil {
					t.Errorf("the %s CA: %v", kind, err)
				}
			}
			if joined, err := d.Joined(); !joined || err != nil {
				t.Errorf("the directory holds no complete identity: %v", err)
			}
			after, err := os.ReadFile(filepath.Join(n.dir, bootstrapCredentialFile))
			if err != nil || (len(before) > 0 && string(before) != string(after)) {
				t.Errorf("the bootstrap credential changed or is missing: %v", err)
			}
			n.stop()
			n.start()
			if n.r.first {
				t.Error("a serve that holds its peer certificate counts as the first")
			}
		})
	}
}

// TestFirstServeWaitsForItsBootstrapCredential: while the bootstrap
// credential cannot be stored, here because its file went away after the
// start checked it, the first serve issues no certificate, so the next
// serve still counts as the first and stores the credential.
func TestFirstServeWaitsForItsBootstrapCredential(t *testing.T) {
	h := newHarness(t)
	cred, err := access.NewBootstrapCredential(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "credential")
	writeCredential := func() {
		t.Helper()
		if err := os.WriteFile(file, []byte(cred+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeCredential()
	n := h.newNode("bootstrap:\n  adminCredentialFile: " + file + "\n")
	n.env[EnvAdvertise] = n.advertise()
	o := n.options()
	bind := o.Listen
	o.Listen = func(ctx context.Context, port int, loopback bool) (net.Listener, error) {
		_ = os.Remove(file)
		return bind(ctx, port, loopback)
	}
	r, err := start(context.Background(), o, n.out)
	if err != nil {
		t.Fatal(err)
	}
	n.r, n.sigs, n.exit = r, make(chan os.Signal, 4), make(chan int, 1)
	go func() { n.exit <- r.serve(context.Background(), n.sigs) }()
	waitFor(t, "the CAs to wait for the credential", func() bool {
		return strings.Contains(n.out.String(), "the bootstrap credential is not stored yet")
	})
	if n.issued() {
		t.Error("the replica holds certificates before its bootstrap credential is stored")
	}
	n.stop()
	writeCredential()
	n.start()
	waitFor(t, "the first serve to finish", func() bool {
		has, err := n.r.access.HasBootstrap()
		return n.leads() && n.issued() && has && err == nil
	})
	if _, err := n.r.access.AuthenticateBearer(cred); err != nil {
		t.Errorf("the file's bootstrap credential = %v", err)
	}
	if _, err := os.Stat(filepath.Join(n.dir, bootstrapCredentialFile)); err == nil {
		t.Error("the replica wrote a credential of its own beside the configured one")
	}
}

// TestServeRefusesAnIncompleteDirectory: a data directory that a join left
// incomplete, or that lost its Control Store, its server ID or, beside
// other replicas, its peer certificate, is refused instead of starting
// another deployment.
func TestServeRefusesAnIncompleteDirectory(t *testing.T) {
	h := newHarness(t)
	leaf := func(t *testing.T, d replicadir.Dir) {
		t.Helper()
		key, err := d.EnsureKey(replicadir.Peer)
		if err != nil {
			t.Fatal(err)
		}
		if err := d.WriteChain(replicadir.Peer, [][]byte{peerLeaf(t, key, testServerID, "127.0.0.1")}); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name string
		dir  func(t *testing.T, d replicadir.Dir, advertise string)
		want string
	}{
		{name: "a join stopped after its peer certificate", want: "no " + replicadir.ServerIDFile, dir: func(t *testing.T, d replicadir.Dir, _ string) {
			leaf(t, d)
		}},
		{name: "a join stopped before its server ID", want: "no " + replicadir.ServerIDFile, dir: func(t *testing.T, d replicadir.Dir, _ string) {
			leaf(t, d)
			if err := d.SetJoinPeer("127.0.0.1:8092"); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "a join without its peer certificate", want: "a join but no peer certificate", dir: func(t *testing.T, d replicadir.Dir, advertise string) {
			if err := errors.Join(d.SetJoinPeer("127.0.0.1:8092"), d.Init(testServerID, advertise)); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "a peer certificate without a Control Store", want: "a peer certificate but no Control Store", dir: func(t *testing.T, d replicadir.Dir, advertise string) {
			leaf(t, d)
			if err := d.Init(testServerID, advertise); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hh := *h
			hh.t = t
			n := hh.newNode("")
			n.env[EnvAdvertise] = n.advertise()
			tc.dir(t, replicadir.Dir{Root: n.dir}, n.advertise())
			if _, err := start(context.Background(), n.options(), io.Discard); exitOf(err) != ExitRefused || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("start = %v, want a refusal naming %q", err, tc.want)
			}
			if n.peerLn != nil {
				_ = n.peerLn.Close()
			}
		})
	}
	t.Run("a Control Store with other replicas", func(t *testing.T) {
		h := newHarness(t)
		n := h.firstServe("")
		tok, err := n.r.joiner.Mint(t.Context(), join.MintOptions{Peer: n.advertise()})
		if err != nil {
			t.Fatal(err)
		}
		other := replicadir.Dir{Root: filepath.Join(t.TempDir(), "data")}
		if _, err := (join.Client{Clock: h.clk}).JoinDir(t.Context(), other, tok.String(), "", "127.0.0.1:1"); err != nil {
			t.Fatal(err)
		}
		pending := 0
		_ = n.r.store.View(func(v controlstore.View) { pending = len(v.Pending()) })
		if pending != 1 {
			t.Fatalf("%d pending members, want the joined one", pending)
		}
		n.stop()
		n.dropPeerCertificate()
		const want = "a Control Store with other replicas but no peer certificate"
		if _, err := start(context.Background(), n.options(), io.Discard); exitOf(err) != ExitRefused || !strings.Contains(err.Error(), want) {
			t.Errorf("start = %v, want a refusal naming %q", err, want)
		}
	})
}

// peerLeaf returns a certificate naming server id at the address host, as
// a peer certificate does.
func peerLeaf(t *testing.T, key *ecdsa.PrivateKey, id, host string) []byte {
	t.Helper()
	ca, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "replica"}, URIs: []*url.URL{pki.PeerURI(id)},
		IPAddresses: []net.IP{net.ParseIP(host)}, NotBefore: testStart.Add(-time.Hour), NotAfter: testStart.Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, ca)
	if err != nil {
		t.Fatal(err)
	}
	return der
}
