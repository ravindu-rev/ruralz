// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand/v2"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/klauspost/compress/s2"
	"github.com/klauspost/compress/zstd"
	"github.com/pierrec/lz4/v4"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/messagingtest"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
)

// packed is a text as some client compresses it.
type packed struct {
	name  string
	codec codec
	src   []byte
}

// xerial is p in the frame that Kafka's own client writes around snappy, in blocks of
// so many bytes.
func xerial(p []byte, block int) []byte {
	all := []byte("\x82SNAPPY\x00\x00\x00\x00\x01\x00\x00\x00\x01")
	for some := range slices.Chunk(p, block) {
		short := s2.EncodeSnappy(nil, some)
		all = binary.BigEndian.AppendUint32(all, uint32(len(short))) //nolint:gosec // G115: a test has small ones.
		all = append(all, short...)
	}
	return all
}

// frame is p in a frame of LZ4 with those options.
func frame(t testing.TB, p []byte, options ...lz4.Option) []byte {
	t.Helper()
	var b bytes.Buffer
	w := lz4.NewWriter(&b)
	if err := errors.Join(w.Apply(options...), func() error { _, err := w.Write(p); return err }(), w.Close()); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// stream is p as a compressor of zstd writes it that does not know how much comes.
func stream(t testing.TB, p []byte) []byte {
	t.Helper()
	var b bytes.Buffer
	w, err := zstd.NewWriter(&b, zstd.WithEncoderConcurrency(1))
	if err != nil {
		t.Fatal(err)
	}
	for some := range slices.Chunk(p, 1000) {
		if _, err := w.Write(some); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(w.Flush(), w.Close()); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// packs returns p as all the clients compress it.
func packs(t testing.TB, p []byte) []packed {
	t.Helper()
	half := len(p) / 2
	two := func(f func(p []byte) []byte) []byte { return append(f(p[:half]), f(p[half:])...) }
	plain := func(c codec) func(p []byte) []byte { return func(p []byte) []byte { return squeeze(t, c, p) } }
	skipped := []byte{0x53, 0x2A, 0x4D, 0x18, 3, 0, 0, 0, 1, 2, 3}
	wrongHead := frame(t, p)
	wrongHead[6]++
	return []packed{
		{"gzip", gzipped, squeeze(t, gzipped, p)},
		{"gzip in two parts", gzipped, two(plain(gzipped))},
		{"snappy", snappy, squeeze(t, snappy, p)},
		{"snappy of Kafka's own client", snappy, xerial(p, 32<<10)},
		{"LZ4", lz4ed, squeeze(t, lz4ed, p)},
		{"LZ4 in two frames", lz4ed, two(plain(lz4ed))},
		{"LZ4 in small blocks", lz4ed, frame(t, p, lz4.BlockSizeOption(lz4.Block64Kb))},
		{"LZ4 with everything in its head", lz4ed, frame(t, p, lz4.BlockSizeOption(lz4.Block256Kb), lz4.BlockChecksumOption(true), lz4.ChecksumOption(true), lz4.SizeOption(uint64(len(p))))},
		{"LZ4 without a checksum", lz4ed, frame(t, p, lz4.ChecksumOption(false))},
		{"LZ4 with the wrong head of old clients", lz4ed, wrongHead},
		{"LZ4 behind a frame without content", lz4ed, append(slices.Clone(skipped), squeeze(t, lz4ed, p)...)},
		{"zstd", zstded, squeeze(t, zstded, p)},
		{"zstd of Kafka's own client", zstded, stream(t, p)},
		{"zstd in two frames", zstded, two(plain(zstded))},
		{"zstd in two frames of which one says its size", zstded, append(squeeze(t, zstded, p[:half]), stream(t, p[half:])...)},
		{"zstd behind a frame without content", zstded, append(slices.Clone(skipped), squeeze(t, zstded, p)...)},
	}
}

// noiseOf returns n bytes that do not compress, others for each seed.
func noiseOf(seed uint64, n int) []byte {
	r := rand.New(rand.NewPCG(seed, 1)) //nolint:gosec // G404: a test has the same ones each time.
	p := make([]byte, 0, n+8)
	for len(p) < n {
		p = binary.LittleEndian.AppendUint64(p, r.Uint64())
	}
	return p[:n]
}

// texts of a few kinds: one that compresses well, one that does not at all, and one
// that is both.
func samples() map[string][]byte {
	random := noiseOf(1, 300_000)
	return map[string][]byte{
		"a short one":                         []byte("a value"),
		"one byte":                            {7},
		"one that does not compress":          random,
		"one that compresses well":            []byte(strings.Repeat("the same again, ", 60_000)),
		"one that is both, one after another": slices.Concat(random, make([]byte, 300_000), random[:1000]),
	}
}

// TestUnpack checks that what any client has compressed comes out as it was, in no
// more room than there is, and that the room that it needs is known before.
func TestUnpack(t *testing.T) {
	u := &unpacker{}
	defer u.close()
	for name, text := range samples() {
		for _, p := range packs(t, text) {
			t.Run(p.name+", "+name, func(t *testing.T) {
				n, most, err := unpackedSize(p.codec, p.src)
				if err != nil || most < int64(len(text)) || n != 0 && n > most {
					t.Fatalf("unpackedSize = %d, %d, %v, want at most %d", n, most, err, len(text))
				}
				if (p.codec == snappy || p.codec == lz4ed) && (n != int64(len(text)) || most != n) {
					t.Errorf("unpackedSize = %d, %d, want %d", n, most, len(text))
				}
				got, err := u.unpack(p.codec, make([]byte, 0, len(text)), p.src)
				if err != nil || !bytes.Equal(got, text) {
					t.Fatalf("unpack = %d bytes, %v, want the %d that they were", len(got), err, len(text))
				}
				if got, err := u.unpack(p.codec, make([]byte, 0, len(text)-1), p.src); !errors.Is(err, errFull) || len(got) > len(text)-1 {
					t.Errorf("unpack into too little room = %d bytes, %v, want %v", len(got), err, errFull)
				}
			})
		}
	}
	t.Run("nothing", func(t *testing.T) {
		for _, p := range packs(t, nil) {
			if got, err := u.unpack(p.codec, nil, p.src); err != nil || len(got) > 0 {
				t.Errorf("%s: unpack = %d bytes, %v, want none", p.name, len(got), err)
			}
		}
	})
}

// TestLinkedBlocks checks a frame of LZ4 whose blocks refer to those before them.
func TestLinkedBlocks(t *testing.T) {
	block := func(stored bool, p ...byte) []byte {
		n := uint32(len(p)) //nolint:gosec // G115: a test has small ones.
		if stored {
			n |= 1 << 31
		}
		return append(binary.LittleEndian.AppendUint32(nil, n), p...)
	}
	// 8 bytes from 8 bytes before, and then others as they are.
	second := []byte{0x04, 8, 0, 0x50, 'v', 'w', 'x', 'y', 'z'}
	src := slices.Concat([]byte{0x04, 0x22, 0x4D, 0x18, 0x40, 0x40, 0}, block(true, []byte("abcdefgh")...), block(false, second...), block(false, second...), make([]byte, 4))
	const want = "abcdefgh" + "abcdefghvwxyz" + "fghvwxyzvwxyz"
	n, most, err := unpackedSize(lz4ed, src)
	if n != int64(len(want)) || most != n || err != nil {
		t.Errorf("unpackedSize = %d, %d, %v, want %d", n, most, err, len(want))
	}
	got, err := (&unpacker{}).unpack(lz4ed, make([]byte, 0, len(want)), src)
	if string(got) != want || err != nil {
		t.Errorf("unpack = %q, %v, want %q", got, err, want)
	}
}

// TestBlockLargerThanItsFrame checks that a block of LZ4 which becomes more than the head
// of its frame allows is damaged, and takes nothing.
func TestBlockLargerThanItsFrame(t *testing.T) {
	for _, stored := range []bool{false, true} {
		t.Run(fmt.Sprintf("as it is: %t", stored), func(t *testing.T) {
			// One byte again and again, and five as they are: 64 KiB in all, and then one more.
			block := func(more byte) []byte {
				p := slices.Concat([]byte{0x1F, 'a', 1, 0}, bytes.Repeat([]byte{255}, 256), []byte{231 + more}, []byte{0x50, 'v', 'w', 'x', 'y', 'z'})
				size := uint32(len(p)) //nolint:gosec // G115: a small one.
				if stored {
					p = make([]byte, 64<<10+int(more))
					size = 1<<31 | uint32(len(p)) //nolint:gosec // G115: see above.
				}
				return slices.Concat([]byte{0x04, 0x22, 0x4D, 0x18, 0x60, 0x40, 0}, binary.LittleEndian.AppendUint32(nil, size), p, make([]byte, 4))
			}
			u, room := &unpacker{}, make([]byte, 0, 1<<20)
			if n, _, err := unpackedSize(lz4ed, block(0)); n != 64<<10 || err != nil {
				t.Errorf("unpackedSize = %d, %v, want %d", n, err, 64<<10)
			}
			if got, err := u.unpack(lz4ed, room, block(0)); len(got) != 64<<10 || err != nil {
				t.Errorf("unpack = %d bytes, %v, want %d", len(got), err, 64<<10)
			}
			if _, _, err := unpackedSize(lz4ed, block(1)); !errors.Is(err, errBroken) {
				t.Errorf("unpackedSize = %v for one byte more, want %v", err, errBroken)
			}
			if got, err := u.unpack(lz4ed, room, block(1)); len(got) > 0 || !errors.Is(err, errBroken) {
				t.Errorf("unpack = %d bytes, %v for one byte more, want %v", len(got), err, errBroken)
			}
		})
	}
}

// TestFrameLargerThanItsBlocks checks that a frame of zstd which says that it has more
// bytes than its blocks can become is damaged, and that one which has less is taken as large
// as it says.
func TestFrameLargerThanItsBlocks(t *testing.T) {
	// The size of the content takes one byte, and is followed by blocks of bytes as they are,
	// of one byte again and again, and the last one.
	frame := func(size byte) []byte {
		return slices.Concat([]byte{0x28, 0xB5, 0x2F, 0xFD, 0x20, size}, []byte{2 << 3, 0, 0, 'a', 'b'}, []byte{5<<3 | 1<<1, 0, 0, 'c'}, []byte{1<<3 | 1, 0, 0, 'd'})
	}
	const text = "abcccccd"
	u := &unpacker{}
	defer u.close()
	n, most, err := unpackedSize(zstded, frame(byte(len(text))))
	if n != int64(len(text)) || most != n || err != nil {
		t.Errorf("unpackedSize = %d, %d, %v, want %d", n, most, err, len(text))
	}
	if got, err := u.unpack(zstded, make([]byte, 0, len(text)), frame(byte(len(text)))); string(got) != text || err != nil {
		t.Errorf("unpack = %q, %v, want %q", got, err, text)
	}
	for _, more := range []byte{byte(len(text)) + 1, 255} {
		if n, most, err := unpackedSize(zstded, frame(more)); !errors.Is(err, errBroken) {
			t.Errorf("unpackedSize = %d, %d, %v of a frame that says %d, want %v", n, most, err, more, errBroken)
		}
		if got, err := u.unpack(zstded, make([]byte, 0, 1<<10), frame(more)); err == nil || errors.Is(err, errFull) {
			t.Errorf("unpack = %q, %v of a frame that says %d, want that it is damaged", got, err, more)
		}
	}
	less := frame(byte(len(text)) - 1)
	if n, most, err := unpackedSize(zstded, less); n != int64(len(text))-1 || most != n || err != nil {
		t.Errorf("unpackedSize = %d, %d, %v, want %d", n, most, err, len(text)-1)
	}
	if got, err := u.unpack(zstded, make([]byte, 0, 1<<10), less); err == nil {
		t.Errorf("unpack = %q of a frame that says one byte less, want that it is damaged", got)
	}
}

// zeros are so many bytes of zero as each codec compresses them, which is a few KiB
// for 100 MiB where the codec allows that.
func zeros(t testing.TB, n int) []packed {
	t.Helper()
	p := make([]byte, n)
	// The head of snappy says what it likes.
	liar := append(binary.AppendUvarint(nil, uint64(n)), 0, 'a') //nolint:gosec // G115: a length.
	return []packed{
		{"gzip", gzipped, squeeze(t, gzipped, p)},
		{"snappy", snappy, liar},
		{"snappy of Kafka's own client", snappy, xerial(p, 32<<10)},
		{"LZ4", lz4ed, squeeze(t, lz4ed, p)},
		{"zstd", zstded, squeeze(t, zstded, p)},
		{"zstd of Kafka's own client", zstded, stream(t, p)},
	}
}

// spends returns how many bytes f allocates.
func spends(f func()) int64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	f()
	runtime.ReadMemStats(&after)
	return int64(after.TotalAlloc - before.TotalAlloc) //nolint:gosec // G115: a test takes little.
}

// TestUnpackBomb checks that a few bytes which become 100 MiB take no more memory
// than there is for them.
func TestUnpackBomb(t *testing.T) {
	const size, room = 100 << 20, 1 << 20
	for _, p := range zeros(t, size) {
		t.Run(p.name, func(t *testing.T) {
			u := &unpacker{}
			defer u.close()
			var (
				most int64
				err  error
			)
			if got := spends(func() { _, most, err = unpackedSize(p.codec, p.src) }); got > 64<<10 {
				t.Errorf("it takes %d bytes to learn the size", got)
			}
			if most < size || err != nil {
				t.Errorf("unpackedSize = at most %d, %v, want at least %d", most, err, size)
			}
			dst := make([]byte, 0, room)
			if got := spends(func() { dst, err = u.unpack(p.codec, dst, p.src) }); got > 2<<20 {
				t.Errorf("unpack takes %d bytes beside the room of %d", got, room)
			}
			if !errors.Is(err, errFull) || cap(dst) > room {
				t.Errorf("unpack = %d bytes in a room of %d, %v, want %v", len(dst), cap(dst), err, errFull)
			}
		})
	}
}

// TestUnpackDamaged checks that no byte of a compressed batch makes the consumer
// panic, read beyond the batch or take more room than there is.
func TestUnpackDamaged(t *testing.T) {
	text := []byte(strings.Repeat("the same again, ", 20) + "and another end")
	const room = 1000
	u := &unpacker{}
	defer u.close()
	for _, p := range packs(t, text) {
		check := func(what string, src []byte) {
			t.Helper()
			defer func() {
				if v := recover(); v != nil {
					t.Fatalf("%s, %s: %v", p.name, what, goroutine.Recovered(v))
				}
			}()
			n, most, err := unpackedSize(p.codec, src)
			if n < 0 || n > most && err == nil {
				t.Errorf("%s, %s: unpackedSize = %d, %d", p.name, what, n, most)
			}
			got, err := u.unpack(p.codec, make([]byte, 0, room), src)
			if len(got) > room || cap(got) > room && err == nil {
				t.Errorf("%s, %s: unpack = %d bytes in a room of %d", p.name, what, len(got), cap(got))
			}
		}
		for i := range p.src {
			check(fmt.Sprintf("%d bytes", i), p.src[:i])
			for _, x := range []byte{0x00, 0x01, 0x7F, 0x80, 0xFF, p.src[i] + 1, p.src[i] - 1} {
				bad := slices.Clone(p.src)
				bad[i] = x
				check(fmt.Sprintf("byte %d = %#x", i, x), bad)
			}
		}
		// It can be used again after all that.
		if got, err := u.unpack(p.codec, make([]byte, 0, room), p.src); err != nil || !bytes.Equal(got, text) {
			t.Errorf("%s: unpack = %q, %v after damaged ones", p.name, got, err)
		}
	}
	if _, err := u.unpack(7, nil, text); err == nil {
		t.Error("unpack takes a codec that there is none of")
	}
}

// TestPress checks that a panic while a batch is unpacked is an error of the batch of
// which the client tells once, and that the next one is unpacked all the same.
func TestPress(t *testing.T) {
	p := press{set: &messaging.Connection{}}
	defer p.close()
	panics := messagingtest.Hear(p.set)
	src := squeeze(t, gzipped, []byte("a value"))
	_, err := p.unpack(gzipped, src, -1) // It panics for want of room.
	if _, fell := errors.AsType[goroutine.Fault](err); !fell || panics.Count() != 1 {
		t.Errorf("unpack = %v, and the client told of %d panics, want the panic, once", err, panics.Count())
	}
	if got, err := p.unpack(gzipped, src, 7); string(got) != "a value" || err != nil {
		t.Errorf("unpack = %q, %v after a panic", got, err)
	}
}
