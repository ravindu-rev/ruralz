// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package apikey

import (
	"math"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/auth"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
	"github.com/ravindu-rev/ruralz/internal/identity"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/secret"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// device returns the sign-in of a device with a user name and a password.
func device(user, password string) *filtertest.Exchange {
	x := exchange(nil)
	x.ReceivedV.Connect = &filter.Connect{UserName: user, Password: password}
	return x
}

// TestDeviceSignsIn covers docs/architecture/08-security-and-identity.md "Credentials of a device"
// for auth.api-key: the password of the CONNECT is the key, whatever header config names, and the
// user name is not read.
func TestDeviceSignsIn(t *testing.T) {
	cfg := &v1alpha1.AuthAPIKeyConfig{Header: ptr("x-partner-key")}
	f := build(t, buildEnv(cfg, nil, consumer("acme", "gold", literal("main", keyAcme))))
	f.revoker = &revoker{digests: map[[32]byte]bool{identity.DigestString(keyOld): true}}
	for name, x := range map[string]*filtertest.Exchange{
		"the key":                     device("", keyAcme),
		"the key beside a user name":  device("anything", keyAcme),
		"the key beside another name": device("globex", keyAcme),
	} {
		t.Run(name, func(t *testing.T) {
			id := wantAllow(t, f.Handle(t.Context(), phase.OnRequestHeaders, x), x, "acme")
			if id.Method != filter.MethodAPIKey || id.Principal != "acme" {
				t.Errorf("identity = %+v, want that of the key in a header", id)
			}
			if g := x.ReceivedV.Connect.Grant; g.Proof == nil || !g.Until.IsZero() {
				t.Errorf("Grant = %+v, want a proof that never expires", g)
			}
			if len(x.Hdr) != 0 {
				t.Errorf("the key is in the header section: %v", x.Hdr)
			}
		})
	}
	for name, tt := range map[string]struct {
		x    *filtertest.Exchange
		code string
	}{
		"nothing":                     {device("", ""), auth.CodeMissing},
		"a user name alone":           {device(keyAcme, ""), auth.CodeMissing},
		"a key that nobody holds":     {device("", keyGlobex), auth.CodeInvalid},
		"a password that is no UTF-8": {device("", "\xff\xfe"+keyAcme), auth.CodeInvalid},
		"base64url of the key":        {device("", "YWNtZS0wMTIz"), auth.CodeInvalid},
	} {
		t.Run(name, func(t *testing.T) {
			wantDeny(t, f.Handle(t.Context(), phase.OnRequestHeaders, tt.x), tt.x, tt.code, `APIKey header="x-partner-key"`)
			if g := tt.x.ReceivedV.Connect.Grant; g.Proof != nil {
				t.Errorf("a refused device has the Grant %+v", g)
			}
		})
	}
	f = build(t, buildEnv(cfg, nil, consumer("acme", "gold", literal("main", keyOld))))
	f.revoker = &revoker{digests: map[[32]byte]bool{identity.DigestString(keyOld): true}}
	x := device("", keyOld)
	wantDeny(t, f.Handle(t.Context(), phase.OnRequestHeaders, x), x, auth.CodeRevoked, `APIKey header="x-partner-key"`)
}

// TestKeeps covers docs/architecture/07-multi-protocol.md "Life of a connection" for auth.api-key:
// what a later look says of a device whose key the Filter took, by the Filter of each snapshot.
func TestKeeps(t *testing.T) {
	st := newStore(map[secret.Ref]string{refPrevious: keyOld})
	acme := consumer("acme", "gold", literal("main", keyAcme), held(refPrevious))
	first := build(t, buildEnv(nil, st, acme))
	revoked := &revoker{digests: map[[32]byte]bool{}}
	first.revoker = revoked
	grant := func(key string) *filter.Grant {
		t.Helper()
		x := device("", key)
		wantAllow(t, first.Handle(t.Context(), phase.OnRequestHeaders, x), x, "acme")
		return &x.ReceivedV.Connect.Grant
	}
	main, old := grant(keyAcme), grant(keyOld)
	now := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	check := func(what string, f *Filter, g *filter.Grant, want filter.Standing) {
		t.Helper()
		if got := f.Keeps(g, now); got != want {
			t.Errorf("Keeps with %s = %v, want %v", what, got, want)
		}
	}
	check("nothing changed", first, main, filter.Kept)
	check("nothing changed", first, old, filter.Kept)
	check("another tier", build(t, buildEnv(nil, st, consumer("acme", "silver", literal("main", keyAcme)))), main, filter.Kept)
	check("the key at another Consumer", build(t, buildEnv(nil, st, consumer("globex", "", literal("main", keyAcme)))), main, filter.Rebound)
	check("the key at two Consumers", build(t, buildEnv(nil, st, acme, consumer("globex", "", literal("main", keyAcme)))), main, filter.Withdrawn)
	check("the key at no Consumer", build(t, buildEnv(nil, st, consumer("acme", "gold", literal("main", keyNew)))), main, filter.Withdrawn)
	check("no Consumer", build(t, buildEnv(nil, st)), main, filter.Withdrawn)
	check("the proof of another Policy type", first, &filter.Grant{Proof: 1}, filter.Withdrawn)

	st.rotate(refPrevious, keyNew)
	check("another key in its secret", first, old, filter.Withdrawn)
	check("a rotation of another key", first, main, filter.Kept)

	revoked.digests[identity.DigestString(keyAcme)] = true
	check("its key revoked", first, main, filter.Revoked)

	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	delete(revoked.digests, identity.DigestString(keyAcme))
	check("the Filter closed", first, main, filter.Kept)
}

// TestKeepsAllocatesNothing checks that a look at an open connection, which every packet of its
// device costs, allocates nothing.
func TestKeepsAllocatesNothing(t *testing.T) {
	f := build(t, buildEnv(nil, nil, consumer("acme", "gold", literal("main", keyAcme))))
	x := device("", keyAcme)
	wantAllow(t, f.Handle(t.Context(), phase.OnRequestHeaders, x), x, "acme")
	if a := testing.AllocsPerRun(100, func() { f.Keeps(&x.ReceivedV.Connect.Grant, x.Start) }); a != 0 {
		t.Errorf("Keeps() allocates %v times", a)
	}
}

// TestRequestAllocations checks that no HTTP request pays for the sign-in of devices: Handle
// allocates for one what it did without.
func TestRequestAllocations(t *testing.T) {
	f := build(t, buildEnv(nil, nil, consumer("acme", "gold", literal("main", keyAcme))))
	for name, tt := range map[string]struct {
		key  string
		want float64
	}{"a key": {keyAcme, 5}, "no key": {"", 8}, "a key that nobody holds": {keyOld, 8}} {
		least := math.Inf(1)
		for range 20 {
			least = min(least, testing.AllocsPerRun(1, func() { f.Handle(t.Context(), phase.OnRequestHeaders, withKey(tt.key)) }))
		}
		if least != tt.want {
			t.Errorf("a request with %s allocates %v times, want %v", name, least, tt.want)
		}
	}
}
