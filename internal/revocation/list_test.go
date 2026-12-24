// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package revocation

import (
	"crypto/sha256"
	"crypto/x509/pkix"
	"encoding/asn1"
	"fmt"
	"math/big"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
)

// entriesOf returns the entries of items.
func entriesOf(items ...Item) []entry {
	out := make([]entry, len(items))
	for i, it := range items {
		out[i] = entryOf(it)
	}
	return out
}

// TestListLookups covers what each entry type refuses and what it leaves
// alone, whether the entry came in bulk or alone.
func TestListLookups(t *testing.T) {
	ca, other := newCA(t, "Example CA"), newCA(t, "Other CA")
	cert, err := CertificateItem(ca.cert.RawSubject, big.NewInt(0x1a2b), t0().Add(24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	const iss = "https://idp.example"
	apiKey := sha256.Sum256([]byte("secret key"))
	items := []Item{
		{Type: TypeJWT, Issuer: iss, JTI: "id-1", Exp: t0().Add(time.Hour)},
		{Type: TypeSubject, Issuer: iss, Subject: "alice", CutOff: t0()},
		{Type: TypeKey, Issuer: iss, KID: "k1"},
		{Type: TypeAPIKey, Hash: fmt.Sprintf("sha256:%x", apiKey)},
		{Type: TypeBasic, Username: "bob"},
		cert,
	}
	bulk := newList(clocktest.New(t0()))
	bulk.replace(entriesOf(items...))
	single := newList(clocktest.New(t0()))
	for _, i := range items {
		if !single.add(entriesOf(i)) {
			t.Fatal("no room for a few entries")
		}
	}
	jwt := func(iss, kid, jti, sub string, iat time.Time) func(*List) bool {
		return func(l *List) bool { return l.RevokedJWT(iss, kid, jti, sub, iat) }
	}
	now := t0()
	for _, tt := range []struct {
		name string
		ask  func(*List) bool
		want bool
	}{
		{"the token", jwt(iss, "k2", "id-1", "carol", now), true},
		{"another token", jwt(iss, "k2", "id-2", "carol", now), false},
		{"the jti of another issuer", jwt("https://other.example", "k2", "id-1", "carol", now), false},
		{"a token without a jti", jwt(iss, "k2", "", "carol", now), false},
		{"a token from before the cut-off", jwt(iss, "k2", "id-2", "alice", now.Add(-time.Second)), true},
		{"a token from the cut-off on", jwt(iss, "k2", "id-2", "alice", now), false},
		{"a token without an iat", jwt(iss, "k2", "id-2", "alice", time.Time{}), true},
		{"a subject without a cut-off and no iat", jwt(iss, "k2", "id-2", "carol", time.Time{}), false},
		{"the subject of another issuer", jwt("https://other.example", "k2", "id-2", "alice", time.Time{}), false},
		{"a token of the revoked key", jwt(iss, "k1", "id-2", "carol", now), true},
		{"a key of that kid at another issuer", jwt("https://other.example", "k1", "id-2", "carol", now), false},
		{"a token of a key without a kid", jwt(iss, "", "id-2", "carol", now), false},
		{"the key", func(l *List) bool { return l.RevokedKey(iss, "k1") }, true},
		{"another key", func(l *List) bool { return l.RevokedKey(iss, "k2") }, false},
		{"the API key", func(l *List) bool { return l.RevokedAPIKey(apiKey) }, true},
		{"another API key", func(l *List) bool { return l.RevokedAPIKey(sha256.Sum256([]byte("other"))) }, false},
		{"the user", func(l *List) bool { return l.RevokedBasic("bob") }, true},
		{"another user", func(l *List) bool { return l.RevokedBasic("alice") }, false},
		{"the certificate", func(l *List) bool { return l.RevokedCert(ca.cert.RawSubject, big.NewInt(0x1a2b)) }, true},
		{"its serial at another issuer", func(l *List) bool { return l.RevokedCert(other.cert.RawSubject, big.NewInt(0x1a2b)) }, false},
		{"another serial", func(l *List) bool { return l.RevokedCert(ca.cert.RawSubject, big.NewInt(0x1a2c)) }, false},
		{"an issuer that is no name", func(l *List) bool { return l.RevokedCert([]byte("x"), big.NewInt(0x1a2b)) }, false},
		{"no serial", func(l *List) bool { return l.RevokedCert(ca.cert.RawSubject, nil) }, false},
		{"a negative serial", func(l *List) bool { return l.RevokedCert(ca.cert.RawSubject, big.NewInt(-0x1a2b)) }, false},
		{"a serial over 20 octets", func(l *List) bool { return l.RevokedCert(ca.cert.RawSubject, new(big.Int).Lsh(big.NewInt(1), 160)) }, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.ask(bulk); got != tt.want {
				t.Errorf("in bulk = %v, want %v", got, tt.want)
			}
			if got := tt.ask(single); got != tt.want {
				t.Errorf("one by one = %v, want %v", got, tt.want)
			}
			if tt.ask(newList(clocktest.New(t0()))) {
				t.Error("an empty list refuses it")
			}
		})
	}
	if bulk.Len() != len(items) || single.Len() != len(items) {
		t.Errorf("Len = %d and %d, want %d", bulk.Len(), single.Len(), len(items))
	}
}

// TestListCertificateNames: an entry refuses its certificate however the
// operator's tool ordered and quoted the issuer's name, and all of the
// spellings name one credential.
func TestListCertificateNames(t *testing.T) {
	encode := func(name pkix.Name) []byte {
		der, err := asn1.Marshal(name.ToRDNSequence())
		if err != nil {
			t.Fatal(err)
		}
		return der
	}
	// Encoded with the country first.
	issuer := encode(pkix.Name{Country: []string{"NZ"}, Organization: []string{"Acme, Inc."}, CommonName: "Partner CA"})
	other := encode(pkix.Name{Country: []string{"NZ"}, Organization: []string{"Acme"}, CommonName: "Partner CA"})
	want, err := CertificateItem(issuer, big.NewInt(9), t0().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	for name, printed := range map[string]string{
		"RFC 4514":                  `CN=Partner CA,O=Acme\\, Inc.,C=NZ`,
		"the default of openssl":    `C = NZ, O = \"Acme, Inc.\", CN = Partner CA`,
		"RFC 2253 of openssl":       `CN=Partner CA,O=Acme\\, Inc.,C=NZ`,
		"hex values of openssl":     `2.5.4.3=#130A506172746E6572204341,2.5.4.10=#130A41636D652C20496E632E,2.5.4.6=#13024E5A`,
		"lower case, first to last": `c=NZ,o=Acme\\2C Inc.,cn=Partner CA`,
	} {
		t.Run(name, func(t *testing.T) {
			i, err := ParseItem([]byte(`{"type":"certificate","issuer":"` + printed + `","serial":"09","notAfter":"` + t0().Add(time.Hour).Format(time.RFC3339) + `"}`))
			if err != nil {
				t.Fatal(err)
			}
			if i.Credential() != want.Credential() {
				t.Errorf("Credential = %q, want %q", i.Credential(), want.Credential())
			}
			l := newList(clocktest.New(t0()))
			l.replace(entriesOf(i))
			if !l.RevokedCert(issuer, big.NewInt(9)) {
				t.Error("the certificate is accepted")
			}
			if l.RevokedCert(other, big.NewInt(9)) {
				t.Error("a certificate of another issuer is refused")
			}
		})
	}
}

// TestListExpiry covers entries that end by themselves, against the
// Node's clock and without an update: the last moment they refuse, and the
// first they do not.
func TestListExpiry(t *testing.T) {
	ca := newCA(t, "Example CA")
	cert, err := CertificateItem(ca.cert.RawSubject, big.NewInt(9), t0().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name string
		item Item
		ask  func(*List) bool
		ends time.Time
	}{
		{
			"a token with its exp and the clock skew",
			Item{Type: TypeJWT, Issuer: "iss", JTI: "j", Exp: t0().Add(time.Hour)},
			func(l *List) bool { return l.RevokedJWT("iss", "k", "j", "s", t0()) },
			t0().Add(time.Hour + ClockSkew),
		},
		{
			"a cut-off after the maximum lifetime and the clock skew",
			Item{Type: TypeSubject, Issuer: "iss", Subject: "s", CutOff: t0().Add(time.Minute)},
			func(l *List) bool { return l.RevokedJWT("iss", "k", "j", "s", t0()) },
			t0().Add(time.Minute + MaxTokenLifetime + ClockSkew),
		},
		{
			"a certificate with its notAfter and the clock skew", cert,
			func(l *List) bool { return l.RevokedCert(ca.cert.RawSubject, big.NewInt(9)) },
			t0().Add(time.Hour + ClockSkew),
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			clk := clocktest.New(t0())
			l := newList(clk)
			l.replace(entriesOf(tt.item))
			clk.Set(tt.ends.Add(-1))
			if !tt.ask(l) {
				t.Error("it ended early")
			}
			clk.Set(tt.ends)
			if tt.ask(l) {
				t.Error("it refuses after its end")
			}
		})
	}
}

// TestListKeepsTheStricterOfTwo covers two entries for one credential: the
// one that refuses longer counts, in either order and however they came.
func TestListKeepsTheStricterOfTwo(t *testing.T) {
	early := Item{Type: TypeSubject, Issuer: "iss", Subject: "s", CutOff: t0()}
	late := Item{Type: TypeSubject, Issuer: "iss", Subject: "s", CutOff: t0().Add(time.Minute)}
	short := Item{Type: TypeJWT, Issuer: "iss", JTI: "j", Exp: t0().Add(time.Minute)}
	long := Item{Type: TypeJWT, Issuer: "iss", JTI: "j", Exp: t0().Add(time.Hour)}
	for name, order := range map[string][]Item{
		"stricter first": {late, early, long, short},
		"stricter last":  {early, late, short, long},
	} {
		clk := clocktest.New(t0().Add(30 * time.Minute))
		bulk, single := newList(clk), newList(clk)
		bulk.replace(entriesOf(order...))
		for _, i := range order {
			single.add(entriesOf(i))
		}
		for how, l := range map[string]*List{"bulk": bulk, "single": single} {
			if !l.RevokedJWT("iss", "k", "x", "s", t0().Add(30*time.Second)) {
				t.Errorf("%s, %s: the later cut-off does not count", name, how)
			}
			if !l.RevokedJWT("iss", "k", "j", "x", t0()) {
				t.Errorf("%s, %s: the later exp does not count", name, how)
			}
		}
	}
}

// TestListAdd covers entries beside the bulk: there is room for
// recentEntries of them, after which the list is built anew.
func TestListAdd(t *testing.T) {
	l := newList(clocktest.New(t0()))
	l.replace(entriesOf(Item{Type: TypeBasic, Username: "first"}))
	user := func(i int) Item { return Item{Type: TypeBasic, Username: "user-" + strconv.Itoa(i)} }
	for i := range recentEntries {
		if !l.add(entriesOf(user(i))) {
			t.Fatalf("no room for entry %d of %d", i, recentEntries)
		}
	}
	if l.add(entriesOf(user(recentEntries))) {
		t.Error("more entries beside the bulk than there is room for")
	}
	if !l.add(nil) {
		t.Error("no entries at all have no room")
	}
	if !l.RevokedBasic("first") || !l.RevokedBasic("user-0") || !l.RevokedBasic("user-1023") || l.RevokedBasic("user-1024") {
		t.Error("the list does not hold just the entries added")
	}
	if l.Len() != recentEntries+1 {
		t.Errorf("Len = %d, want %d", l.Len(), recentEntries+1)
	}
	l.replace(entriesOf(user(1)))
	if l.RevokedBasic("first") || l.RevokedBasic("user-0") || !l.RevokedBasic("user-1") {
		t.Error("replace left entries behind")
	}
}

// fullItem returns item i of a full list: every type a list holds, most
// of them tokens as in practice.
func fullItem(i int) Item {
	n := strconv.Itoa(i)
	switch {
	case i%10 == 1:
		return Item{Type: TypeAPIKey, Hash: fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(n)))}
	case i%10 == 2:
		return Item{Type: TypeSubject, Issuer: "https://idp.example", Subject: "user-" + n, CutOff: t0()}
	case i%100 == 3:
		return Item{Type: TypeKey, Issuer: "https://idp.example", KID: "kid-" + n}
	case i%100 == 4:
		return Item{Type: TypeBasic, Username: "user-" + n}
	case i%100 == 5:
		return Item{Type: TypeCertificate, Issuer: "CN=Example CA", Serial: strconv.FormatInt(int64(i)+1, 16), NotAfter: t0().Add(time.Hour)}
	default:
		return Item{Type: TypeJWT, Issuer: "https://idp.example", JTI: fmt.Sprintf("%08x-0000-4000-8000-%012x", i, i), Exp: t0().Add(time.Hour)}
	}
}

// heapUse returns how many bytes of heap do leaves in use.
func heapUse(do func()) int64 {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	do()
	runtime.GC()
	runtime.ReadMemStats(&after)
	return int64(after.HeapAlloc) - int64(before.HeapAlloc) //nolint:gosec // G115: no heap has 2^63 bytes.
}

// TestFullListBounds holds a list of MaxEntries to the documented bounds:
// the filter's size and how many credentials that are not listed it passes
// on to the exact set, no allocation for a lookup, and the memory it
// takes.
func TestFullListBounds(t *testing.T) {
	l := newList(clocktest.New(t0()))
	if got := heapUse(func() {
		entries := make([]entry, MaxEntries)
		for i := range entries {
			entries[i] = entryOf(fullItem(i))
		}
		l.replace(entries)
	}); got > 16<<20 {
		t.Errorf("a full list takes %d bytes, over 16 MiB", got)
	} else {
		t.Logf("a full list takes %d bytes", got)
	}
	if l.Len() != MaxEntries {
		t.Fatalf("Len = %d, want %d", l.Len(), MaxEntries)
	}
	base := l.cur.Load().base
	if n := len(base.filter.words) * 8; n != 256<<10 {
		t.Errorf("the filter takes %d bytes, want 256 KiB", n)
	}

	passed := 0
	const asked = 200_000
	for i := range asked {
		if base.filter.has(hashPair(l.seed, tagToken, "https://idp.example", "absent-"+strconv.Itoa(i))) {
			passed++
		}
	}
	// Fewer than 2 in 10,000 pass on average, so 40 here; the seed is
	// random, and 100 is far beyond chance.
	if passed > 100 {
		t.Errorf("the filter passed %d of %d credentials that are not listed", passed, asked)
	}

	listed := fullItem(0)
	digest := sha256.Sum256([]byte("absent"))
	ca := newCA(t, "Example CA")
	serial := big.NewInt(0x7fff_ffff)
	iat := t0().Add(time.Minute)
	for name, ask := range map[string]func() bool{
		"a token that is not listed": func() bool {
			return l.RevokedJWT("https://idp.example", "kid", "00000000-0000-0000-0000-000000000000", "someone", iat)
		},
		"a key that is not listed":         func() bool { return l.RevokedKey("https://idp.example", "kid") },
		"an API key that is not listed":    func() bool { return l.RevokedAPIKey(digest) },
		"a user that is not listed":        func() bool { return l.RevokedBasic("someone") },
		"a certificate that is not listed": func() bool { return l.RevokedCert(ca.cert.RawSubject, serial) },
	} {
		if ask() {
			t.Errorf("%s is refused", name)
		}
		if n := testing.AllocsPerRun(100, func() { _ = ask() }); n != 0 {
			t.Errorf("%s: %v allocations, want none", name, n)
		}
	}
	if n := testing.AllocsPerRun(100, func() { _ = l.RevokedJWT(listed.Issuer, "kid", listed.JTI, "someone", iat) }); n != 0 {
		t.Errorf("a listed token: %v allocations, want none", n)
	}
	// Every entry is found, so the filter hides none.
	for i := range MaxEntries {
		if item := fullItem(i); !refuses(t, l, item) {
			t.Fatalf("%+v is not refused", item)
		}
	}
}

// refuses asks the list for the credential of an item. A certificate item
// is asked by a name with the item's issuer.
func refuses(t testing.TB, l *List, i Item) bool {
	t.Helper()
	switch i.Type {
	case TypeJWT:
		return l.RevokedJWT(i.Issuer, "", i.JTI, "", time.Time{})
	case TypeSubject:
		return l.RevokedJWT(i.Issuer, "", "", i.Subject, i.CutOff.Add(-1))
	case TypeKey:
		return l.RevokedKey(i.Issuer, i.KID)
	case TypeAPIKey:
		d := digest(i.Hash)
		return l.RevokedAPIKey(d)
	case TypeBasic:
		return l.RevokedBasic(i.Username)
	case TypeCertificate:
		n, _ := new(big.Int).SetString(i.Serial, 16)
		return l.RevokedCert(rawIssuer(t, i.Issuer), n)
	default:
		return false
	}
}

// rawIssuer returns the DER of a name that is one common name.
func rawIssuer(t testing.TB, name string) []byte {
	t.Helper()
	const lead = "CN="
	if len(name) <= len(lead) || name[:len(lead)] != lead {
		t.Fatalf("no name for %q", name)
	}
	der, err := asn1.Marshal(pkix.Name{CommonName: name[len(lead):]}.ToRDNSequence())
	if err != nil {
		t.Fatal(err)
	}
	return der
}

// TestListKeysChanged covers the signal the JWKS manager waits for: it
// comes with a revoked or restored IdP key and with nothing else.
func TestListKeysChanged(t *testing.T) {
	l := newList(clocktest.New(t0()))
	fired := func(c <-chan struct{}) bool {
		select {
		case <-c:
			return true
		default:
			return false
		}
	}
	key := Item{Type: TypeKey, Issuer: "iss", KID: "k1"}
	user := Item{Type: TypeBasic, Username: "bob"}
	for _, tt := range []struct {
		name string
		do   func()
		want bool
	}{
		{"another entry", func() { l.add(entriesOf(user)) }, false},
		{"a key", func() { l.add(entriesOf(key)) }, true},
		{"the same key in bulk", func() { l.replace(entriesOf(user, key)) }, false},
		{"the same key again", func() { l.add(entriesOf(key)) }, false},
		{"a second key", func() { l.add(entriesOf(Item{Type: TypeKey, Issuer: "iss", KID: "k2"})) }, true},
		{"the keys gone", func() { l.replace(entriesOf(user)) }, true},
	} {
		c := l.KeysChanged()
		if fired(c) {
			t.Fatalf("%s: signaled before the change", tt.name)
		}
		tt.do()
		if got := fired(c); got != tt.want {
			t.Errorf("%s: signaled %v, want %v", tt.name, got, tt.want)
		}
	}
}

// TestListKeysChangedFirst checks that the signal comes before the change:
// a caller whose lookup shows a newly revoked key finds the channel that it
// took before closed, however long the list is.
func TestListKeysChangedFirst(t *testing.T) {
	l := newList(clocktest.New(t0()))
	key := func(kid string) Item { return Item{Type: TypeKey, Issuer: "iss", KID: kid} }
	bulk := make([]Item, 20_000)
	for i := range bulk {
		bulk[i] = key("bulk-" + strconv.Itoa(i))
	}
	l.replace(entriesOf(bulk...))
	for i := range 20 {
		kid := "new-" + strconv.Itoa(i)
		changed := l.KeysChanged()
		var adding sync.WaitGroup
		adding.Go(func() { l.add(entriesOf(key(kid))) })
		for !l.RevokedKey("iss", kid) {
			runtime.Gosched()
		}
		select {
		case <-changed:
		default:
			t.Errorf("%s is revoked and its signal has not come", kid)
		}
		adding.Wait()
	}
}

// TestRevokedKeysServed covers the keys a Node reports as still served:
// what each JWKS held at its last fetch, once each and in order, as long
// as they are revoked.
func TestRevokedKeysServed(t *testing.T) {
	l := newList(clocktest.New(t0()))
	key := func(iss, kid string) Item { return Item{Type: TypeKey, Issuer: iss, KID: kid} }
	l.replace(entriesOf(key("b", "k1"), key("b", "k2"), key("a", "k9")))
	served := func() []pair {
		var out []pair
		for iss, kid := range l.RevokedKeysServed() {
			out = append(out, pair{iss, kid})
		}
		return out
	}
	if got := served(); len(got) != 0 {
		t.Fatalf("served before a fetch: %v", got)
	}
	l.ObserveKeys("b", "https://b.example/1", []string{"k2", "k1"})
	l.ObserveKeys("b", "https://b.example/2", []string{"k1"})
	l.ObserveKeys("a", "https://a.example/", []string{"k9", "not-revoked"})
	if got, want := served(), []pair{{"a", "k9"}, {"b", "k1"}, {"b", "k2"}}; !slices.Equal(got, want) {
		t.Errorf("served = %v, want %v", got, want)
	}
	for iss := range l.RevokedKeysServed() {
		if iss != "a" {
			t.Errorf("first issuer = %q", iss)
		}
		break // An early end is fine.
	}
	l.ObserveKeys("b", "https://b.example/1", []string{"k1"})
	if got, want := served(), []pair{{"a", "k9"}, {"b", "k1"}}; !slices.Equal(got, want) {
		t.Errorf("after a fetch without k2: %v, want %v", got, want)
	}
	l.replace(entriesOf(key("b", "k1")))
	if got, want := served(), []pair{{"b", "k1"}}; !slices.Equal(got, want) {
		t.Errorf("after the removal of a's key: %v, want %v", got, want)
	}
	l.ObserveKeys("b", "https://b.example/1", nil)
	l.ObserveKeys("b", "https://b.example/2", nil)
	if got := served(); len(got) != 0 {
		t.Errorf("after both sources are gone: %v", got)
	}
}

// TestListConcurrentUse: lookups run beside updates, and an entry that
// stays on the list is refused throughout.
func TestListConcurrentUse(t *testing.T) {
	l := newList(clocktest.New(t0()))
	stays := Item{Type: TypeBasic, Username: "bob"}
	l.replace(entriesOf(stays))
	done := make(chan struct{})
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for {
				select {
				case <-done:
					return
				default:
				}
				if !l.RevokedBasic("bob") {
					t.Error("bob was accepted during an update")
					return
				}
				_ = l.RevokedJWT("iss", "k1", "j", "s", t0())
				l.ObserveKeys("iss", "https://idp.example/", []string{"k1"})
				for range l.RevokedKeysServed() {
					break
				}
			}
		})
	}
	for i := range 200 {
		l.add(entriesOf(Item{Type: TypeKey, Issuer: "iss", KID: strconv.Itoa(i)}))
		if i%50 == 0 {
			l.replace(entriesOf(stays, Item{Type: TypeKey, Issuer: "iss", KID: "k1"}))
		}
	}
	close(done)
	wg.Wait()
}
