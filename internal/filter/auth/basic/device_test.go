// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package basic

import (
	"math"
	"net/http"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/auth"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
	"github.com/ravindu-rev/ruralz/internal/phase"
)

// device returns the sign-in of a device at 192.0.2.1 with a user name and a password.
func device(user, password string) *filtertest.Exchange {
	x := exchange("192.0.2.1")
	x.ReceivedV.Connect = &filter.Connect{UserName: user, Password: password}
	return x
}

// TestDeviceSignsIn covers docs/architecture/08-security-and-identity.md "Credentials of a device"
// for auth.basic: the user name and the password of the CONNECT are the pair, as they are, and go
// through the same throttle as those of a request.
func TestDeviceSignsIn(t *testing.T) {
	fx := newFixture(t, consumer("acme", credential("acme-batch", "pa:ss", 0), credential("bytes", "\xff\x00", 0)),
		consumer("globex", credential("globex-batch", "s3cret", 0)))
	for _, tt := range []struct{ name, user, password string }{
		{"a pair", "acme-batch", "pa:ss"},
		{"the pair again", "acme-batch", "pa:ss"},
		{"a password that is no UTF-8", "bytes", "\xff\x00"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			x := device(tt.user, tt.password)
			id := wantAllow(t, fx.handle(x), x, "acme")
			if id.Method != filter.MethodBasic || id.Principal != "acme" {
				t.Errorf("identity = %+v, want that of the pair in a field", id)
			}
			if g := x.ReceivedV.Connect.Grant; g.Proof == nil || !g.Until.IsZero() {
				t.Errorf("Grant = %+v, want a proof that never expires", g)
			}
			if len(x.Hdr) != 0 {
				t.Errorf("the pair is in the header section: %v", x.Hdr)
			}
		})
	}
	hashes := fx.hashes.count()
	for _, tt := range []struct{ name, user, password, code string }{
		{"nothing", "", "", auth.CodeMissing},
		{"a user name without a password", "acme-batch", "", auth.CodeMissing},
		{"a password without a user name", "", "pa:ss", auth.CodeMissing},
		{"a pair in the password", "", "acme-batch:pa:ss", auth.CodeMissing},
		{"a user name with a colon", "acme-batch:pa", "ss", auth.CodeInvalid},
		{"a colon at the end of the user name", "acme-batch:", "pa:ss", auth.CodeInvalid},
	} {
		t.Run(tt.name, func(t *testing.T) {
			x := device(tt.user, tt.password)
			wantDeny(t, fx.handle(x), x, tt.code, http.StatusUnauthorized)
			if g := x.ReceivedV.Connect.Grant; g.Proof != nil {
				t.Errorf("a refused device has the Grant %+v", g)
			}
		})
	}
	if n := fx.hashes.count(); n != hashes {
		t.Errorf("%d hashes for credentials that are no pair, want none", n-hashes)
	}
	for _, tt := range []struct{ name, user, password string }{
		{"a wrong password", "acme-batch", "pass"},
		{"the password of another user", "acme-batch", "s3cret"},
		{"a user name that nobody declares", "nobody", "pa:ss"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			x := device(tt.user, tt.password)
			wantInvalid(t, fx.handle(x), x)
		})
	}
	if n := fx.hashes.count(); n != hashes+3 {
		t.Errorf("%d hashes for three wrong pairs, want one each", n-hashes)
	}
	fx.revoker.usernames["globex-batch"] = true
	x := device("globex-batch", "s3cret")
	wantDeny(t, fx.handle(x), x, auth.CodeRevoked, http.StatusUnauthorized)
}

// TestDevicePairIsNoOther checks that a user name with a colon never stands for the pair that it
// makes together with the password, neither before nor after that pair was verified.
func TestDevicePairIsNoOther(t *testing.T) {
	fx := newFixture(t, consumer("acme", credential("a", "b:c", 0)))
	for range 2 {
		x := device("a:b", "c")
		wantInvalid(t, fx.handle(x), x)
		x = device("a", "b:c")
		wantAllow(t, fx.handle(x), x, "acme")
	}
}

// TestDeviceIsThrottled checks that failures of devices count against their address, as those of
// requests do (docs/architecture/08-security-and-identity.md "Pre-authentication throttling").
func TestDeviceIsThrottled(t *testing.T) {
	fx := newFixture(t, consumer("acme", credential("acme-batch", "s3cret", 0)))
	for range SourceFailures {
		x := device("acme-batch", "wrong")
		wantInvalid(t, fx.handle(x), x)
	}
	x := device("acme-batch", "s3cret")
	wantThrottled(t, fx.handle(x), x, "6")
}

// TestKeeps covers docs/architecture/07-multi-protocol.md "Life of a connection" for auth.basic:
// what a later look says of a device whose pair the Filter took, by the Filter of each snapshot,
// without a hash.
func TestKeeps(t *testing.T) {
	fx := newFixture(t, consumer("acme", credential("acme-batch", "s3cret", 0)))
	x := device("acme-batch", "s3cret")
	wantAllow(t, fx.handle(x), x, "acme")
	g := &x.ReceivedV.Connect.Grant
	hashes := fx.hashes.count()
	check := func(what string, f *Filter, want filter.Standing) {
		t.Helper()
		if got := f.Keeps(g, t0); got != want {
			t.Errorf("Keeps with %s = %v, want %v", what, got, want)
		}
	}
	check("nothing changed", fx.f, filter.Kept)
	check("another user beside it", fx.build(t, fx.f, consumer("acme", credential("acme-batch", "s3cret", 0), credential("other", "x", 0))), filter.Kept)
	check("another password", fx.build(t, fx.f, consumer("acme", credential("acme-batch", "other", 0))), filter.Withdrawn)
	check("other iterations", fx.build(t, fx.f, consumer("acme", credential("acme-batch", "s3cret", 700_000))), filter.Withdrawn)
	check("the user at another Consumer", fx.build(t, fx.f, consumer("globex", credential("acme-batch", "s3cret", 0))), filter.Rebound)
	check("the user at two Consumers", fx.build(t, fx.f, consumer("acme", credential("acme-batch", "s3cret", 0)),
		consumer("globex", credential("acme-batch", "s3cret", 0))), filter.Withdrawn)
	check("no such user", fx.build(t, fx.f, consumer("acme", credential("other", "s3cret", 0))), filter.Withdrawn)
	if got := fx.f.Keeps(&filter.Grant{Proof: 1}, t0); got != filter.Withdrawn {
		t.Errorf("Keeps with the proof of another Policy type = %v, want %v", got, filter.Withdrawn)
	}
	fx.revoker.usernames["acme-batch"] = true
	check("the user revoked", fx.f, filter.Revoked)
	if n := fx.hashes.count(); n != hashes {
		t.Errorf("Keeps took %d hashes, want none", n-hashes)
	}
}

// TestKeepsAllocatesNothing checks that a look at an open connection, which every packet of its
// device costs, allocates nothing.
func TestKeepsAllocatesNothing(t *testing.T) {
	fx := newFixture(t, consumer("acme", credential("acme-batch", "s3cret", 0)))
	x := device("acme-batch", "s3cret")
	wantAllow(t, fx.handle(x), x, "acme")
	if a := testing.AllocsPerRun(100, func() { fx.f.Keeps(&x.ReceivedV.Connect.Grant, t0) }); a != 0 {
		t.Errorf("Keeps() allocates %v times", a)
	}
}

// TestRequestAllocations checks that no HTTP request pays for the sign-in of devices: Handle
// allocates for one what it did without. The pools of the throttle drop what they hold now and then
// with the race detector, so the least of several runs counts.
func TestRequestAllocations(t *testing.T) {
	fx := newFixture(t, consumer("acme", credential("acme-batch", "s3cret", 0)))
	value := basicValue("acme-batch", "s3cret")
	for name, tt := range map[string]struct {
		x    func() *filtertest.Exchange
		want float64
	}{
		"a pair":         {func() *filtertest.Exchange { return exchange("192.0.2.1", value) }, 8},
		"nothing":        {func() *filtertest.Exchange { return exchange("192.0.2.1") }, 6},
		"another scheme": {func() *filtertest.Exchange { return exchange("192.0.2.1", "Bearer x") }, 8},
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
