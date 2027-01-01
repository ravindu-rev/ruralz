// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package chart

import (
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/config"
	"github.com/ravindu-rev/ruralz/internal/control/replicadir"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
)

// serverID is a replica's server ID.
const serverID = "01JGFJJZ000000000000000001"

// identity makes parts of a replica's data directory.
func identity(t *testing.T, dir replicadir.Dir, id, cert, store, peer bool) {
	t.Helper()
	if store {
		if err := os.MkdirAll(filepath.Join(dir.Root, "raft"), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir.Root, "raft", "raft.db"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if cert {
		ca, err := pki.NewCA(pki.CAOptions{})
		if err != nil {
			t.Fatal(err)
		}
		key, err := dir.EnsureKey(replicadir.Peer)
		if err != nil {
			t.Fatal(err)
		}
		tmpl := &x509.Certificate{SerialNumber: big.NewInt(2), NotBefore: ca.Cert.NotBefore, NotAfter: ca.Cert.NotAfter}
		leaf, err := x509.CreateCertificate(rand.Reader, tmpl, ca.Cert, key.Public(), ca.Key)
		if err != nil {
			t.Fatal(err)
		}
		if err := dir.WriteChain(replicadir.Peer, [][]byte{leaf, ca.Cert.Raw}); err != nil {
			t.Fatal(err)
		}
	}
	if peer {
		if err := dir.SetJoinPeer("control-1.peers.edge.svc:8092"); err != nil {
			t.Fatal(err)
		}
	}
	if id {
		if err := dir.Init(serverID, "control-0.peers.edge.svc:8092"); err != nil {
			t.Fatal(err)
		}
	}
}

// TestVolumeOutcome: a data directory that holds a replica serves, also a
// restored one without a certificate. An empty one, or one a first serve
// stopped in, serves only at ordinal 0 while no marker exists and no other
// replica answers on 8092; every other pod joins, as does one whose join
// did not complete. The report names the key 8090 will serve.
func TestVolumeOutcome(t *testing.T) {
	type dir struct{ id, cert, store, peer bool }
	peers := []netip.Addr{netip.MustParseAddr("10.0.0.1"), netip.MustParseAddr("::ffff:10.0.0.2"), netip.MustParseAddr("10.0.0.3")}
	for name, tc := range map[string]struct {
		pod     string
		dir     dir
		marker  bool
		peers   []netip.Addr
		answers string
		want    string
	}{
		"an empty volume at first install":                 {pod: "control-0", want: outcomeServe},
		"at first install beside pods that do not serve":   {pod: "control-0", peers: peers, want: outcomeServe},
		"at first install the pod's own address answers":   {pod: "control-0", peers: peers, answers: "10.0.0.1:8092", want: outcomeServe},
		"an empty volume after install":                    {pod: "control-0", marker: true, want: outcomeJoin},
		"an empty volume beside a replica that answers":    {pod: "control-0", peers: peers, answers: "10.0.0.2:8092", want: outcomeJoin},
		"an empty volume at another ordinal":               {pod: "control-1", want: outcomeJoin},
		"an empty volume at another ordinal after install": {pod: "control-2", marker: true, want: outcomeJoin},
		"a replica":                                            {pod: "control-0", dir: dir{id: true, cert: true, store: true}, marker: true, want: outcomeServe},
		"a replica at another ordinal":                         {pod: "control-1", dir: dir{id: true, cert: true, store: true, peer: true}, want: outcomeServe},
		"a joined replica that never served":                   {pod: "control-1", dir: dir{id: true, cert: true, peer: true}, marker: true, want: outcomeServe},
		"a restored Control Store":                             {pod: "control-0", dir: dir{id: true, store: true}, marker: true, want: outcomeServe},
		"a first serve that stopped before its certificate":    {pod: "control-0", dir: dir{id: true}, want: outcomeServe},
		"a first serve that stopped in a deployment since":     {pod: "control-0", dir: dir{id: true}, marker: true, want: outcomeJoin},
		"a join that stopped before its server ID":             {pod: "control-0", dir: dir{cert: true, peer: true}, want: outcomeJoin},
		"a join that stopped before its certificate was whole": {pod: "control-1", dir: dir{peer: true}, want: outcomeJoin},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPod(t, tc.pod)
			d := replicadir.Dir{Root: p.data}
			identity(t, d, tc.dir.id, tc.dir.cert, tc.dir.store, tc.dir.peer)
			if tc.marker {
				p.write(filepath.Join(p.marker, markerInstalled), "2027-01-01T00:00:00Z")
			}
			if tc.peers != nil {
				p.lookup = func(host string) ([]netip.Addr, error) {
					if host != "peers.edge.svc" {
						t.Errorf("looked up %q", host)
					}
					return tc.peers, nil
				}
			}
			p.dial = func(address string) (net.Conn, error) {
				if address != tc.answers {
					return nil, refusedDial()
				}
				a, b := net.Pipe()
				t.Cleanup(func() { _ = b.Close() })
				return a, nil
			}
			c := p.volume()
			c.ends(ExitOK)
			var got volumeReport
			p.report(&got)
			if got.Outcome != tc.want {
				t.Errorf("the outcome is %q, want %q; the log:\n%s", got.Outcome, tc.want, c.stdout)
			}
			b, err := os.ReadFile(filepath.Join(p.state, outcomeFile))
			if err != nil || strings.TrimSpace(string(b)) != tc.want {
				t.Errorf("join reads the outcome %q, %v; want %q", b, err, tc.want)
			}
			key, ok, err := d.Key(replicadir.API)
			if err != nil || !ok {
				t.Fatalf("the data directory holds no 8090 key: %v", err)
			}
			spki, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
			if err != nil {
				t.Fatal(err)
			}
			if got.APIKey != fingerprint(spki) {
				t.Errorf("the report names the key %s, want %s", got.APIKey, fingerprint(spki))
			}
			if slices.Contains(p.dials(), "10.0.0.1:8092") {
				t.Error("the pod dialed itself")
			}
		})
	}
}

// postgresConfig is a process configuration that has the Control Store in
// PostgreSQL.
func (p *pod) postgresConfig() string {
	url := filepath.Join(p.files, "database-url")
	p.write(url, "postgres://ruralz@database.example/ruralz")
	return fmt.Sprintf(`{"controlStore":{"driver":%q,"postgres":{"urlFile":%q}}}`, config.DriverPostgres, url)
}

// TestVolumeOnPostgres: with the Control Store in PostgreSQL every pod serves,
// whatever its volume holds, whether or not the install marker exists, and
// without a look at the other replicas. A volume of the other driver is for
// ruralz-control to refuse, so its pod waits for no join token either.
func TestVolumeOnPostgres(t *testing.T) {
	place := func(p *pod) {
		if err := os.MkdirAll(filepath.Join(p.data, "postgres"), 0o750); err != nil {
			t.Fatal(err)
		}
		p.write(filepath.Join(p.data, "postgres", "applied.json"), "{}")
	}
	for name, tc := range map[string]struct {
		pod    string
		raft   bool
		volume func(p *pod)
		marker bool
		why    string
	}{
		"an empty volume at first install":                 {pod: "control-0", why: "joins nothing"},
		"an empty volume at another ordinal":               {pod: "control-2", why: "joins nothing"},
		"an empty volume after install":                    {pod: "control-1", marker: true, why: "joins nothing"},
		"a replica":                                        {pod: "control-1", marker: true, why: "joins nothing", volume: place},
		"the volume of a replica of Raft":                  {pod: "control-1", marker: true, why: "joins nothing", volume: func(p *pod) { identity(p.t, replicadir.Dir{Root: p.data}, true, true, true, true) }},
		"over Raft, the volume of a replica of a database": {pod: "control-1", raft: true, marker: true, why: "whose Control Store is in PostgreSQL", volume: place},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPod(t, tc.pod)
			if !tc.raft {
				p.write(p.config, p.postgresConfig())
			}
			if tc.volume != nil {
				tc.volume(p)
			}
			if tc.marker {
				p.write(filepath.Join(p.marker, markerInstalled), "2027-01-01T00:00:00Z")
			}
			p.lookup = func(host string) ([]netip.Addr, error) {
				t.Errorf("looked up %q", host)
				return nil, errors.New("no lookup")
			}
			c := p.volume()
			c.ends(ExitOK)
			var got volumeReport
			if p.report(&got); got.Outcome != outcomeServe || got.APIKey == "" {
				t.Errorf("the report is %+v, want %s and the key of 8090", got, outcomeServe)
			}
			c.logs(tc.why)
			if got := p.dials(); len(got) != 0 {
				t.Errorf("the pod dialed %q", got)
			}
		})
	}
}

// TestVolumeKeepsTheAPIKey: the key a report names stays the replica's own
// through later runs.
func TestVolumeKeepsTheAPIKey(t *testing.T) {
	p := newPod(t, "control-1")
	var first, second volumeReport
	p.volume().ends(ExitOK)
	p.report(&first)
	p.volume().ends(ExitOK)
	p.report(&second)
	if first != second || first.APIKey == "" {
		t.Errorf("the reports %+v and %+v differ", first, second)
	}
}

// TestVolumeSuppliedCertificate: with api.tlsCertFile the report names the
// key of that certificate, the first of its file, and the data directory
// gets no key of its own.
func TestVolumeSuppliedCertificate(t *testing.T) {
	p := newPod(t, "control-0")
	ca, err := pki.NewCA(pki.CAOptions{})
	if err != nil {
		t.Fatal(err)
	}
	mid, err := ca.Intermediate(pki.CAOptions{})
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := mid.Server("control.shop.example")
	if err != nil {
		t.Fatal(err)
	}
	cert := filepath.Join(p.files, "tls.crt")
	p.write(p.config, fmt.Sprintf(`{"api":{"tlsCertFile":%q}}`, cert))
	p.write(cert, "-----BEGIN EC PARAMETERS-----\nBggqhkjOPQMBBw==\n-----END EC PARAMETERS-----\n"+string(leaf.ChainPEM))
	p.volume().ends(ExitOK)
	var got volumeReport
	p.report(&got)
	if want := fingerprint(leaf.Cert.RawSubjectPublicKeyInfo); got.APIKey != want {
		t.Errorf("the report names the key %s, want the certificate's %s", got.APIKey, want)
	}
	if _, ok, err := (replicadir.Dir{Root: p.data}).Key(replicadir.API); ok || err != nil {
		t.Errorf("the data directory holds an 8090 key of its own (%v)", err)
	}
	for name, text := range map[string]string{"no certificate": "none", "a malformed one": "-----BEGIN CERTIFICATE-----\nMAA=\n-----END CERTIFICATE-----\n"} {
		p.write(cert, text)
		p.volume().ends(ExitFailure)
		var bad joinReport
		if p.report(&bad); !strings.Contains(bad.Error, "api.tlsCertFile") {
			t.Errorf("%s: the termination message is %q", name, bad.Error)
		}
	}
}

// TestVolumeWaitsForFiles: a pod waits, and says what for, until the files
// exist that ruralz-control would refuse to start without: those of a
// first serve only when the pod is to make one, which with the Control Store in
// PostgreSQL may be any pod before the install marker exists, and the
// connection string only with that driver.
func TestVolumeWaitsForFiles(t *testing.T) {
	const cfg = `{"keyEncryptionKeyFile":"%[1]s/kek","trust":{"rootKeyFile":"%[1]s/root.pem"},"controlStore":{"driver":"%[2]s","postgres":{"urlFile":"%[1]s/url"}},` +
		`"signer":{"driver":"vault-transit","vaultTransit":{"tokenFile":"%[1]s/vault"}},"git":{"credentialsFile":"%[1]s/git"}}`
	for name, tc := range map[string]struct {
		pod    string
		driver string
		marker bool
		waits  []string
		never  []string
	}{
		"the first replica":                 {pod: "control-0", driver: config.DriverRaft, waits: []string{"kek", "vault", "root.pem"}, never: []string{"git", "url"}},
		"another replica":                   {pod: "control-1", driver: config.DriverRaft, waits: []string{"kek", "vault"}, never: []string{"git", "root.pem", "url"}},
		"any replica on PostgreSQL":         {pod: "control-1", driver: config.DriverPostgres, waits: []string{"kek", "url", "vault", "root.pem"}, never: []string{"git"}},
		"on PostgreSQL after the install":   {pod: "control-1", driver: config.DriverPostgres, marker: true, waits: []string{"kek", "url", "vault"}, never: []string{"git", "root.pem"}},
		"ordinal 0 on PostgreSQL after it":  {pod: "control-0", driver: config.DriverPostgres, marker: true, waits: []string{"kek", "url", "vault"}, never: []string{"git", "root.pem"}},
		"ordinal 0 on PostgreSQL before it": {pod: "control-0", driver: config.DriverPostgres, waits: []string{"kek", "url", "vault", "root.pem"}, never: []string{"git"}},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPod(t, tc.pod)
			p.write(p.config, fmt.Sprintf(cfg, p.files, tc.driver))
			if tc.marker {
				p.write(filepath.Join(p.marker, markerInstalled), "2027-01-01T00:00:00Z")
			}
			c := p.volume()
			for _, f := range tc.waits {
				asleep(t, p.clk, pollInterval)
				c.logs("waiting for the files the process configuration names")
				c.logs(filepath.Join(p.files, f))
				if b, err := os.ReadFile(filepath.Join(p.state, outcomeFile)); err == nil {
					t.Errorf("without %s the outcome is %q already", f, b)
				}
				p.write(filepath.Join(p.files, f), "x")
				p.clk.Advance(pollInterval)
			}
			c.ends(ExitOK)
			for _, f := range tc.never {
				if strings.Contains(c.stdout.String(), filepath.Join(p.files, f)) {
					t.Errorf("the pod waited for %s, which the start does not read: %s", f, c.stdout)
				}
			}
		})
	}
}

// TestVolumeStops: a pod deleted while it waits ends with a failure whose
// message names the files.
func TestVolumeStops(t *testing.T) {
	p := newPod(t, "control-0")
	p.write(p.config, `{"keyEncryptionKeyFile":"/absent/kek"}`)
	c := p.volume()
	asleep(t, p.clk, pollInterval)
	c.stop()
	c.ends(ExitFailure)
	var got joinReport
	if p.report(&got); !strings.Contains(got.Error, "/absent/kek") {
		t.Errorf("the termination message is %q", got.Error)
	}
}

// TestVolumeRetriesTheLookup: a resolver that fails says nothing about
// other replicas, so ordinal 0 asks again instead of starting a second
// deployment.
func TestVolumeRetriesTheLookup(t *testing.T) {
	p := newPod(t, "control-0")
	p.lookup = func(string) ([]netip.Addr, error) {
		return nil, &net.DNSError{Err: "server misbehaving", Name: "peers.edge.svc", IsTemporary: true}
	}
	c := p.volume()
	for _, d := range []time.Duration{time.Second, 2 * time.Second} {
		asleep(t, p.clk, d)
		p.clk.Advance(d)
	}
	asleep(t, p.clk, 4*time.Second)
	p.set(func() {
		p.lookup = func(string) ([]netip.Addr, error) { return []netip.Addr{netip.MustParseAddr("10.0.0.2")}, nil }
		p.dial = func(string) (net.Conn, error) { a, b := net.Pipe(); _ = b.Close(); return a, nil }
	})
	p.clk.Advance(4 * time.Second)
	c.ends(ExitOK)
	var got volumeReport
	if p.report(&got); got.Outcome != outcomeJoin {
		t.Errorf("the outcome is %q, want the answer of the lookup that worked", got.Outcome)
	}
	if n := strings.Count(c.stdout.String(), "does not resolve"); n != 1 {
		t.Errorf("%d lines report the failing lookup, want one", n)
	}
}

// TestVolumeFailures: a data directory no start can use, and a process
// configuration that is no JSON object, end with a failure that names it.
func TestVolumeFailures(t *testing.T) {
	for name, tc := range map[string]struct {
		make func(p *pod)
		want string
	}{
		"a Control Store without a server ID": {func(p *pod) { identity(p.t, replicadir.Dir{Root: p.data}, false, true, true, false) }, "holds a Control Store but no server-id"},
		"a malformed server ID": {func(p *pod) {
			identity(p.t, replicadir.Dir{Root: p.data}, true, false, false, false)
			p.write(filepath.Join(p.data, "server-id"), "x")
		}, "server-id"},
		"no configuration":          {func(p *pod) { _ = os.Remove(p.config) }, "RURALZ_CONFIG"},
		"a malformed configuration": {func(p *pod) { p.write(p.config, "[") }, "ruralz-control.json"},
		"no state directory":        {func(p *pod) { p.state = filepath.Join(p.state, "absent") }, "absent"},
		"a resolver error":          {func(p *pod) { p.lookup = func(string) ([]netip.Addr, error) { return nil, errors.New("no resolver") } }, "no resolver"},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPod(t, "control-0")
			tc.make(p)
			c := p.volume()
			c.ends(ExitFailure)
			var got joinReport
			if p.report(&got); !strings.Contains(got.Error, tc.want) {
				t.Errorf("the termination message is %q, want %q", got.Error, tc.want)
			}
		})
	}
}

// TestFilesOfTheProcessConfiguration holds the files volume waits for to
// the process configuration: it finds every setting that names a file, and
// each top-level setting with one is either read by every start, by every
// start with the Control Store in PostgreSQL, by a first serve, or later, by
// the part that uses it.
func TestFilesOfTheProcessConfiguration(t *testing.T) {
	var cfg config.Config
	var want []string
	fill(reflect.ValueOf(&cfg).Elem(), "", &want)
	b, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	slices.Sort(want)
	if got := filesOf(m, slices.Collect(maps.Keys(m))); !slices.Equal(got, want) || len(want) < 20 {
		t.Errorf("filesOf finds %d files:\n%q\nwant %d:\n%q", len(got), got, len(want), want)
	}
	later := []string{"git", "webhooks", "registries", "enrollment", "backup", "metrics"}
	class := map[string]int{}
	if got, want := settingsOfStart(true), append(settingsOfStart(false), "controlStore"); !slices.Equal(got, want) {
		t.Errorf("a start on PostgreSQL reads %q, want %q", got, want)
	}
	for _, name := range settingsOfRelay() {
		if !slices.Contains(settingsOfStart(false), name) {
			t.Errorf("a relay's start reads %s, and that of a replica does not", name)
		}
	}
	for _, list := range [][]string{settingsOfStart(true), settingsOfFirstServe(), later} {
		for _, s := range list {
			class[s]++
			if _, ok := m[s]; !ok {
				t.Errorf("%s is no setting of the process configuration", s)
			}
		}
	}
	for s := range m {
		if len(filesOf(m, []string{s})) > 0 && class[s] != 1 {
			t.Errorf("%s names a file and is in %d lists, want one: say which start reads it", s, class[s])
		}
	}
}

// fill gives every string setting whose name ends in File, or list whose
// name ends in Files, a path of its own, which it appends to paths, with
// one element in every list of mappings.
func fill(v reflect.Value, name string, paths *[]string) {
	switch v.Kind() {
	case reflect.Struct:
		for i := range v.NumField() {
			tag, _, _ := strings.Cut(v.Type().Field(i).Tag.Get("json"), ",")
			if tag != "-" {
				fill(v.Field(i), tag, paths)
			}
		}
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		fill(v.Elem(), name, paths)
	case reflect.Slice:
		if v.Type() == reflect.TypeFor[json.RawMessage]() {
			v.SetBytes([]byte("{}"))
			return
		}
		v.Set(reflect.MakeSlice(v.Type(), 1, 1))
		fill(v.Index(0), name, paths)
	case reflect.String:
		if strings.HasSuffix(name, "File") || strings.HasSuffix(name, "Files") {
			path := fmt.Sprintf("/files/%02d", len(*paths))
			v.SetString(path)
			*paths = append(*paths, path)
		}
	default:
	}
}
