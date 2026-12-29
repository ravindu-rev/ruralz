// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package backup

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/signed"
)

// goldenPlaintext is the stream testdata/v1.bak encrypts.
const goldenPlaintext = "the Control Store's backup stream\n"

// golden returns testdata/v1.bak and the private keys of its recipients.
// Another implementation of the documented format wrote the file, Python's
// cryptography package for HPKE, AES-256-GCM and ECDSA, and openssl
// genpkey the keys, so a mistake this package's writer and reader share
// is seen.
func golden(t *testing.T) ([]byte, []Key) {
	t.Helper()
	file, err := os.ReadFile(filepath.Join("testdata", "v1.bak"))
	if err != nil {
		t.Fatal(err)
	}
	var out []Key
	for _, name := range []string{"v1-x25519.pem", "v1-p256.pem"} {
		k, err := LoadKey(filepath.Join("testdata", name))
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, k)
	}
	return file, out
}

// TestGoldenBackup reads a ruralz.backup.v1 file another implementation
// wrote: without a key it checks out, and each recipient's key opens it.
func TestGoldenBackup(t *testing.T) {
	file, recipients := golden(t)
	c, err := Check(bytes.NewReader(file))
	if err != nil {
		t.Fatal(err)
	}
	h := c.Header
	epoch := time.Date(2027, 1, 4, 10, 1, 0, 0, time.UTC)
	if h.Format != "ruralz.backup.v1" || h.ID != "01KE5A3P000000000000000000" || !h.Created.Equal(epoch.Add(4*time.Minute)) || h.Index != 1234 ||
		h.Version != "0.2" || h.BinaryVersion != "0.2.0" || !h.StoreEpoch.Equal(epoch) || len(h.RootChain.Roots) != 1 {
		t.Errorf("Header = %+v", h)
	}
	if want := "sha256:" + hex.EncodeToString(sum([]byte("server CA"))); h.ServerCAFingerprint != want || c.AnchorSet.ServerCAFingerprint != want {
		t.Errorf("the server CA is %s and %s, want %s", h.ServerCAFingerprint, c.AnchorSet.ServerCAFingerprint, want)
	}
	if len(c.AnchorSet.OnlineKeys) != 1 || c.Signer != c.AnchorSet.OnlineKeys[0].KeyID {
		t.Errorf("signed by %s, want the anchor set's online key", c.Signer)
	}
	if c.HeaderDigest != "sha256:"+hex.EncodeToString(sum(split(t, file).head)) || c.HeaderDigest != c.Manifest.HeaderDigest {
		t.Errorf("HeaderDigest = %s, the manifest's %s", c.HeaderDigest, c.Manifest.HeaderDigest)
	}
	for i, k := range recipients {
		if h.Recipients[i].KeyID != k.KeyID || h.Recipients[i].KEM != []uint16{0x0020, 0x0010}[i] {
			t.Errorf("recipient %d = %s with KEM %#04x, want %s", i, h.Recipients[i].KeyID, h.Recipients[i].KEM, k.KeyID)
		}
		o, err := Open(bytes.NewReader(file), k)
		if err != nil {
			t.Fatalf("Open with recipient %d's key: %v", i, err)
		}
		if !reflect.DeepEqual(o.Checked, c) {
			t.Errorf("Open = %+v, want what Check returned", o.Checked)
		}
		pt, err := o.reopen(bytes.NewReader(file))
		if err != nil {
			t.Fatal(err)
		}
		if got, err := io.ReadAll(pt); err != nil || string(got) != goldenPlaintext {
			t.Errorf("the stream = %q, %v, want %q", got, err, goldenPlaintext)
		}
		if err := pt.finish(); err != nil {
			t.Errorf("finish = %v", err)
		}
	}
}

// sum returns the SHA-256 of b.
func sum(b []byte) []byte {
	s := sha256.Sum256(b)
	return s[:]
}

// TestEveryByteCounts changes each byte of a backup in turn: no change to
// the header or a chunk opens, and a trailer that still opens, as with a
// base64 digit whose changed bits encode nothing, holds the same manifest
// of the same signer.
func TestEveryByteCounts(t *testing.T) {
	file, recipients := golden(t)
	want, err := Open(bytes.NewReader(file), recipients[0])
	if err != nil {
		t.Fatal(err)
	}
	trailer := len(file) - len(split(t, file).trailer)
	for i := range file {
		changed := bytes.Clone(file)
		changed[i] ^= 1
		o, err := Open(bytes.NewReader(changed), recipients[0])
		if err == nil && (i < trailer || !reflect.DeepEqual(o.Checked, want.Checked)) {
			t.Errorf("a backup with byte %d of %d changed opens as %+v", i, len(file), o.Checked)
		}
	}
}

// TestChunkFrames seals streams of every edge size: the frames are those
// another implementation of the format wrote, whatever the sizes of the
// writes, and opening them yields the stream.
func TestChunkFrames(t *testing.T) {
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i)
	}
	aad := bytes.Repeat([]byte{1}, 32)
	for _, tt := range []struct {
		size, chunks int
		frames       string
	}{
		{0, 1, "c34c4a23c49683f1b3264f82287a911c0e09db65bd0d2c390bf8f19f5bfc2373"},
		{ChunkSize, 1, "c331f9599971d5f80330e265c73418368b76eb02eeeb0da34987ad96f23ec80c"},
		{ChunkSize + 1, 2, "d3b247d09d9e0d875c8860336ca8b2fff6b6c4cade7d8a483b8946978723ab6d"},
		{2*ChunkSize + 100, 3, "7c41bf915935fcb61bff04e22dc62f4378d244a92e08c67f0177938ebd8b9701"},
	} {
		for _, write := range []int{1000, ChunkSize, 3 * ChunkSize} {
			plain := pattern(tt.size)
			var out bytes.Buffer
			s, err := newSealer(&out, key, aad)
			if err != nil {
				t.Fatal(err)
			}
			for rest := plain; len(rest) > 0; {
				n, err := s.Write(rest[:min(write, len(rest))])
				if err != nil {
					t.Fatal(err)
				}
				rest = rest[n:]
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			if got := hex.EncodeToString(sum(out.Bytes())); got != tt.frames {
				t.Errorf("%d bytes in writes of %d: the frames' SHA-256 = %s, want %s", tt.size, write, got, tt.frames)
			}
			if s.size != int64(tt.size) || s.n != uint64(tt.chunks) { //nolint:gosec // G115: a small constant.
				t.Errorf("%d bytes in writes of %d: sealed %d bytes in %d chunks, want %d", tt.size, write, s.size, s.n, tt.chunks)
			}
			digest := digestText(sum(plain))
			if s.plaintextDigest() != digest {
				t.Errorf("%d bytes in writes of %d: plaintextDigest = %s, want %s", tt.size, write, s.plaintextDigest(), digest)
			}
			env, err := encodeTrailer(signed.Envelope{Payload: []byte("p"), KeyID: "k", Signature: []byte("s")})
			if err != nil {
				t.Fatal(err)
			}
			out.Write(env)
			o, err := newOpener(bufio.NewReader(&out), key, aad)
			if err != nil {
				t.Fatal(err)
			}
			if got, err := io.ReadAll(o); err != nil || !bytes.Equal(got, plain) {
				t.Errorf("%d bytes in writes of %d: opened %d bytes, %v, want the stream", tt.size, write, len(got), err)
			}
			if got, trailer, err := o.finish(); err != nil || got != digest || trailer.KeyID != "k" {
				t.Errorf("%d bytes in writes of %d: finish = %s, %+v, %v", tt.size, write, got, trailer, err)
			}
		}
	}
	if _, err := newSealer(io.Discard, key[:16], aad); err == nil {
		t.Error("a 16-byte data key seals")
	}
	if _, err := newOpener(bufio.NewReader(strings.NewReader("")), key[:16], aad); err == nil {
		t.Error("a 16-byte data key opens")
	}
}

// TestHeaderRefusals refuses each malformed member of a header, when it
// is written and when it is read.
func TestHeaderRefusals(t *testing.T) {
	file, _ := golden(t)
	for _, tt := range []struct {
		name string
		edit func(*Header)
		want string
	}{
		{"another format", func(h *Header) { h.Format = "ruralz.backup.v2" }, `format "ruralz.backup.v2" is not ruralz.backup.v1`},
		{"no index", func(h *Header) { h.Index = 0 }, "index 0"},
		{"no creation time", func(h *Header) { h.Created = time.Time{} }, "created, version and binaryVersion are required"},
		{"no version", func(h *Header) { h.Version = "" }, "created, version and binaryVersion are required"},
		{"a malformed version", func(h *Header) { h.Version = "0" }, `version: controlstore: invalid: version "0" is not MAJOR.MINOR`},
		{"no binary version", func(h *Header) { h.BinaryVersion = "" }, "created, version and binaryVersion are required"},
		{"a malformed fingerprint", func(h *Header) { h.ServerCAFingerprint = "sha256:AB" }, `serverCaFingerprint "sha256:AB"`},
		{"no anchor set", func(h *Header) { h.AnchorSet = signed.Envelope{} }, "the anchor set and root chain are required"},
		{"no root chain", func(h *Header) { h.RootChain = signed.RootChain{} }, "the anchor set and root chain are required"},
		{"no recipients", func(h *Header) { h.Recipients = nil }, "no recipients"},
		{"an ID that is no ULID", func(h *Header) { h.ID = "1" }, "id: "},
		{"a storeEpoch before 1970", func(h *Header) { h.StoreEpoch = signed.Time{Time: time.Date(1969, 1, 1, 0, 0, 0, 0, time.UTC)} }, "storeEpoch: "},
		{"a recipient without a key ID", func(h *Header) { h.Recipients[0].KeyID = "" }, `recipient "" is malformed`},
		{"a recipient of another KEM", func(h *Header) { h.Recipients[0].KEM = 0x0011 }, "is malformed or listed twice"},
		{"a recipient without an encapsulated key", func(h *Header) { h.Recipients[0].Enc = nil }, "is malformed or listed twice"},
		{"a recipient without a sealed key", func(h *Header) { h.Recipients[0].SealedKey = nil }, "is malformed or listed twice"},
		{"a recipient listed twice", func(h *Header) { h.Recipients[1] = h.Recipients[0] }, "is malformed or listed twice"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := split(t, file)
			var edited Header
			p.editHeader(t, func(h *Header) { tt.edit(h); edited = *h })
			if _, err := encodeHeader(edited); !refused(err, tt.want) {
				t.Errorf("encodeHeader = %v, want %q", err, tt.want)
			}
			if _, _, err := readHeader(bufio.NewReader(bytes.NewReader(p.head))); !refused(err, tt.want) || !errors.Is(err, ErrFormat) {
				t.Errorf("readHeader = %v, want ErrFormat and %q", err, tt.want)
			}
		})
	}
	h := Header{}
	split1 := split(t, file)
	split1.editHeader(t, func(g *Header) { h = *g })
	h.BinaryVersion = strings.Repeat("0", maxHeader)
	if _, err := encodeHeader(h); !refused(err, "a header of ") {
		t.Errorf("encodeHeader of a header over the limit = %v", err)
	}
}

// TestHeaderBytes reads a header strictly: its magic line, its bounded
// length and each member once, none unknown.
func TestHeaderBytes(t *testing.T) {
	file, _ := golden(t)
	head := split(t, file).head
	js := string(head[len(magic)+4:])
	framed := func(js string) []byte {
		return append(binary.BigEndian.AppendUint32([]byte(magic), uint32(len(js))), js...) //nolint:gosec // G115: a test's header is small.
	}
	length := func(n uint32) []byte { return binary.BigEndian.AppendUint32([]byte(magic), n) }
	for _, tt := range []struct {
		name string
		file []byte
		want string
	}{
		{"an empty file", nil, "no ruralz.backup.v1 magic line"},
		{"a cut magic line", head[:10], "no ruralz.backup.v1 magic line"},
		{"another version's magic line", bytes.Replace(head, []byte("v1\n"), []byte("v2\n"), 1), "no ruralz.backup.v1 magic line"},
		{"a cut length", head[:len(magic)+2], "no ruralz.backup.v1 magic line"},
		{"an empty header", length(0), "a header of 0 bytes"},
		{"a header over the limit", length(maxHeader + 1), "a header of 1048577 bytes"},
		{"a cut header", head[:len(head)-1], "a truncated header"},
		{"a member twice", framed(strings.Replace(js, `{"anchorSet"`, `{"index":1,"anchorSet"`, 1)), "header: "},
		{"an unknown member", framed(strings.Replace(js, `{"anchorSet"`, `{"a":1,"anchorSet"`, 1)), `unknown field "a"`},
		{"bytes after the JSON", framed(js + "{}"), "header: "},
		{"no JSON", framed("backup"), "header: "},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for name, read := range readers(t) {
				if err := read(tt.file); !refused(err, tt.want) || !errors.Is(err, ErrFormat) {
					t.Errorf("%s = %v, want ErrFormat and %q", name, err, tt.want)
				}
			}
		})
	}
	if h, d, err := readHeader(bufio.NewReader(bytes.NewReader(head))); err != nil || hex.EncodeToString(d[:]) != hex.EncodeToString(sum(head)) {
		t.Errorf("readHeader = %+v, %x, %v, want the digest of every header byte", h, d, err)
	}
}

// readers are Check and Open with a recipient's key.
func readers(t *testing.T) map[string]func([]byte) error {
	t.Helper()
	_, recipients := golden(t)
	return map[string]func([]byte) error{
		"Check": func(b []byte) error { _, err := Check(bytes.NewReader(b)); return err },
		"Open":  func(b []byte) error { _, err := Open(bytes.NewReader(b), recipients[0]); return err },
	}
}

// TestTrailerLimits bounds the trailer when it is written and read.
func TestTrailerLimits(t *testing.T) {
	if _, err := encodeTrailer(signed.Envelope{Payload: make([]byte, maxTrailer)}); !refused(err, "a trailer of ") {
		t.Errorf("encodeTrailer of a trailer over the limit = %v", err)
	}
	for name, n := range map[string]uint32{"a trailer of 0 bytes": 0, "a trailer of 65537 bytes": maxTrailer + 1} {
		if _, err := readTrailer(bufio.NewReader(bytes.NewReader(binary.BigEndian.AppendUint32(nil, n)))); !refused(err, name) || !errors.Is(err, ErrFormat) {
			t.Errorf("readTrailer = %v, want ErrFormat and %q", err, name)
		}
	}
}

// TestTamperedBackup changes every part of a backup of three chunks.
// Without a key, Check finds each change to the header, the framing and
// the trailer; the ciphertext is what only a recipient's key verifies, so
// a changed, reordered, cut or repeated chunk passes Check and no such
// backup opens.
func TestTamperedBackup(t *testing.T) {
	r, _ := newMemRig(t, 2*ChunkSize+1000)
	file, _ := r.take(t)
	other, _ := r.take(t)
	stranger, _ := newRecipient(t, KEMX25519)
	const otherHeader = "the manifest names another header, index or storeEpoch"
	resign := func(t *testing.T, p *parts, edit func(*signed.BackupManifest)) {
		t.Helper()
		m := p.manifest(t)
		edit(&m)
		env, err := signed.Sign(t.Context(), r.online(t), m)
		if err != nil {
			t.Fatal(err)
		}
		p.setManifest(t, env)
	}
	for _, tt := range []struct {
		name   string
		tamper func(*testing.T, *parts)
		// check is Check's refusal, "" for none; open is Open's.
		check, open string
	}{
		{"untouched", func(*testing.T, *parts) {}, "", ""},
		{"header: another index", func(t *testing.T, p *parts) { p.editHeader(t, func(h *Header) { h.Index++ }) }, otherHeader, "chunk 0 does not open"},
		{"header: another ID", func(t *testing.T, p *parts) {
			p.editHeader(t, func(h *Header) { h.ID = "01KE5A3P000000000000000001" })
		}, otherHeader, "chunk 0 does not open"},
		{"header: a recipient removed", func(t *testing.T, p *parts) {
			p.editHeader(t, func(h *Header) { h.Recipients = h.Recipients[:1] })
		}, otherHeader, "chunk 0 does not open"},
		{"header: a recipient added", func(t *testing.T, p *parts) {
			p.editHeader(t, func(h *Header) {
				h.Recipients = append(h.Recipients, RecipientEntry{KeyID: stranger.KeyID, KEM: KEMX25519, Enc: h.Recipients[0].Enc, SealedKey: h.Recipients[0].SealedKey})
			})
		}, otherHeader, "chunk 0 does not open"},
		{"header: the sealed data key changed", func(t *testing.T, p *parts) {
			p.editHeader(t, func(h *Header) { h.Recipients[0].SealedKey[0] ^= 1 })
		}, otherHeader, "the data key sealed to " + r.x25519.KeyID + " does not open"},
		{"header: the encapsulated key changed", func(t *testing.T, p *parts) {
			p.editHeader(t, func(h *Header) { h.Recipients[0].Enc[0] ^= 1 })
		}, otherHeader, "the data key sealed to " + r.x25519.KeyID + " does not open"},
		{"header: an encapsulated key cut", func(t *testing.T, p *parts) {
			p.editHeader(t, func(h *Header) { h.Recipients[0].Enc = h.Recipients[0].Enc[1:] })
		}, otherHeader, "the data key sealed to " + r.x25519.KeyID},
		{"header: another recipient's sealed key", func(t *testing.T, p *parts) {
			p.editHeader(t, func(h *Header) { h.Recipients[0].SealedKey = h.Recipients[1].SealedKey })
		}, otherHeader, "the data key sealed to " + r.x25519.KeyID + " does not open"},
		{"header: another KEM", func(t *testing.T, p *parts) {
			p.editHeader(t, func(h *Header) { h.Recipients[0].KEM = KEMP256 })
		}, otherHeader, "names KEM 0x0010, the key is 0x0020"},
		{"header: another backup's", func(t *testing.T, p *parts) { p.head = split(t, other).head }, otherHeader, "chunk 0 does not open"},
		{"header: an anchor set of another root", func(t *testing.T, p *parts) {
			p.editHeader(t, func(h *Header) {
				h.AnchorSet = sign(t, newECKey(t), signed.AnchorSet{Version: h.StoreEpoch, StoreEpoch: h.StoreEpoch, OnlineKeys: onlineKeys(t, r), ServerCAFingerprint: h.ServerCAFingerprint})
			})
		}, "the backup's anchor set: ", "chunk 0 does not open"},
		{"chunk: a byte changed", func(_ *testing.T, p *parts) { p.frames[1][100] ^= 1 }, "", "chunk 1 does not open"},
		{"chunk: the tag changed", func(_ *testing.T, p *parts) { p.frames[2][len(p.frames[2])-1] ^= 1 }, "", "chunk 2 does not open"},
		{"chunk: another backup's", func(t *testing.T, p *parts) { p.frames[1] = split(t, other).frames[1] }, "", "chunk 1 does not open"},
		{"chunks: reordered", func(_ *testing.T, p *parts) { p.frames[0], p.frames[1] = p.frames[1], p.frames[0] }, "", "chunk 0 does not open"},
		{"chunks: one removed", func(_ *testing.T, p *parts) { p.frames = [][]byte{p.frames[0], p.frames[2]} }, "", "chunk 1 does not open"},
		{"chunks: one repeated", func(_ *testing.T, p *parts) {
			p.frames = [][]byte{p.frames[0], p.frames[1], p.frames[1], p.frames[2]}
		}, "", "chunk 2 does not open"},
		{"chunks: cut after one marked last", func(_ *testing.T, p *parts) { p.frames[1][0] = 1; p.frames = p.frames[:2] }, "", "chunk 1 does not open"},
		{"chunks: the last cut", func(_ *testing.T, p *parts) { p.frames = p.frames[:2] }, "a chunk of ", "a chunk of "},
		{"chunks: extended after the last", func(_ *testing.T, p *parts) { p.frames = append(p.frames, p.frames[0]) }, "bytes after the trailer", "bytes after the trailer"},
		{"chunks: the last not marked", func(_ *testing.T, p *parts) { p.frames[2][0] = 0 }, "a chunk of 1016 bytes", "a chunk of 1016 bytes"},
		{"chunk: a flag of 2", func(_ *testing.T, p *parts) { p.frames[0][0] = 2 }, "chunk flag 2", "chunk flag 2"},
		{"chunk: a shorter length", func(_ *testing.T, p *parts) { p.frames[0][4]-- }, "a chunk of ", "a chunk of "},
		{"chunk: a last chunk shorter than its tag", func(_ *testing.T, p *parts) {
			p.frames[2] = append([]byte{1, 0, 0, 0, 15}, make([]byte, 15)...)
		}, "a chunk of 15 bytes", "a chunk of 15 bytes"},
		{"trailer: no JSON", func(_ *testing.T, p *parts) { p.trailer = []byte("signed") }, "trailer: ", "trailer: "},
		{"trailer: the signature changed", func(t *testing.T, p *parts) {
			env, err := signed.ParseEnvelope(p.trailer)
			if err != nil {
				t.Fatal(err)
			}
			env.Signature[len(env.Signature)-1] ^= 1
			p.setManifest(t, env)
		}, "the manifest: signed: the signature does not verify", "the manifest: signed: the signature does not verify"},
		{"trailer: signed by a key the anchor set does not list", func(t *testing.T, p *parts) {
			p.setManifest(t, sign(t, newECKey(t), p.manifest(t)))
		}, "is not trusted", "is not trusted"},
		{"trailer: signed by the trust root", func(t *testing.T, p *parts) {
			p.setManifest(t, sign(t, r.root, p.manifest(t)))
		}, "is not trusted", "is not trusted"},
		{"trailer: another backup's", func(t *testing.T, p *parts) { p.trailer = split(t, other).trailer }, otherHeader, otherHeader},
		{"manifest: another index", func(t *testing.T, p *parts) {
			resign(t, p, func(m *signed.BackupManifest) { m.Index++ })
		}, otherHeader, otherHeader},
		{"manifest: another storeEpoch", func(t *testing.T, p *parts) {
			resign(t, p, func(m *signed.BackupManifest) { m.StoreEpoch = signed.Time{Time: m.StoreEpoch.Add(time.Second)} })
		}, otherHeader, otherHeader},
		{"manifest: no digests", func(t *testing.T, p *parts) {
			resign(t, p, func(m *signed.BackupManifest) { m.PlaintextDigest = "" })
		}, "the manifest: ", "the manifest: "},
		{"manifest: another stream", func(t *testing.T, p *parts) {
			resign(t, p, func(m *signed.BackupManifest) { m.PlaintextDigest = digestText(sum(nil)) })
		}, "", "the backup's plaintext is not the stream its manifest signs"},
		{"manifest: another content", func(t *testing.T, p *parts) {
			env, err := signed.Sign(t.Context(), r.online(t), signed.RevocationList{Index: 1, StoreEpoch: p.manifest(t).StoreEpoch})
			if err != nil {
				t.Fatal(err)
			}
			p.setManifest(t, env)
		}, "the manifest: ", "the manifest: "},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := split(t, file)
			tt.tamper(t, &p)
			b := p.join()
			if _, err := Check(bytes.NewReader(b)); !refused(err, tt.check) {
				t.Errorf("Check = %v, want %q", err, tt.check)
			}
			if _, err := Open(bytes.NewReader(b), r.x25519); !refused(err, tt.open) {
				t.Errorf("Open = %v, want %q", err, tt.open)
			}
		})
	}
}

// onlineKeys returns the keys the deployment's accepted anchor set lists.
func onlineKeys(t *testing.T, r *rig) []signed.OnlineKey {
	t.Helper()
	tr, err := r.keys.Trust()
	if err != nil || tr.AnchorSet == nil {
		t.Fatalf("Trust = %+v, %v", tr, err)
	}
	return tr.AnchorSet.OnlineKeys
}

// TestCutBackup cuts a backup at the edges of its parts and inside each:
// no cut file checks or opens, nor does one with a byte more.
func TestCutBackup(t *testing.T) {
	r, _ := newMemRig(t, 2*ChunkSize+1000)
	file, _ := r.take(t)
	p := split(t, file)
	chunk := len(p.head)
	last := chunk + len(p.frames[0]) + len(p.frames[1])
	trailer := last + len(p.frames[2])
	for _, tt := range []struct {
		name string
		size int
		want string
	}{
		{"after the header", chunk, "a truncated stream"},
		{"inside a chunk's frame header", chunk + 3, "a truncated stream"},
		{"inside a chunk", chunk + 1000, "a truncated chunk"},
		{"between chunks", chunk + len(p.frames[0]), "a truncated stream"},
		{"inside the last chunk", trailer - 1, "a truncated chunk"},
		{"before the trailer", trailer, "no trailer"},
		{"inside the trailer's length", trailer + 2, "no trailer"},
		{"inside the trailer", len(file) - 1, "a truncated trailer"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := Check(bytes.NewReader(file[:tt.size])); !refused(err, tt.want) || !errors.Is(err, ErrFormat) {
				t.Errorf("Check = %v, want ErrFormat and %q", err, tt.want)
			}
			if _, err := Open(bytes.NewReader(file[:tt.size]), r.p256); !refused(err, tt.want) || !errors.Is(err, ErrFormat) {
				t.Errorf("Open = %v, want ErrFormat and %q", err, tt.want)
			}
		})
	}
	longer := append(bytes.Clone(file), '\n')
	if _, err := Check(bytes.NewReader(longer)); !refused(err, "bytes after the trailer") {
		t.Errorf("Check of a longer file = %v", err)
	}
	if _, err := Open(bytes.NewReader(longer), r.p256); !refused(err, "bytes after the trailer") {
		t.Errorf("Open of a longer file = %v", err)
	}
}

// TestHeaderNamesItsAnchorSetsDeployment refuses a backup whose header
// names another storeEpoch or server CA than the anchor set it carries,
// though the deployment's own online key signed it: a retirement record
// made from such a header would retire another deployment.
func TestHeaderNamesItsAnchorSetsDeployment(t *testing.T) {
	r, _ := newMemRig(t, 100)
	file, _ := r.take(t)
	c, err := Check(bytes.NewReader(file))
	if err != nil {
		t.Fatal(err)
	}
	for name, edit := range map[string]func(*Header){
		"storeEpoch": func(h *Header) { h.StoreEpoch = signed.Time{Time: h.StoreEpoch.Add(time.Second)} },
		"server CA":  func(h *Header) { h.ServerCAFingerprint = digestText(sum(nil)) },
	} {
		h := c.Header
		edit(&h)
		m := c.Manifest
		m.StoreEpoch = h.StoreEpoch
		env, err := signed.Sign(t.Context(), r.online(t), m)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := verifyManifest(h, m.HeaderDigest, env); !refused(err, "names another storeEpoch or server CA than its header") {
			t.Errorf("a header with another %s: %v", name, err)
		}
	}
}
