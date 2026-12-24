// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package canary

import (
	"cmp"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

// Tests that every encoding is found at the right offset, with no false
// positives on random data over 10,000 cases, for the encodings the secret
// leak tests scan: raw, standard and URL-safe base64, hex, URL-encoded and
// JSON-escaped.

// fixedValue is a canary value that is stable across runs.
const fixedValue = Prefix + "0123456789abcdef0123456789abcdef"

func TestNewFormat(t *testing.T) { // rzcanary-<32 hex from crypto/rand>
	re := regexp.MustCompile(`^rzcanary-[0-9a-f]{32}$`)
	seen := map[string]bool{}
	for range 100 {
		c, err := New()
		if err != nil {
			t.Fatal(err)
		}
		if !re.MatchString(c.Value) {
			t.Fatalf("New() = %q, want rzcanary-<32 hex>", c.Value)
		}
		if seen[c.Value] {
			t.Fatalf("New() repeated %q", c.Value)
		}
		seen[c.Value] = true
	}
}

// percentAll percent-encodes every byte.
func percentAll(s string, upper bool) string {
	var b strings.Builder
	for i := range len(s) {
		if upper {
			fmt.Fprintf(&b, "%%%02X", s[i])
		} else {
			fmt.Fprintf(&b, "%%%02x", s[i])
		}
	}
	return b.String()
}

// jsonEscapeAll \u-escapes every byte.
func jsonEscapeAll(s string) string {
	var b strings.Builder
	for i := range len(s) {
		fmt.Fprintf(&b, `\u%04x`, s[i])
	}
	return b.String()
}

func TestScanEncodingsAtOffsets(t *testing.T) {
	c := Canary{Value: fixedValue}
	v := c.Value
	mixedHex := []byte(hex.EncodeToString([]byte(v)))
	for i := range mixedHex {
		if i%2 == 0 {
			mixedHex[i] = strings.ToUpper(string(mixedHex[i]))[0]
		}
	}
	halfJSON := v[:10] + jsonEscapeAll(v[10:12]) + v[12:]
	halfURL := v[:5] + percentAll(v[5:6], true) + v[6:]
	tests := []struct {
		name    string
		encoded string
		enc     string
		skip    int // offset of the pattern inside encoded
	}{
		{"raw", v, EncodingRaw, 0},
		{"hex lower", hex.EncodeToString([]byte(v)), EncodingHex, 0},
		{"hex upper", strings.ToUpper(hex.EncodeToString([]byte(v))), EncodingHex, 0},
		{"hex mixed", string(mixedHex), EncodingHex, 0},
		{"url every byte upper", percentAll(v, true), EncodingURL, 0},
		{"url every byte lower", percentAll(v, false), EncodingURL, 0},
		{"url one byte", halfURL, EncodingURL, 0},
		{"json every byte", jsonEscapeAll(v), EncodingJSON, 0},
		{"json two bytes", halfJSON, EncodingJSON, 0},
		{"base64 std padded aligned", base64.StdEncoding.EncodeToString([]byte(v)), EncodingBase64, 0},
		{"base64 url raw aligned", base64.RawURLEncoding.EncodeToString([]byte(v)), EncodingBase64, 0},
		{"base64 std shifted 1", base64.StdEncoding.EncodeToString([]byte("u:" + v + "!")), EncodingBase64, 3},
		{"base64 std shifted 2", base64.StdEncoding.EncodeToString([]byte("u" + v)), EncodingBase64, 2},
		{"base64 basic auth", base64.StdEncoding.EncodeToString([]byte("user:" + v)), EncodingBase64, 7},
	}
	for _, tt := range tests {
		for _, prefix := range []string{"", "x", "log line: ", strings.Repeat("-", 1000)} {
			t.Run(fmt.Sprintf("%s/prefix%d", tt.name, len(prefix)), func(t *testing.T) {
				data := []byte(prefix + tt.encoded + " trailer")
				got := c.Scan("src", data)
				want := Finding{Source: "src", Encoding: tt.enc, Offset: len(prefix) + tt.skip}
				found := false
				for _, f := range got {
					if f == want {
						found = true
					} else if f.Encoding == EncodingRaw && tt.enc != EncodingRaw {
						// Escaped forms that leave a raw run are reported
						// once as raw only when the whole value is literal.
						t.Errorf("unexpected raw finding %v", f)
					}
				}
				if !found {
					t.Fatalf("Scan(%q) = %v, want %v", tt.encoded, got, want)
				}
			})
		}
	}
}

func TestScanBase64EveryAlignment(t *testing.T) { // Base64 embedded in longer values
	c := Canary{Value: fixedValue}
	skip := [3]int{0, 2, 3}
	for k := range 3 {
		for tail := range 3 {
			for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.URLEncoding, base64.RawStdEncoding} {
				plain := strings.Repeat("\xff", k) + c.Value + strings.Repeat("\xfe", tail)
				data := []byte("[" + enc.EncodeToString([]byte(plain)) + "]")
				got := c.Scan("s", data)
				want := Finding{Source: "s", Encoding: EncodingBase64, Offset: 1 + skip[k]}
				if len(got) != 1 || got[0] != want {
					t.Fatalf("k=%d tail=%d: Scan = %v, want [%v]", k, tail, got, want)
				}
			}
		}
	}
}

func TestScanBase64URLDistinct(t *testing.T) {
	// A value whose base64 uses '+' and '/' in the standard alphabet is
	// reported as base64url when encoded with the URL-safe alphabet.
	c := Canary{Value: "\xfb\xff\xbf" + "secretsecret"}
	if std, u := base64.StdEncoding.EncodeToString([]byte(c.Value)), base64.URLEncoding.EncodeToString([]byte(c.Value)); std == u {
		t.Fatal("test value does not exercise the URL-safe alphabet")
	}
	data := []byte(base64.URLEncoding.EncodeToString([]byte(c.Value)))
	got := c.Scan("s", data)
	if len(got) != 1 || got[0].Encoding != EncodingBase64URL || got[0].Offset != 0 {
		t.Fatalf("Scan = %v, want one base64url finding at 0", got)
	}
}

func TestScanMultipleAndOrdered(t *testing.T) {
	c := Canary{Value: fixedValue}
	data := []byte(c.Value + " " + hex.EncodeToString([]byte(c.Value)) + " " + c.Value)
	got := c.Scan("s", data)
	if len(got) != 3 {
		t.Fatalf("Scan = %v, want 3 findings", got)
	}
	for i := 1; i < len(got); i++ {
		if got[i-1].Offset > got[i].Offset {
			t.Fatalf("findings out of order: %v", got)
		}
	}
	if got[0].Encoding != EncodingRaw || got[1].Encoding != EncodingHex || got[2].Encoding != EncodingRaw {
		t.Fatalf("encodings = %v", got)
	}
}

func TestScanJSONMarshal(t *testing.T) {
	// encoding/json leaves the canary alphabet literal: found as raw.
	c := Canary{Value: fixedValue}
	b, err := json.Marshal(map[string]string{"secret": c.Value})
	if err != nil {
		t.Fatal(err)
	}
	if got := c.Scan("s", b); len(got) != 1 || got[0].Encoding != EncodingRaw {
		t.Fatalf("Scan = %v", got)
	}
	// url.QueryEscape likewise.
	if got := c.Scan("s", []byte("a="+url.QueryEscape(c.Value))); len(got) != 1 || got[0].Encoding != EncodingRaw {
		t.Fatalf("Scan = %v", got)
	}
}

func TestScanJSONSurrogatesAndShortEscapes(t *testing.T) {
	c := Canary{Value: "a\U0001F600b/c\n"}
	data := []byte(`"a😀b\/c\n"`)
	got := c.Scan("s", data)
	if len(got) != 1 || got[0].Encoding != EncodingJSON || got[0].Offset != 1 {
		t.Fatalf("Scan = %v", got)
	}
	// Truncated and invalid escapes pass through without a match or panic.
	for _, s := range []string{`\`, `\u12`, `\uzzzz`, `\ud83d`, `\ud83dA`, `%`, `%4`, `%zz`} {
		if got := c.Scan("s", []byte(s)); len(got) != 0 {
			t.Fatalf("Scan(%q) = %v", s, got)
		}
	}
}

func TestScanShortValue(t *testing.T) {
	for _, v := range []string{"", "a"} {
		if got := (Canary{Value: v}).Scan("s", []byte("anything")); got != nil {
			t.Fatalf("Scan for the value %q = %v", v, got)
		}
	}
	if got := (Canary{Value: "ab"}).Scan("s", []byte("ab")); len(got) != 1 || got[0].Encoding != EncodingRaw || got[0].Offset != 0 {
		t.Fatalf("Scan for a value of two bytes = %v", got)
	}
}

func TestNoFalsePositives(t *testing.T) { // 10,000 random cases
	c, err := New()
	if err != nil {
		t.Fatal(err)
	}
	other, err := New()
	if err != nil {
		t.Fatal(err)
	}
	src := rand.NewChaCha8([32]byte{1})
	rng := rand.New(src) //nolint:gosec // G404: deterministic test data
	alphabet := []byte("0123456789abcdefABCDEF%\\u-rzcanary")
	for i := range 10000 {
		n := 64 + rng.IntN(512)
		data := make([]byte, n)
		switch i % 3 {
		case 0: // arbitrary bytes
			_, _ = src.Read(data)
		case 1: // bytes from the alphabets the decoders act on
			for j := range data {
				data[j] = alphabet[rng.IntN(len(alphabet))]
			}
		default: // a different canary in every encoding
			data = append(data, other.Value...)
			data = append(data, base64.StdEncoding.EncodeToString([]byte(other.Value))...)
			data = append(data, hex.EncodeToString([]byte(other.Value))...)
			data = append(data, percentAll(other.Value, true)...)
			data = append(data, jsonEscapeAll(other.Value)...)
		}
		if got := c.Scan("random", data); len(got) != 0 {
			t.Fatalf("case %d: false positive %v", i, got)
		}
	}
}

// TestScanMany scans random text, full of escapes and of the forms of
// several values of different lengths, for all of them at once, with pieces
// of every size down to the smallest, and finds what the definition of each
// form says: a plain search of what the text decodes to from its start.
func TestScanMany(t *testing.T) {
	rng := rand.New(rand.NewPCG(7, 7)) //nolint:gosec // G404: deterministic test data
	cs := []Canary{{Value: fixedValue, Name: "a"}, {Value: "s%cr\\t", Name: "b"}, {Value: "aa", Name: "c"}, {Name: "none"}, {Value: "p\U0001F600ss", Name: "d"}}
	forms := []func(string) string{
		func(v string) string { return v },
		func(v string) string { return percentAll(v, true) },
		func(v string) string { return percentAll(v[:1], false) + v[1:] },
		jsonEscapeAll,
		func(v string) string { return v[:len(v)-1] + fmt.Sprintf(`\u%04x`, v[len(v)-1]) },
		func(v string) string { return hex.EncodeToString([]byte(v)) },
		func(v string) string { return base64.StdEncoding.EncodeToString([]byte("x" + v)) },
	}
	noise := []string{"a", "s", "%", "%4", "%61", `\`, `\\`, `\u00`, `\u0061`, `\ud83d`, `\"`, "p", " ", "\U0001F600", strings.Repeat("-", 40), strings.Repeat("z", 246)}
	for i := range 2000 {
		var b strings.Builder
		for range 1 + rng.IntN(30) {
			if c := cs[rng.IntN(len(cs))]; rng.IntN(3) == 0 && c.Value != "" {
				b.WriteString(forms[rng.IntN(len(forms))](c.Value))
			} else {
				b.WriteString(noise[rng.IntN(len(noise))])
			}
		}
		data := []byte(b.String())
		var want []Finding
		for _, c := range cs {
			want = append(want, defined(c, data)...)
		}
		s := newScanner(cs)
		s.piece = 1 + rng.IntN(400)
		if got := s.scan("s", data); !slices.Equal(got, want) {
			t.Fatalf("case %d: scan of %q = %v, want %v", i, data, got, want)
		}
	}
}

// defined returns the findings of c in data by the definition of each form.
func defined(c Canary, data []byte) []Finding {
	if c.Value == "" {
		return nil
	}
	var out []Finding
	add := func(encoding string, off int) {
		out = append(out, Finding{Name: c.Name, Source: "s", Encoding: encoding, Offset: off})
	}
	search := func(encoding, form string, equal func(a, b string) bool) {
		for off := 0; off+len(form) <= len(data); off++ {
			if equal(string(data[off:off+len(form)]), form) {
				add(encoding, off)
			}
		}
	}
	same := func(a, b string) bool { return a == b }
	search(EncodingRaw, c.Value, same)
	search(EncodingHex, hex.EncodeToString([]byte(c.Value)), strings.EqualFold)
	url := base64Patterns([]byte(c.Value), base64.RawURLEncoding)
	for i, std := range base64Patterns([]byte(c.Value), base64.RawStdEncoding) {
		search(EncodingBase64, string(std), same)
		if string(url[i]) != string(std) {
			search(EncodingBase64URL, string(url[i]), same)
		}
	}
	for encoding, dec := range map[string]decoder{EncodingURL: decodePercent, EncodingJSON: decodeJSON} {
		var text []byte
		var from, to []int
		var buf [utf8.UTFMax]byte
		for i := 0; i < len(data); {
			n, consumed := dec(data, i, &buf)
			for _, b := range buf[:n] {
				text, from, to = append(text, b), append(from, i), append(to, i+consumed)
			}
			i += consumed
		}
		for i, j := 0, len(c.Value); j <= len(text); i, j = i+1, j+1 {
			if string(text[i:j]) == c.Value && to[j-1]-from[i] > len(c.Value) {
				add(encoding, from[i])
			}
		}
	}
	slices.SortFunc(out, func(a, b Finding) int {
		return cmp.Or(cmp.Compare(a.Offset, b.Offset), cmp.Compare(a.Encoding, b.Encoding))
	})
	return out
}

func TestScanDir(t *testing.T) {
	c := Canary{Value: fixedValue}
	other := Canary{Value: "another-secret", Name: "the token"}
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "clean.log"), []byte("nothing here\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	leak := filepath.Join(dir, "sub", "node.err")
	if err := os.WriteFile(leak, []byte("x="+hex.EncodeToString([]byte(c.Value))), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(leak, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "token.log"), []byte("got another-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := ScanDir(dir, []Canary{c, other})
	if err != nil {
		t.Fatal(err)
	}
	want := []Finding{
		{Source: "sub/node.err", Encoding: EncodingHex, Offset: 2},
		{Name: "the token", Source: "token.log", Encoding: EncodingRaw, Offset: 4},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("ScanDir = %v, want %v (symbolic links are not followed)", got, want)
	}
	for i, want := range []string{"sub/node.err: canary (hex) at byte 2", "token.log: canary the token (raw) at byte 4"} {
		if s := got[i].String(); s != want {
			t.Errorf("String() = %q, want %q", s, want)
		}
	}
	if _, err := ScanDir(filepath.Join(dir, "missing"), []Canary{c}); err == nil {
		t.Fatal("ScanDir on a missing directory: want error")
	}
}

func FuzzScan(f *testing.F) {
	c := Canary{Value: fixedValue}
	f.Add([]byte(c.Value), 0)
	f.Add([]byte(percentAll(c.Value, false)), 3)
	f.Add([]byte(jsonEscapeAll(c.Value)), 1)
	f.Add([]byte(`😀%%\u`), 2)
	f.Fuzz(func(t *testing.T, data []byte, at int) {
		// Scanning never panics, and a raw canary inserted anywhere is
		// always found at its offset.
		_ = c.Scan("fuzz", data)
		if at < 0 {
			at = -at
		}
		at %= len(data) + 1
		in := append(append(append([]byte{}, data[:at]...), c.Value...), data[at:]...)
		for _, fd := range c.Scan("fuzz", in) {
			if fd.Encoding == EncodingRaw && fd.Offset == at {
				return
			}
		}
		t.Fatalf("raw canary at %d not found", at)
	})
}
