// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dn

import (
	"encoding/asn1"
	"errors"
	"strings"
	"testing"
)

// OIDs of the tests.
var (
	oidCN     = asn1.ObjectIdentifier{2, 5, 4, 3}
	oidO      = asn1.ObjectIdentifier{2, 5, 4, 10}
	oidOU     = asn1.ObjectIdentifier{2, 5, 4, 11}
	oidC      = asn1.ObjectIdentifier{2, 5, 4, 6}
	oidL      = asn1.ObjectIdentifier{2, 5, 4, 7}
	oidST     = asn1.ObjectIdentifier{2, 5, 4, 8}
	oidStreet = asn1.ObjectIdentifier{2, 5, 4, 9}
	oidSerial = asn1.ObjectIdentifier{2, 5, 4, 5}
	oidDC     = asn1.ObjectIdentifier{0, 9, 2342, 19200300, 100, 1, 25}
	oidUID    = asn1.ObjectIdentifier{0, 9, 2342, 19200300, 100, 1, 1}
	oidEmail  = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 9, 1}
)

// atv returns one attribute with a primitive universal value of tag.
func atv(oid asn1.ObjectIdentifier, tag int, value string) attributeTypeAndValue {
	return attributeTypeAndValue{Type: oid, Value: asn1.RawValue{Class: asn1.ClassUniversal, Tag: tag, Bytes: []byte(value)}}
}

// text returns one attribute with a UTF8String value.
func text(oid asn1.ObjectIdentifier, value string) attributeTypeAndValue {
	return atv(oid, asn1.TagUTF8String, value)
}

// rdn returns one RDN of members.
func rdn(members ...attributeTypeAndValue) relativeDistinguishedNameSET {
	return relativeDistinguishedNameSET(members)
}

// encode returns the DER of seq.
func encode(t *testing.T, seq rdnSequence) []byte {
	t.Helper()
	der, err := asn1.Marshal(seq)
	if err != nil {
		t.Fatal(err)
	}
	return der
}

// TestFormat checks the RFC 4514 string of a name: RDNs from
// last to first joined by ",", multi-valued RDN members joined by "+" in
// encoded order, the section 3 short names, directory strings decoded to
// UTF-8 as crypto/x509 decodes them, the section 2.4 escapes, and "#" with
// the hex of the BER encoding for other types and values.
func TestFormat(t *testing.T) {
	tests := []struct {
		name string
		seq  rdnSequence
		want string
	}{
		{"last RDN first", rdnSequence{rdn(text(oidC, "NZ")), rdn(text(oidO, "Acme")), rdn(text(oidCN, "client"))}, "CN=client,O=Acme,C=NZ"},
		{"encoded order kept", rdnSequence{rdn(text(oidCN, "client")), rdn(text(oidO, "Acme"))}, "O=Acme,CN=client"},
		{"multi-valued RDN", rdnSequence{rdn(text(oidCN, "aaa"), text(oidOU, "bbb")), rdn(text(oidO, "Acme"))}, "O=Acme,CN=aaa+OU=bbb"},
		{"repeated attribute", rdnSequence{rdn(text(oidOU, "one")), rdn(text(oidOU, "two"))}, "OU=two,OU=one"},
		{"all short names", rdnSequence{
			rdn(atv(oidDC, asn1.TagIA5String, "com")), rdn(atv(oidDC, asn1.TagIA5String, "example")),
			rdn(atv(oidC, asn1.TagPrintableString, "NZ")), rdn(text(oidST, "Otago")), rdn(text(oidL, "Dunedin")),
			rdn(text(oidStreet, "1 Main St")), rdn(text(oidUID, "jdoe")),
		}, "UID=jdoe,STREET=1 Main St,L=Dunedin,ST=Otago,C=NZ,DC=example,DC=com"},
		{"leading space", rdnSequence{rdn(text(oidCN, " lead"))}, `CN=\ lead`},
		{"trailing space", rdnSequence{rdn(text(oidCN, "trail "))}, `CN=trail\ `},
		{"single space", rdnSequence{rdn(text(oidCN, " "))}, `CN=\ `},
		{"leading number sign", rdnSequence{rdn(text(oidCN, "#hash"))}, `CN=\#hash`},
		{"inner number sign and equals", rdnSequence{rdn(text(oidCN, "a#b=c"))}, `CN=a#b=c`},
		{"special characters", rdnSequence{rdn(text(oidCN, `a,b+c;d<e>f"g\h`))}, `CN=a\,b\+c\;d\<e\>f\"g\\h`},
		{"NUL", rdnSequence{rdn(text(oidCN, "nul\x00byte"))}, `CN=nul\00byte`},
		{"UTF-8", rdnSequence{rdn(text(oidO, "Café Ōtautahi"))}, "O=Café Ōtautahi"},
		{"T61String as Latin-1", rdnSequence{rdn(atv(oidCN, asn1.TagT61String, "caf\xe9"))}, "CN=café"},
		{"BMPString", rdnSequence{rdn(atv(oidCN, asn1.TagBMPString, "\x00h\x00i"))}, "CN=hi"},
		{"BMPString with terminator", rdnSequence{rdn(atv(oidCN, asn1.TagBMPString, "\x00h\x00i\x00\x00"))}, "CN=hi"},
		{"other type", rdnSequence{rdn(atv(oidEmail, asn1.TagIA5String, "a@b.example")), rdn(text(oidCN, "x"))}, "CN=x,1.2.840.113549.1.9.1=#160b6140622e6578616d706c65"},
		{"serialNumber has no short name", rdnSequence{rdn(atv(oidSerial, asn1.TagPrintableString, "1234"))}, "2.5.4.5=#130431323334"},
		{"short name with a non-string value", rdnSequence{rdn(atv(oidCN, asn1.TagInteger, "\x05"))}, "CN=#020105"},
		{"invalid UTF-8", rdnSequence{rdn(text(oidCN, "\xff"))}, "CN=#0c01ff"},
		{"non-ASCII PrintableString", rdnSequence{rdn(atv(oidCN, asn1.TagPrintableString, "\xe9"))}, "CN=#1301e9"},
		{"odd BMPString", rdnSequence{rdn(atv(oidCN, asn1.TagBMPString, "\x00"))}, "CN=#1e0100"},
		{"BMPString surrogate", rdnSequence{rdn(atv(oidCN, asn1.TagBMPString, "\xd8\x00"))}, "CN=#1e02d800"},
		{"empty RDN skipped", rdnSequence{rdn(text(oidCN, "a")), rdn(), rdn(text(oidO, "b"))}, "O=b,CN=a"},
		{"empty name", rdnSequence{}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := Format(encode(t, tt.seq))
			if !ok || got != tt.want {
				t.Errorf("Format = %q, %t; want %q", got, ok, tt.want)
			}
			// What Format writes is its own canonical form.
			if again, err := Canonical(got); err != nil || again != got {
				t.Errorf("Canonical(%q) = %q, %v; want it unchanged", got, again, err)
			}
		})
	}
}

// TestFormatUnreadable checks that a name encoding/asn1 cannot read, or
// one followed by more data, is reported and never half rendered.
func TestFormatUnreadable(t *testing.T) {
	trailing := append(encode(t, rdnSequence{rdn(text(oidCN, "x"))}), 0)
	for name, raw := range map[string][]byte{"truncated": {0x30, 0x05, 0x01}, "trailing data": trailing, "nothing": nil} {
		if got, ok := Format(raw); ok || got != "" {
			t.Errorf("%s: Format = %q, %t; want none", name, got, ok)
		}
	}
}

// TestCanonical checks that every spelling RFC 4514 section 3 lets a
// reader accept, and the spaces and quotes openssl writes, becomes the
// string Format writes for the same name.
func TestCanonical(t *testing.T) {
	tests := []struct{ name, in, want string }{
		{"canonical", "CN=Issuing CA,O=Acme,C=NZ", "CN=Issuing CA,O=Acme,C=NZ"},
		{"spaces around separators", " CN = Issuing CA , O = Acme,  C = NZ ", "CN=Issuing CA,O=Acme,C=NZ"},
		{"short names in lower case", "cn=x,o=y,street=1 Main St,uid=j,dc=example", "CN=x,O=y,STREET=1 Main St,UID=j,DC=example"},
		{"multi-valued RDN", "CN=aaa + OU=bbb,O=Acme", "CN=aaa+OU=bbb,O=Acme"},
		{"hex escapes of UTF-8", `O=Caf\C3\A9`, "O=Café"},
		{"hex escape of a special", `O=Acme\2C Ltd.`, `O=Acme\, Ltd.`},
		{"needless escapes", `O=a\=b\#c`, "O=a=b#c"},
		{"escaped leading and trailing space", `CN=\ x\ `, `CN=\ x\ `},
		{"hex-escaped trailing space", `CN=x\20`, `CN=x\ `},
		{"escaped trailing space then padding", `CN=x\  ,O=y`, `CN=x\ ,O=y`},
		{"NUL", `CN=nul\00byte`, `CN=nul\00byte`},
		{"empty value", "CN=,O=y", "CN=,O=y"},
		{"string value in hex form", "CN=#0C0161", "CN=a"},
		{"dotted short name in hex form", "2.5.4.3=#130161", "CN=a"},
		{"other type", "1.2.840.113549.1.9.1=#160B6140622E6578616D706C65,CN=x", "1.2.840.113549.1.9.1=#160b6140622e6578616d706c65,CN=x"},
		{"quoted value", `O = "Acme, Inc." , CN="a+b;c<d>#e=f"`, `O=Acme\, Inc.,CN=a\+b\;c\<d\>#e=f`},
		{"quoted value with escapes", `O="Acme \"EU\" \\ Caf\C3\A9"+OU=x`, `O=Acme \"EU\" \\ Café+OU=x`},
		{"quoted value with spaces at its ends", `O=" x ",OU="",CN="#1"`, `O=\ x\ ,OU=,CN=\#1`},
		{"empty", "", ""},
		{"only spaces", "  ", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Canonical(tt.in)
			if err != nil || got != tt.want {
				t.Fatalf("Canonical(%q) = %q, %v; want %q", tt.in, got, err, tt.want)
			}
			if again, err := Canonical(got); err != nil || again != got {
				t.Errorf("Canonical(%q) = %q, %v; want it unchanged", got, again, err)
			}
		})
	}
}

// TestCanonicalRefuses checks the strings that name nothing Format could
// write, so an entry never holds an issuer no certificate can match.
func TestCanonicalRefuses(t *testing.T) {
	tests := []struct{ name, in, message string }{
		{"no value", "CN", "no value"},
		{"trailing separator", "CN=x,", "no value"},
		{"doubled separator", "CN=x,,O=y", "not an RFC 4514 short name"},
		{"unknown short name", "emailAddress=a@b.example", "dotted object identifier"},
		{"long attribute type", strings.Repeat("a", 1<<20) + "=x", "not an RFC 4514 short name"},
		{"long bad object identifier", "1" + strings.Repeat("0", 1<<20) + ".1=#0500", "not an object identifier"},
		{"long dotted type with text", "1" + strings.Repeat(".1", 1<<19) + "=x", "# and hex form"},
		{"dotted type with text", "1.2.840.113549.1.9.1=a@b.example", "# and hex form"},
		{"bad object identifier", "1.02=#0500", "not an object identifier"},
		{"one-arc object identifier", "1=#0500", "not an object identifier"},
		{"quoted value without an end", `O="Acme, Ltd.`, "no end"},
		{"text after a quoted value", `O="Acme" Ltd.`, "after a quoted value"},
		{"quote inside a value", `O=Acme "Ltd."`, "unescaped"},
		{"NUL in a quoted value", "O=\"a\x00b\"", "unescaped"},
		{"quoted value that is not UTF-8", `O="\FF"`, "not UTF-8"},
		{"unknown escape in a quoted value", `O="a\zb"`, "unknown escape"},
		{"dotted type with a quoted value", `1.2.840.113549.1.9.1="a@b.example"`, "# and hex form"},
		{"unescaped semicolon", "O=a;b", "unescaped"},
		{"unknown escape", `O=a\zb`, "unknown escape"},
		{"escape at the end", `O=a\`, "unknown escape"},
		{"escapes that are not UTF-8", `O=\FF`, "not UTF-8"},
		{"invalid UTF-8", "O=\xff", "invalid UTF-8"},
		{"hex value that is not hex", "CN=#0g", "not hex"},
		{"hex value that is not BER", "CN=#0c05", "not one BER value"},
		{"hex value with more data", "CN=#0c016100", "not one BER value"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Canonical(tt.in)
			if !errors.Is(err, ErrSyntax) || !strings.Contains(err.Error(), tt.message) {
				t.Errorf("Canonical(%.99q) = %q, %.999v; want ErrSyntax naming %q", tt.in, got, err, tt.message)
			} else if len(err.Error()) > 512 {
				t.Errorf("Canonical(%.99q) fails with a message of %d bytes", tt.in, len(err.Error()))
			}
		})
	}
}

// TestKey checks that every spelling of one certificate's issuer has the
// key of the name Format reads from the certificate: the five are what
// OpenSSL 3.0 prints for it by default and under -nameopt options. Names of
// other RDNs have other keys.
func TestKey(t *testing.T) {
	name, ok := Format(encode(t, rdnSequence{
		rdn(atv(oidC, asn1.TagPrintableString, "NZ")), rdn(text(oidO, "Acme, Inc.")), rdn(text(oidOU, `Edge "EU"`)),
		rdn(text(oidCN, "Issuing CA"), text(oidUID, "ca-1")), rdn(text(oidL, "Café")),
	}))
	if want := `L=Café,CN=Issuing CA+UID=ca-1,OU=Edge \"EU\",O=Acme\, Inc.,C=NZ`; !ok || name != want {
		t.Fatalf("Format = %q, want %q", name, want)
	}
	for option, printed := range map[string]string{
		"":                     `C = NZ, O = "Acme, Inc.", OU = Edge \"EU\", CN = Issuing CA + UID = ca-1, L = Caf\C3\A9`,
		"oneline,-esc_msb":     `C = NZ, O = "Acme, Inc.", OU = Edge \"EU\", CN = Issuing CA + UID = ca-1, L = Café`,
		"RFC2253":              `L=Caf\C3\A9,UID=ca-1+CN=Issuing CA,OU=Edge \"EU\",O=Acme\, Inc.,C=NZ`,
		"RFC2253,oid,dump_all": `2.5.4.7=#0C05436166C3A9,0.9.2342.19200300.100.1.1=#0C0463612D31+2.5.4.3=#0C0A49737375696E67204341,2.5.4.11=#0C09456467652022455522,2.5.4.10=#0C0A41636D652C20496E632E,2.5.4.6=#13024E5A`,
	} {
		got, err := Canonical(printed)
		if err != nil || Key(got) != Key(name) {
			t.Errorf("-nameopt %q: Canonical(%s) = %q, %v, whose key is not that of %q", option, printed, got, err, name)
		}
	}
	keys := map[string]string{}
	for _, other := range []string{
		"", "CN=a", "CN=b", "OU=a", "CN=a,OU=b", "CN=a+OU=b", "CN=a,OU=b,O=c", "OU=b,CN=a,O=c", "CN=a,O=c,OU=b", `CN=a\,OU=b`, `CN=a\+OU=b`, `CN=a\\,OU=b`,
		"CN=a,CN=a", "CN=a+OU=b,O=c", "CN=a,O=c+OU=b", name,
	} {
		if same, taken := keys[Key(other)]; taken {
			t.Errorf("%q and %q share the key %q", other, same, Key(other))
		}
		keys[Key(other)] = other
	}
}

// FuzzCanonical checks that Canonical never panics and is idempotent: a
// canonical string spells itself, and its key names the same.
func FuzzCanonical(f *testing.F) {
	for _, s := range []string{"CN=x,O=Acme\\, Ltd.,C=NZ", "2.5.4.5=#130431323334", `CN=\ a\ +OU=\#b`, "cn = x , o = y", `O=Caf\C3\A9`, `O = "Acme, \"x\"" + CN = y`} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		got, err := Canonical(s)
		if err != nil {
			return
		}
		if again, err := Canonical(got); err != nil || again != got {
			t.Errorf("Canonical(%q) = %q, then %q, %v", s, got, again, err)
		}
		key := Key(got)
		if again, err := Canonical(key); err != nil || again != key || Key(key) != key {
			t.Errorf("Key(%q) = %q, whose own is %q, %q, %v", got, key, Key(key), again, err)
		}
	})
}
