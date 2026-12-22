// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package revocation

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/revocation"
	"github.com/ravindu-rev/ruralz/internal/signed"
)

func TestCreate(t *testing.T) {
	skew := revocation.ClockSkew
	tests := []struct {
		name string
		body string
		want revocation.Item
		// expires is when the entry ends, from t0; zero for never.
		expires time.Duration
		audit   string
	}{
		{
			"a token", `{"type":"jwt","issuer":"https://idp.example","jti":"t-1","exp":"2027-01-04T11:00:00Z","subject":"u-1"}`,
			revocation.Item{Type: revocation.TypeJWT, Issuer: issuer, JTI: "t-1", Subject: "u-1", Exp: t0().Add(time.Hour)}, time.Hour + skew,
			`jwt "t-1" of issuer "https://idp.example"`,
		},
		{
			"a token that lives longer than a list keeps it", `{"type":"jwt","issuer":"https://idp.example","jti":"t-1","exp":"2027-02-01T00:00:00Z"}`,
			revocation.Item{Type: revocation.TypeJWT, Issuer: issuer, JTI: "t-1", Exp: t0().Add(24 * time.Hour)}, 24*time.Hour + skew,
			`jwt "t-1" of issuer "https://idp.example"`,
		},
		{
			"a subject's tokens until now", `{"type":"subject","issuer":"https://idp.example","subject":"u-1"}`,
			revocation.Item{Type: revocation.TypeSubject, Issuer: issuer, Subject: "u-1", CutOff: t0()}, 24*time.Hour + skew,
			`tokens of subject "u-1" of issuer "https://idp.example" issued before 2027-01-04T10:00:00Z`,
		},
		{
			"a subject's tokens until a time", `{"type":"subject","issuer":"https://idp.example","subject":"u-1","cutOff":"2027-01-04T08:00:00Z"}`,
			revocation.Item{Type: revocation.TypeSubject, Issuer: issuer, Subject: "u-1", CutOff: t0().Add(-2 * time.Hour)}, 22*time.Hour + skew,
			`tokens of subject "u-1" of issuer "https://idp.example" issued before 2027-01-04T08:00:00Z`,
		},
		{
			"an IdP key", `{"type":"key","issuer":"https://idp.example","kid":"2026-a"}`,
			kid("2026-a"), 0, `key "2026-a" of issuer "https://idp.example"`,
		},
		{
			"an API key", `{"type":"api-key","hash":"SHA256:` + strings.ToUpper(strings.TrimPrefix(hashOf("k"), "sha256:")) + `"}`,
			apiKey("k"), 0, "API key " + hashOf("k"),
		},
		{
			"a user", `{"type":"basic","username":"alice"}`,
			user("alice"), 0, `user "alice"`,
		},
		{
			"a certificate", `{"type":"certificate","issuer":"cn=Partner CA, O=Partner","serial":"00:0A:FF","notAfter":"2027-06-01T00:00:00Z"}`,
			revocation.Item{Type: revocation.TypeCertificate, Issuer: "CN=Partner CA,O=Partner", Serial: "aff", NotAfter: time.Date(2027, 6, 1, 0, 0, 0, 0, time.UTC)},
			time.Date(2027, 6, 1, 0, 1, 0, 0, time.UTC).Sub(t0()), `certificate aff of issuer "CN=Partner CA,O=Partner"`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newControl(t)
			c.work()
			e, created, err := c.Create(t.Context(), operator(), prod, json.RawMessage(tt.body), "ticket 42")
			if err != nil || !created {
				t.Fatalf("Create = %v, %v", created, err)
			}
			want := Entry{
				ID: fmt.Sprintf("%s.%d", prod, base()+1), Cluster: prod, Sequence: base() + 1, Item: tt.want, Reason: "ticket 42",
				CreatedAt: t0(), CreatedBy: operator().Actor,
			}
			if tt.expires != 0 {
				want.ExpiresAt = t0().Add(tt.expires)
			}
			if e != want {
				t.Errorf("Create = %+v\nwant %+v", e, want)
			}
			if got, err := c.Get(e.ID); err != nil || got != want {
				t.Errorf("Get = %+v, %v", got, err)
			}
			if got, want := c.audits("credential.revoked"), []string{"user sec: revocation entry " + e.ID + " added: " + tt.audit + "; reason: ticket 42"}; !slices.Equal(got, want) {
				t.Errorf("audit = %q, want %q", got, want)
			}
			// The entry's signature covers the item as the leader read it.
			entries, _, _ := c.Since(prod, base())
			var signedEntry signed.RevocationEntry
			if len(entries) != 1 {
				t.Fatalf("Since = %d entries, want 1", len(entries))
			}
			if err := signed.Open(entries[0], public(c.active), &signedEntry); err != nil {
				t.Fatal(err)
			}
			if i, ok := revocation.ReadItem(signedEntry.Item); !ok || i != tt.want {
				t.Errorf("the signed item is %+v, %v", i, ok)
			}
			if strings.Contains(string(entries[0].Payload), "ticket") {
				t.Error("the reason reaches the Nodes")
			}
			// The same request again changes nothing.
			before := c.store.Proposals
			again, created, err := c.Create(t.Context(), operator(), prod, json.RawMessage(tt.body), "ticket 43")
			if err != nil || created || again != want || c.store.Proposals != before {
				t.Errorf("Create again = %+v, %v, %v", again, created, err)
			}
		})
	}
}

func TestCreateRefuses(t *testing.T) {
	const jwtBody = `{"type":"jwt","issuer":"https://idp.example","jti":"t-1","exp":"2027-01-04T11:00:00Z"}`
	tests := []struct {
		name    string
		cluster string
		body    string
		reason  string
		want    string
	}{
		{"an unknown Cluster", "nowhere", jwtBody, "x", "not found"},
		{"no reason", prod, jwtBody, "", "RZ-CP-025"},
		{"a blank reason", prod, jwtBody, " \t", "RZ-CP-025"},
		{"a long reason", prod, jwtBody, strings.Repeat("x", MaxReason+1), "RZ-CP-025"},
		{"a reason that is no text", prod, jwtBody, "\xff", "RZ-CP-025"},
		{"no item", prod, ``, "x", "RZ-CP-025"},
		{"no object", prod, `[]`, "x", "RZ-CP-025"},
		{"an unknown type", prod, `{"type":"passkey"}`, "x", "RZ-CP-025"},
		{"an unknown member", prod, `{"type":"basic","username":"a","realm":"b"}`, "x", "RZ-CP-025"},
		{"a repeated member", prod, `{"type":"basic","username":"a","username":"b"}`, "x", "RZ-CP-025"},
		{"a missing member", prod, `{"type":"jwt","issuer":"https://idp.example","jti":"t-1"}`, "x", "RZ-CP-025"},
		{"an expired token", prod, `{"type":"jwt","issuer":"i","jti":"t","exp":"2027-01-04T09:59:00Z"}`, "x", "RZ-CP-025"},
		{"a cut-off so old that its tokens expired", prod, `{"type":"subject","issuer":"i","subject":"s","cutOff":"2027-01-03T09:59:00Z"}`, "x", "RZ-CP-025"},
		{"a cut-off ahead", prod, `{"type":"subject","issuer":"i","subject":"s","cutOff":"2027-01-04T10:01:01Z"}`, "x", "RZ-CP-025"},
		{"an expired certificate", prod, `{"type":"certificate","issuer":"CN=a","serial":"1","notAfter":"2026-12-31T00:00:00Z"}`, "x", "RZ-CP-025"},
		{"an API key instead of its digest", prod, `{"type":"api-key","hash":"rk_live_abc"}`, "x", "RZ-CP-025"},
		{"a collected run", prod, `{"type":"collected","through":9}`, "x", "RZ-CP-025"},
		{"a removal", prod, `{"type":"removed","sequence":9}`, "x", "RZ-CP-025"},
	}
	c := newControl(t)
	c.work()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e, created, err := c.Create(t.Context(), operator(), tt.cluster, json.RawMessage(tt.body), tt.reason)
			if code(err) != tt.want || created || e != (Entry{}) {
				t.Errorf("Create = %+v, %v, %v, want %s", e, created, err, tt.want)
			}
		})
	}
	if got := c.audits("credential.revoked"); len(got) != 0 || c.shape(prod) != "-1-0 collected" {
		t.Errorf("a refused request left %q and %s", got, c.shape(prod))
	}
	// A minute of skew lets an entry through for a token that has just
	// expired, and for a cut-off from a clock that runs ahead.
	for _, body := range []string{
		`{"type":"jwt","issuer":"i","jti":"t","exp":"2027-01-04T09:59:01Z"}`,
		`{"type":"subject","issuer":"i","subject":"s","cutOff":"2027-01-04T10:01:00Z"}`,
	} {
		if _, created, err := c.Create(t.Context(), operator(), prod, json.RawMessage(body), "x"); err != nil || !created {
			t.Errorf("Create(%s) = %v, %v", body, created, err)
		}
	}
}

func TestCreateWithoutAKey(t *testing.T) {
	c := newControl(t)
	c.work()
	c.seal(errSealed())
	if _, _, err := c.Create(t.Context(), operator(), prod, itemJSON(t, user("alice")), "x"); code(err) != "RZ-CP-014" {
		t.Errorf("Create without a key = %v, want RZ-CP-014", err)
	}
	c.seal(nil)
	c.store.SetLeading(false)
	if _, _, err := c.Create(t.Context(), operator(), prod, itemJSON(t, user("alice")), "x"); code(err) != "RZ-CP-004" {
		t.Errorf("Create on a follower = %v, want RZ-CP-004", err)
	}
}

func TestCreateBeforeTheLeaderBeganTheFeed(t *testing.T) {
	c := newControl(t)
	if err := c.sync(t.Context()); err != nil {
		t.Fatal(err)
	}
	c.revoke(prod, user("alice"))
	if got, want := c.shape(prod), "-1-0 collected, 1 basic"; got != want {
		t.Errorf("feed = %s, want %s", got, want)
	}
	n := c.newNode(prod)
	n.pull()
	if !n.refuses(user("alice")) {
		t.Error("the Node accepts the user")
	}
}

// TestCreateNamesOneCertificate: a certificate has one entry, whichever
// order the operator's tool printed its issuer in.
func TestCreateNamesOneCertificate(t *testing.T) {
	c := newControl(t)
	c.work()
	var first Entry
	for i, issuer := range []string{"CN=Partner CA,O=Partner", "O = Partner, CN = Partner CA"} {
		body := json.RawMessage(`{"type":"certificate","issuer":"` + issuer + `","serial":"0a","notAfter":"2027-06-01T00:00:00Z"}`)
		e, created, err := c.Create(t.Context(), operator(), prod, body, "x")
		if err != nil || created != (i == 0) {
			t.Fatalf("Create for %q = %v, %v", issuer, created, err)
		}
		if i == 0 {
			first = e
		} else if e != first {
			t.Errorf("Create for %q = %+v, want the first entry %+v", issuer, e, first)
		}
	}
}

func TestLongerEntryReplaces(t *testing.T) {
	c := newControl(t)
	c.work()
	n := c.newNode(prod)
	n.pull()
	first := c.revoke(prod, jwt("a", time.Hour))
	c.revoke(prod, user("alice"))
	n.pull()
	longer := c.revoke(prod, jwt("a", 3*time.Hour))
	if got, want := c.shape(prod), "-1-0 collected, 1 collected, 2 basic, 3 jwt"; got != want {
		t.Errorf("feed = %s, want %s", got, want)
	}
	if _, err := c.Get(first.ID); code(err) != "not found" {
		t.Errorf("Get of the replaced entry = %v, want not found", err)
	}
	// A shorter one is answered with the entry that holds.
	e, created, err := c.Create(t.Context(), operator(), prod, itemJSON(t, jwt("a", 2*time.Hour)), "x")
	if err != nil || created || e.ID != longer.ID {
		t.Errorf("Create of a shorter entry = %s, %v, %v, want %s", e.ID, created, err, longer.ID)
	}
	n.pull()
	late := c.newNode(prod)
	late.pull()
	c.pass(2 * time.Hour)
	for name, n := range map[string]*node{"a Node that held the first entry": n, "a later Node": late} {
		if !n.refuses(jwt("a", 0)) || !n.refuses(user("alice")) {
			t.Errorf("%s accepts the token after its first entry expired", name)
		}
	}
	if got := len(c.audits("credential.revoked")); got != 3 {
		t.Errorf("%d audit entries, want one for each new entry", got)
	}
}

func TestCutOffReplacesTokens(t *testing.T) {
	c := newControl(t)
	c.work()
	token := func(jti, issuer, subject string) revocation.Item {
		return revocation.Item{Type: revocation.TypeJWT, Issuer: issuer, JTI: jti, Subject: subject, Exp: t0().Add(10 * time.Hour)}
	}
	c.revoke(prod, token("a", issuer, "u-1"))
	c.revoke(prod, token("b", issuer, "u-1"))
	c.revoke(prod, token("c", issuer, "u-2"))
	c.revoke(prod, token("d", issuer, ""))
	c.revoke(prod, token("e", "https://other.example", "u-1"))
	c.revoke(prod, token("f", issuer, "u-1"))
	n := c.newNode(prod)
	n.pull()
	// Tokens issued by a clock a minute ahead may be younger than this
	// cut-off, so their entries stay.
	c.clk.Advance(time.Minute)
	c.revoke(prod, revocation.Item{Type: revocation.TypeSubject, Issuer: issuer, Subject: "u-1", CutOff: c.clk.Now()})
	if got, want := c.shape(prod), "-1-0 collected, 1 jwt, 2 jwt, 3 jwt, 4 jwt, 5 jwt, 6 jwt, 7 subject"; got != want {
		t.Errorf("feed = %s, want %s", got, want)
	}
	c.clk.Advance(time.Second)
	c.revoke(prod, revocation.Item{Type: revocation.TypeSubject, Issuer: issuer, Subject: "u-1", CutOff: c.clk.Now()})
	if got, want := c.shape(prod), "-1-0 collected, 1-2 collected, 3 jwt, 4 jwt, 5 jwt, 6-7 collected, 8 subject"; got != want {
		t.Errorf("feed = %s, want %s", got, want)
	}
	n.pull()
	late := c.newNode(prod)
	late.pull()
	old := t0().Add(-time.Hour)
	for name, n := range map[string]*node{"a Node that held the entries": n, "a later Node": late} {
		for _, tt := range []struct {
			jti, issuer, subject string
			want                 bool
		}{
			{"a", issuer, "u-1", true},
			{"z", issuer, "u-1", true},
			{"c", issuer, "u-2", true},
			{"y", issuer, "u-2", false},
			{"d", issuer, "u-3", true},
			{"e", "https://other.example", "u-1", true},
			{"x", "https://other.example", "u-1", false},
		} {
			if got := n.RevokedJWT(tt.issuer, "", tt.jti, tt.subject, old); got != tt.want {
				t.Errorf("%s refuses token %s of %s at %s = %v, want %v", name, tt.jti, tt.subject, tt.issuer, got, tt.want)
			}
		}
	}
}

func TestCap(t *testing.T) {
	c := newControl(t)
	c.limit, c.reserved = 10, 3
	c.work()
	create := func(i revocation.Item) error {
		t.Helper()
		_, _, err := c.Create(t.Context(), operator(), prod, itemJSON(t, i), "leaked")
		return err
	}
	for i := range 7 {
		if err := create(jwt(fmt.Sprint("t", i), time.Duration(i+1)*time.Hour)); err != nil {
			t.Fatalf("entry %d: %v", i, err)
		}
	}
	// The last three are kept for IdP keys.
	err := create(user("alice"))
	if code(err) != CodeCap || !strings.Contains(err.Error(), "Cluster prod-eu takes 10 entries, 3 of them only for revoked IdP keys") {
		t.Errorf("an entry at the cap = %v, want %s", err, CodeCap)
	}
	if got, want := c.audits("credential.revoked")[7:], []string{`user sec: revocation entry of Cluster prod-eu refused at the entry cap: user "alice"; reason: leaked (failure)`}; !slices.Equal(got, want) {
		t.Errorf("audit = %q, want %q", got, want)
	}
	// One that replaces another, and a cut-off that outdates others, take no
	// room.
	if err := create(jwt("t0", 20*time.Hour)); err != nil {
		t.Errorf("a longer entry of the same token at the cap = %v", err)
	}
	for i := range 3 {
		if err := create(kid(fmt.Sprint("k", i))); err != nil {
			t.Errorf("key %d = %v, want room", i, err)
		}
	}
	if code(create(kid("k3"))) != CodeCap || code(create(user("alice"))) != CodeCap {
		t.Error("the full feed took another entry")
	}
	// An expired entry makes room at once, before it is collected.
	c.clk.Advance(2*time.Hour + revocation.ClockSkew)
	if err := create(user("alice")); err != nil {
		t.Errorf("an entry after another one expired = %v", err)
	}
	if code(create(user("bob"))) != CodeCap {
		t.Error("the full feed took another entry")
	}
	c.work()
	if st := c.stateOf(prod); st.Entries != 10 || st.ByType[revocation.TypeKey] != 3 || c.entries.Load() != 10 {
		t.Errorf("state = %+v, gauge %d", st, c.entries.Load())
	}
}

func TestCutOffRelievesAFullFeed(t *testing.T) {
	c := newControl(t)
	c.limit, c.reserved = 8, 0
	c.work()
	for i := range 8 {
		c.revoke(prod, revocation.Item{Type: revocation.TypeJWT, Issuer: issuer, JTI: fmt.Sprint("t", i), Subject: "u-1", Exp: t0().Add(10 * time.Hour)})
	}
	c.clk.Advance(2 * time.Minute)
	_, _, err := c.Create(t.Context(), operator(), prod, itemJSON(t, revocation.Item{Type: revocation.TypeSubject, Issuer: issuer, Subject: "u-2", CutOff: c.clk.Now()}), "x")
	if code(err) != CodeCap {
		t.Errorf("a cut-off that outdates nothing = %v, want %s", err, CodeCap)
	}
	c.revoke(prod, revocation.Item{Type: revocation.TypeSubject, Issuer: issuer, Subject: "u-1", CutOff: c.clk.Now()})
	if got, want := c.shape(prod), "-1-0 collected, 1-8 collected, 9 subject"; got != want {
		t.Errorf("feed = %s, want %s", got, want)
	}
	c.revoke(prod, user("alice"))
}

func TestKeyEntriesBeyondTheReserveCountAgainstTheCap(t *testing.T) {
	c := newControl(t)
	c.limit, c.reserved = 6, 2
	c.work()
	for i := range 4 {
		c.revoke(prod, kid(fmt.Sprint("k", i)))
	}
	c.revoke(prod, user("u0"))
	c.revoke(prod, user("u1"))
	for _, i := range []revocation.Item{user("u2"), kid("k9")} {
		if _, _, err := c.Create(t.Context(), operator(), prod, itemJSON(t, i), "x"); code(err) != CodeCap {
			t.Errorf("Create(%s) = %v, want %s", nameOf(i), err, CodeCap)
		}
	}
}

func TestRemove(t *testing.T) {
	c := newControl(t)
	c.work()
	key, other := c.revoke(prod, kid("leaked")), c.revoke(prod, user("alice"))
	n, detached := c.newNode(prod), c.newNode(prod)
	n.pull()
	detached.pull()
	for _, tt := range []struct{ name, id, want string }{
		{"an entry that expires or is collected", other.ID, "RZ-CP-025"},
		{"a housekeeping item", fmt.Sprintf("%s.%d", prod, 1), "not found"},
		{"a sequence without an entry", fmt.Sprintf("%s.%d", prod, base()+9), "not found"},
		{"an unknown Cluster", "nowhere.1", "not found"},
		{"no ID", "x", "not found"},
	} {
		if err := c.Remove(t.Context(), operator(), tt.id); code(err) != tt.want {
			t.Errorf("Remove of %s = %v, want %s", tt.name, err, tt.want)
		}
	}
	if err := c.Remove(t.Context(), operator(), key.ID); err != nil {
		t.Fatal(err)
	}
	if got, want := c.shape(prod), "-1-0 collected, 1 collected, 2 basic, 3 removed"; got != want {
		t.Errorf("feed = %s, want %s", got, want)
	}
	if _, err := c.Get(key.ID); code(err) != "not found" {
		t.Errorf("Get of a removed entry = %v", err)
	}
	if err := c.Remove(t.Context(), operator(), key.ID); code(err) != "not found" {
		t.Errorf("Remove again = %v", err)
	}
	if got, want := c.audits("credential.revoked")[2:], []string{`user sec: revocation entry ` + key.ID + ` removed: key "leaked" of issuer "https://idp.example"`}; !slices.Equal(got, want) {
		t.Errorf("audit = %q, want %q", got, want)
	}
	n.pull()
	late := c.newNode(prod)
	late.pull()
	for name, n := range map[string]*node{"a Node that held the entry": n, "a later Node": late} {
		if n.refuses(kid("leaked")) || !n.refuses(user("alice")) {
			t.Errorf("%s: key refused = %v, user refused = %v", name, n.refuses(kid("leaked")), n.refuses(user("alice")))
		}
	}
	// The key may be revoked again.
	c.revoke(prod, kid("leaked"))
	n.pull()
	if !n.refuses(kid("leaked")) {
		t.Error("the key revoked again is accepted")
	}
	// A Node that was away while the removed item itself was collected still
	// learns of the removal: it gets the whole feed.
	if err := c.Remove(t.Context(), operator(), fmt.Sprintf("%s.%d", prod, base()+4)); err != nil {
		t.Fatal(err)
	}
	c.pass(25 * time.Hour)
	if got, want := c.shape(prod), "-1-1 collected, 2 basic, 3-5 collected"; got != want {
		t.Errorf("feed = %s, want %s", got, want)
	}
	if entries, _, _ := c.Since(prod, detached.Sequence()); len(entries) != 3 {
		t.Errorf("a Node behind a collected removal gets %d entries, want the whole feed", len(entries))
	}
	detached.pull()
	if detached.refuses(kid("leaked")) || !detached.refuses(user("alice")) {
		t.Error("a Node behind a collected removal still refuses the key")
	}
	if entries, _, _ := c.Since(prod, base()+5); len(entries) != 0 {
		t.Errorf("a Node that saw the removal gets %d entries", len(entries))
	}
}

func TestConcurrentCreates(t *testing.T) {
	c := newControl(t)
	c.work()
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Go(func() {
			if _, _, err := c.Create(t.Context(), operator(), prod, itemJSON(t, user(fmt.Sprint("u", i%10))), "x"); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if st := c.stateOf(prod); st.Entries != 10 || st.Sequence != base()+10 {
		t.Errorf("state = %+v, want ten entries at ten sequences", st)
	}
}

func TestWriteIsComputedAgain(t *testing.T) {
	c := newControl(t)
	c.work()
	racing := &racingStore{Store: c.store}
	racing.before = func() { c.revoke(prod, user(fmt.Sprint("other", racing.races))) }
	s := c.replica(racing)
	racing.left = writeAttempts - 1
	e, created, err := s.Create(t.Context(), operator(), prod, itemJSON(t, user("alice")), "x")
	if err != nil || !created || e.Sequence != base()+writeAttempts {
		t.Errorf("Create overtaken %d times = %+v, %v, %v", writeAttempts-1, e, created, err)
	}
	racing.left = writeAttempts
	if _, _, err := s.Create(t.Context(), operator(), prod, itemJSON(t, user("bob")), "x"); err == nil || !strings.Contains(err.Error(), "rejected") {
		t.Errorf("Create overtaken %d times = %v, want the rejection", writeAttempts, err)
	}
	c.compareTo(s)
}

// compareTo fails the test unless another replica's copy holds the same
// entries.
func (c *control) compareTo(s *Service) {
	c.t.Helper()
	for _, x := range []*Service{c.Service, s} {
		if err := x.sync(context.Background()); err != nil {
			c.t.Fatal(err)
		}
	}
	a, b := (*c.feeds.Load())[prod], (*s.feeds.Load())[prod]
	if len(a.recs) != len(b.recs) || a.head.Sequence != b.head.Sequence {
		c.t.Errorf("the replicas hold %d and %d entries", len(a.recs), len(b.recs))
	}
}

// racingStore lets another write in before some proposals.
type racingStore struct {
	Store
	left, races int
	before      func()
}

// Propose proposes after another write, while some are left.
func (r *racingStore) Propose(ctx context.Context, p controlstore.Proposal) (controlstore.Result, error) {
	if r.left > 0 {
		r.left--
		r.races++
		r.before()
	}
	return r.Store.Propose(ctx, p)
}

func TestWriteWaitsNoLongerThanItsContext(t *testing.T) {
	c := newControl(t)
	c.work()
	c.writing <- struct{}{} // another write is under way
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := c.Create(ctx, operator(), prod, itemJSON(t, user("alice")), "x"); err == nil || !strings.Contains(err.Error(), "canceled") {
		t.Errorf("Create = %v, want the context's end", err)
	}
	<-c.writing
	c.revoke(prod, user("alice"))
}

// stateOf returns the state of a Cluster's feed.
func (s *Service) stateOf(cluster string) State {
	st, err := s.States(Query{Covers: everyCluster, Cluster: cluster})
	if err != nil || len(st) != 1 {
		return State{}
	}
	return st[0]
}
