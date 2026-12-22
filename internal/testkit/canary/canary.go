// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package canary generates secret canaries and scans captured bytes for them
// in every form a leak could take: raw, standard and URL-safe base64 at any
// byte alignment, hexadecimal in any letter case, percent-encoding and JSON
// string escaping (each byte escaped or literal).
//
// A canary is injected where a real secret would be (secretRef files and
// environment variables, API keys, State Store passwords); the process
// harness then scans logs, admin responses, telemetry and error bodies with
// Scan and fails the run on any Finding outside the designated destinations.
package canary

import (
	"bytes"
	"cmp"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"unicode/utf16"
	"unicode/utf8"
)

// Prefix starts every canary value New generates.
const Prefix = "rzcanary-"

// Encoding names reported in Finding.Encoding.
const (
	// EncodingRaw is the canary value byte for byte.
	EncodingRaw = "raw"
	// EncodingBase64 is standard base64 (with or without padding), at any
	// alignment of the canary inside the encoded bytes. For canary values
	// made of letters, digits and '-' the URL-safe alphabet produces the
	// same characters, so this name covers both alphabets.
	EncodingBase64 = "base64"
	// EncodingBase64URL is URL-safe base64, reported only when its
	// characters differ from the standard alphabet's.
	EncodingBase64URL = "base64url"
	// EncodingHex is hexadecimal in upper, lower or mixed case.
	EncodingHex = "hex"
	// EncodingURL is percent-encoding of at least one byte of the value.
	EncodingURL = "url"
	// EncodingJSON is JSON string escaping (\uXXXX or a short escape) of at
	// least one byte of the value.
	EncodingJSON = "json"
)

// Canary is one secret canary value.
type Canary struct {
	// Value is the canary, "rzcanary-" followed by 32 lowercase hex digits
	// when made by New.
	Value string
	// Name says which secret the value is, never the value, for a report
	// that has many to tell apart.
	Name string
}

// New returns a canary made of Prefix and 32 hex digits from crypto/rand.
func New() (Canary, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return Canary{}, fmt.Errorf("canary: read random bytes: %w", err)
	}
	return Canary{Value: Prefix + hex.EncodeToString(b[:])}, nil
}

// Finding is one occurrence of the canary.
type Finding struct {
	// Name is the canary's.
	Name string
	// Source names where the bytes came from (a log file, an endpoint).
	Source string
	// Encoding is one of the Encoding* names.
	Encoding string
	// Offset is the byte offset in the scanned data where the matched
	// (encoded) form starts. For base64 at a shifted alignment it is the
	// first character determined only by canary bytes.
	Offset int
}

// String formats the finding without the canary value.
func (f Finding) String() string {
	name := ""
	if f.Name != "" {
		name = f.Name + " "
	}
	return fmt.Sprintf("%s: canary %s(%s) at byte %d", f.Source, name, f.Encoding, f.Offset)
}

// Scan returns every occurrence of the canary in data, ordered by offset
// and then encoding. A value of less than two bytes finds nothing: its forms
// are anywhere.
func (c Canary) Scan(source string, data []byte) []Finding {
	return newScanner([]Canary{c}).scan(source, data)
}

// scanner finds the forms of many canaries in the same number of passes over
// the data as those of one.
type scanner struct {
	cs []Canary
	// plain are the raw values and their base64 forms, hex the hexadecimal
	// ones in lower case, and values what escapes decode to.
	plain, hex, values matcher
	// longest is the length of the longest value, and piece how many decoded
	// bytes unescape hands over at once.
	longest, piece int
}

func newScanner(cs []Canary) *scanner {
	s := &scanner{cs: cs, piece: pieceSize}
	for i, c := range cs {
		v := []byte(c.Value)
		if len(v) < 2 {
			continue
		}
		s.longest = max(s.longest, len(v))
		s.values.add(pattern{canary: i, text: v})
		s.plain.add(pattern{canary: i, encoding: EncodingRaw, text: v})
		std := base64Patterns(v, base64.RawStdEncoding)
		for k, url := range base64Patterns(v, base64.RawURLEncoding) {
			s.plain.add(pattern{canary: i, encoding: EncodingBase64, text: std[k]})
			if !bytes.Equal(url, std[k]) {
				s.plain.add(pattern{canary: i, encoding: EncodingBase64URL, text: url})
			}
		}
		s.hex.add(pattern{canary: i, encoding: EncodingHex, text: []byte(hex.EncodeToString(v))})
	}
	return s
}

// scan returns every occurrence of each canary in data, those of one canary
// together as Scan orders them.
func (s *scanner) scan(source string, data []byte) []Finding {
	if s.longest == 0 {
		return nil
	}
	found := make([][]Finding, len(s.cs))
	add := func(i int, encoding string, off int) {
		found[i] = append(found[i], Finding{Name: s.cs[i].Name, Source: source, Encoding: encoding, Offset: off})
	}
	s.plain.search(data, false, func(p pattern, off int) { add(p.canary, p.encoding, off) })
	s.hex.search(data, true, func(p pattern, off int) { add(p.canary, p.encoding, off) })
	for _, form := range []struct {
		encoding string
		escape   byte
		decode   decoder
	}{
		{EncodingURL, '%', decodePercent},
		{EncodingJSON, '\\', decodeJSON},
	} {
		last := make([]int, len(s.cs)) // where the unit ends that the last match starts in
		unescape(data, s.longest, max(s.piece, 2*s.longest+utf8.UTFMax), form.escape, form.decode, func(t decoded) {
			s.values.search(t.text, false, func(p pattern, off int) {
				end := off + len(p.text)
				// A match without an escape is a raw finding.
				if end > t.seen && t.to[end-1]-t.from[off] > len(p.text) && t.to[off] > last[p.canary] {
					last[p.canary] = t.to[off]
					add(p.canary, form.encoding, t.from[off])
				}
			})
		})
	}
	for _, f := range found {
		slices.SortFunc(f, func(a, b Finding) int {
			return cmp.Or(cmp.Compare(a.Offset, b.Offset), cmp.Compare(a.Encoding, b.Encoding))
		})
	}
	return slices.Concat(found...)
}

// pattern is bytes to look for: a form of a canary.
type pattern struct {
	canary   int // its index
	encoding string
	text     []byte
}

// matcher finds many patterns, each of two bytes at least, in one pass.
type matcher struct {
	// starts has the bit of each pair of bytes that a pattern starts with,
	// and of the patterns by that pair.
	starts [1 << 10]uint64
	of     map[uint16][]pattern
}

func (m *matcher) add(p pattern) {
	if m.of == nil {
		m.of = map[uint16][]pattern{}
	}
	pair := uint16(p.text[0])<<8 | uint16(p.text[1])
	m.starts[pair>>6] |= 1 << (pair & 63)
	m.of[pair] = append(m.of[pair], p)
}

// search calls found with each pattern, at each offset where data holds it.
// fold matches the letters A to F as a to f.
func (m *matcher) search(data []byte, fold bool, found func(p pattern, off int)) {
	var pair uint16
	for i, b := range data {
		if fold && 'A' <= b && b <= 'F' {
			b |= 0x20
		}
		pair = pair<<8 | uint16(b)
		if m.starts[pair>>6]&(1<<(pair&63)) == 0 || i == 0 {
			continue
		}
		for _, p := range m.of[pair] {
			rest := data[i-1:]
			if len(rest) < len(p.text) {
				continue
			}
			if rest = rest[:len(p.text)]; bytes.Equal(rest, p.text) || fold && bytes.EqualFold(rest, p.text) {
				found(p, i-1)
			}
		}
	}
}

// ScanDir scans every regular file under root (symbolic links are not
// followed) for each of cs and returns the findings, a file's together, with
// its slash path relative to root as the Source. It reads a file once, several
// files at a time.
func ScanDir(root string, cs []Canary) ([]Finding, error) {
	var paths []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			paths = append(paths, p)
		}
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("canary: scan %s: %w", root, err)
	}
	found, errs := make([][]Finding, len(paths)), make([]error, len(paths))
	forms := newScanner(cs)
	var next atomic.Int64
	var wg sync.WaitGroup
	for range min(len(paths), runtime.GOMAXPROCS(0)) {
		wg.Go(func() {
			for i := next.Add(1) - 1; i < int64(len(paths)); i = next.Add(1) - 1 {
				found[i], errs[i] = forms.scanFile(root, paths[i])
			}
		})
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return slices.Concat(found...), fmt.Errorf("canary: scan %s: %w", root, err)
	}
	return slices.Concat(found...), nil
}

// scanFile scans the file path under root.
func (s *scanner) scanFile(root, path string) ([]Finding, error) {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path) //nolint:gosec // G304: walking a directory the caller names
	if err != nil {
		return nil, err
	}
	return s.scan(filepath.ToSlash(rel), data), nil
}

// base64Patterns returns, for each of the three byte alignments of v in the
// encoded stream, the characters determined only by v's bytes: the first
// characters mixed with preceding bytes and the last character mixed with
// following bytes are dropped, so a pattern matches whatever surrounds v.
func base64Patterns(v []byte, enc *base64.Encoding) [3][]byte {
	var out [3][]byte
	skip := [3]int{0, 2, 3}
	for k := range 3 {
		buf := make([]byte, k+len(v))
		copy(buf[k:], v)
		s := enc.EncodeToString(buf)
		end := len(s)
		if len(buf)%3 != 0 {
			end--
		}
		out[k] = []byte(s[skip[k]:end])
	}
	return out
}

// maxEscape is the longest source form of one decoded byte, \uXXXX: a
// surrogate pair, twice as long, stands for four bytes.
const maxEscape = 6

// pieceSize is how many decoded bytes a scan searches at once.
const pieceSize = 64 << 10

// decoder decodes one unit at data[i:]: it returns the decoded bytes and
// the number of source bytes consumed (at least 1).
type decoder func(data []byte, i int, out *[utf8.UTFMax]byte) (n, consumed int)

// decoded is a piece of decoded data. The unit behind text[i] is the source
// bytes from[i] to to[i].
type decoded struct {
	text     []byte
	from, to []int
	// seen is how many bytes at the start of text repeat the end of the
	// piece before.
	seen int
}

// unescape decodes data and hands it to visit, in pieces of at most piece
// decoded bytes, except where no escape is near: a value of at most longest
// bytes with an escape in it spans at most maxEscape source bytes per byte,
// so only that radius around each escape is decoded. Pieces that follow one
// another overlap by one byte less than longest, so a value lies whole in
// one of them.
func unescape(data []byte, longest, piece int, esc byte, dec decoder, visit func(decoded)) {
	radius := maxEscape * longest
	var d decoded
	var buf [utf8.UTFMax]byte
	next, literal := 0, 0 // where the last window and the last escape end
	for {
		e := bytes.IndexByte(data[next:], esc)
		if e < 0 {
			return
		}
		i, end := max(literal, next+e-radius), next+e+1
		d.text, d.from, d.to, d.seen = d.text[:0], d.from[:0], d.to[:0], 0
		for i < end {
			n, consumed := 1, 1
			if c := data[i]; c == esc {
				n, consumed = dec(data, i, &buf)
				literal = i + consumed
				end = min(len(data), literal+radius)
			} else {
				buf[0] = c
			}
			for _, b := range buf[:n] {
				d.text, d.from, d.to = append(d.text, b), append(d.from, i), append(d.to, i+consumed)
			}
			i += consumed
			if len(d.text)+utf8.UTFMax > piece {
				visit(d)
				d.seen = longest - 1
				keep := len(d.text) - d.seen
				d.text = append(d.text[:0], d.text[keep:]...)
				d.from = append(d.from[:0], d.from[keep:]...)
				d.to = append(d.to[:0], d.to[keep:]...)
			}
		}
		visit(d)
		next = i
	}
}

// decodePercent decodes one %XX escape, or passes one byte through.
func decodePercent(data []byte, i int, out *[utf8.UTFMax]byte) (n, consumed int) {
	if data[i] == '%' && i+2 < len(data) {
		hi, ok1 := unhex(data[i+1])
		lo, ok2 := unhex(data[i+2])
		if ok1 && ok2 {
			out[0] = hi<<4 | lo
			return 1, 3
		}
	}
	out[0] = data[i]
	return 1, 1
}

// decodeJSON decodes one JSON string escape (short forms, \uXXXX and
// surrogate pairs), or passes one byte through.
func decodeJSON(data []byte, i int, out *[utf8.UTFMax]byte) (n, consumed int) {
	if data[i] != '\\' || i+1 >= len(data) {
		out[0] = data[i]
		return 1, 1
	}
	switch c := data[i+1]; c {
	case '"', '\\', '/':
		out[0] = c
		return 1, 2
	case 'b':
		out[0] = '\b'
		return 1, 2
	case 'f':
		out[0] = '\f'
		return 1, 2
	case 'n':
		out[0] = '\n'
		return 1, 2
	case 'r':
		out[0] = '\r'
		return 1, 2
	case 't':
		out[0] = '\t'
		return 1, 2
	case 'u':
		r, ok := hex4(data, i+2)
		if !ok {
			break
		}
		consumed = 6
		if utf16.IsSurrogate(r) {
			if r2, ok := hex4(data, i+8); ok && i+7 < len(data) && data[i+6] == '\\' && data[i+7] == 'u' {
				if pair := utf16.DecodeRune(r, r2); pair != utf8.RuneError {
					r, consumed = pair, 12
				}
			}
		}
		return utf8.EncodeRune(out[:], r), consumed
	}
	out[0] = data[i]
	return 1, 1
}

// hex4 parses four hex digits at data[i:].
func hex4(data []byte, i int) (rune, bool) {
	if i+4 > len(data) {
		return 0, false
	}
	var r rune
	for _, b := range data[i : i+4] {
		v, ok := unhex(b)
		if !ok {
			return 0, false
		}
		r = r<<4 | rune(v)
	}
	return r, true
}

func unhex(b byte) (byte, bool) {
	switch {
	case '0' <= b && b <= '9':
		return b - '0', true
	case 'a' <= b && b <= 'f':
		return b - 'a' + 10, true
	case 'A' <= b && b <= 'F':
		return b - 'A' + 10, true
	}
	return 0, false
}
