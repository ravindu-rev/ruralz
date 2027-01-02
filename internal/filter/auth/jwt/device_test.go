// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package jwt

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/auth"
	"github.com/ravindu-rev/ruralz/internal/filter/auth/jwt/jwks"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockidp"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// device returns the sign-in of a device at t0 with a user name and a password.
func device(user, password string) *filtertest.Exchange {
	x := exchange()
	x.ReceivedV.Connect = &filter.Connect{UserName: user, Password: password}
	return x
}

// TestDeviceSignsIn covers docs/architecture/08-security-and-identity.md "Credentials of a device"
// for auth.jwt: the password of the CONNECT is the token, alone, with the rules and codes for one in
// a field, and the user name is not read.
func TestDeviceSignsIn(t *testing.T) {
	fx := newFixture(t, options{})
	expires := t0.Add(10 * time.Minute)
	good := mint(t, fx.keys.es, nil, map[string]any{"exp": expires.Unix()})
	for name, x := range map[string]*filtertest.Exchange{
		"a token":                    device("", good),
		"a token beside a user name": device("device-1", good),
	} {
		t.Run(name, func(t *testing.T) {
			id := wantAllow(t, fx.f.Handle(t.Context(), phase.OnRequestHeaders, x), x)
			if id.Method != filter.MethodJWT || id.Principal != "jwt:"+issA+"#user-1" {
				t.Errorf("identity = %+v, want that of the token", id)
			}
			if g := x.ReceivedV.Connect.Grant; g.Proof == nil || !g.Until.Equal(expires.Add(ClockSkew)) {
				t.Errorf("Grant = %+v, want a proof until %v", g, expires.Add(ClockSkew))
			}
			if len(x.Hdr) != 0 {
				t.Errorf("the token is in the header section: %v", x.Hdr)
			}
		})
	}
	fx.revoker.jtis["gone"] = true
	for _, tt := range []struct {
		name string
		x    *filtertest.Exchange
		code string
	}{
		{"nothing", device("", ""), auth.CodeMissing},
		{"a user name alone", device(good, ""), auth.CodeMissing},
		{"a token with its scheme", device("", "Bearer "+good), auth.CodeInvalid},
		{"a password that is no UTF-8", device("", "\xff"+good), auth.CodeInvalid},
		{"a token over 16 KiB", device("", mint(t, fx.keys.es, nil, map[string]any{"pad": strings.Repeat("a", MaxTokenBytes)})), auth.CodeInvalid},
		{"a token of another issuer", device("", mint(t, fx.keys.es, nil, map[string]any{"iss": issB})), auth.CodeClaims},
		{"an expired token", device("", mint(t, fx.keys.es, nil, map[string]any{"exp": t0.Add(-time.Hour).Unix()})), auth.CodeClaims},
		{"a revoked token", device("", mint(t, fx.keys.es, nil, map[string]any{"jti": "gone"})), auth.CodeRevoked},
	} {
		t.Run(tt.name, func(t *testing.T) {
			wantDeny(t, fx.f.Handle(t.Context(), phase.OnRequestHeaders, tt.x), tt.x, tt.code)
			if g := tt.x.ReceivedV.Connect.Grant; g.Proof != nil {
				t.Errorf("a refused device has the Grant %+v", g)
			}
		})
	}
}

// TestKeeps covers docs/architecture/07-multi-protocol.md "Life of a connection" for auth.jwt: what
// a later look says of a device whose token the Filter took, by the Filter of each snapshot,
// without a look at the signature.
func TestKeeps(t *testing.T) {
	bound := consumer("acme", v1alpha1.Credentials{JWT: []v1alpha1.JWTBinding{{Issuer: issA, Subject: "user-1"}}})
	fx := newFixture(t, options{consumers: []*v1alpha1.Consumer{bound}})
	expires := t0.Add(10 * time.Minute)
	signIn := func(t *testing.T, fx *fixture, k *mockidp.Key, claims map[string]any) *filter.Grant {
		t.Helper()
		x := device("", mint(t, k, nil, claims))
		wantAllow(t, fx.f.Handle(t.Context(), phase.OnRequestHeaders, x), x)
		return &x.ReceivedV.Connect.Grant
	}
	g := signIn(t, fx, fx.keys.ed, map[string]any{"jti": "j1", "exp": expires.Unix()})
	check := func(what string, f *Filter, g *filter.Grant, now time.Time, want filter.Standing) {
		t.Helper()
		if got := f.Keeps(g, now); got != want {
			t.Errorf("Keeps with %s = %v, want %v", what, got, want)
		}
	}
	verified := countEdDSA(fx)
	check("nothing changed", fx.f, g, t0, filter.Kept)
	check("the tolerance for clocks", fx.f, g, expires.Add(ClockSkew-time.Second), filter.Kept)
	check("the token expired", fx.f, g, expires.Add(ClockSkew), filter.Expired)
	if fx.revoker.kid != fx.keys.ed.ID || fx.revoker.iss != issA || fx.revoker.sub != "user-1" || fx.revoker.jti != "j1" || !fx.revoker.iat.Equal(t0) {
		t.Errorf("the revocation list was asked about %q %q %q %q %v", fx.revoker.iss, fx.revoker.kid, fx.revoker.sub, fx.revoker.jti, fx.revoker.iat)
	}

	narrowed := newFixture(t, options{consumers: []*v1alpha1.Consumer{bound}, audiences: []string{"admin-api"}})
	widened := newFixture(t, options{consumers: []*v1alpha1.Consumer{bound}, audiences: []string{"more", audA}})
	check("an issuer that does not accept the audience any more", narrowed.f, g, t0, filter.Withdrawn)
	check("an issuer that accepts more audiences", widened.f, g, t0, filter.Kept)
	other := newFixture(t, options{consumers: []*v1alpha1.Consumer{consumer("globex", bound.Spec.Credentials)}})
	none := newFixture(t, options{})
	two := newFixture(t, options{consumers: []*v1alpha1.Consumer{bound, consumer("globex", bound.Spec.Credentials)}})
	check("the subject at another Consumer", other.f, g, t0, filter.Rebound)
	check("no Consumer any more", none.f, g, t0, filter.Rebound)
	check("two Consumers", two.f, g, t0, filter.Withdrawn)
	unbound := signIn(t, none, none.keys.ed, nil)
	check("no Consumer as before", none.f, unbound, t0, filter.Kept)
	check("a Consumer for the first time", fx.f, unbound, t0, filter.Rebound)
	check("the proof of another Policy type", fx.f, &filter.Grant{Proof: 1}, t0, filter.Withdrawn)

	fx.revoker.jtis["j1"] = true
	check("the token revoked", fx.f, g, t0, filter.Revoked)
	check("the token revoked and expired", fx.f, g, expires.Add(ClockSkew), filter.Revoked)
	if n := verified.n; n != 0 {
		t.Errorf("Keeps verified %d signatures, want none", n)
	}
}

// TestKeepsAsHandleDecides checks that a later look says of a token what the sign-in would by then:
// for each rule that Handle has on one, the Filter of a later snapshot judges the same token both
// ways, and keeps the device, or finds another Consumer, exactly where it would sign it in.
func TestKeepsAsHandleDecides(t *testing.T) {
	keys := keysFor(t)
	another := otherKey(t, keys.rs)
	named := func(kid, alg string) mockidp.JWK {
		j := keys.rs.JWK()
		j.Kid, j.Alg = kid, alg
		return j
	}
	acme := consumer("acme", v1alpha1.Credentials{JWT: []v1alpha1.JWTBinding{{Issuer: issA, Subject: "user-1"}}})
	same := consumer("globex", acme.Spec.Credentials)
	noKID := map[string]any{"kid": nil}
	for _, tt := range []struct {
		name           string
		header, claims map[string]any
		later          options
		now            time.Time
		revoked        bool
		want           filter.Standing
	}{
		{name: "nothing changed", want: filter.Kept},
		{name: "another issuer in the place of its own", later: options{issuer: issB}, want: filter.Withdrawn},
		{name: "an audience less, which the token names", later: options{audiences: []string{"admin-api"}}, want: filter.Withdrawn},
		{name: "an audience less, which it names beside another", claims: map[string]any{"aud": []string{audA, "admin-api"}}, later: options{audiences: []string{"admin-api"}}, want: filter.Kept},
		{name: "its key gone", later: options{keys: keySet(t, keys.ed)}, want: filter.Withdrawn},
		{name: "another key under its name", later: options{keys: keySet(t, another)}, want: filter.Withdrawn},
		{name: "another key under its name before it", later: options{keys: keySet(t, another, keys.rs)}, want: filter.Withdrawn},
		{name: "another key under its name after it", later: options{keys: keySet(t, keys.rs, another)}, want: filter.Kept},
		{name: "its key under another name", later: options{keys: keySet(t, named("renamed", "RS256"))}, want: filter.Withdrawn},
		{name: "its key under another name, which it does not say", header: noKID, later: options{keys: keySet(t, another, named("renamed", "RS256"))}, want: filter.Kept},
		{name: "its key without a name, which it does not say", header: noKID, later: options{keys: keySet(t, named("", "RS256"))}, want: filter.Kept},
		{name: "its key for another algorithm", later: options{keys: keySet(t, named(keys.rs.ID, "PS256"))}, want: filter.Withdrawn},
		{name: "its key for any algorithm", later: options{keys: keySet(t, named(keys.rs.ID, ""))}, want: filter.Kept},
		{name: "within the tolerance after its end", now: t0.Add(time.Hour + ClockSkew - time.Second), want: filter.Kept},
		{name: "after its end", now: t0.Add(time.Hour + ClockSkew), want: filter.Expired},
		{name: "after its end, for an audience less", later: options{audiences: []string{"admin-api"}}, now: t0.Add(time.Hour + ClockSkew), want: filter.Withdrawn},
		{name: "a clock set back before its begin", claims: map[string]any{"nbf": t0.Unix()}, now: t0.Add(-ClockSkew - time.Second), want: filter.Withdrawn},
		{name: "a clock set back to where its end is too far", now: t0.Add(-MaxExpiry), want: filter.Withdrawn},
		{name: "revoked", revoked: true, want: filter.Revoked},
		{name: "another Consumer", later: options{consumers: []*v1alpha1.Consumer{same}}, want: filter.Rebound},
		{name: "two Consumers", later: options{consumers: []*v1alpha1.Consumer{acme, same}}, want: filter.Withdrawn},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fx := newFixture(t, options{consumers: []*v1alpha1.Consumer{acme}})
			tok := mint(t, keys.rs, tt.header, tt.claims)
			x := device("", tok)
			wantAllow(t, fx.f.Handle(t.Context(), phase.OnRequestHeaders, x), x)

			if tt.later.consumers == nil {
				tt.later.consumers = []*v1alpha1.Consumer{acme}
			}
			if tt.now.IsZero() {
				tt.now = t0
			}
			if tt.later.keys != nil && tt.now != t0 {
				t.Fatal("the key sets of this test have expired by then")
			}
			later := newFixture(t, tt.later)
			later.revoker.jtis[""] = tt.revoked
			again := device("", tok)
			again.Start = tt.now
			if later.src.Keys().Expired(tt.now) {
				later.src.keys.Store(keySetAt(t, tt.now, keys.rs))
			}
			taken := later.f.Handle(t.Context(), phase.OnRequestHeaders, again).Outcome == filter.Continue
			got := later.f.Keeps(&x.ReceivedV.Connect.Grant, tt.now)
			if got != tt.want {
				t.Errorf("Keeps() = %v, want %v", got, tt.want)
			}
			if kept := got == filter.Kept || got == filter.Rebound; kept != taken {
				t.Errorf("Keeps() = %v, and a sign-in with the same token is taken: %v", got, taken)
			}
		})
	}
}

// TestKeepsAsksAboutTheKeyOfToday checks that the revocation list is asked about the name that the
// issuer has for the key by then, which is another one for a token that names none.
func TestKeepsAsksAboutTheKeyOfToday(t *testing.T) {
	fx := newFixture(t, options{})
	x := device("", mint(t, fx.keys.ed, map[string]any{"kid": nil}, nil))
	wantAllow(t, fx.f.Handle(t.Context(), phase.OnRequestHeaders, x), x)
	renamed := fx.keys.ed.JWK()
	renamed.Kid = "renamed"
	fx.src.keys.Store(keySet(t, renamed))
	if got := fx.f.Keeps(&x.ReceivedV.Connect.Grant, t0); got != filter.Kept || fx.revoker.kid != "renamed" {
		t.Errorf("Keeps() = %v, asked about the key %q, want %v and %q", got, fx.revoker.kid, filter.Kept, "renamed")
	}
}

// TestKeepsWhileTheKeyIsServed checks that a token does not outlive the key that signed it: the
// connection ends once the issuer serves the key no more, as Handle would refuse the token then, and
// stands while the Node has no key set of the issuer, which says nothing of the token.
func TestKeepsWhileTheKeyIsServed(t *testing.T) {
	fx := newFixture(t, options{})
	x := device("", mint(t, fx.keys.ed, nil, map[string]any{"exp": t0.Add(3 * time.Hour).Unix()}))
	wantAllow(t, fx.f.Handle(t.Context(), phase.OnRequestHeaders, x), x)
	g := &x.ReceivedV.Connect.Grant
	another := otherKey(t, fx.keys.ed)
	added, err := mockidp.GenerateKey(mockidp.EdDSA)
	if err != nil {
		t.Fatal(err)
	}
	renamed := fx.keys.ed.JWK()
	renamed.Kid = "renamed"
	for _, tt := range []struct {
		name string
		keys *jwks.Keys
		now  time.Time
		want filter.Standing
	}{
		{"the same keys, fetched again", keySet(t, fx.keys.rs, fx.keys.ps, fx.keys.es, fx.keys.ed), t0, filter.Kept},
		{"a new key beside it", keySet(t, added, fx.keys.ed), t0, filter.Kept},
		{"the key alone", keySet(t, fx.keys.ed), t0, filter.Kept},
		{"no keys", nil, t0, filter.Kept},
		{"keys that expired", keySet(t, fx.keys.rs), t0.Add(2 * time.Hour), filter.Kept},
		{"the key gone", keySet(t, fx.keys.rs, fx.keys.es), t0, filter.Withdrawn},
		{"another key under its name", keySet(t, another), t0, filter.Withdrawn},
		{"the key under another name", keySet(t, renamed), t0, filter.Withdrawn},
		{"the key again", keySet(t, fx.keys.ed), t0, filter.Kept},
	} {
		fx.src.keys.Store(tt.keys)
		g := *g
		g.Until = tt.now.Add(time.Hour)
		if got := fx.f.Keeps(&g, tt.now); got != tt.want {
			t.Errorf("Keeps with %s = %v, want %v", tt.name, got, tt.want)
		}
	}
}

// TestKeepsAllocatesNothing checks that a look at an open connection, which every packet of its
// device costs, allocates nothing.
func TestKeepsAllocatesNothing(t *testing.T) {
	fx := newFixture(t, options{consumers: []*v1alpha1.Consumer{
		consumer("acme", v1alpha1.Credentials{JWT: []v1alpha1.JWTBinding{{Issuer: issA, Claims: map[string]string{"sub": "user-1"}}}}),
	}})
	x := device("", mint(t, fx.keys.ed, nil, nil))
	wantAllow(t, fx.f.Handle(t.Context(), phase.OnRequestHeaders, x), x)
	if a := testing.AllocsPerRun(100, func() { fx.f.Keeps(&x.ReceivedV.Connect.Grant, t0) }); a != 0 {
		t.Errorf("Keeps() allocates %v times", a)
	}
}

// TestRequestAllocations checks that no HTTP request pays for the sign-in of devices: Handle
// allocates for one what it did without. The pool of the codec drops what it holds now and then with
// the race detector, so the least of several runs counts.
func TestRequestAllocations(t *testing.T) {
	fx := newFixture(t, options{})
	value := "Bearer " + mint(t, fx.keys.ed, nil, nil)
	for name, tt := range map[string]struct {
		x    func() *filtertest.Exchange
		want float64
	}{
		"a token":        {func() *filtertest.Exchange { return exchange(value) }, 37},
		"nothing":        {func() *filtertest.Exchange { return exchange() }, 6},
		"another scheme": {func() *filtertest.Exchange { return exchange("Basic x") }, 8},
	} {
		least := math.Inf(1)
		for range 20 {
			least = min(least, testing.AllocsPerRun(1, func() { fx.f.Handle(t.Context(), phase.OnRequestHeaders, tt.x()) }))
		}
		if least != tt.want {
			t.Errorf("a request with %s allocates %v times, want %v", name, least, tt.want)
		}
	}
}
