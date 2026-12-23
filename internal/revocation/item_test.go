// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package revocation

import (
	"encoding/json"
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/signed"
)

// t0 is the time the tests start at.
func t0() time.Time { return time.Date(2026, 9, 26, 12, 0, 0, 0, time.UTC) }

// hashOf is an API key hash of 64 times c.
func hashOf(c string) string { return "sha256:" + strings.Repeat(c, 64) }

// everyItem returns one valid item of each type.
func everyItem() []Item {
	return []Item{
		{Type: TypeJWT, Issuer: "https://idp.example", JTI: "id-1", Exp: t0().Add(time.Hour)},
		{Type: TypeSubject, Issuer: "https://idp.example", Subject: "alice", CutOff: t0()},
		{Type: TypeKey, Issuer: "https://idp.example", KID: "2026-09"},
		{Type: TypeAPIKey, Hash: hashOf("a")},
		{Type: TypeBasic, Username: "bob"},
		{Type: TypeCertificate, Issuer: "CN=Example CA,O=Example", Serial: "1a2b", NotAfter: t0().Add(24 * time.Hour)},
		{Type: TypeCollected, Through: 12},
		{Type: TypeRemoved, Sequence: 7},
	}
}

// TestItemJSON covers the one JSON form of every type: the documented
// members, in RFC 3339 UTC and lower-case hex, read back to the same item.
func TestItemJSON(t *testing.T) {
	want := map[Type]string{
		TypeJWT:         `{"type":"jwt","issuer":"https://idp.example","jti":"id-1","exp":"2026-09-26T13:00:00Z"}`,
		TypeSubject:     `{"type":"subject","issuer":"https://idp.example","subject":"alice","cutOff":"2026-09-26T12:00:00Z"}`,
		TypeKey:         `{"type":"key","issuer":"https://idp.example","kid":"2026-09"}`,
		TypeAPIKey:      `{"type":"api-key","hash":"` + hashOf("a") + `"}`,
		TypeBasic:       `{"type":"basic","username":"bob"}`,
		TypeCertificate: `{"type":"certificate","issuer":"CN=Example CA,O=Example","serial":"1a2b","notAfter":"2026-09-27T12:00:00Z"}`,
		TypeCollected:   `{"type":"collected","through":12}`,
		TypeRemoved:     `{"type":"removed","sequence":7}`,
	}
	for _, i := range everyItem() {
		t.Run(string(i.Type), func(t *testing.T) {
			if err := i.Validate(); err != nil {
				t.Fatalf("Validate: %v", err)
			}
			b, err := json.Marshal(i)
			if err != nil {
				t.Fatal(err)
			}
			if string(b) != want[i.Type] {
				t.Errorf("JSON = %s\nwant   %s", b, want[i.Type])
			}
			back, err := DecodeItem(b)
			if err != nil || back != i {
				t.Errorf("DecodeItem = %+v, %v; want %+v", back, err, i)
			}
			if got, ok := ReadItem(b); !ok || got != i {
				t.Errorf("ReadItem = %+v, %v; want the item", got, ok)
			}
			_, err = ParseItem(b)
			if refused := errors.Is(err, ErrItem); refused != i.Type.Housekeeping() || (err != nil) != refused {
				t.Errorf("ParseItem = %v, housekeeping %v", err, i.Type.Housekeeping())
			}
		})
	}
	// A jwt item may also name its token's subject.
	i := Item{Type: TypeJWT, Issuer: "iss", JTI: "j", Subject: "alice", Exp: t0()}
	b, err := json.Marshal(i)
	if back, derr := ParseItem(b); err != nil || derr != nil || back != i {
		t.Errorf("a jwt item with a subject reads back as %+v, %v, %v", back, err, derr)
	}
}

// TestParseItemRefuses covers every way an operator's item can be wrong.
func TestParseItemRefuses(t *testing.T) {
	long, huge := strings.Repeat("x", MaxText+1), strings.Repeat("x", 1<<20)
	for _, tt := range []struct{ name, in, want string }{
		{"no JSON", `{`, ""},
		{"no object", `["jwt"]`, "JSON object"},
		{"null", `null`, "JSON object"},
		{"trailing data", `{"type":"basic","username":"bob"} {}`, ""},
		{"a member twice", `{"type":"basic","username":"bob","username":"eve"}`, ""},
		{"no type", `{"username":"bob"}`, "type is a required string"},
		{"a type that is no string", `{"type":1}`, "type is a required string"},
		{"an unknown type", `{"type":"cookie","id":"x"}`, `unknown type "cookie"`},
		{"a long unknown type", `{"type":"` + huge + `"}`, "unknown type "},
		{"a member of another type", `{"type":"basic","username":"bob","jti":"x"}`, `type basic has no member "jti"`},
		{"an unknown member", `{"type":"basic","username":"bob","note":"x"}`, `type basic has no member "note"`},
		{"a long unknown member", `{"type":"basic","username":"bob","` + huge + `":"x"}`, "type basic has no member "},
		{"a member in another case", `{"type":"basic","Username":"bob"}`, `type basic has no member "Username"`},
		{"a null member", `{"type":"basic","username":null}`, "member username is null"},
		{"a text that is no string", `{"type":"basic","username":7}`, "username is a string"},
		{"a time that is no string", `{"type":"jwt","issuer":"iss","jti":"j","exp":1790427600}`, "exp is an RFC 3339 time in UTC"},
		{"a sequence that is no number", `{"type":"removed","sequence":"5"}`, "sequence is a whole number"},
		{"a missing member", `{"type":"jwt","issuer":"iss","jti":"j"}`, "type jwt needs member exp"},
		{"an empty member", `{"type":"basic","username":""}`, "type basic needs member username"},
		{"a cut-off missing", `{"type":"subject","issuer":"iss","subject":"s"}`, "type subject needs member cutOff"},
		{"a kid missing", `{"type":"key","issuer":"iss"}`, "type key needs member kid"},
		{"a time without a zone", `{"type":"jwt","issuer":"iss","jti":"j","exp":"2026-09-26T13:00:00"}`, "exp is an RFC 3339 time in UTC"},
		{"a time with an offset", `{"type":"subject","issuer":"iss","subject":"s","cutOff":"2026-09-26T13:00:00+02:00"}`, "cutOff is an RFC 3339 time in UTC"},
		{"a long text for a time", `{"type":"certificate","issuer":"CN=x","serial":"1","notAfter":"` + huge + `Z"}`, "notAfter is an RFC 3339 time in UTC"},
		{"a time before 1970", `{"type":"jwt","issuer":"iss","jti":"j","exp":"1969-01-01T00:00:00Z"}`, "out of range"},
		{"a time too far ahead", `{"type":"certificate","issuer":"CN=x","serial":"1","notAfter":"9999-12-31T23:59:59Z"}`, "out of range"},
		{"a text too long", `{"type":"basic","username":"` + long + `"}`, "username holds more than 1024 bytes"},
		{"a hash of another digest", `{"type":"api-key","hash":"md5:00"}`, "hash is sha256:"},
		{"a hash too short", `{"type":"api-key","hash":"sha256:abcd"}`, "hash is sha256:"},
		{"an issuer that is no name", `{"type":"certificate","issuer":"no name","serial":"1","notAfter":"2027-01-01T00:00:00Z"}`, "issuer"},
		{"a long issuer that is no name", `{"type":"certificate","issuer":"` + huge + `=x","serial":"1","notAfter":"2027-01-01T00:00:00Z"}`, "issuer"},
		{"a serial that is no hex", `{"type":"certificate","issuer":"CN=x","serial":"xyz","notAfter":"2027-01-01T00:00:00Z"}`, "serial is at most"},
		{"a negative serial", `{"type":"certificate","issuer":"CN=x","serial":"-1","notAfter":"2027-01-01T00:00:00Z"}`, "serial is at most"},
		{"a serial over 20 octets", `{"type":"certificate","issuer":"CN=x","serial":"` + strings.Repeat("f", 41) + `","notAfter":"2027-01-01T00:00:00Z"}`, "serial is at most"},
		{"housekeeping", `{"type":"collected","through":5}`, "only Ruralz Control writes type collected"},
		{"a removal", `{"type":"removed","sequence":5}`, "only Ruralz Control writes type removed"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			i, err := ParseItem([]byte(tt.in))
			if !errors.Is(err, ErrItem) || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("ParseItem = %+v, %.999v; want ErrItem with %q", i, err, tt.want)
			}
			if n := len(err.Error()); n > 512 {
				t.Errorf("ParseItem fails with a message of %d bytes", n)
			}
		})
	}
	// JSON cannot carry it, but a caller that builds an item can.
	if err := (Item{Type: TypeBasic, Username: "\xff"}).Validate(); !errors.Is(err, ErrItem) {
		t.Errorf("a username that is not UTF-8: %v, want ErrItem", err)
	}
	if err := (Item{}).Validate(); !errors.Is(err, ErrItem) {
		t.Errorf("an item without a type: %v, want ErrItem", err)
	}
}

// TestParseItemNormalizes covers the forms other tools print, which become
// the one the lists compare.
func TestParseItemNormalizes(t *testing.T) {
	for _, tt := range []struct {
		name, in string
		want     Item
	}{
		{
			"an upper-case hash", `{"type":"api-key","hash":"SHA256:` + strings.Repeat("A", 64) + `"}`,
			Item{Type: TypeAPIKey, Hash: hashOf("a")},
		},
		{
			"openssl's issuer and serial",
			`{"type":"certificate","issuer":"O = Example, CN = Example CA","serial":"00:1A:2B","notAfter":"2026-09-27T12:00:00Z"}`,
			Item{Type: TypeCertificate, Issuer: "O=Example,CN=Example CA", Serial: "1a2b", NotAfter: t0().Add(24 * time.Hour)},
		},
		{
			"a serial of zero", `{"type":"certificate","issuer":"CN=x","serial":"00:00","notAfter":"2026-09-27T12:00:00Z"}`,
			Item{Type: TypeCertificate, Issuer: "CN=x", Serial: "0", NotAfter: t0().Add(24 * time.Hour)},
		},
		{
			"texts as they are", `{"type":"subject","issuer":" ISS ","subject":"Alice","cutOff":"2026-09-26T12:00:00.5Z"}`,
			Item{Type: TypeSubject, Issuer: " ISS ", Subject: "Alice", CutOff: t0().Add(500 * time.Millisecond)},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseItem([]byte(tt.in))
			if err != nil || got != tt.want {
				t.Fatalf("ParseItem = %+v, %v; want %+v", got, err, tt.want)
			}
		})
	}
}

// TestParseSignedIsLenient covers a feed a newer leader signed: a member
// this version does not know changes nothing, and an item it cannot
// enforce is told apart instead of refused.
func TestParseSignedIsLenient(t *testing.T) {
	i, ok := ReadItem([]byte(`{"type":"basic","username":"bob","tenant":"x","jti":"y"}`))
	if want := (Item{Type: TypeBasic, Username: "bob"}); !ok || i != want {
		t.Errorf("a new member: %+v, %v; want %+v", i, ok, want)
	}
	for name, in := range map[string]string{
		"a new type":              `{"type":"passkey","id":"x"}`,
		"a type without a member": `{"type":"key","issuer":"iss"}`,
		"a member of a new form":  `{"type":"basic","username":{"name":"bob"}}`,
	} {
		if i, ok := ReadItem([]byte(in)); ok {
			t.Errorf("%s: %+v taken as enforceable", name, i)
		}
	}
	if i, _ := ReadItem([]byte(`{"type":"passkey","id":"x"}`)); i.Type != "passkey" {
		t.Errorf("type = %q, want the new type for the log", i.Type)
	}
}

// TestItemExpires covers when each type ends by itself, the clock skew
// auth.jwt gives included.
func TestItemExpires(t *testing.T) {
	want := map[Type]time.Time{
		TypeJWT:         t0().Add(time.Hour + 60*time.Second),
		TypeSubject:     t0().Add(24*time.Hour + 60*time.Second),
		TypeCertificate: t0().Add(24*time.Hour + 60*time.Second),
	}
	for _, i := range everyItem() {
		if got := i.Expires(); !got.Equal(want[i.Type]) {
			t.Errorf("%s expires at %v, want %v", i.Type, got, want[i.Type])
		}
	}
}

// TestItemCredential covers the identity Ruralz Control keeps one entry
// for: times do not matter, and no two credentials share one.
func TestItemCredential(t *testing.T) {
	a := Item{Type: TypeSubject, Issuer: "iss", Subject: "s", CutOff: t0()}
	b := a
	b.CutOff = t0().Add(time.Minute)
	if a.Credential() != b.Credential() {
		t.Error("two cut-offs of one subject differ")
	}
	seen := map[string]Item{}
	for _, i := range []Item{
		{Type: TypeJWT, Issuer: "iss", JTI: "s"},
		{Type: TypeSubject, Issuer: "iss", Subject: "s"},
		{Type: TypeKey, Issuer: "iss", KID: "s"},
		{Type: TypeKey, Issuer: "is", KID: "s:s"},
		{Type: TypeKey, Issuer: "iss:s", KID: "s"},
		{Type: TypeKey, Issuer: "iss", KID: "s:s"},
		{Type: TypeBasic, Username: "s"},
		{Type: TypeAPIKey, Hash: "s"},
		{Type: TypeCertificate, Issuer: "iss", Serial: "s"},
	} {
		if other, dup := seen[i.Credential()]; dup {
			t.Errorf("%+v and %+v share %q", i, other, i.Credential())
		}
		seen[i.Credential()] = i
	}
	if c := (Item{Type: TypeCollected, Through: 1}).Credential(); c != "" {
		t.Errorf("a housekeeping item names credential %q", c)
	}
}

// TestCertificateItem covers the item of a certificate Ruralz Control
// itself revokes, a Node's.
func TestCertificateItem(t *testing.T) {
	ca := newCA(t, "Ruralz Node CA")
	i, err := CertificateItem(ca.cert.RawSubject, big.NewInt(0x1a2b), t0())
	want := Item{Type: TypeCertificate, Issuer: "CN=Ruralz Node CA", Serial: "1a2b", NotAfter: t0()}
	if err != nil || i != want {
		t.Fatalf("CertificateItem = %+v, %v; want %+v", i, err, want)
	}
	if _, err := CertificateItem([]byte("no name"), big.NewInt(1), t0()); !errors.Is(err, ErrItem) {
		t.Errorf("an unreadable issuer: %v, want ErrItem", err)
	}
	if _, err := CertificateItem(ca.cert.RawSubject, big.NewInt(-1), t0()); !errors.Is(err, ErrItem) {
		t.Errorf("a negative serial: %v, want ErrItem", err)
	}
}

// TestSignedItemStaysWithinALine: the largest item signs into a line the
// feed's file can hold, however its texts escape.
func TestSignedItemStaysWithinALine(t *testing.T) {
	text := strings.Repeat("\x01", MaxText)
	i := Item{Type: TypeJWT, Issuer: text, JTI: text, Subject: text, Exp: t0()}
	if err := i.Validate(); err != nil {
		t.Fatal(err)
	}
	s := newSigner(t)
	env := s.entry(1, i)
	if n := len(entryLine(env)); n > maxLine {
		t.Errorf("the largest entry is a line of %d bytes, over %d", n, maxLine)
	}
	if signed.MaxPayload < maxLine {
		t.Errorf("a line of %d bytes holds more than a payload", maxLine)
	}
}
