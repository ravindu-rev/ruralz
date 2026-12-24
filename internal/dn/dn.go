// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package dn writes and reads X.509 distinguished names as RFC 4514
// strings, the one form Ruralz names a certificate's subject or issuer in:
// auth.mtls subjects and certificate revocation entries
// (docs/architecture/08-security-and-identity.md "Basic and mTLS schemas" and
// "Revocation").
package dn

import (
	"encoding/asn1"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// ErrSyntax reports a string that is not an RFC 4514 distinguished name,
// or one that names a value Format could never write.
var ErrSyntax = errors.New("dn: not an RFC 4514 distinguished name")

// attributeTypeAndValue is one RDN member, its value kept as encoded so
// the "#" form repeats the certificate's own bytes.
type attributeTypeAndValue struct {
	Type  asn1.ObjectIdentifier
	Value asn1.RawValue
}

// relativeDistinguishedNameSET is one RDN; the SET suffix makes
// encoding/asn1 read it as a SET OF.
type relativeDistinguishedNameSET []attributeTypeAndValue

// rdnSequence is a Name in encoded order.
type rdnSequence []relativeDistinguishedNameSET

// Format returns the RFC 4514 string of raw, a DER Name such as a
// certificate's RawSubject or RawIssuer (RFC 4514 section 2):
//
//   - the RDNs from the last one encoded to the first, joined by ",", and
//     the members of a multi-valued RDN joined by "+" in encoded order;
//   - an attribute type is its RFC 4514 section 3 short name (CN, L, ST,
//     O, OU, C, STREET, DC, UID), else its dotted OID;
//   - a value of a short-named type held as a directory string is its
//     UTF-8 text, a T61String read as Latin-1 and a BMPString as UCS-2 as
//     crypto/x509 reads them, with a leading space or "#", a trailing
//     space and any of `"+,;<>\` escaped by a backslash and NUL as \00;
//   - every other value is "#" and the lower-case hex of its BER
//     encoding as the certificate holds it.
//
// It reports false for a name encoding/asn1 cannot read. An empty name is
// "".
func Format(raw []byte) (string, bool) {
	var seq rdnSequence
	rest, err := asn1.Unmarshal(raw, &seq)
	if err != nil || len(rest) != 0 {
		return "", false
	}
	var b strings.Builder
	for i := len(seq) - 1; i >= 0; i-- {
		if len(seq[i]) == 0 {
			continue
		}
		if b.Len() > 0 {
			b.WriteByte(',')
		}
		for j, atv := range seq[i] {
			if j > 0 {
				b.WriteByte('+')
			}
			writeAttribute(&b, atv)
		}
	}
	return b.String(), true
}

// writeAttribute appends one type=value pair.
func writeAttribute(b *strings.Builder, atv attributeTypeAndValue) {
	name := shortName(atv.Type)
	if name == "" {
		b.WriteString(atv.Type.String())
		writeHexValue(b, atv.Value.FullBytes)
		return
	}
	b.WriteString(name)
	s, ok := directoryString(atv.Value)
	if !ok {
		writeHexValue(b, atv.Value.FullBytes)
		return
	}
	b.WriteByte('=')
	writeEscaped(b, s)
}

// writeHexValue appends "=#" and the lower-case hex of der.
func writeHexValue(b *strings.Builder, der []byte) {
	b.WriteString("=#")
	b.WriteString(hex.EncodeToString(der))
}

// shortNames returns the RFC 4514 section 3 short names and their OIDs.
func shortNames() map[string]asn1.ObjectIdentifier {
	return map[string]asn1.ObjectIdentifier{
		"CN":     {2, 5, 4, 3},
		"C":      {2, 5, 4, 6},
		"L":      {2, 5, 4, 7},
		"ST":     {2, 5, 4, 8},
		"STREET": {2, 5, 4, 9},
		"O":      {2, 5, 4, 10},
		"OU":     {2, 5, 4, 11},
		"UID":    {0, 9, 2342, 19200300, 100, 1, 1},
		"DC":     {0, 9, 2342, 19200300, 100, 1, 25},
	}
}

// shortName returns the RFC 4514 section 3 short name of oid, "" for any
// other type.
func shortName(oid asn1.ObjectIdentifier) string {
	switch {
	case len(oid) == 4 && oid[0] == 2 && oid[1] == 5 && oid[2] == 4:
		switch oid[3] {
		case 3:
			return "CN"
		case 6:
			return "C"
		case 7:
			return "L"
		case 8:
			return "ST"
		case 9:
			return "STREET"
		case 10:
			return "O"
		case 11:
			return "OU"
		}
	case len(oid) == 7 && oid[0] == 0 && oid[1] == 9 && oid[2] == 2342 && oid[3] == 19200300 && oid[4] == 100 && oid[5] == 1:
		switch oid[6] {
		case 1:
			return "UID"
		case 25:
			return "DC"
		}
	}
	return ""
}

// directoryString decodes a primitive universal string value to UTF-8 the
// way crypto/x509 does; it reports false for any other value.
func directoryString(v asn1.RawValue) (string, bool) {
	if v.Class != asn1.ClassUniversal || v.IsCompound {
		return "", false
	}
	switch v.Tag {
	case asn1.TagUTF8String:
		if !utf8.Valid(v.Bytes) {
			return "", false
		}
		return string(v.Bytes), true
	case asn1.TagPrintableString, asn1.TagIA5String, asn1.TagNumericString:
		for _, c := range v.Bytes {
			if c >= utf8.RuneSelf {
				return "", false
			}
		}
		return string(v.Bytes), true
	case asn1.TagT61String:
		r := make([]rune, len(v.Bytes))
		for i, c := range v.Bytes {
			r[i] = rune(c)
		}
		return string(r), true
	case asn1.TagBMPString:
		return bmpString(v.Bytes)
	default:
		return "", false
	}
}

// bmpString decodes UCS-2 big-endian text as crypto/x509 does: a
// terminating NUL is dropped, and surrogates and the noncharacters FFFE,
// FFFF and FDD0 to FDEF are refused.
func bmpString(b []byte) (string, bool) {
	if len(b)%2 != 0 {
		return "", false
	}
	if l := len(b); l >= 2 && b[l-1] == 0 && b[l-2] == 0 {
		b = b[:l-2]
	}
	u := make([]uint16, 0, len(b)/2)
	for i := 0; i < len(b); i += 2 {
		p := uint16(b[i])<<8 | uint16(b[i+1])
		if p == 0xfffe || p == 0xffff || (p >= 0xfdd0 && p <= 0xfdef) || (p >= 0xd800 && p <= 0xdfff) {
			return "", false
		}
		u = append(u, p)
	}
	return string(utf16.Decode(u)), true
}

// writeEscaped appends s with the escapes RFC 4514 section 2.4 requires.
func writeEscaped(b *strings.Builder, s string) {
	for i := range len(s) {
		c := s[i]
		switch {
		case c == 0:
			b.WriteString(`\00`)
		case isSpecial(c),
			i == 0 && (c == ' ' || c == '#'),
			i == len(s)-1 && c == ' ':
			b.WriteByte('\\')
			b.WriteByte(c)
		default:
			b.WriteByte(c)
		}
	}
}

// isSpecial reports a character RFC 4514 escapes wherever it stands.
func isSpecial(c byte) bool {
	switch c {
	case '"', '+', ',', ';', '<', '>', '\\':
		return true
	default:
		return false
	}
}

// Canonical returns the RFC 4514 string Format writes for a name with the
// RDNs and members of s in the order of s; Key tells whether two of them
// name the same. It accepts what RFC 4514 section 3 lets a reader accept:
// any escape, a value in "#" and hex form, and a short name or hex digits
// in either case; and what openssl prints besides: spaces around the
// separators and "=", and a value in quotes. Everything Format never writes
// is ErrSyntax: an attribute type that is neither a short name nor a dotted
// OID, and a dotted OID with a value in text form (the string type, and so
// the certificate's bytes, would be a guess). An empty string is the empty
// name.
func Canonical(s string) (string, error) {
	if !utf8.ValidString(s) {
		return "", fmt.Errorf("%w: invalid UTF-8", ErrSyntax)
	}
	if strings.Trim(s, " ") == "" {
		return "", nil
	}
	names := shortNames()
	p := parser{in: s}
	var b strings.Builder
	for {
		atv, text, err := p.attribute(names)
		if err != nil {
			return "", err
		}
		if text != nil {
			b.WriteString(shortName(atv.Type))
			b.WriteByte('=')
			writeEscaped(&b, *text)
		} else {
			writeAttribute(&b, atv)
		}
		sep, ok := p.separator()
		if !ok {
			return b.String(), nil
		}
		b.WriteByte(sep)
	}
}

// Key returns one string for all the ways to order the parts of a name that
// Canonical or Format returned, so a name an operator copied from another
// tool finds the one a Node reads from a certificate: RFC 4514 begins with
// the last RDN encoded, openssl by default with the first, and in its
// RFC 2253 form it turns the members of a multi-valued RDN around too. A
// string does not tell which order it is in, so a name shares its key with
// the name of the same RDNs in reverse.
func Key(s string) string {
	var rdns, members []string
	start := 0
	for i := 0; i <= len(s); i++ {
		switch {
		case i == len(s) || s[i] == ',':
			members = append(members, s[start:i])
			slices.Sort(members)
			rdns = append(rdns, strings.Join(members, "+"))
			members, start = members[:0], i+1
		case s[i] == '+':
			members, start = append(members, s[start:i]), i+1
		case s[i] == '\\':
			i++ // The character after it is part of the value.
		}
	}
	one := strings.Join(rdns, ",")
	slices.Reverse(rdns)
	return min(one, strings.Join(rdns, ","))
}

// parser reads one RFC 4514 string.
type parser struct {
	in  string
	pos int
}

// fail returns an ErrSyntax naming the parser's position.
func (p *parser) fail(format string, args ...any) error {
	return fmt.Errorf("%w: %s at byte %d", ErrSyntax, fmt.Sprintf(format, args...), p.pos)
}

// clip quotes an attribute type in an error, cut short, so that no name
// makes a message or a log line long.
func clip(s string) string {
	const limit = 64
	if len(s) > limit {
		s = s[:limit] + "..."
	}
	return strconv.Quote(s)
}

// spaces skips the optional spaces around a separator.
func (p *parser) spaces() {
	for p.pos < len(p.in) && p.in[p.pos] == ' ' {
		p.pos++
	}
}

// separator consumes the "," or "+" after a value; ok is false at the end
// of the string.
func (p *parser) separator() (sep byte, ok bool) {
	if p.pos >= len(p.in) {
		return 0, false
	}
	sep = p.in[p.pos]
	p.pos++
	return sep, true
}

// attribute reads one type=value pair. text holds a value given as text,
// nil for one given in "#" and hex form, whose encoding atv then carries.
func (p *parser) attribute(names map[string]asn1.ObjectIdentifier) (atv attributeTypeAndValue, text *string, err error) {
	p.spaces()
	start := p.pos
	for p.pos < len(p.in) && p.in[p.pos] != '=' {
		p.pos++
	}
	if p.pos == len(p.in) {
		p.pos = start
		return atv, nil, p.fail("an attribute has no value")
	}
	typ := strings.TrimRight(p.in[start:p.pos], " ")
	p.pos++
	dotted := typ != "" && typ[0] >= '0' && typ[0] <= '9'
	if dotted {
		atv.Type, err = parseOID(typ)
		if err != nil {
			p.pos = start
			return atv, nil, p.fail("attribute type %s is not an object identifier", clip(typ))
		}
	} else {
		atv.Type = names[strings.ToUpper(typ)]
		if atv.Type == nil {
			p.pos = start
			return atv, nil, p.fail("attribute type %s is not an RFC 4514 short name; write its dotted object identifier, with the value as # and hex", clip(typ))
		}
	}
	p.spaces()
	if p.pos < len(p.in) && p.in[p.pos] == '#' {
		p.pos++
		atv.Value, err = p.hexValue()
		return atv, nil, err
	}
	if dotted {
		return atv, nil, p.fail("the value of %s is not in # and hex form", clip(typ))
	}
	read := p.textValue
	if p.pos < len(p.in) && p.in[p.pos] == '"' {
		read = p.quotedValue
	}
	v, err := read()
	return atv, &v, err
}

// hexValue reads the hex digits of a BER value up to a separator.
func (p *parser) hexValue() (asn1.RawValue, error) {
	start := p.pos
	for p.pos < len(p.in) && p.in[p.pos] != ',' && p.in[p.pos] != '+' {
		p.pos++
	}
	der, err := hex.DecodeString(strings.TrimRight(p.in[start:p.pos], " "))
	if err != nil {
		p.pos = start
		return asn1.RawValue{}, p.fail("a # value is not hex")
	}
	var v asn1.RawValue
	if rest, err := asn1.Unmarshal(der, &v); err != nil || len(rest) != 0 {
		p.pos = start
		return asn1.RawValue{}, p.fail("a # value is not one BER value")
	}
	return v, nil
}

// textValue reads a value in text form up to an unescaped separator,
// resolving its escapes. Unescaped spaces before the separator are
// padding, since RFC 4514 escapes a value's own trailing space.
func (p *parser) textValue() (string, error) {
	var out []byte
	keep := 0 // the length up to which trailing spaces belong to the value
	for p.pos < len(p.in) {
		c := p.in[p.pos]
		switch {
		case c == ',' || c == '+':
			return p.text(out[:keep])
		case c == '\\':
			b, err := p.escape()
			if err != nil {
				return "", err
			}
			out = append(out, b)
			keep = len(out)
			continue
		case isSpecial(c) || c == 0:
			return "", p.fail("an unescaped %q", c)
		}
		out = append(out, c)
		if c != ' ' {
			keep = len(out)
		}
		p.pos++
	}
	return p.text(out[:keep])
}

// quotedValue reads a value in quotes, between which only a quote and a
// backslash are escaped, up to the separator after it.
func (p *parser) quotedValue() (string, error) {
	start := p.pos
	var out []byte
	for p.pos++; p.pos < len(p.in); {
		switch c := p.in[p.pos]; c {
		case '\\':
			b, err := p.escape()
			if err != nil {
				return "", err
			}
			out = append(out, b)
		case '"':
			p.pos++
			p.spaces()
			if p.pos < len(p.in) && p.in[p.pos] != ',' && p.in[p.pos] != '+' {
				return "", p.fail("text after a quoted value")
			}
			return p.text(out)
		case 0:
			return "", p.fail("an unescaped %q", c)
		default:
			out = append(out, c)
			p.pos++
		}
	}
	p.pos = start
	return "", p.fail("a quoted value has no end")
}

// text returns a value's bytes, which its hex escapes may have made
// invalid UTF-8.
func (p *parser) text(b []byte) (string, error) {
	if !utf8.Valid(b) {
		return "", p.fail("a value that is not UTF-8")
	}
	return string(b), nil
}

// escape reads one escape: a backslash and the special character it
// stands for, or a backslash and two hex digits.
func (p *parser) escape() (byte, error) {
	rest := p.in[p.pos+1:]
	if rest != "" {
		if c := rest[0]; isSpecial(c) || c == ' ' || c == '#' || c == '=' {
			p.pos += 2
			return c, nil
		}
	}
	if len(rest) >= 2 {
		if v, err := strconv.ParseUint(rest[:2], 16, 8); err == nil {
			p.pos += 3
			return byte(v), nil
		}
	}
	return 0, p.fail("an unknown escape")
}

// parseOID parses a dotted object identifier.
func parseOID(s string) (asn1.ObjectIdentifier, error) {
	parts := strings.Split(s, ".")
	if len(parts) < 2 {
		return nil, ErrSyntax
	}
	oid := make(asn1.ObjectIdentifier, len(parts))
	for i, part := range parts {
		n, err := strconv.ParseUint(part, 10, 31)
		if err != nil || (len(part) > 1 && part[0] == '0') {
			return nil, ErrSyntax
		}
		oid[i] = int(n)
	}
	return oid, nil
}
