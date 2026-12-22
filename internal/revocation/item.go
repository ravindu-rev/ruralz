// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package revocation

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ravindu-rev/ruralz/internal/dn"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/signed"
)

// Type names what an Item revokes, or the housekeeping it does.
type Type string

// The item types.
const (
	// TypeJWT revokes one token by its issuer and jti until it expires.
	TypeJWT Type = "jwt"
	// TypeSubject revokes a subject's older tokens: those issued before
	// the cut-off, and those without an iat.
	TypeSubject Type = "subject"
	// TypeKey revokes an IdP key by its issuer and kid, and with it every
	// token it signed.
	TypeKey Type = "key"
	// TypeAPIKey revokes an API key by the digest its Consumer names.
	TypeAPIKey Type = "api-key"
	// TypeBasic revokes an auth.basic user.
	TypeBasic Type = "basic"
	// TypeCertificate revokes a client certificate by its issuer and
	// serial until it expires.
	TypeCertificate Type = "certificate"
	// TypeCollected stands at the first of a run of sequences whose
	// entries Ruralz Control collected, so the feed never has an unsigned
	// gap. Only a signed feed holds it.
	TypeCollected Type = "collected"
	// TypeRemoved ends an entry before it expires, at a sequence of its
	// own, so a Node that holds the entry learns of it. Only a signed feed
	// holds it.
	TypeRemoved Type = "removed"
)

// Limits every item keeps.
const (
	// MaxTokenLifetime is how far ahead auth.jwt lets a token expire, the
	// maximum lifetime of docs/architecture/08-security-and-identity.md
	// "JWT and OIDC": 24 hours (target). A cut-off outlives the tokens it
	// refuses after it, and a jti entry never lasts longer.
	MaxTokenLifetime = 24 * time.Hour
	// ClockSkew is the leeway auth.jwt gives a token's exp, 60 s (target),
	// for which an entry goes on refusing the credential it names.
	ClockSkew = 60 * time.Second
	// MaxEntries is the most entries a list holds: the cap of a Cluster's
	// feed and of RURALZ_REVOCATION_FILE, 100,000 (target).
	MaxEntries = 100_000
	// MaxText bounds each text member of an item, 1,024 bytes (target), so
	// a full list stays within a known size.
	MaxText = 1024
	// maxSerialDigits is the hex length of the longest serial a
	// certificate may have, 20 octets (RFC 5280 section 4.1.2.2).
	maxSerialDigits = 40
)

// itemDepth bounds the nesting of an item's JSON; no item nests.
const itemDepth = 4

// ErrItem reports an item that is not in its type's form.
var ErrItem = errors.New("revocation: invalid item")

// Item is one revoked credential, or one housekeeping item of the signed
// feed. Each type uses the members its comment on Type names; every other
// one is zero.
type Item struct {
	Type Type
	// Issuer is the token issuer of a jwt, subject or key item, and the
	// RFC 4514 issuer name of a certificate.
	Issuer string
	// JTI is the revoked token's jti.
	JTI string
	// Subject is the sub of a subject item; a jwt item may name its
	// token's, so that a later cut-off of the subject relieves the entry.
	Subject string
	// KID is the revoked key's kid.
	KID string
	// Hash is the revoked API key's digest, sha256: and 64 lower-case hex
	// digits.
	Hash string
	// Username is the revoked auth.basic user.
	Username string
	// Serial is the revoked certificate's serial number in lower-case hex
	// without leading zeros.
	Serial string
	// Exp is the revoked token's exp.
	Exp time.Time
	// CutOff is the time from which on a subject's tokens are good.
	CutOff time.Time
	// NotAfter is the revoked certificate's notAfter.
	NotAfter time.Time
	// Through is the last sequence a collected run covers.
	Through uint64
	// Sequence is the sequence of the entry a removed item ends.
	Sequence uint64
}

// itemJSON is the JSON form of every type; members a type does not use are
// absent.
type itemJSON struct {
	Type     Type         `json:"type"`
	Issuer   string       `json:"issuer,omitempty"`
	JTI      string       `json:"jti,omitempty"`
	Subject  string       `json:"subject,omitempty"`
	KID      string       `json:"kid,omitempty"`
	Hash     string       `json:"hash,omitempty"`
	Username string       `json:"username,omitempty"`
	Serial   string       `json:"serial,omitempty"`
	Exp      *signed.Time `json:"exp,omitempty"`
	CutOff   *signed.Time `json:"cutOff,omitempty"`
	NotAfter *signed.Time `json:"notAfter,omitempty"`
	Through  uint64       `json:"through,omitempty"`
	Sequence uint64       `json:"sequence,omitempty"`
}

// timeOf returns t for a JSON form, nil when it is zero.
func timeOf(t time.Time) *signed.Time {
	if t.IsZero() {
		return nil
	}
	return &signed.Time{Time: t.UTC()}
}

// timeIn returns the time of a JSON form, zero for nil.
func timeIn(t *signed.Time) time.Time {
	if t == nil {
		return time.Time{}
	}
	return t.Time
}

// MarshalJSON writes the members the item holds.
func (i Item) MarshalJSON() ([]byte, error) {
	return json.Marshal(itemJSON{
		Type: i.Type, Issuer: i.Issuer, JTI: i.JTI, Subject: i.Subject, KID: i.KID, Hash: i.Hash,
		Username: i.Username, Serial: i.Serial, Exp: timeOf(i.Exp), CutOff: timeOf(i.CutOff),
		NotAfter: timeOf(i.NotAfter), Through: i.Through, Sequence: i.Sequence,
	})
}

// UnmarshalJSON reads an item as DecodeItem does.
func (i *Item) UnmarshalJSON(b []byte) error {
	v, err := DecodeItem(b)
	if err != nil {
		return err
	}
	*i = v
	return nil
}

// item returns the Item of a decoded JSON form.
func (j itemJSON) item() Item {
	return Item{
		Type: j.Type, Issuer: j.Issuer, JTI: j.JTI, Subject: j.Subject, KID: j.KID, Hash: j.Hash,
		Username: j.Username, Serial: j.Serial, Exp: timeIn(j.Exp), CutOff: timeIn(j.CutOff),
		NotAfter: timeIn(j.NotAfter), Through: j.Through, Sequence: j.Sequence,
	}
}

// members returns the JSON members of each type besides type, and whether
// each is required.
func members(t Type) (map[string]bool, bool) {
	switch t {
	case TypeJWT:
		return map[string]bool{"issuer": true, "jti": true, "exp": true, "subject": false}, true
	case TypeSubject:
		return map[string]bool{"issuer": true, "subject": true, "cutOff": true}, true
	case TypeKey:
		return map[string]bool{"issuer": true, "kid": true}, true
	case TypeAPIKey:
		return map[string]bool{"hash": true}, true
	case TypeBasic:
		return map[string]bool{"username": true}, true
	case TypeCertificate:
		return map[string]bool{"issuer": true, "serial": true, "notAfter": true}, true
	case TypeCollected:
		return map[string]bool{"through": true}, true
	case TypeRemoved:
		return map[string]bool{"sequence": true}, true
	default:
		return nil, false
	}
}

// DecodeItem reads an item's JSON strictly: one object of a known type
// with only that type's members, each once and of its JSON type. It does
// not check their values or that the required ones are there; Validate
// does, after a caller filled the ones it defaults.
func DecodeItem(b []byte) (Item, error) {
	if err := jsonval.Validate(b, jsonval.ScanOptions{MaxDepth: itemDepth}); err != nil {
		return Item{}, fmt.Errorf("%w: %w", ErrItem, err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil || raw == nil {
		return Item{}, fmt.Errorf("%w: an item is a JSON object", ErrItem)
	}
	var j itemJSON
	if err := json.Unmarshal(raw["type"], &j.Type); err != nil {
		return Item{}, fmt.Errorf("%w: type is a required string", ErrItem)
	}
	known, ok := members(j.Type)
	if !ok {
		return Item{}, fmt.Errorf("%w: unknown type %s", ErrItem, clip(string(j.Type)))
	}
	for _, name := range slices.Sorted(keysOf(raw)) {
		if _, ok := known[name]; !ok && name != "type" {
			return Item{}, fmt.Errorf("%w: type %s has no member %s", ErrItem, j.Type, clip(name))
		}
		if string(raw[name]) == "null" {
			return Item{}, fmt.Errorf("%w: member %s is null", ErrItem, name)
		}
		// The decoder's own error may quote a value whole.
		if field, form := j.member(name); json.Unmarshal(raw[name], field) != nil {
			return Item{}, fmt.Errorf("%w: %s is %s", ErrItem, name, form)
		}
	}
	return j.item(), nil
}

// member returns the field that holds a member's value, and the form the
// value has, in the words of an error.
func (j *itemJSON) member(name string) (field any, form string) {
	const text, instant, number = "a string", "an RFC 3339 time in UTC", "a whole number"
	switch name {
	case "type":
		return &j.Type, text
	case "issuer":
		return &j.Issuer, text
	case "jti":
		return &j.JTI, text
	case "subject":
		return &j.Subject, text
	case "kid":
		return &j.KID, text
	case "hash":
		return &j.Hash, text
	case "username":
		return &j.Username, text
	case "serial":
		return &j.Serial, text
	case "exp":
		return &j.Exp, instant
	case "cutOff":
		return &j.CutOff, instant
	case "notAfter":
		return &j.NotAfter, instant
	case "through":
		return &j.Through, number
	case "sequence":
		return &j.Sequence, number
	default:
		return nil, ""
	}
}

// clip quotes what an item or a file holds in an error, cut short, so that
// neither makes a message or a log line long.
func clip(s string) string {
	const limit = 64
	if len(s) > limit {
		s = s[:limit] + "..."
	}
	return strconv.Quote(s)
}

// keysOf ranges over a map's keys.
func keysOf[V any](m map[string]V) func(yield func(string) bool) {
	return func(yield func(string) bool) {
		for k := range m {
			if !yield(k) {
				return
			}
		}
	}
}

// ParseItem reads an item an operator wrote, in a REST API request or in
// RURALZ_REVOCATION_FILE: DecodeItem, then the canonical form of its
// values, then Validate. Housekeeping items are refused, since only Ruralz
// Control writes them.
func ParseItem(b []byte) (Item, error) {
	i, err := DecodeItem(b)
	if err != nil {
		return Item{}, err
	}
	if i, err = i.Normal(); err != nil {
		return Item{}, err
	}
	if i.Type.Housekeeping() {
		return Item{}, fmt.Errorf("%w: only Ruralz Control writes type %s", ErrItem, i.Type)
	}
	return i, i.Validate()
}

// ReadItem reads the item of a signed entry. Members and types a newer
// leader added are no error: a member the type does not have here is
// ignored, and an unknown type, or a known one without what it needs to be
// enforced, is reported by ok false, with its Type.
func ReadItem(b []byte) (i Item, ok bool) {
	var j itemJSON
	if err := json.Unmarshal(b, &j); err != nil {
		return Item{Type: j.Type}, false
	}
	i = j.item().own()
	return i, i.Validate() == nil
}

// own returns i with only the members its type has.
func (i Item) own() Item {
	o := Item{Type: i.Type}
	switch i.Type {
	case TypeJWT:
		o.Issuer, o.JTI, o.Subject, o.Exp = i.Issuer, i.JTI, i.Subject, i.Exp
	case TypeSubject:
		o.Issuer, o.Subject, o.CutOff = i.Issuer, i.Subject, i.CutOff
	case TypeKey:
		o.Issuer, o.KID = i.Issuer, i.KID
	case TypeAPIKey:
		o.Hash = i.Hash
	case TypeBasic:
		o.Username = i.Username
	case TypeCertificate:
		o.Issuer, o.Serial, o.NotAfter = i.Issuer, i.Serial, i.NotAfter
	case TypeCollected:
		o.Through = i.Through
	case TypeRemoved:
		o.Sequence = i.Sequence
	}
	return o
}

// Types returns the types that revoke a credential.
func Types() []Type {
	return []Type{TypeJWT, TypeSubject, TypeKey, TypeAPIKey, TypeBasic, TypeCertificate}
}

// Housekeeping reports whether t is a type only the signed feed holds.
func (t Type) Housekeeping() bool { return t == TypeCollected || t == TypeRemoved }

// Normal returns i with each value in the one form lists compare: an API
// key's hash in lower case, a certificate's issuer as dn.Canonical writes
// it, and its serial in lower-case hex without the colons and leading
// zeros other tools write.
func (i Item) Normal() (Item, error) {
	i.Hash = strings.ToLower(i.Hash)
	if i.Type != TypeCertificate {
		return i, nil
	}
	name, err := dn.Canonical(i.Issuer)
	if err != nil {
		return Item{}, fmt.Errorf("%w: issuer: %w", ErrItem, err)
	}
	i.Issuer = name
	s := strings.ToLower(strings.ReplaceAll(i.Serial, ":", ""))
	if t := strings.TrimLeft(s, "0"); t != "" {
		s = t
	} else if s != "" {
		s = "0"
	}
	i.Serial = s
	return i, nil
}

// Validate checks that the item has every member its type requires, each
// in its form, and no other.
func (i Item) Validate() error {
	req, ok := members(i.Type)
	if !ok {
		return fmt.Errorf("%w: unknown type %s", ErrItem, clip(string(i.Type)))
	}
	texts := []struct{ name, value string }{
		{"issuer", i.Issuer},
		{"jti", i.JTI},
		{"subject", i.Subject},
		{"kid", i.KID},
		{"hash", i.Hash},
		{"username", i.Username},
		{"serial", i.Serial},
	}
	for _, m := range texts {
		if err := present(i.Type, req, m.name, m.value != ""); err != nil {
			return err
		}
		if len(m.value) > MaxText {
			return fmt.Errorf("%w: %s holds more than %d bytes", ErrItem, m.name, MaxText)
		}
		if !utf8.ValidString(m.value) {
			return fmt.Errorf("%w: %s is not UTF-8", ErrItem, m.name)
		}
	}
	others := []struct {
		name string
		set  bool
	}{
		{"exp", !i.Exp.IsZero()},
		{"cutOff", !i.CutOff.IsZero()},
		{"notAfter", !i.NotAfter.IsZero()},
		{"through", i.Through != 0},
		{"sequence", i.Sequence != 0},
	}
	for _, m := range others {
		if err := present(i.Type, req, m.name, m.set); err != nil {
			return err
		}
	}
	for _, t := range []time.Time{i.Exp, i.CutOff, i.NotAfter} {
		// Expiry arithmetic is in Unix nanoseconds, which end in 2262.
		if !t.IsZero() && (t.Year() < 1970 || t.Year() > 2200) {
			return fmt.Errorf("%w: %s is out of range", ErrItem, t.UTC().Format(time.RFC3339))
		}
	}
	if i.Type == TypeAPIKey && !signed.IsDigest(i.Hash) {
		return fmt.Errorf("%w: hash is sha256: and 64 lower-case hex digits", ErrItem)
	}
	if i.Type == TypeCertificate && !isSerial(i.Serial) {
		return fmt.Errorf("%w: serial is at most %d lower-case hex digits without leading zeros", ErrItem, maxSerialDigits)
	}
	return nil
}

// present checks one member against the ones req lists: a required one is
// set, and one the type does not have is not.
func present(t Type, req map[string]bool, name string, set bool) error {
	required, ok := req[name]
	switch {
	case required && !set:
		return fmt.Errorf("%w: type %s needs member %s", ErrItem, t, name)
	case !ok && set:
		return fmt.Errorf("%w: type %s has no member %s", ErrItem, t, name)
	default:
		return nil
	}
}

// isSerial reports a serial number in lower-case hex without leading
// zeros.
func isSerial(s string) bool {
	if s == "" || len(s) > maxSerialDigits || (s[0] == '0' && len(s) > 1) {
		return false
	}
	for i := range len(s) {
		if c := s[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// Expires returns when the item stops refusing anything by itself: a
// token's exp, or the end of the maximum lifetime after a cut-off, each
// with the clock skew auth.jwt allows, or a certificate's notAfter with
// the same skew. It is zero for an item that holds until it is collected
// or removed.
func (i Item) Expires() time.Time {
	switch i.Type {
	case TypeJWT:
		return i.Exp.Add(ClockSkew)
	case TypeSubject:
		return i.CutOff.Add(MaxTokenLifetime + ClockSkew)
	case TypeCertificate:
		return i.NotAfter.Add(ClockSkew)
	default:
		return time.Time{}
	}
}

// Credential returns a string that two items share exactly when they name
// the same credential, whatever their times: the identity by which Ruralz
// Control keeps one entry per credential.
func (i Item) Credential() string {
	switch i.Type {
	case TypeJWT:
		return credential(i.Type, i.Issuer, i.JTI)
	case TypeSubject:
		return credential(i.Type, i.Issuer, i.Subject)
	case TypeKey:
		return credential(i.Type, i.Issuer, i.KID)
	case TypeAPIKey:
		return credential(i.Type, "", i.Hash)
	case TypeBasic:
		return credential(i.Type, "", i.Username)
	case TypeCertificate:
		return credential(i.Type, dn.Key(i.Issuer), i.Serial)
	default:
		return ""
	}
}

// credential joins a credential's parts, the issuer led by its length so
// no two pairs share a string.
func credential(t Type, issuer, id string) string {
	return fmt.Sprintf("%s:%d:%s:%s", t, len(issuer), issuer, id)
}

// CertificateItem returns the item that revokes the certificate with the
// DER issuer name and serial, valid until notAfter.
func CertificateItem(issuer []byte, serial *big.Int, notAfter time.Time) (Item, error) {
	name, ok := dn.Format(issuer)
	if !ok {
		return Item{}, fmt.Errorf("%w: the certificate's issuer cannot be read", ErrItem)
	}
	i := Item{Type: TypeCertificate, Issuer: name, Serial: serial.Text(16), NotAfter: notAfter.UTC()}
	return i, i.Validate()
}

// digest returns the raw digest of an api-key item's hash.
func digest(hash string) (d [32]byte, ok bool) {
	h, found := strings.CutPrefix(hash, "sha256:")
	if !found || len(h) != 2*len(d) {
		return d, false
	}
	_, err := hex.Decode(d[:], []byte(h))
	return d, err == nil
}
