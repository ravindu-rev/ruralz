// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/control/join"
	"github.com/ravindu-rev/ruralz/internal/control/keys"
	"github.com/ravindu-rev/ruralz/internal/control/pki"
	"github.com/ravindu-rev/ruralz/internal/control/replicadir"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/controlstoretest"
)

// leads is a Leadership that always leads.
type leads struct{}

func (leads) Leads() bool           { return true }
func (leads) LeaderAddress() string { return "" }

// leader is a leader's Join server on an in-memory Control Store.
type leader struct {
	clk    *clocktest.Fake
	store  *controlstoretest.Store
	joiner *join.Joiner
	addr   string
}

// newLeader serves Join on a loopback port with a peer certificate of
// its peer CA.
func newLeader(t *testing.T) *leader {
	t.Helper()
	clk := clocktest.New(time.Date(2027, 1, 4, 0, 0, 0, 0, time.UTC))
	store := controlstoretest.New(clk)
	k := make([]byte, keys.KEKSize)
	if _, err := rand.Read(k); err != nil {
		t.Fatal(err)
	}
	kek, err := keys.NewKEK(k)
	if err != nil {
		t.Fatal(err)
	}
	custodian, err := keys.New(keys.Options{Store: store, KEK: kek, Clock: clk})
	if err != nil {
		t.Fatal(err)
	}
	ca := pki.New(store, custodian, clk, "01JLEADER")
	if err := ca.Bootstrap(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := ca.IssuePeer(csr, "01JLEADER", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	peerCA, err := ca.CA(pki.KindPeer)
	if err != nil {
		t.Fatal(err)
	}
	j := join.New(store, leads{}, ca, clk)
	tl := tls.NewListener(ln, &tls.Config{
		MinVersion: tls.VersionTLS13, NextProtos: []string{join.ALPN},
		Certificates: []tls.Certificate{{Certificate: [][]byte{leaf, peerCA.Raw}, PrivateKey: key}},
	})
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			c, err := tl.Accept()
			if err != nil {
				return
			}
			wg.Go(func() {
				defer func() { _ = c.Close() }()
				j.Serve(ctx, c, c.RemoteAddr().String())
			})
		}
	})
	t.Cleanup(func() {
		cancel()
		_ = tl.Close()
		wg.Wait()
	})
	return &leader{clk: clk, store: store, joiner: j, addr: ln.Addr().String()}
}

// tokenFile mints a token and writes it to a file.
func (l *leader) tokenFile(t *testing.T) string {
	t.Helper()
	tok, err := l.joiner.Mint(t.Context(), l.addr, nil)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "join-token")
	if err := os.WriteFile(p, []byte(tok.String()+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// run executes ruralz with the control noun on linux.
func run(t *testing.T, o Options, environ []string, args ...string) (int, string, string) {
	t.Helper()
	var out, errOut bytes.Buffer
	sio := command.NewIO(&out, &errOut, environ, time.Now, "linux")
	code := command.Execute(t.Context(), sio, "ruralz", Specs(o), args)
	return code, out.String(), errOut.String()
}

// TestJoin writes a joined replica's data directory, which a second join
// refuses, and records the pending member at the leader.
func TestJoin(t *testing.T) {
	l := newLeader(t)
	o := Options{Clock: l.clk}
	dir := filepath.Join(t.TempDir(), "data")
	code, out, errOut := run(t, o, nil, "control", "join", "--data-dir", dir, "--advertise", "10.0.0.9:8092", "--join-token-file", l.tokenFile(t))
	if code != command.ExitOK {
		t.Fatalf("join = %d, %s", code, errOut)
	}
	d := replicadir.Dir{Root: dir}
	id, ok, err := d.ServerID()
	if err != nil || !ok || !strings.Contains(out, "joined as server "+id+" through "+l.addr) {
		t.Errorf("join printed %q; server-id %q, %v", out, id, err)
	}
	if adv, _, _ := d.Advertise(); adv != "10.0.0.9:8092" {
		t.Errorf("advertise = %q", adv)
	}
	if peer, _, _ := d.JoinPeer(); peer != l.addr {
		t.Errorf("join-peer = %q, want %s", peer, l.addr)
	}
	chain, err := d.Chain(replicadir.Peer)
	if err != nil || len(chain[0].URIs) != 1 || chain[0].URIs[0].String() != "urn:ruralz:replica:"+id {
		t.Errorf("peer chain = %v, %v", chain, err)
	}
	if _, err := d.PeerCA(); err != nil {
		t.Errorf("peer CA: %v", err)
	}
	_ = l.store.View(func(v controlstore.View) {
		if _, ok := v.PendingMember(controlstore.ServerID(id)); !ok {
			t.Error("no pending member at the leader")
		}
	})
	code, _, errOut = run(t, o, nil, "control", "join", "--data-dir", dir, "--advertise", "10.0.0.9:8092", "--join-token-file", l.tokenFile(t))
	if code != command.ExitNoResult || !strings.Contains(errOut, "already holds a server ID") {
		t.Errorf("a second join = %d, %s", code, errOut)
	}
}

// TestJoinDataDirFromEnvironment: without --data-dir, join writes
// RURALZ_DATA_DIR.
func TestJoinDataDirFromEnvironment(t *testing.T) {
	l := newLeader(t)
	dir := filepath.Join(t.TempDir(), "env-data")
	code, _, errOut := run(t, Options{Clock: l.clk}, []string{EnvDataDir + "=" + dir}, "control", "join", "--advertise", "10.0.0.9:8092", "--join-token-file", l.tokenFile(t))
	if code != command.ExitOK {
		t.Fatalf("join = %d, %s", code, errOut)
	}
	if _, ok, _ := (replicadir.Dir{Root: dir}).ServerID(); !ok {
		t.Error("RURALZ_DATA_DIR holds no server ID")
	}
}

// TestJoinRefuses missing flags, an unreadable or invalid token and a
// refused join, each exiting 2.
func TestJoinRefuses(t *testing.T) {
	l := newLeader(t)
	o := Options{Clock: l.clk}
	bad := filepath.Join(t.TempDir(), "bad-token")
	if err := os.WriteFile(bad, []byte("not a token"), 0o600); err != nil {
		t.Fatal(err)
	}
	used := l.tokenFile(t)
	if code, _, errOut := run(t, o, nil, "control", "join", "--data-dir", t.TempDir(), "--advertise", "10.0.0.20:8092", "--join-token-file", used); code != command.ExitOK {
		t.Fatalf("join = %d, %s", code, errOut)
	}
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"no --advertise":   {args: []string{"--join-token-file", used}, want: "--advertise and --join-token-file are required"},
		"no token file":    {args: []string{"--advertise", "10.0.0.9:8092"}, want: "--advertise and --join-token-file are required"},
		"a missing file":   {args: []string{"--advertise", "10.0.0.9:8092", "--join-token-file", filepath.Join(t.TempDir(), "absent")}, want: "--join-token-file"},
		"an invalid token": {args: []string{"--advertise", "10.0.0.9:8092", "--join-token-file", bad}, want: "rzjoin1."},
		"a used token":     {args: []string{"--advertise", "10.0.0.9:8092", "--join-token-file", used}, want: "RZ-CP-007"},
		"a bad advertise":  {args: []string{"--advertise", "nohost", "--join-token-file", l.tokenFile(t)}, want: "advertised address"},
	} {
		args := append([]string{"control", "join", "--data-dir", filepath.Join(t.TempDir(), "d")}, tc.args...)
		code, _, errOut := run(t, o, nil, args...)
		if code != command.ExitNoResult || !strings.Contains(errOut, tc.want) {
			t.Errorf("%s: join = %d, %q; want 2 naming %q", name, code, errOut, tc.want)
		}
	}
}
