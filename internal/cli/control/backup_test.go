// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/buildinfo"
	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/trust"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/control/backup"
	"github.com/ravindu-rev/ruralz/internal/control/keys"
	"github.com/ravindu-rev/ruralz/internal/control/pki"
	"github.com/ravindu-rev/ruralz/internal/control/replicadir"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/peernet"
	"github.com/ravindu-rev/ruralz/internal/controlstore/raft"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/signed"
	testpki "github.com/ravindu-rev/ruralz/internal/testkit/pki"
	"github.com/ravindu-rev/ruralz/internal/testkit/proc"
)

// replicaID is the server ID of the backed-up deployment's replica.
const replicaID = "01KE5A3P00000000000000000A"

// apiToken is the API token the deployment's REST API takes.
const apiToken = "rzapi1.01JTOKEN0000000000000000AA.AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA" //nolint:gosec // G101: a test token.

// deployment is a one-replica deployment that accepted an anchor set, its
// REST API's backup operations served on loopback, with the files of the
// operator who backs it up and restores it.
type deployment struct {
	clk       *clocktest.Fake
	custodian *keys.Custodian
	svc       *backup.Service
	url       string
	// files holds the operator's files: token, the API token; root.key,
	// the trust root's private key; backup.key, the backup private key;
	// kek, the key-encryption key; and ruralz-control.yaml.
	files string
	// answer answers a request in place of the deployment when set.
	answer http.HandlerFunc
}

// newDeployment starts a deployment of this binary's release.
func newDeployment(t *testing.T) *deployment {
	t.Helper()
	return newDeploymentOf(t, buildinfo.Get().Version)
}

// newDeploymentOf starts a deployment of a release.
func newDeploymentOf(t *testing.T, version string) *deployment {
	t.Helper()
	d := &deployment{clk: clocktest.New(time.Date(2027, 1, 4, 0, 0, 0, 0, time.UTC)), files: t.TempDir()}
	store := d.openStore(t, version)

	kekBytes := make([]byte, keys.KEKSize)
	if _, err := rand.Read(kekBytes); err != nil {
		t.Fatal(err)
	}
	d.write(t, "kek", kekBytes)
	d.write(t, "ruralz-control.yaml", []byte("keyEncryptionKeyFile: "+d.path("kek")+"\n"))
	d.write(t, "token", []byte(apiToken+"\n"))
	root, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	d.writeKey(t, "root.key", root)
	recipient, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	d.writeKey(t, "backup.key", recipient)

	kek, err := keys.NewKEK(kekBytes)
	if err != nil {
		t.Fatal(err)
	}
	var ca *pki.Authority
	d.custodian, err = keys.New(keys.Options{Store: store, KEK: kek, Clock: d.clk, ServerCA: func() (string, bool) {
		c, err := ca.CA(pki.KindServer)
		return pki.Fingerprint(c), err == nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	ca = pki.New(store, d.custodian, d.clk, replicaID)
	if err := ca.Bootstrap(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if err := d.custodian.PinRoot(t.Context(), &root.PublicKey, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := d.custodian.EnsureOnlineKey(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	tr, err := d.custodian.Trust()
	if err != nil {
		t.Fatal(err)
	}
	next, ok := tr.NextAnchorSet(nil)
	if !ok {
		t.Fatal("the deployment holds no online key to list")
	}
	set, err := json.Marshal(next)
	if err != nil {
		t.Fatal(err)
	}
	env, err := backup.ReadSigned(d.sign(t, "first-set.json", set))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.custodian.AcceptAnchorSet(t.Context(), env, nil); err != nil {
		t.Fatal(err)
	}

	pub, err := x509.MarshalPKIXPublicKey(recipient.PublicKey())
	if err != nil {
		t.Fatal(err)
	}
	r, err := backup.ParseRecipient(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pub}))
	if err != nil {
		t.Fatal(err)
	}
	d.svc = backup.NewService(backup.ServiceOptions{
		Store: store, Signer: d.custodian.Signer, Recipients: func() ([]backup.Recipient, error) { return []backup.Recipient{r}, nil }, Clock: d.clk,
	})
	srv := httptest.NewServer(http.HandlerFunc(d.serve))
	t.Cleanup(srv.Close)
	d.url = srv.URL
	return d
}

// openStore opens the deployment's Raft Control Store with a binary of a
// release and waits until it leads.
func (d *deployment) openStore(t *testing.T, version string) *raft.Store {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	nb, na := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)
	ca, err := testpki.NewCA(testpki.CAOptions{CommonName: "Ruralz Test Peer CA", NotBefore: nb, NotAfter: na})
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := ca.Issue(testpki.LeafOptions{CommonName: "peer", IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}, URIs: []string{pki.PeerURI(replicaID).String()}, NotBefore: nb, NotAfter: na})
	if err != nil {
		t.Fatal(err)
	}
	cert, err := leaf.TLSCertificate()
	if err != nil {
		t.Fatal(err)
	}
	store, err := raft.Open(raft.Config{
		DataDir: filepath.Join(t.TempDir(), "replica"), ServerID: replicaID, Address: ln.Addr().String(), Listener: ln, TLS: peernet.StaticTLS{Cert: cert, Pool: ca.Pool()},
		Bootstrap: true, BinaryVersion: version, Clock: d.clk, Logger: slog.New(slog.DiscardHandler),
		HeartbeatTimeout: 100 * time.Millisecond, ElectionTimeout: 100 * time.Millisecond, LeaderLeaseTimeout: 100 * time.Millisecond, CommitTimeout: 5 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	const bound = 30 * time.Second
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), bound)
		defer cancel()
		if err := store.Shutdown(ctx); err != nil {
			t.Errorf("Shutdown = %v", err)
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), bound)
	defer cancel()
	if _, err := store.AwaitLeadership(ctx); err != nil {
		t.Fatal(err)
	}
	return store
}

// serve answers the backup operations as the REST API does.
func (d *deployment) serve(w http.ResponseWriter, r *http.Request) {
	switch op := r.Method + " " + r.URL.Path; {
	case r.Header.Get("Authorization") != "Bearer "+apiToken:
		w.WriteHeader(http.StatusUnauthorized)
	case d.answer != nil:
		d.answer(w, r)
	case op == "POST /api/v1/backup":
		d.stream(r.Context(), w)
	case op == "GET /api/v1/backup/revocation-list":
		env, _, err := d.svc.RevocationList(r.Context(), func(signed.RevocationList) ([]byte, error) { return []byte("{}"), nil })
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(env)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// stream answers a new backup.
func (d *deployment) stream(ctx context.Context, w io.Writer) {
	p, err := d.svc.Open()
	if err != nil {
		panic(http.ErrAbortHandler)
	}
	defer p.Close()
	if _, err := p.Stream(ctx, w, "token t of root", func(backup.Record) ([]byte, error) { return []byte("{}"), nil }); err != nil {
		panic(http.ErrAbortHandler)
	}
}

// path returns one of the operator's files.
func (d *deployment) path(name string) string { return filepath.Join(d.files, name) }

// write writes one of the operator's files and returns its path.
func (d *deployment) write(t *testing.T, name string, b []byte) string {
	t.Helper()
	if err := os.WriteFile(d.path(name), b, 0o600); err != nil {
		t.Fatal(err)
	}
	return d.path(name)
}

// writeKey writes a private key as openssl genpkey does.
func (d *deployment) writeKey(t *testing.T, name string, key any) {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	d.write(t, name, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

// sign signs an unsigned object with ruralz trust sign, a second later on
// the deployment's clock, and returns the Signed object's file.
func (d *deployment) sign(t *testing.T, name string, unsigned []byte) string {
	t.Helper()
	d.clk.Advance(time.Second)
	in, out := d.write(t, name, unsigned), d.path(name+".signed")
	var stderr bytes.Buffer
	sio := command.NewIO(io.Discard, &stderr, nil, d.clk.Now, "linux")
	args := []string{"trust", "sign", in, "--root-key-file", d.path("root.key"), "--output-file", out}
	if code := command.Execute(t.Context(), sio, "ruralz", trust.Specs(trust.Options{Clock: d.clk}), args); code != command.ExitOK {
		t.Fatalf("ruralz trust sign = %d %s", code, stderr.String())
	}
	return out
}

// run runs a ruralz command on the deployment's clock, RURALZ_CONFIG
// naming its process configuration.
func (d *deployment) run(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	return run(t, Options{Clock: d.clk}, []string{EnvConfig + "=" + d.path("ruralz-control.yaml")}, args...)
}

// backup runs ruralz control backup against the deployment.
func (d *deployment) backup(t *testing.T, flags ...string) (int, string, string) {
	t.Helper()
	return d.run(t, append([]string{"control", "backup", "--control", d.url, "--token-file", d.path("token")}, flags...)...)
}

// files returns a directory's entries.
func files(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

// check verifies a backup file and returns what it says.
func check(t *testing.T, file string) backup.Checked {
	t.Helper()
	b, err := os.ReadFile(file) //nolint:gosec // G304: a file of the test's directory.
	if err != nil {
		t.Fatal(err)
	}
	c, err := backup.Check(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// TestBackup writes a verified backup and the Node revocation list, each
// readable only by its user, and says what it wrote; it replaces an
// earlier backup whole and asks for the revocation list only when told
// where it goes.
func TestBackup(t *testing.T) {
	d := newDeployment(t)
	dir := t.TempDir()
	file, list := filepath.Join(dir, "control.bak"), filepath.Join(dir, "revoked.json")
	if err := os.WriteFile(file, []byte("an earlier backup"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, errOut := d.backup(t, "--output-file", file, "--revocation-list-file", list)
	if code != command.ExitOK || errOut != "" {
		t.Fatalf("backup = %d, %q", code, errOut)
	}
	c := check(t, file)
	info, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	env, err := backup.ReadSigned(list)
	if err != nil {
		t.Fatal(err)
	}
	l, err := backup.CheckRevocationList(c, env)
	if err != nil {
		t.Fatalf("the written revocation list: %v", err)
	}
	want := fmt.Sprintf("backup %s at index %d, %d bytes, encrypted to 1 keys and signed by %s, written to %s\n", c.Header.ID, c.Header.Index, info.Size(), c.Signer, file) +
		fmt.Sprintf("Node revocation list at index %d, 0 node.ids and 0 serials, written to %s\n", l.Index, list)
	if out != want {
		t.Errorf("backup printed %q, want %q", out, want)
	}
	if got := files(t, dir); !slices.Equal(got, []string{"control.bak", "revoked.json"}) {
		t.Errorf("backup left %v", got)
	}
	if runtime.GOOS != "windows" {
		for _, f := range []string{file, list} {
			if info, err := os.Stat(f); err != nil || info.Mode().Perm() != 0o600 {
				t.Errorf("%s has mode %v, %v, want 0600", f, info.Mode(), err)
			}
		}
	}

	d.answer = func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/backup" {
			t.Errorf("backup without --revocation-list-file requests %s", r.URL.Path)
		}
		d.stream(r.Context(), w)
	}
	alone := filepath.Join(t.TempDir(), "control.bak")
	if code, out, errOut := d.backup(t, "--output-file", alone); code != command.ExitOK || strings.Contains(out, "revocation") {
		t.Errorf("backup without a revocation list = %d, %q, %q", code, out, errOut)
	}
	check(t, alone)
}

// TestBackupRefuses exits 2 for a missing flag, a refusal of the REST
// API, an answer broken off and one that does not verify, and leaves no
// output file, nor changes an earlier one.
func TestBackupRefuses(t *testing.T) {
	d := newDeployment(t)
	var whole bytes.Buffer
	d.stream(t.Context(), &whole)
	changed := bytes.Clone(whole.Bytes())
	changed[len(changed)-10] ^= 1
	good := []string{"--control", d.url, "--token-file", d.path("token")}
	for _, tt := range []struct {
		name string
		// flags follow --output-file, or stand alone with bare.
		flags  []string
		bare   bool
		answer http.HandlerFunc
		want   string
	}{
		{"no --output-file", good, true, nil, "--output-file is required"},
		{"no --control", []string{"--token-file", d.path("token")}, false, nil, "--control is required"},
		{"no --token-file", []string{"--control", d.url}, false, nil, "--token-file is required"},
		{"a missing token file", []string{"--control", d.url, "--token-file", d.path("none")}, false, nil, "--token-file"},
		{"a refused credential", good, false, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"status":403,"code":"RZ-CP-007","detail":"backup.create needs the admin role"}`))
		}, "RZ-CP-007: backup.create needs the admin role"},
		{"no recipient", good, false, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"status":500,"code":"RZ-CP-015","detail":"RZ-CP-015: backup.recipientFiles names no key"}`))
		}, "RZ-CP-015: backup.recipientFiles names no key"},
		{"an answer broken off", good, false, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write(whole.Bytes()[:whole.Len()/2])
			_ = http.NewResponseController(w).Flush()
			panic(http.ErrAbortHandler)
		}, "the answer broke off"},
		{"an answer cut short", good, false, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(whole.Bytes()[:whole.Len()/2]) }, "the backup does not verify: "},
		{"a changed answer", good, false, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(changed) }, "the backup does not verify: "},
		{"another answer", good, false, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("<html>")) }, "the backup does not verify: "},
		{"an empty answer", good, false, func(http.ResponseWriter, *http.Request) {}, "the backup does not verify: "},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d.answer = tt.answer
			dir := t.TempDir()
			file := filepath.Join(dir, "control.bak")
			if err := os.WriteFile(file, []byte("an earlier backup"), 0o600); err != nil {
				t.Fatal(err)
			}
			args := append([]string{"control", "backup"}, tt.flags...)
			if !tt.bare {
				args = append(args, "--output-file", file)
			}
			code, out, errOut := d.run(t, args...)
			if code != command.ExitNoResult || out != "" || !strings.Contains(errOut, tt.want) {
				t.Errorf("backup = %d, %q, %q, want 2 naming %q", code, out, errOut, tt.want)
			}
			if strings.Count(errOut, "RZ-CP-") > 1 {
				t.Errorf("backup names the code twice: %q", errOut)
			}
			if got := files(t, dir); !slices.Equal(got, []string{"control.bak"}) {
				t.Errorf("backup left %v", got)
			}
			if b, err := os.ReadFile(file); err != nil || string(b) != "an earlier backup" { //nolint:gosec // G304: a file of the test's directory.
				t.Errorf("backup changed the earlier file: %q, %v", b, err)
			}
		})
	}
	d.answer = nil
	if code, _, errOut := d.backup(t, "--output-file", filepath.Join(t.TempDir(), "none", "control.bak")); code != command.ExitNoResult || !strings.Contains(errOut, "--output-file: ") {
		t.Errorf("backup into a missing directory = %d, %q", code, errOut)
	}
}

// TestBackupRefusesTheRevocationList exits 2 and writes no list when the
// REST API refuses it or answers one that is not the backup's, such as
// one another deployment's key signed; the backup itself stays.
func TestBackupRefusesTheRevocationList(t *testing.T) {
	d := newDeployment(t)
	stranger, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name string
		list func(w http.ResponseWriter, c backup.Checked)
		want string
	}{
		{"a refusal", func(w http.ResponseWriter, _ backup.Checked) {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"status":503,"code":"RZ-CP-014","detail":"RZ-CP-014: no accepted anchor set lists an online key"}`))
		}, "RZ-CP-014: no accepted anchor set"},
		{"another deployment's list", func(w http.ResponseWriter, c backup.Checked) {
			env, err := signed.Sign(t.Context(), signed.KeySigner{Key: stranger}, signed.RevocationList{Index: c.Header.Index + 1, StoreEpoch: c.Header.StoreEpoch, NodeIDs: []string{}, Serials: []string{}})
			if err != nil {
				t.Error(err)
			}
			_ = json.NewEncoder(w).Encode(env)
		}, "the Node revocation list: "},
		{"the backup's own trailer", func(w http.ResponseWriter, c backup.Checked) {
			signer, err := d.custodian.Signer()
			if err != nil {
				t.Error(err)
				return
			}
			env, err := signed.Sign(t.Context(), signer, c.Manifest)
			if err != nil {
				t.Error(err)
			}
			_ = json.NewEncoder(w).Encode(env)
		}, "the Node revocation list: "},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			file := filepath.Join(dir, "control.bak")
			d.answer = func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/backup" {
					d.stream(r.Context(), w)
					return
				}
				tt.list(w, check(t, file))
			}
			code, out, errOut := d.backup(t, "--output-file", file, "--revocation-list-file", filepath.Join(dir, "revoked.json"))
			if code != command.ExitNoResult || !strings.Contains(errOut, tt.want) || strings.Contains(out, "revocation") {
				t.Errorf("backup = %d, %q, %q, want 2 naming %q", code, out, errOut, tt.want)
			}
			if got := files(t, dir); !slices.Equal(got, []string{"control.bak"}) {
				t.Errorf("backup left %v, want the backup alone", got)
			}
		})
	}
	d.answer = nil
	code, _, errOut := d.backup(t, "--output-file", filepath.Join(t.TempDir(), "control.bak"), "--revocation-list-file", filepath.Join(t.TempDir(), "none", "revoked.json"))
	if code != command.ExitNoResult || !strings.Contains(errOut, "--revocation-list-file: ") {
		t.Errorf("a revocation list into a missing directory = %d, %q", code, errOut)
	}
}

// prepare takes a backup of the deployment, prepares its restore into a
// new directory and signs what --prepare prints. It returns the backup,
// the directory, the anchor set's file and the retirement record's.
func (d *deployment) prepare(t *testing.T) (file, dir, set, record string) {
	t.Helper()
	file, dir = filepath.Join(t.TempDir(), "control.bak"), filepath.Join(t.TempDir(), "restored")
	if code, _, errOut := d.backup(t, "--output-file", file); code != command.ExitOK {
		t.Fatalf("backup = %d, %q", code, errOut)
	}
	code, out, errOut := d.run(t, "control", "restore", file, "--prepare", "--data-dir", dir, "--backup-key-file", d.path("backup.key"))
	if code != command.ExitOK {
		t.Fatalf("restore --prepare = %d, %q", code, errOut)
	}
	var p struct {
		OnlineKey        signed.OnlineKey `json:"onlineKey"`
		AnchorSet        json.RawMessage  `json:"anchorSet"`
		RetirementRecord json.RawMessage  `json:"retirementRecord"`
	}
	dec := json.NewDecoder(strings.NewReader(out))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		t.Fatalf("restore --prepare printed %q: %v", out, err)
	}
	h := check(t, file).Header
	want := fmt.Sprintf("prepared online key %s in %s for backup %s at index %d; sign anchorSet and retirementRecord with ruralz trust sign, then restore\n", p.OnlineKey.KeyID, dir, h.ID, h.Index)
	if errOut != want {
		t.Errorf("restore --prepare says %q, want %q", errOut, want)
	}
	return file, dir, d.sign(t, "anchor-set.json", p.AnchorSet), d.sign(t, "retirement-record.json", p.RetirementRecord)
}

// TestRestore restores a backup with what ruralz trust sign signed: into
// --data-dir with every optional file, and into RURALZ_DATA_DIR without
// one, under a key-encryption key that replaced the backup's.
func TestRestore(t *testing.T) {
	d := newDeployment(t)
	list := d.path("revoked.json")
	if code, _, errOut := d.backup(t, "--output-file", d.path("first.bak"), "--revocation-list-file", list); code != command.ExitOK {
		t.Fatalf("backup = %d, %q", code, errOut)
	}
	restored := func(dir, advertise string) string {
		t.Helper()
		rd := replicadir.Dir{Root: dir}
		id, ok, err := rd.ServerID()
		if err != nil || !ok || id == replicaID {
			t.Errorf("the restored server ID is %q, %t, %v", id, ok, err)
		}
		if a, _, err := rd.Advertise(); err != nil || a != advertise {
			t.Errorf("the restored address is %q, %v, want %s", a, err, advertise)
		}
		if ok, err := rd.HasControlStore(); err != nil || !ok {
			t.Errorf("%s holds no Control Store: %v", dir, err)
		}
		if slices.Contains(files(t, dir), backup.PreparedKeyFile) {
			t.Error("the prepared key is still there")
		}
		return id
	}

	// The list was taken with the first backup, before the second's index.
	file, dir, set, record := d.prepare(t)
	restore := []string{"control", "restore", "--backup-key-file", d.path("backup.key")}
	code, _, errOut := d.run(t, append(restore, file, "--data-dir", dir, "--advertise", "10.0.0.9:8092", "--anchor-set", set, "--revocation-list", list)...)
	if code != command.ExitNoResult || !strings.Contains(errOut, "RZ-CP-015: --revocation-list: the revocation list is at index ") {
		t.Errorf("restore with an earlier revocation list = %d, %q", code, errOut)
	}
	d.answer = nil
	h := check(t, file).Header
	env, _, err := d.svc.RevocationList(t.Context(), func(signed.RevocationList) ([]byte, error) { return []byte("{}"), nil })
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	list = d.write(t, "revoked.json", b)
	epoch := d.clk.Now().Add(-time.Second)
	code, out, errOut := d.run(t, append(restore, file, "--data-dir", dir, "--advertise", "10.0.0.9:8092", "--anchor-set", set, "--revocation-list", list, "--retirement-record", record)...)
	if code != command.ExitOK || errOut != "" {
		t.Fatalf("restore = %d, %q", code, errOut)
	}
	want := fmt.Sprintf("restored backup %s at index %d into %s as server %s at 10.0.0.9:8092, storeEpoch %s, with the Node revocation list, in the restore hold; start it with ruralz control serve\n",
		h.ID, h.Index, dir, restored(dir, "10.0.0.9:8092"), epoch.Format(time.RFC3339Nano))
	if out != want {
		t.Errorf("restore printed %q, want %q", out, want)
	}

	// A replaced key-encryption key: the backup's opens its CA keys.
	replaced := make([]byte, keys.KEKSize)
	if _, err := rand.Read(replaced); err != nil {
		t.Fatal(err)
	}
	d.write(t, "new-kek", replaced)
	d.write(t, "ruralz-control.yaml", []byte("keyEncryptionKeyFile: "+d.path("new-kek")+"\npreviousKeyEncryptionKeyFile: "+d.path("kek")+"\n"))
	file, dir, set, _ = d.prepare(t)
	code, out, errOut = run(t, Options{Clock: d.clk}, []string{EnvConfig + "=" + d.path("ruralz-control.yaml"), EnvDataDir + "=" + dir},
		append(restore, file, "--advertise", "10.0.0.10:8092", "--anchor-set", set)...)
	if code != command.ExitOK || !strings.Contains(out, "without a Node revocation list: every Node re-enrolls, in the restore hold") {
		t.Fatalf("restore without the optional files = %d, %q, %q", code, out, errOut)
	}
	restored(dir, "10.0.0.10:8092")
}

// TestPrepareRefusesALaterRelease exits 2 for a backup whose Control Store
// version is above that of ruralz, before the root signs anything: it prints
// nothing to sign and makes no data directory.
func TestPrepareRefusesALaterRelease(t *testing.T) {
	own, err := controlstore.ParseVersion(buildinfo.Get().Version)
	if err != nil {
		t.Fatal(err)
	}
	later := controlstore.Version{Major: own.Major, Minor: own.Minor + 1}
	d := newDeploymentOf(t, later.String()+".0")
	file, dir := filepath.Join(t.TempDir(), "control.bak"), filepath.Join(t.TempDir(), "restored")
	if code, _, errOut := d.backup(t, "--output-file", file); code != command.ExitOK {
		t.Fatalf("backup = %d, %q", code, errOut)
	}
	code, out, errOut := d.run(t, "control", "restore", file, "--prepare", "--data-dir", dir, "--backup-key-file", d.path("backup.key"))
	want := fmt.Sprintf("RZ-CP-015: %s: the backup's Control Store version %s is above this binary's %s: restore it with ruralz %s\n", file, later, own, later)
	if code != command.ExitNoResult || out != "" || !strings.HasSuffix(errOut, want) {
		t.Errorf("restore --prepare = %d, %q, %q, want 2 and %q", code, out, errOut, want)
	}
	if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("restore --prepare left %s: %v", dir, err)
	}
}

// TestRestoreWithoutItsDatabase: where the process configuration keeps the
// Control Store in PostgreSQL, restore reads the connection string that it
// names. A database that does not answer fails both runs with RZ-CP-015: the
// first makes no key for the root to sign, the second leaves the prepared key
// alone, and none shows the password. A release that does not serve the driver
// refuses the configuration.
func TestRestoreWithoutItsDatabase(t *testing.T) {
	const password = "canary-5be0"
	d := newDeployment(t)
	file, dir, set, _ := d.prepare(t)
	url := d.write(t, "url", []byte("postgresql://ruralz:"+password+"@127.0.0.1:"+strconv.Itoa(proc.FreePort(t))+"/ruralz\n"))
	env := []string{EnvConfig + "=" + d.write(t, "postgres.yaml", []byte("keyEncryptionKeyFile: "+d.path("kek")+"\ncontrolStore:\n  driver: postgres\n  postgres:\n    urlFile: "+url+"\n"))}
	other := filepath.Join(t.TempDir(), "other")
	prepare := []string{file, "--prepare", "--data-dir", other, "--backup-key-file", d.path("backup.key")}
	restore := []string{file, "--data-dir", dir, "--backup-key-file", d.path("backup.key"), "--advertise", "10.0.0.9:8092", "--anchor-set", set}
	preview, release := milestone.Preview(), milestone.Serving{Release: 3}
	for _, tt := range []struct {
		name    string
		args    []string
		serving *milestone.Serving
		want    string
	}{
		{"--prepare", prepare, &preview, "RZ-CP-015: there is no connection to the database: "},
		{"the restore", restore, &preview, "RZ-CP-015: there is no connection to the database: "},
		{"--prepare of a release without the driver", prepare, &release, "RURALZ_CONFIG: "},
		{"the restore of a release without the driver", restore, &release, "controlStore.driver postgres is Planned (M4: Multi-region)"},
	} {
		code, out, errOut := run(t, Options{Clock: d.clk, Serving: tt.serving}, env, append([]string{"control", "restore"}, tt.args...)...)
		if code != command.ExitNoResult || out != "" || !strings.Contains(errOut, tt.want) || strings.Contains(errOut, password) {
			t.Errorf("%s = %d, %q, %q, want 2 and %q, without the password", tt.name, code, out, errOut, tt.want)
		}
		if _, err := os.Stat(other); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s made the data directory: %v", tt.name, err)
		}
		if got := files(t, dir); !slices.Equal(got, []string{backup.PreparedKeyFile}) {
			t.Errorf("%s left %v, want the prepared key alone", tt.name, got)
		}
	}
}

// TestRestoreRefuses exits 2 for a command line, file or backup it cannot
// take, before it writes anything: the prepared key stays alone, and the
// restore then succeeds with it.
func TestRestoreRefuses(t *testing.T) {
	d := newDeployment(t)
	file, dir, set, record := d.prepare(t)
	key := d.path("backup.key")
	garbage := d.write(t, "garbage", []byte("not a key, a Signed object or a backup"))
	stranger, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	d.writeKey(t, "stranger.key", stranger)
	restore := []string{file, "--data-dir", dir, "--backup-key-file", key, "--advertise", "10.0.0.9:8092", "--anchor-set", set}
	prepare := []string{file, "--prepare", "--data-dir", dir, "--backup-key-file", key}
	config := func(body string) []string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "ruralz-control.yaml")
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return []string{EnvConfig + "=" + path}
	}
	valid := []string{EnvConfig + "=" + d.path("ruralz-control.yaml")}
	with := func(args []string, more ...string) []string { return slices.Concat(args, more) }
	for _, tt := range []struct {
		name string
		env  []string
		args []string
		want string
	}{
		{"no FILE", valid, []string{"--backup-key-file", key}, "FILE"},
		{"two FILEs", valid, with(restore, file), "unexpected argument"},
		{"no --backup-key-file", valid, []string{file, "--data-dir", dir, "--advertise", "10.0.0.9:8092", "--anchor-set", set}, "--backup-key-file is required"},
		{"no --advertise", valid, []string{file, "--data-dir", dir, "--backup-key-file", key, "--anchor-set", set}, "--advertise and --anchor-set are required to restore; run --prepare first"},
		{"no --anchor-set", valid, []string{file, "--data-dir", dir, "--backup-key-file", key, "--advertise", "10.0.0.9:8092"}, "--advertise and --anchor-set are required to restore; run --prepare first"},
		{"--prepare with --advertise", valid, with(prepare, "--advertise", "10.0.0.9:8092"), "--prepare takes only FILE, --data-dir and --backup-key-file"},
		{"--prepare with --anchor-set", valid, with(prepare, "--anchor-set", set), "--prepare takes only FILE, --data-dir and --backup-key-file"},
		{"--prepare with --revocation-list", valid, with(prepare, "--revocation-list", garbage), "--prepare takes only FILE, --data-dir and --backup-key-file"},
		{"--prepare with --retirement-record", valid, with(prepare, "--retirement-record", record), "--prepare takes only FILE, --data-dir and --backup-key-file"},
		{"--prepare again", valid, prepare, "RZ-CP-015: " + dir + " already holds a prepared online key"},
		{"no RURALZ_CONFIG", nil, restore, "RURALZ_CONFIG must name the replica's process configuration"},
		{"a missing process configuration", []string{EnvConfig + "=" + d.path("none")}, restore, "RURALZ_CONFIG: "},
		{"an invalid process configuration", config("unknownSetting: 1\n"), restore, `RURALZ_CONFIG: `},
		{"a missing key-encryption key", config("keyEncryptionKeyFile: " + d.path("none") + "\n"), restore, "keyEncryptionKeyFile: "},
		{"a missing previous key-encryption key", config("keyEncryptionKeyFile: " + d.path("kek") + "\npreviousKeyEncryptionKeyFile: " + d.path("none") + "\n"), restore, "previousKeyEncryptionKeyFile: "},
		{"a file that is no private key", valid, []string{file, "--data-dir", dir, "--backup-key-file", garbage, "--advertise", "10.0.0.9:8092", "--anchor-set", set}, "--backup-key-file: "},
		{"a private key of no recipient", valid, []string{file, "--data-dir", dir, "--backup-key-file", d.path("stranger.key"), "--advertise", "10.0.0.9:8092", "--anchor-set", set}, "RZ-CP-015: "},
		{"a missing anchor set", valid, []string{file, "--data-dir", dir, "--backup-key-file", key, "--advertise", "10.0.0.9:8092", "--anchor-set", d.path("none")}, "--anchor-set: "},
		{"an unsigned anchor set", valid, []string{file, "--data-dir", dir, "--backup-key-file", key, "--advertise", "10.0.0.9:8092", "--anchor-set", d.path("anchor-set.json")}, "--anchor-set: "},
		{"the retirement record for an anchor set", valid, []string{file, "--data-dir", dir, "--backup-key-file", key, "--advertise", "10.0.0.9:8092", "--anchor-set", record}, "RZ-CP-015: --anchor-set is not an anchor set"},
		{"a malformed revocation list", valid, with(restore, "--revocation-list", garbage), "--revocation-list: "},
		{"a malformed retirement record", valid, with(restore, "--retirement-record", garbage), "--retirement-record: "},
		{"the anchor set for a retirement record", valid, with(restore, "--retirement-record", set), "RZ-CP-015: --retirement-record is not a retirement record"},
		{"a malformed address", valid, []string{file, "--data-dir", dir, "--backup-key-file", key, "--advertise", "nohost", "--anchor-set", set}, "RZ-CP-015: advertised address"},
		{"a file that is no backup", valid, []string{garbage, "--data-dir", dir, "--backup-key-file", key, "--advertise", "10.0.0.9:8092", "--anchor-set", set}, "RZ-CP-015: "},
		{"a missing backup", valid, []string{d.path("none"), "--data-dir", dir, "--backup-key-file", key, "--advertise", "10.0.0.9:8092", "--anchor-set", set}, "RZ-CP-015: "},
	} {
		code, out, errOut := run(t, Options{Clock: d.clk}, tt.env, append([]string{"control", "restore"}, tt.args...)...)
		if code != command.ExitNoResult || out != "" || !strings.Contains(errOut, tt.want) {
			t.Errorf("%s: restore = %d, %q, %q, want 2 naming %q", tt.name, code, out, errOut, tt.want)
		}
		if strings.Count(errOut, "RZ-CP-") > 1 {
			t.Errorf("%s: restore names the code twice: %q", tt.name, errOut)
		}
		if got := files(t, dir); !slices.Equal(got, []string{backup.PreparedKeyFile}) {
			t.Errorf("%s: restore left %v, want the prepared key alone", tt.name, got)
		}
	}
	if code, _, errOut := run(t, Options{Clock: d.clk}, valid, append([]string{"control", "restore"}, restore...)...); code != command.ExitOK {
		t.Errorf("restore after the refusals = %d, %q", code, errOut)
	}
	code, _, errOut := run(t, Options{Clock: d.clk}, valid, append([]string{"control", "restore"}, restore...)...)
	if code != command.ExitNoResult || !strings.Contains(errOut, "holds no prepared online key") {
		t.Errorf("a second restore into the same directory = %d, %q", code, errOut)
	}
}
