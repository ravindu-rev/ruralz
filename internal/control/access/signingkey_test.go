// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package access

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/gitsig"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// sshKey returns a new SSH public key in the authorized_keys form.
func sshKey(t *testing.T) string {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	var blob []byte
	for _, s := range [][]byte{[]byte("ssh-ed25519"), pub} {
		blob = binary.BigEndian.AppendUint32(blob, uint32(len(s))) //nolint:gosec // G115: a key's length.
		blob = append(blob, s...)
	}
	return "ssh-ed25519 " + base64.StdEncoding.EncodeToString(blob) + " laptop"
}

// auditTargets returns the targets of the audit entries of action.
func (r *rig) auditTargets(t *testing.T, action string) []string {
	t.Helper()
	var out []string
	if err := r.store.View(func(v controlstore.View) {
		for _, e := range v.AuditEntries() {
			var d struct{ Action, Target string }
			if err := json.Unmarshal(e.Data, &d); err != nil {
				t.Fatal(err)
			}
			if d.Action == action {
				out = append(out, d.Target)
			}
		}
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestSigningKeys registers a key for a user, which the listing shows and
// the audit log names, refuses the same key for anyone, an invalid key, an
// absent user and more keys than one user holds, and deletes it by its
// user and ID.
func TestSigningKeys(t *testing.T) {
	r := newRig(t)
	for _, name := range []string{"alice", "bob"} {
		if _, err := r.newUser(t, name, []Grant{{Role: RoleViewer, Scope: Global()}}); err != nil {
			t.Fatal(err)
		}
	}
	line := sshKey(t)
	want, err := gitsig.ParseKey(line)
	if err != nil {
		t.Fatal(err)
	}
	k, err := r.d.CreateSigningKey(t.Context(), "alice", line, admin())
	if err != nil {
		t.Fatal(err)
	}
	if k.User != "alice" || k.Kind != gitsig.KindSSH || k.Fingerprint != want.Fingerprint || k.PublicKey != want.Public || len(k.ID) != 32 || !k.Created.Equal(r.clk.Now()) {
		t.Errorf("CreateSigningKey = %+v", k)
	}
	if v, err := r.d.List(); err != nil || len(v.SigningKeys) != 1 || v.SigningKeys[0] != k {
		t.Errorf("List = %+v, %v", v.SigningKeys, err)
	}
	for name, tt := range map[string]struct {
		user, key string
		want      error
		code      string
	}{
		"the same key again":      {"alice", line, ErrExists, ""},
		"another user's key":      {"bob", line, ErrExists, ""},
		"an absent user":          {"carol", sshKey(t), ErrNotFound, ""},
		"text that is no key":     {"bob", "ssh-ed25519 AAAA", nil, CodeInvalid},
		"a private key by header": {"bob", "-----BEGIN OPENSSH PRIVATE KEY-----", nil, CodeInvalid},
	} {
		_, err := r.d.CreateSigningKey(t.Context(), tt.user, tt.key, admin())
		if err == nil || (tt.want != nil && !errors.Is(err, tt.want)) || codeOf(err) != tt.code {
			t.Errorf("%s: CreateSigningKey = %v, want %v %s", name, err, tt.want, tt.code)
		}
	}
	for i := 1; i < MaxSigningKeys; i++ {
		if _, err := r.d.CreateSigningKey(t.Context(), "alice", sshKey(t), admin()); err != nil {
			t.Fatalf("key %d: %v", i+1, err)
		}
	}
	if _, err := r.d.CreateSigningKey(t.Context(), "alice", sshKey(t), admin()); codeOf(err) != CodeInvalid {
		t.Errorf("a key over the bound = %v, want RZ-CP-025", err)
	}
	if err := r.d.DeleteSigningKey(t.Context(), "bob", k.ID, admin()); !errors.Is(err, ErrNotFound) {
		t.Errorf("deleting alice's key as bob's = %v, want ErrNotFound", err)
	}
	if err := r.d.DeleteSigningKey(t.Context(), "alice", k.ID, admin()); err != nil {
		t.Fatal(err)
	}
	if err := r.d.DeleteSigningKey(t.Context(), "alice", k.ID, admin()); !errors.Is(err, ErrNotFound) {
		t.Errorf("a second delete = %v, want ErrNotFound", err)
	}
	if _, err := r.d.CreateSigningKey(t.Context(), "bob", line, admin()); err != nil {
		t.Errorf("a deleted key for another user: %v", err)
	}
	targets := strings.Join(r.auditTargets(t, audit.ActionUserChanged), "\n")
	for _, want := range []string{
		"signing key " + k.ID + " of user alice created: " + k.Fingerprint,
		"signing key " + k.ID + " of user alice deleted: " + k.Fingerprint,
		"signing key " + k.ID + " of user bob created: " + k.Fingerprint,
	} {
		if !strings.Contains(targets, want) {
			t.Errorf("the audit log lacks %q in:\n%s", want, targets)
		}
	}
}
