// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package replicadir

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// selfSigned returns a certificate for key's public half.
func selfSigned(t *testing.T, key *ecdsa.PrivateKey) *x509.Certificate {
	t.Helper()
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "r"}, NotBefore: time.Unix(0, 0), NotAfter: time.Unix(1<<31, 0)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	c, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// TestIdentity records a server ID and address once, and refuses a
// malformed server ID.
func TestIdentity(t *testing.T) {
	d := Dir{Root: filepath.Join(t.TempDir(), "data")}
	if _, ok, err := d.ServerID(); ok || err != nil {
		t.Fatalf("an empty directory has a server ID: %v", err)
	}
	if err := d.Init("not-a-ulid", "10.0.0.1:8092"); err == nil {
		t.Error("Init took a malformed server ID")
	}
	const id = "01JRBPNC0000000000000000AA"
	if err := d.Init(id, "10.0.0.1:8092"); err != nil {
		t.Fatal(err)
	}
	if got, ok, err := d.ServerID(); !ok || err != nil || got != id {
		t.Errorf("ServerID = %q, %v, %v", got, ok, err)
	}
	if got, ok, _ := d.Advertise(); !ok || got != "10.0.0.1:8092" {
		t.Errorf("Advertise = %q", got)
	}
	if err := d.Init(id, "10.0.0.2:8092"); err == nil {
		t.Error("a second Init passed")
	}
	if err := d.SetJoinPeer("10.0.0.3:8092"); err != nil {
		t.Fatal(err)
	}
	if got, ok, _ := d.JoinPeer(); !ok || got != "10.0.0.3:8092" {
		t.Errorf("JoinPeer = %q", got)
	}
	if err := os.WriteFile(filepath.Join(d.Root, ServerIDFile), []byte("two\nlines\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.ServerID(); err == nil {
		t.Error("a two-line server-id was read")
	}
}

// TestRole: a directory is a replica's until it says that it is a relay's, as
// those are that an earlier release made, and one that says anything else is
// nobody's.
func TestRole(t *testing.T) {
	d := Dir{Root: t.TempDir()}
	role := func(want controlstore.Role) {
		t.Helper()
		if got, err := d.Role(); err != nil || got != want {
			t.Errorf("Role = %q, %v; want %s", got, err, want)
		}
	}
	role(controlstore.RoleReplica)
	for _, r := range []controlstore.Role{controlstore.RoleReplica, controlstore.RoleRelay, controlstore.RoleReplica, controlstore.RoleRelay} {
		if err := d.SetRole(r); err != nil {
			t.Fatal(err)
		}
		role(r)
	}
	for _, text := range []string{"witness\n", "replica\n", "", "relay\nrelay\n"} {
		if err := os.WriteFile(filepath.Join(d.Root, RoleFile), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		if got, err := d.Role(); err == nil {
			t.Errorf("Role of a directory that holds %q = %q, want an error", text, got)
		}
	}
}

// TestInitAfterAStop: an Init that stopped between its two files left the
// address alone, and the next one replaces it.
func TestInitAfterAStop(t *testing.T) {
	d := Dir{Root: t.TempDir()}
	if err := os.WriteFile(filepath.Join(d.Root, AdvertiseFile), []byte("10.0.0.1:8092\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := d.Init("01JRBPNC0000000000000000AA", "10.0.0.2:8092"); err != nil {
		t.Fatalf("Init over an address without a server ID = %v", err)
	}
	if got, _, _ := d.Advertise(); got != "10.0.0.2:8092" {
		t.Errorf("Advertise = %q, want the new address", got)
	}
}

// TestResetJoin removes what every interrupted join or first serve left
// and refuses a directory that holds a Control Store, a complete identity or
// the place of a replica on PostgreSQL, whose server ID stays.
func TestResetJoin(t *testing.T) {
	const id, addr = "01JRBPNC0000000000000000AA", "10.0.0.1:8092"
	cert := func(t *testing.T, d Dir) {
		t.Helper()
		key, err := d.EnsureKey(Peer)
		if err != nil {
			t.Fatal(err)
		}
		c := selfSigned(t, key)
		if err := errors.Join(d.WriteChain(Peer, [][]byte{c.Raw}), d.WritePeerCA(c)); err != nil {
			t.Fatal(err)
		}
	}
	store := func(t *testing.T, d Dir) {
		t.Helper()
		if err := errors.Join(os.MkdirAll(filepath.Join(d.Root, "raft"), 0o700), os.WriteFile(filepath.Join(d.Root, "raft", "raft.db"), nil, 0o600)); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name   string
		steps  func(t *testing.T, d Dir)
		joined bool
		want   string // the refusal, "" when reset
	}{
		{name: "an empty directory", steps: func(*testing.T, Dir) {}},
		{name: "a join stopped after its peer certificate", steps: cert},
		{name: "a join stopped after its peer", steps: func(t *testing.T, d Dir) {
			cert(t, d)
			if err := d.SetJoinPeer("10.0.0.3:8092"); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "a relay's join stopped before its server ID", steps: func(t *testing.T, d Dir) {
			cert(t, d)
			if err := errors.Join(d.SetJoinPeer("10.0.0.3:8092"), d.SetRole(controlstore.RoleRelay)); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "a first serve stopped before its Control Store", steps: func(t *testing.T, d Dir) {
			if err := d.Init(id, addr); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "a complete join", joined: true, want: "identity", steps: func(t *testing.T, d Dir) {
			cert(t, d)
			if err := errors.Join(d.SetJoinPeer("10.0.0.3:8092"), d.Init(id, addr)); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "a Control Store", want: "Control Store", steps: store},
		{name: "a replica on PostgreSQL", want: "in PostgreSQL", steps: func(t *testing.T, d Dir) {
			if err := errors.Join(d.Init(id, addr), os.MkdirAll(filepath.Join(d.Root, "postgres"), 0o700),
				os.WriteFile(filepath.Join(d.Root, "postgres", "applied.json"), nil, 0o600)); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := Dir{Root: t.TempDir()}
			api, err := d.EnsureKey(API)
			if err != nil {
				t.Fatal(err)
			}
			tc.steps(t, d)
			if got, err := d.Joined(); got != tc.joined || err != nil {
				t.Errorf("Joined = %v, %v; want %v", got, err, tc.joined)
			}
			err = d.ResetJoin()
			if tc.want != "" {
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("ResetJoin = %v, want a refusal naming %q", err, tc.want)
				}
				if got, _ := d.Joined(); got != tc.joined {
					t.Errorf("the refused reset changed the directory")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			entries, err := os.ReadDir(d.Root)
			if err != nil || len(entries) != 1 || entries[0].Name() != string(API) {
				t.Errorf("the directory holds %v after the reset, want only %s/: %v", entries, API, err)
			}
			if key, ok, err := d.Key(API); !ok || err != nil || !key.Equal(api) {
				t.Errorf("the reset changed the 8090 key: %v", err)
			}
		})
	}
	d := Dir{Root: t.TempDir()}
	if err := os.WriteFile(filepath.Join(d.Root, ServerIDFile), []byte("not a ulid\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Joined(); err == nil {
		t.Error("Joined read a malformed server ID")
	}
	if err := d.ResetJoin(); err == nil {
		t.Error("ResetJoin removed a malformed server ID instead of reporting it")
	}
}

// TestCredential keeps a generated key, refuses a chain whose leaf
// certifies another key, and reads back a stored chain and peer CA.
func TestCredential(t *testing.T) {
	d := Dir{Root: t.TempDir()}
	if _, err := d.Chain(Server); !errors.Is(err, ErrNoCertificate) {
		t.Errorf("Chain of an empty credential = %v", err)
	}
	key, err := d.EnsureKey(Server)
	if err != nil {
		t.Fatal(err)
	}
	again, err := d.EnsureKey(Server)
	if err != nil || !again.Equal(key) {
		t.Errorf("EnsureKey generated another key: %v", err)
	}
	fi, err := os.Stat(filepath.Join(d.Root, string(Server), KeyFile))
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm()&0o077 != 0 {
		t.Errorf("the key file has mode %v", fi.Mode().Perm())
	}
	if _, err := d.CSR(Server); err != nil {
		t.Fatal(err)
	}
	other, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.WriteChain(Server, [][]byte{selfSigned(t, other).Raw}); err == nil {
		t.Error("WriteChain took a certificate of another key")
	}
	cert := selfSigned(t, key)
	if err := d.WriteChain(Server, [][]byte{cert.Raw}); err != nil {
		t.Fatal(err)
	}
	if chain, err := d.Chain(Server); err != nil || len(chain) != 1 || !chain[0].Equal(cert) {
		t.Errorf("Chain = %v, %v", chain, err)
	}
	if err := d.WritePeerCA(cert); err != nil {
		t.Fatal(err)
	}
	if ca, err := d.PeerCA(); err != nil || !ca.Equal(cert) {
		t.Errorf("PeerCA = %v", err)
	}
}

// TestHasControlStore sees Raft's log or a snapshot.
func TestHasControlStore(t *testing.T) {
	d := Dir{Root: t.TempDir()}
	if has, err := d.HasControlStore(); has || err != nil {
		t.Errorf("an empty directory holds a Control Store: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(d.Root, "snapshots", "1-2-3"), 0o700); err != nil {
		t.Fatal(err)
	}
	if has, _ := d.HasControlStore(); !has {
		t.Error("a snapshot was not seen")
	}
	d = Dir{Root: t.TempDir()}
	if err := os.MkdirAll(filepath.Join(d.Root, "raft"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d.Root, "raft", "raft.db"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if has, _ := d.HasControlStore(); !has {
		t.Error("Raft's log was not seen")
	}
}

// TestUnfinishedRestore sees the online key ruralz control restore
// --prepare wrote, which a restore removes last, whatever a killed restore
// left beside it.
func TestUnfinishedRestore(t *testing.T) {
	d := Dir{Root: filepath.Join(t.TempDir(), "data")}
	if got, err := d.UnfinishedRestore(); got || err != nil {
		t.Errorf("UnfinishedRestore of an absent directory = %t, %v", got, err)
	}
	if err := d.Init("01KE5A3P00000000000000000A", "10.0.0.9:8092"); err != nil {
		t.Fatal(err)
	}
	if got, err := d.UnfinishedRestore(); got || err != nil {
		t.Errorf("UnfinishedRestore of a replica's directory = %t, %v", got, err)
	}
	if err := os.WriteFile(filepath.Join(d.Root, "restore-online-key"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := d.UnfinishedRestore(); !got || err != nil {
		t.Errorf("UnfinishedRestore beside a prepared key = %t, %v", got, err)
	}
}

// TestFileBound refuses a file over 64 KiB.
func TestFileBound(t *testing.T) {
	d := Dir{Root: t.TempDir()}
	if err := os.WriteFile(filepath.Join(d.Root, AdvertiseFile), make([]byte, maxFile+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.Advertise(); err == nil || !strings.Contains(err.Error(), "over") {
		t.Errorf("Advertise of an oversized file = %v", err)
	}
}
