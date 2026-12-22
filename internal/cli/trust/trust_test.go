// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package trust

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/signing/signingtest"
)

// now is the signing time of the tests.
func now() time.Time { return time.Date(2027, 3, 1, 12, 0, 0, 0, time.UTC) }

// result is one invocation's exit code and streams.
type result struct {
	code           int
	stdout, stderr string
}

// run runs ruralz trust with args and the environment env.
func run(t *testing.T, env []string, args ...string) result {
	t.Helper()
	var out, errb bytes.Buffer
	sio := command.NewIO(&out, &errb, env, now, "linux")
	code := command.Execute(t.Context(), sio, "ruralz", Specs(Options{Clock: clocktest.New(now())}), append([]string{"trust"}, args...))
	return result{code: code, stdout: out.String(), stderr: errb.String()}
}

// write writes a file under dir.
func write(t *testing.T, dir, name string, b []byte) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// onlineKeyJSON is an onlineKeys member for a fresh P-256 key.
func onlineKeyJSON(t *testing.T) string {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ok, err := signed.NewOnlineKey(&k.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(ok)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// rootOf returns the chain of the PKCS #8 key file's root.
func rootOf(t *testing.T, key *signingtest.Key) signed.RootChain {
	t.Helper()
	block, _ := pem.Decode(key.PublicKeyPEM(t))
	pub, err := signed.ParsePublicKey(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	chain, err := signed.NewRootChain(pub)
	if err != nil {
		t.Fatal(err)
	}
	return chain
}

// readEnvelope reads the Signed file at p.
func readEnvelope(t *testing.T, p string) signed.Envelope {
	t.Helper()
	b, err := os.ReadFile(p) //nolint:gosec // G304: the test's own output.
	if err != nil {
		t.Fatal(err)
	}
	env, err := signed.ParseEnvelope(b)
	if err != nil {
		t.Fatal(err)
	}
	return env
}

// TestSignAnchorSet signs an anchor set carrying the current epoch and
// one opening a new epoch at the signing time, each verifying against the
// root; an encrypted root key needs COSIGN_PASSWORD.
func TestSignAnchorSet(t *testing.T) {
	dir := t.TempDir()
	key := signingtest.NewKey(t)
	keyFile := write(t, dir, "root.pem", key.PKCS8PEM(t))
	fp := "sha256:" + strings.Repeat("ab", 32)
	carry := write(t, dir, "carry.json", []byte(`{"storeEpoch":"2027-01-01T00:00:00Z","onlineKeys":[`+onlineKeyJSON(t)+`],"serverCaFingerprint":"`+fp+`","pluginTrustPolicy":{"keys":[]}}`))
	out := filepath.Join(dir, "carry.signed.json")
	r := run(t, nil, "sign", carry, "--root-key-file", keyFile, "--output-file", out)
	if r.code != command.ExitOK || !strings.Contains(r.stdout, "anchor set version 2027-03-01T12:00:00Z with 1 online keys, carrying storeEpoch 2027-01-01T00:00:00Z") {
		t.Fatalf("sign = %d %q %q", r.code, r.stdout, r.stderr)
	}
	set, err := rootOf(t, key).OpenAnchorSet(readEnvelope(t, out))
	if err != nil || set.OpensEpoch() || !set.Version.Equal(now()) {
		t.Errorf("the signed set = %+v, %v", set, err)
	}

	open := write(t, dir, "open.json", []byte(`{"onlineKeys":[`+onlineKeyJSON(t)+`],"serverCaFingerprint":"`+fp+`"}`))
	enc := write(t, dir, "root.key", key.CosignPEM(t, "s3cret"))
	args := []string{"sign", open, "--root-key-file", enc, "--output-file", filepath.Join(dir, "open.signed.json")}
	if r := run(t, nil, args...); r.code != command.ExitNoResult || !strings.Contains(r.stderr, "COSIGN_PASSWORD") {
		t.Errorf("an encrypted key without its password = %d %q", r.code, r.stderr)
	}
	r = run(t, []string{"COSIGN_PASSWORD=s3cret"}, args...)
	if r.code != command.ExitOK || !strings.Contains(r.stdout, "opening a new storeEpoch") {
		t.Fatalf("sign = %d %q %q", r.code, r.stdout, r.stderr)
	}
	if set, err := rootOf(t, key).OpenAnchorSet(readEnvelope(t, filepath.Join(dir, "open.signed.json"))); err != nil || !set.OpensEpoch() {
		t.Errorf("the set opening an epoch = %+v, %v", set, err)
	}
}

// TestSignRootLink signs a link to the next root that the chain accepts,
// filling previousKeyId with the signing key.
func TestSignRootLink(t *testing.T) {
	dir := t.TempDir()
	key := signingtest.NewKey(t)
	keyFile := write(t, dir, "root.pem", key.PKCS8PEM(t))
	next, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&next.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	link := write(t, dir, "link.json", []byte(`{"rootKey":"`+base64.StdEncoding.EncodeToString(der)+`"}`))
	out := filepath.Join(dir, "link.signed.json")
	r := run(t, nil, "sign", link, "--root-key-file", keyFile, "--output-file", out)
	if r.code != command.ExitOK || !strings.Contains(r.stdout, "root link version 2027-03-01T12:00:00Z to root sha256:") {
		t.Fatalf("sign = %d %q %q", r.code, r.stdout, r.stderr)
	}
	chain, l, err := rootOf(t, key).Extend(readEnvelope(t, out))
	if err != nil || len(chain.Roots) != 2 || l.PreviousKeyID != key.ID(t) {
		t.Errorf("Extend = %+v, %v", chain, err)
	}
}

// TestSignRefuses: neither kind of object, unknown or duplicate members,
// an invalid set, one whose Plugin trust policy no Node can use, a link
// following another root or naming the signing key, and missing flags.
func TestSignRefuses(t *testing.T) {
	dir := t.TempDir()
	key := signingtest.NewKey(t)
	keyFile := write(t, dir, "root.pem", key.PKCS8PEM(t))
	block, _ := pem.Decode(key.PublicKeyPEM(t))
	self := base64.StdEncoding.EncodeToString(block.Bytes)
	out := filepath.Join(dir, "out.json")
	for name, tc := range map[string]struct{ in, want string }{
		"neither kind":                   {in: `{"version":"2027-01-01T00:00:00Z"}`, want: "not one of an anchor set"},
		"two kinds":                      {in: `{"onlineKeys":[],"retiredStoreEpoch":"2027-01-01T00:00:00Z"}`, want: "not one of an anchor set"},
		"a retirement after its version": {in: `{"version":"2027-01-01T00:00:00Z","retiredStoreEpoch":"2027-02-01T00:00:00Z","serverCaFingerprint":"sha256:` + strings.Repeat("0", 64) + `"}`, want: "retiredStoreEpoch is after version"},
		"a retirement without its CA":    {in: `{"retiredStoreEpoch":"2026-01-01T00:00:00Z","serverCaFingerprint":"x"}`, want: "serverCaFingerprint"},
		"an unknown member":              {in: `{"onlineKeys":[],"serverCaFingerprint":"x","color":1}`, want: `unknown field "color"`},
		"a duplicate member":             {in: `{"rootKey":"` + self + `","rootKey":"` + self + `"}`, want: "duplicate"},
		"no online key":                  {in: `{"onlineKeys":[],"serverCaFingerprint":"sha256:` + strings.Repeat("0", 64) + `"}`, want: "at least one online key"},
		"a link to another root":         {in: `{"rootKey":"` + self + `","previousKeyId":"sha256:` + strings.Repeat("1", 64) + `"}`, want: "is not the signing key"},
		"a link to the same root":        {in: `{"rootKey":"` + self + `"}`, want: "the signing key itself"},
		"a Plugin trust policy naming a key file": {
			in:   `{"onlineKeys":[` + onlineKeyJSON(t) + `],"serverCaFingerprint":"sha256:` + strings.Repeat("0", 64) + `","pluginTrustPolicy":{"keys":["plugins.pem"]}}`,
			want: "pluginTrustPolicy.keys[0]: signing: invalid public key",
		},
	} {
		in := write(t, dir, strings.ReplaceAll(name, " ", "-")+".json", []byte(tc.in))
		if r := run(t, nil, "sign", in, "--root-key-file", keyFile, "--output-file", out); r.code != command.ExitNoResult || !strings.Contains(r.stderr, tc.want) {
			t.Errorf("%s: sign = %d %q, want 2 naming %q", name, r.code, r.stderr, tc.want)
		}
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Error("a refused object was written")
	}
	if r := run(t, nil, "sign", keyFile, "--output-file", out); r.code != command.ExitNoResult || !strings.Contains(r.stderr, "--root-key-file and --output-file are required") {
		t.Errorf("without --root-key-file = %d %q", r.code, r.stderr)
	}
}

// TestSignRetirementRecord: a retirement record takes the signing time as
// its version and verifies against the root.
func TestSignRetirementRecord(t *testing.T) {
	dir := t.TempDir()
	key := signingtest.NewKey(t)
	keyFile := write(t, dir, "root.pem", key.PKCS8PEM(t))
	ca := "sha256:" + strings.Repeat("ab", 32)
	in := write(t, dir, "retire.json", []byte(`{"retiredStoreEpoch":"2026-06-01T00:00:00Z","serverCaFingerprint":"`+ca+`"}`))
	out := filepath.Join(dir, "retire.signed.json")
	r := run(t, nil, "sign", in, "--root-key-file", keyFile, "--output-file", out)
	if r.code != command.ExitOK || !strings.Contains(r.stdout, "retirement record version 2027-03-01T12:00:00Z retiring storeEpoch 2026-06-01T00:00:00Z of server CA "+ca) {
		t.Fatalf("sign = %d %q %q", r.code, r.stdout, r.stderr)
	}
	rec, err := rootOf(t, key).OpenRetirementRecord(readEnvelope(t, out))
	if err != nil || rec.ServerCAFingerprint != ca || !rec.Version.Equal(time.Date(2027, 3, 1, 12, 0, 0, 0, time.UTC)) {
		t.Errorf("OpenRetirementRecord = %+v, %v", rec, err)
	}
}
