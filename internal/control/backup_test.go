// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"bytes"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	clicontrol "github.com/ravindu-rev/ruralz/internal/cli/control"
	clitrust "github.com/ravindu-rev/ruralz/internal/cli/trust"
	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/backup"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/control/join"
	"github.com/ravindu-rev/ruralz/internal/control/keys"
	"github.com/ravindu-rev/ruralz/internal/control/pki"
	"github.com/ravindu-rev/ruralz/internal/control/replicadir"
	"github.com/ravindu-rev/ruralz/internal/control/rest"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/signed"
)

// ruralz runs a ruralz command of the control or trust noun on the store
// clock with a replica's environment, and returns its exit code, standard
// output and standard error.
func (n *node) ruralz(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	sio := command.NewIO(&stdout, &stderr, []string{EnvConfig + "=" + n.cfgFile, EnvDataDir + "=" + n.dir}, n.h.clk.Now, "linux")
	o := clicontrol.Options{Clock: n.h.clk}
	if n.urlFile != "" {
		serving := milestone.Preview()
		o.Serving = &serving
	}
	specs := slices.Concat(clicontrol.Specs(o), clitrust.Specs(clitrust.Options{Clock: n.h.clk}))
	code := command.Execute(t.Context(), sio, "ruralz", specs, args)
	return code, stdout.String(), stderr.String()
}

// backup runs ruralz control backup against the replica's REST API with
// an API token.
func (n *node) backup(t *testing.T, token string, flags ...string) (int, string, string) {
	t.Helper()
	ca, err := n.r.ca.CA(pki.KindServer)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	caFile, tokenFile := filepath.Join(dir, "ca.pem"), filepath.Join(dir, "token")
	for path, b := range map[string][]byte{caFile: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.Raw}), tokenFile: []byte(token + "\n")} {
		if err := os.WriteFile(path, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return n.ruralz(t, append([]string{
		"control", "backup", "--control", "https://" + n.r.lns[PortAPI].Addr().String(), "--token-file", tokenFile, "--ca-file", caFile,
	}, flags...)...)
}

// backupKey writes a backup key pair as openssl genpkey and pkey write
// one: the public half backup.recipientFiles[] names, and the private one
// the operator keeps offline.
func backupKey(t *testing.T, curve ecdh.Curve) (public, private string) {
	t.Helper()
	k, err := curve.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := x509.MarshalPKIXPublicKey(k.PublicKey())
	if err != nil {
		t.Fatal(err)
	}
	priv, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	public, private = filepath.Join(dir, "backup.pub"), filepath.Join(dir, "backup.key")
	for path, b := range map[string]*pem.Block{public: {Type: "PUBLIC KEY", Bytes: pub}, private: {Type: "PRIVATE KEY", Bytes: priv}} {
		if err := os.WriteFile(path, pem.EncodeToMemory(b), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return public, private
}

// recipients is the process configuration that encrypts backups to keys.
func recipients(files ...string) string {
	return "backup:\n  recipientFiles:\n    - " + strings.Join(files, "\n    - ") + "\n"
}

// another starts a second replica of n's deployment, whose configuration file
// holds extra too. Over Raft it joins first, with a token of n; in a database it
// needs nothing else.
func (h *harness) another(t *testing.T, n *node, extra string) *node {
	t.Helper()
	second := h.newNode(extra)
	if h.database != "" {
		second.env[EnvAdvertise] = second.advertise()
		second.start()
		return second
	}
	tok, err := n.r.joiner.Mint(t.Context(), join.MintOptions{Peer: n.advertise()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.joinClient().JoinDir(t.Context(), replicadir.Dir{Root: second.dir}, tok.String(), "", second.advertise()); err != nil {
		t.Fatal(err)
	}
	second.start()
	return second
}

// joined starts a second replica of n's deployment and waits until it votes
// and holds its certificates, so it serves its REST API.
func (h *harness) joined(t *testing.T, n *node, extra string) *node {
	t.Helper()
	second := h.another(t, n, extra)
	waitFor(t, "the second replica to vote and serve 8090", func() bool {
		h.walk(controlstore.ReportInterval)
		return n.votes(second) && second.issued()
	})
	return second
}

// votes reports whether the Control Store of n has the replica other as a
// voter.
func (n *node) votes(other *node) bool {
	voter := false
	_ = n.r.store.View(func(v controlstore.View) {
		for _, m := range v.Members() {
			voter = voter || (string(m.ServerID) == other.r.id && m.Voter)
		}
	})
	return voter
}

// backups lists a page of the recorded backups.
func (c *apiClient) backups(query string, headers map[string]string) (recs []backup.Record, next string) {
	c.t.Helper()
	rep := c.call(http.MethodGet, "/api/v1/backup"+query, nil, headers)
	if rep.status != http.StatusOK {
		c.t.Fatalf("GET backup%s = %d %s", query, rep.status, rep.body)
	}
	checkSchema(c.t, "BackupPage", rep.body)
	var page struct {
		Backups []backup.Record `json:"backups"`
		Next    string          `json:"next"`
	}
	rep.json(c.t, &page)
	return page.Backups, page.Next
}

// checked verifies a backup file as whoever holds no private key does.
func checked(t *testing.T, file string) backup.Checked {
	t.Helper()
	f, err := os.Open(file) //nolint:gosec // G304: a file of the test's directory.
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	c, err := backup.Check(f)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// entries returns a directory's entries.
func entries(t *testing.T, dir string) []string {
	t.Helper()
	es, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]string, 0, len(es))
	for _, e := range es {
		out = append(out, e.Name())
	}
	return out
}

// controlStoreAnswer is what the tests read of GET
// /api/v1/control-store.
type controlStoreAnswer struct {
	Hold *struct {
		Since  time.Time `json:"since"`
		Reason string    `json:"reason"`
	} `json:"hold"`
	Restore *struct {
		At                time.Time   `json:"at"`
		Backup            string      `json:"backup"`
		BackupIndex       uint64      `json:"backupIndex"`
		RetiredStoreEpoch signed.Time `json:"retiredStoreEpoch"`
		StoreEpoch        signed.Time `json:"storeEpoch"`
		RevocationList    bool        `json:"revocationList"`
	} `json:"restore"`
	Retired []struct {
		StoreEpoch          signed.Time `json:"storeEpoch"`
		ServerCAFingerprint string      `json:"serverCaFingerprint"`
	} `json:"retired"`
}

// controlStore reads the Control Store's status.
func (c *apiClient) controlStore(headers map[string]string) controlStoreAnswer {
	c.t.Helper()
	rep := c.call(http.MethodGet, "/api/v1/control-store", nil, headers)
	if rep.status != http.StatusOK {
		c.t.Fatalf("GET control-store = %d %s", rep.status, rep.body)
	}
	checkSchema(c.t, "ControlStore", rep.body)
	var out controlStoreAnswer
	rep.json(c.t, &out)
	return out
}

// TestBackupAndRestore takes a deployment of two replicas through a
// disaster with the commands an operator runs: ruralz control backup
// through a follower, with the Node revocation list; the loss of a content
// object, after which a backup fails and leaves no file; ruralz control
// restore --prepare on a new host, ruralz trust sign on the offline one,
// and ruralz control restore. The served directory is the backup's
// deployment under the restore rules: a higher storeEpoch and the prepared
// key, no session, API token or bootstrap credential of before, every
// account, one member with the earlier ones revoked, an audit log that
// verifies past its fork record, and the restore hold. It then backs up
// and takes another replica as any deployment does.
func TestBackupAndRestore(t *testing.T) { backupAndRestore(t, newGroup(t), "") }

// backupAndRestore is TestBackupAndRestore for the replicas of h. The restored
// Control Store goes into the database of the connection string into, or over
// Raft when that is empty.
func backupAndRestore(t *testing.T, h *harness, into string) {
	root := newOfflineRoot(t)
	public, private := backupKey(t, ecdh.X25519())
	standby, _ := backupKey(t, ecdh.P256())
	extra := root.config() + "pluginTrustPolicy:\n  mode: enforce\n" + recipients(public, standby)
	n1 := h.firstServe(extra)
	cred, err := os.ReadFile(filepath.Join(n1.dir, bootstrapCredentialFile))
	if err != nil {
		t.Fatal(err)
	}
	b := h.bootstrap(t, n1)
	custodian := h.operator(t, b, "custodian", access.RoleSecurityAdmin)
	before := h.acceptNextSet(t, b.c, custodian, root)
	n2 := h.joined(t, n1, extra)
	c2 := n2.client(t)
	if before.AnchorSet == nil {
		t.Fatal("no anchor set was accepted")
	}

	object := controlstore.Object{Kind: controlstore.KindSource, Format: "test", Data: []byte("a Bundle's resources")}
	revoked := fleet.Node{
		ID: "01KE5A3P0000000000000000N1", Cluster: "eu", Environment: "prod", EnrolledAt: h.clk.Now(),
		Serials: []string{"1a2b"}, NotAfter: h.clk.Now().Add(30 * 24 * time.Hour), RevokedAt: h.clk.Now(),
	}
	op, err := fleet.Put(fleet.BucketNodes, revoked.ID, revoked, controlstore.Cond{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := n1.r.store.Propose(t.Context(), controlstore.Proposal{Content: []controlstore.Object{object}, Ops: []controlstore.Op{
		op, controlstore.Put{Bucket: "test", Key: "object", Value: []byte("1"), Refs: []controlstore.Digest{object.Digest()}},
	}}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "a sealed audit segment", func() bool {
		h.walk(sealCheck)
		sealed := 0
		_ = n1.r.store.View(func(v controlstore.View) { sealed = len(v.AuditSegments()) })
		return sealed > 0
	})

	// The backup, through the follower.
	out := t.TempDir()
	file, list := filepath.Join(out, "control.bak"), filepath.Join(out, "revoked.json")
	code, stdout, stderr := n2.backup(t, b.adminToken, "--output-file", file, "--revocation-list-file", list)
	if code != command.ExitOK || !strings.Contains(stdout, "encrypted to 2 keys and signed by "+before.ActiveKeyID) || !strings.Contains(stdout, "1 node.ids and 1 serials") {
		t.Fatalf("ruralz control backup = %d %s%s", code, stdout, stderr)
	}
	taken := checked(t, file)
	if !taken.Header.StoreEpoch.Equal(before.StoreEpoch.Time) || taken.Signer != before.ActiveKeyID {
		t.Errorf("the backup is of storeEpoch %v signed by %s, want %v and %s", taken.Header.StoreEpoch, taken.Signer, before.StoreEpoch, before.ActiveKeyID)
	}
	info, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the backup's record on the follower", func() bool {
		recs, _ := c2.backups("", bearer(b.adminToken))
		return len(recs) == 1
	})
	recs, _ := c2.backups("", bearer(b.adminToken))
	if r := recs[0]; r.ID != taken.Header.ID || r.Index != taken.Header.Index || r.Digest != taken.HeaderDigest || r.Size != info.Size() ||
		!r.StoreEpoch.Equal(before.StoreEpoch.Time) || !strings.HasPrefix(r.By, "token ") || !strings.HasSuffix(r.By, " of root") || !slices.Equal(r.Recipients, []string{taken.Header.Recipients[0].KeyID, taken.Header.Recipients[1].KeyID}) {
		t.Errorf("the recorded backup = %+v, want %+v of %d bytes", r, taken.Header, info.Size())
	}
	at := " at index " + strconv.FormatUint(taken.Header.Index, 10)
	if !n1.hasAuditTarget(audit.ActionBackupCreated, "backup "+taken.Header.ID+at) || !n1.hasAudit(audit.ActionBackupCreated, taken.HeaderDigest) {
		t.Error("the backup was not audited with its index and digest")
	}
	signedList, err := os.ReadFile(list) //nolint:gosec // G304: a file of the test's directory.
	if err != nil {
		t.Fatal(err)
	}
	checkSchema(t, "Signed", signedList)
	env, err := signed.ParseEnvelope(signedList)
	if err != nil {
		t.Fatal(err)
	}
	checkSchema(t, "NodeRevocationList", env.Payload)
	revocations, err := backup.CheckRevocationList(taken, env)
	if err != nil || !slices.Equal(revocations.NodeIDs, []string{revoked.ID}) || !slices.Equal(revocations.Serials, revoked.Serials) {
		t.Errorf("the Node revocation list = %+v, %v, want Node %s", revocations, err, revoked.ID)
	}
	if !n1.hasAuditTarget(audit.ActionBackupCreated, "Node revocation list at index "+strconv.FormatUint(revocations.Index, 10)) {
		t.Error("the Node revocation list's download was not audited")
	}

	// After the backup: an account the restored deployment never knew, and
	// the loss of an object every replica held.
	late := h.operator(t, b, "late", access.RoleViewer)
	name := strings.TrimPrefix(object.Digest().String(), "sha256:")
	for _, n := range []*node{n1, n2} {
		if err := os.Remove(filepath.Join(n.dir, "content", "sha256", name[:2], name)); err != nil {
			t.Fatal(err)
		}
	}
	if h.database == "" {
		for _, n := range []*node{n1, n2} {
			code, stdout, stderr = n.backup(t, b.adminToken, "--output-file", filepath.Join(out, "lost.bak"))
			if code != command.ExitNoResult || stdout != "" || !strings.Contains(stderr, "POST /api/v1/backup: the answer broke off: unexpected EOF") {
				t.Errorf("a backup that misses an object = %d %s%s, want an aborted answer", code, stdout, stderr)
			}
		}
		if got := entries(t, out); !slices.Equal(got, []string{"control.bak", "revoked.json"}) {
			t.Errorf("the failed backups left %v", got)
		}
		failures := 0
		for _, e := range n1.audits() {
			if e.Action == audit.ActionBackupCreated && e.Result == audit.ResultFailure && strings.HasSuffix(e.Actor.Name, " of root") && strings.HasPrefix(e.Target, "backup ") {
				failures++
			}
		}
		if recs, _ := c2.backups("", bearer(b.adminToken)); failures != 2 || len(recs) != 1 {
			t.Errorf("the failed backups have %d failure entries and %d records, want 2 and the first backup's alone", failures, len(recs))
		}
	} else if code, _, stderr = n1.backup(t, b.adminToken, "--output-file", filepath.Join(t.TempDir(), "control.bak")); code != command.ExitOK {
		// The database has the object that the disks of the replicas lost.
		t.Errorf("a backup with the objects of the database alone = %d %s", code, stderr)
	}
	old := []string{n1.r.id, n2.r.id}
	n1.stop()
	n2.stop()

	// The restore, on a new host.
	h.database = into
	n3 := h.newNode(extra)
	code, stdout, stderr = n3.ruralz(t, "control", "restore", file, "--prepare", "--backup-key-file", private)
	if code != command.ExitOK || !strings.Contains(stderr, "ruralz trust sign") {
		t.Fatalf("ruralz control restore --prepare = %d %s", code, stderr)
	}
	var prepared struct {
		OnlineKey        signed.OnlineKey `json:"onlineKey"`
		AnchorSet        json.RawMessage  `json:"anchorSet"`
		RetirementRecord json.RawMessage  `json:"retirementRecord"`
	}
	if err := json.Unmarshal([]byte(stdout), &prepared); err != nil {
		t.Fatalf("--prepare printed %s: %v", stdout, err)
	}
	sign := func(name string, unsigned json.RawMessage) string {
		t.Helper()
		path := filepath.Join(out, name)
		if err := os.WriteFile(path, unsigned, 0o600); err != nil {
			t.Fatal(err)
		}
		return h.signFile(t, root, path)
	}
	set, record := sign("anchor-set.json", prepared.AnchorSet), sign("retirement-record.json", prepared.RetirementRecord)
	restoredAt := h.clk.Now()
	code, stdout, stderr = n3.ruralz(t, "control", "restore", file, "--backup-key-file", private, "--advertise", n3.advertise(),
		"--anchor-set", set, "--revocation-list", list, "--retirement-record", record)
	if code != command.ExitOK || !strings.Contains(stdout, "restored backup "+taken.Header.ID+at) || !strings.Contains(stdout, "with the Node revocation list, in the restore hold") {
		t.Fatalf("ruralz control restore = %d %s%s", code, stdout, stderr)
	}
	if strings.Contains(stdout, " into the PostgreSQL database and "+n3.dir+" as server ") != (into != "") {
		t.Errorf("ruralz control restore says %q, want where it restored to", stdout)
	}
	if left := entries(t, n3.dir); slices.Contains(left, backup.PreparedKeyFile) {
		t.Errorf("the restored directory still holds the prepared key: %v", left)
	}

	// The restored deployment, which reads its address from its directory.
	n3.start()
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("restored replica log:\n%s", n3.out.String())
		}
	})
	waitFor(t, "the restored replica to lead with its certificates", func() bool { return n3.leads() && n3.issued() })
	c3 := n3.client(t)
	for name, headers := range map[string]map[string]string{
		"an API token": bearer(b.adminToken), "a session": custodian.s.headers(), "the bootstrap credential": bearer(strings.TrimSpace(string(cred))),
	} {
		if rep := c3.call(http.MethodGet, "/api/v1/trust", nil, headers); rep.code() != access.CodeAuthentication {
			t.Errorf("%s of before the restore = %d %s, want %s", name, rep.status, rep.code(), access.CodeAuthentication)
		}
	}
	if slices.Contains(entries(t, n3.dir), bootstrapCredentialFile) {
		t.Error("the restored deployment wrote a bootstrap credential")
	}
	custodian.signIn(t, c3)
	admin := &operator{h: h, name: "root", uri: b.adminURI}
	admin.signIn(t, c3)
	h.nextStep()
	if _, rep := c3.login(late.name, password, h.totpFor(t, late.uri)); rep.code() != access.CodeAuthentication {
		t.Errorf("an account made after the backup signs in: %d %s", rep.status, rep.body)
	}

	after := c3.getTrust(custodian.s.headers())
	if after.StoreEpoch == nil || !after.StoreEpoch.After(before.StoreEpoch.Time) || after.AnchorSet == nil || !after.AnchorSet.OpensEpoch() {
		t.Fatalf("the restored storeEpoch is %v, want one above %v", after.StoreEpoch, before.StoreEpoch)
	}
	if after.ActiveKeyID != prepared.OnlineKey.KeyID || after.states() != "retiring active" || len(after.AnchorSet.OnlineKeys) != 1 {
		t.Errorf("the restored deployment holds keys %q with %s active, want the prepared %s", after.states(), after.ActiveKeyID, prepared.OnlineKey.KeyID)
	}
	if after.TrustRootFingerprint != before.TrustRootFingerprint || after.ServerCAFingerprint != before.ServerCAFingerprint || string(after.AnchorSet.PluginTrustPolicy) != `{"mode":"enforce"}` {
		t.Errorf("the restored trust = %+v, want the backup's root, server CA and Plugin trust policy", after)
	}

	status := c3.controlStore(admin.s.headers())
	if status.Hold == nil || status.Hold.Reason != "restore" || !status.Hold.Since.Equal(restoredAt) {
		t.Errorf("the hold = %+v, want the restore's since %v", status.Hold, restoredAt)
	}
	if r := status.Restore; r == nil || r.Backup != taken.Header.ID || r.BackupIndex != taken.Header.Index || !r.At.Equal(restoredAt) || !r.RevocationList ||
		!r.RetiredStoreEpoch.Equal(before.StoreEpoch.Time) || !r.StoreEpoch.Equal(after.StoreEpoch.Time) {
		t.Errorf("the restore = %+v, want backup %s%s", r, taken.Header.ID, at)
	}
	if len(status.Retired) != 1 || !status.Retired[0].StoreEpoch.Equal(before.StoreEpoch.Time) || status.Retired[0].ServerCAFingerprint != before.ServerCAFingerprint {
		t.Errorf("the retired deployments = %+v, want the backed-up one", status.Retired)
	}

	_ = n3.r.store.View(func(v controlstore.View) {
		if m := v.Members(); len(m) != 1 || string(m[0].ServerID) != n3.r.id || !m[0].Voter || slices.Contains(old, n3.r.id) {
			t.Errorf("the restored members = %+v, want this replica alone under a new server ID", m)
		}
		for _, id := range old {
			if !v.Revoked(controlstore.ServerID(id)) {
				t.Errorf("replica %s of the backed-up deployment is not revoked", id)
			}
		}
		if got, _, ok, err := fleet.Get[fleet.Node](v, fleet.BucketNodes, revoked.ID); err != nil || !ok || !got.RevokedAt.Equal(revoked.RevokedAt) {
			t.Errorf("the revoked Node's record = %+v, %t, %v", got, ok, err)
		}
	})
	if got, err := n3.r.store.Content(t.Context(), object.Digest()); err != nil || !bytes.Equal(got.Data, object.Data) {
		t.Errorf("the lost object was not restored: %v", err)
	}

	var forks struct {
		Entries []struct {
			Seq   uint64      `json:"seq"`
			Entry audit.Entry `json:"entry"`
		} `json:"entries"`
	}
	c3.call(http.MethodGet, "/api/v1/audit?action="+audit.ActionRestored, nil, admin.s.headers()).json(t, &forks)
	if len(forks.Entries) != 1 || forks.Entries[0].Entry.Actor != (audit.Actor{Kind: audit.ActorReplica, Name: n3.r.id}) || !slices.Equal(forks.Entries[0].Entry.Digests, []string{taken.HeaderDigest}) {
		t.Errorf("the audit log's fork records = %+v, want one by replica %s", forks.Entries, n3.r.id)
	}
	var chain struct {
		OK       bool     `json:"ok"`
		Segments int      `json:"segments"`
		FirstSeq uint64   `json:"firstSeq"`
		LastSeq  uint64   `json:"lastSeq"`
		Problems []string `json:"problems"`
	}
	c3.call(http.MethodGet, "/api/v1/audit/verify", nil, admin.s.headers()).json(t, &chain)
	if !chain.OK || chain.Segments == 0 || chain.FirstSeq != 1 || len(forks.Entries) == 1 && chain.LastSeq <= forks.Entries[0].Seq {
		t.Errorf("the restored audit log = %+v, want its chain whole past the fork", chain)
	}

	// Operating on: a backup of the restored deployment, and a second
	// replica.
	var issued struct {
		Token string `json:"token"`
	}
	c3.call(http.MethodPost, "/api/v1/access/tokens", map[string]any{"user": "root", "days": 1}, admin.stepUp(t)).json(t, &issued)
	next := filepath.Join(out, "restored.bak")
	if code, stdout, stderr = n3.backup(t, issued.Token, "--output-file", next); code != command.ExitOK {
		t.Fatalf("ruralz control backup of the restored deployment = %d %s%s", code, stdout, stderr)
	}
	if c := checked(t, next); c.Signer != prepared.OnlineKey.KeyID || !c.Header.StoreEpoch.Equal(after.StoreEpoch.Time) || c.Header.Index <= taken.Header.Index {
		t.Errorf("the restored deployment's backup = %+v signed by %s", c.Header, c.Signer)
	}
	n4 := h.joined(t, n3, extra)
	if got := n4.client(t).controlStore(bearer(issued.Token)); got.Hold == nil || got.Restore == nil {
		t.Errorf("a replica joined to the restored deployment shows %+v, want the hold and the restore", got)
	}
}

// TestBackupResource: each thing a backup lacks is refused with a problem
// document before the first byte; an admin's session takes one without
// step-up, its headers naming it; the recipient files are read again for
// each backup; the list pages newest first; and the leader deletes a
// record past the audit retention.
func TestBackupResource(t *testing.T) {
	h := newHarness(t)
	root := newOfflineRoot(t)
	n := h.firstServe(root.config())
	b := h.bootstrap(t, n)
	auth := bearer(b.adminToken)
	const path = "/api/v1/backup"
	take := func() reply { return b.c.call(http.MethodPost, path, nil, auth) }

	if rep := take(); rep.status != http.StatusInternalServerError || rep.code() != backup.CodeBackup || !strings.Contains(string(rep.body), "backup.recipientFiles") {
		t.Errorf("a backup without a recipient = %d %s, want 500 %s naming the setting", rep.status, rep.body, backup.CodeBackup)
	}
	public, _ := backupKey(t, ecdh.X25519())
	n.writeConfig(root.config() + recipients(public) + "audit:\n  retentionDays: 1\n")
	n.sigs <- syscall.SIGHUP
	waitFor(t, "a backup refused for its key alone", func() bool { return take().code() == keys.CodeKeyUnavailable })
	if rep := take(); rep.status != http.StatusServiceUnavailable {
		t.Errorf("a backup before an anchor set = %d %s, want 503", rep.status, rep.body)
	}
	if rep := b.c.call(http.MethodGet, path+"/revocation-list", nil, auth); rep.status != http.StatusServiceUnavailable || rep.code() != keys.CodeKeyUnavailable {
		t.Errorf("a revocation list before an anchor set = %d %s, want 503 %s", rep.status, rep.body, keys.CodeKeyUnavailable)
	}
	if recs, _ := b.c.backups("", auth); len(recs) != 0 {
		t.Errorf("the refused backups were recorded: %+v", recs)
	}

	h.acceptNextSet(t, b.c, h.operator(t, b, "custodian", access.RoleSecurityAdmin), root)
	admin := &operator{h: h, name: "root", uri: b.adminURI}
	admin.signIn(t, b.c)
	if rep := b.c.call(http.MethodPost, path, nil, admin.s.headers()); rep.code() != access.CodeDenied || !strings.Contains(string(rep.body), rest.HeaderCSRF) {
		t.Errorf("a session's backup without the CSRF echo = %d %s", rep.status, rep.body)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://"+n.r.lns[PortAPI].Addr().String()+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range admin.s.writes() {
		req.Header.Set(k, v)
	}
	resp, err := b.c.http.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	first, err := backup.Check(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("a session's backup = %d, %v", resp.StatusCode, err)
	}
	if id := first.Header.ID; resp.Header.Get(rest.HeaderBackupID) != id || resp.Header.Get("Content-Type") != "application/octet-stream" ||
		resp.Header.Get("Content-Disposition") != `attachment; filename="ruralz-control-`+id+`.bak"` {
		t.Errorf("the headers of backup %s = %v", id, resp.Header)
	}

	ids := []string{first.Header.ID}
	again := func() backup.Checked {
		t.Helper()
		h.clk.Advance(time.Second)
		rep := take()
		c, err := backup.Check(bytes.NewReader(rep.body))
		if rep.status != http.StatusOK || err != nil {
			t.Fatalf("a backup = %d, %v", rep.status, err)
		}
		ids = append(ids, c.Header.ID)
		return c
	}
	replaced, _ := backupKey(t, ecdh.P256())
	key, err := os.ReadFile(replaced) //nolint:gosec // G304: a file of the test's directory.
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(public, key, 0o600); err != nil { //nolint:gosec // G703: a file under t.TempDir.
		t.Fatal(err)
	}
	if second := again(); second.Header.Recipients[0].KeyID == first.Header.Recipients[0].KeyID || second.Header.Recipients[0].KEM != backup.KEMP256 {
		t.Errorf("a backup after its recipient file changed is encrypted to %+v", second.Header.Recipients)
	}
	again()
	page, next := b.c.backups("?limit=2", auth)
	if len(page) != 2 || page[0].ID != ids[2] || page[1].ID != ids[1] || next == "" {
		t.Errorf("the first page = %+v, next %q, want the two newest of %v", page, next, ids)
	}
	if page, next = b.c.backups("?limit=2&cursor="+next, auth); len(page) != 1 || page[0].ID != ids[0] || page[0].By != "user root" || next != "" {
		t.Errorf("the last page = %+v, next %q, want %s by user root", page, next, ids[0])
	}

	h.clk.Advance(24 * time.Hour)
	waitFor(t, "the records past the retention to go", func() bool {
		h.walk(sweepInterval)
		recs, err := n.r.backups.List()
		return err == nil && len(recs) == 0
	})
}
