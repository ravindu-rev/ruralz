// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"github.com/klauspost/compress/gzip"
	"github.com/klauspost/compress/s2"
	"github.com/klauspost/compress/zstd"
	"github.com/pierrec/lz4/v4"
)

// codec is how the records of a batch are compressed, by its number in the
// attributes of the batch.
type codec uint8

const (
	uncompressed codec = iota
	gzipped
	snappy
	lz4ed
	zstded
	// codecs is how many of them there are. Kafka has room for eight.
	codecs
)

const (
	// lz4Magic begins a frame of LZ4, and lz4Skip, with any number in its last four
	// bits, one without content.
	lz4Magic = 0x184D2204
	lz4Skip  = 0x184D2A50
	// lz4Window is how far back a block of LZ4 refers.
	lz4Window = 64 << 10
	// maxDeflate is how many bytes one byte of gzip becomes at most, and maxBlock
	// how many a block of zstd does.
	maxDeflate = 1032
	maxBlock   = 128 << 10
)

var (
	// errFull is the error of a batch that takes more room unpacked than it got.
	errFull = errors.New("the batch is larger unpacked")
	// errBroken is the error of a batch that does not follow its format.
	errBroken = errors.New("the compressed records are damaged")
)

// unpacker unpacks the records of batches, one batch at a time. It never takes
// more room for them than its caller has for it. What it keeps between two batches
// is the same for any of them: 40 KiB for gzip and up to 1 MiB for zstd.
type unpacker struct {
	src  bytes.Reader
	gzip gzip.Reader
	zstd *zstd.Decoder
}

// unpackedSize returns how many bytes src becomes as far as it says so, zero where
// it does not, and how many at most. Snappy and LZ4 always say it. What gzip says
// is the size of its last part, mostly the only one.
func unpackedSize(c codec, src []byte) (n, most int64, err error) {
	switch c {
	case gzipped:
		if len(src) < 4 {
			return 0, 0, errBroken
		}
		most = maxDeflate * int64(len(src))
		return min(int64(binary.LittleEndian.Uint32(src[len(src)-4:])), most), most, nil
	case snappy:
		err = eachSnappy(src, func(block []byte) error {
			size, err := s2.DecodedLen(block)
			n += int64(size)
			return err
		})
		return n, n, err
	case lz4ed:
		err = eachLZ4(src, func(b lz4Block) error {
			size, err := b.size()
			n += size
			return err
		})
		return n, n, err
	case zstded:
		return zstdSize(src)
	default:
		return int64(len(src)), int64(len(src)), nil
	}
}

// zstdSize is unpackedSize for zstd. Where the compressor did not know the size
// before it began, as that of Kafka's own client, the blocks of a frame tell how
// large it is at most. A frame that says more than that is damaged.
func zstdSize(src []byte) (n, most int64, err error) {
	told := true
	for len(src) > 0 {
		var h zstd.Header
		if err := h.Decode(src); err != nil {
			return 0, 0, err
		}
		src = src[h.HeaderSize:]
		if h.Skippable {
			if uint64(h.SkippableSize) > uint64(len(src)) {
				return 0, 0, errBroken
			}
			src = src[h.SkippableSize:]
			continue
		}
		var frame uint64
		for last := false; !last; {
			if len(src) < 3 {
				return 0, 0, errBroken
			}
			block := uint32(src[0]) | uint32(src[1])<<8 | uint32(src[2])<<16
			src = src[3:]
			last = block&1 != 0
			size := uint64(block >> 3)
			becomes := size
			switch block >> 1 & 3 {
			case 0:
			case 1: // one byte, so many times
				size = 1
			case 2:
				becomes = maxBlock
			default:
				return 0, 0, errBroken
			}
			if size > uint64(len(src)) {
				return 0, 0, errBroken
			}
			src = src[size:]
			frame += becomes
		}
		if h.HasCheckSum {
			if len(src) < 4 {
				return 0, 0, errBroken
			}
			src = src[4:]
		}
		if told = told && h.HasFCS; h.HasFCS {
			if h.FrameContentSize > frame {
				return 0, 0, errBroken
			}
			frame = h.FrameContentSize
		}
		most += int64(frame)
	}
	if told {
		n = most
	}
	return n, most, nil
}

// unpack unpacks src into dst, which has no content, and returns it, or errFull
// where its capacity does not do.
func (u *unpacker) unpack(c codec, dst, src []byte) ([]byte, error) {
	switch c {
	case gzipped:
		return u.gunzip(dst, src)
	case snappy:
		err := eachSnappy(src, func(block []byte) error {
			n, err := s2.DecodedLen(block)
			if err != nil {
				return err
			}
			if n > cap(dst)-len(dst) {
				return errFull
			}
			all := dst[:len(dst)+n]
			if _, err := s2.Decode(all[len(dst):], block); err != nil {
				return err
			}
			dst = all
			return nil
		})
		return dst, err
	case lz4ed:
		err := eachLZ4(src, func(b lz4Block) (err error) {
			dst, err = b.unpack(dst)
			return err
		})
		return dst, err
	case zstded:
		if u.zstd == nil {
			z, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecoderLowmem(true), zstd.WithDecodeAllCapLimit(true))
			if err != nil {
				return dst, err
			}
			u.zstd = z
		}
		all, err := u.zstd.DecodeAll(src, dst)
		if errors.Is(err, zstd.ErrDecoderSizeExceeded) {
			err = errFull
		}
		return all, err
	default:
		return dst, fmt.Errorf("%w: there is no codec %d", errBroken, c)
	}
}

// close ends the unpacker, which no batch comes to any more.
func (u *unpacker) close() {
	if u.zstd != nil {
		u.zstd.Close()
	}
}

func (u *unpacker) gunzip(dst, src []byte) ([]byte, error) {
	u.src.Reset(src)
	defer u.src.Reset(nil)
	if err := u.gzip.Reset(&u.src); err != nil {
		return dst, err
	}
	// beyond has room for a byte more than there is, which may not come.
	var beyond [1]byte
	for {
		to := dst[len(dst):cap(dst)]
		if len(to) == 0 {
			to = beyond[:]
		}
		n, err := u.gzip.Read(to)
		if n > cap(dst)-len(dst) {
			return dst, errFull
		}
		dst = dst[:len(dst)+n]
		if errors.Is(err, io.EOF) {
			return dst, nil
		}
		if err != nil {
			return dst, err
		}
	}
}

// eachSnappy calls f with each block of snappy in src: the one that it is, or those
// of the frame that Kafka's own client writes.
func eachSnappy(src []byte, f func(block []byte) error) error {
	const head = 8 + 4 + 4 // the prefix, the version and the oldest version that can read it
	if !bytes.HasPrefix(src, []byte("\x82SNAPPY\x00")) || len(src) < head {
		return f(src)
	}
	for src = src[head:]; len(src) > 0; {
		if len(src) < 4 {
			return errBroken
		}
		n := uint64(binary.BigEndian.Uint32(src))
		if src = src[4:]; n > uint64(len(src)) {
			return errBroken
		}
		if err := f(src[:n]); err != nil {
			return err
		}
		src = src[n:]
	}
	return nil
}

// lz4Block is one block of a frame of LZ4.
type lz4Block struct {
	data []byte
	// stored says that data is not compressed.
	stored bool
	// most is how many bytes a block of the frame becomes at most.
	most int64
	// first says that it begins its frame, and linked that it may refer to the
	// blocks before it.
	first, linked bool
}

// eachLZ4 calls f with each block of the frames in src. It leaves the checksums
// aside: the one of the batch covers all of src, and that of a frame's head is
// wrong in what the clients before Kafka 0.10 wrote.
func eachLZ4(src []byte, f func(b lz4Block) error) error {
	le := binary.LittleEndian
	for n := 0; len(src) > 0; n++ {
		if len(src) < 7 {
			return errBroken
		}
		magic, flags, sizes := le.Uint32(src), src[4], src[5]
		if magic&^0xF == lz4Skip {
			if len(src) < 8 {
				return errBroken
			}
			size := int64(le.Uint32(src[4:]))
			if src = src[8:]; size > int64(len(src)) {
				return errBroken
			}
			src = src[size:]
			continue
		}
		if magic != lz4Magic || flags>>6 != 1 || sizes>>4&7 < 4 {
			return errBroken
		}
		head := 7
		if flags&8 != 0 { // the size of the content
			head += 8
		}
		if flags&1 != 0 { // the number of a dictionary
			head += 4
		}
		if len(src) < head {
			return errBroken
		}
		src = src[head:]
		b := lz4Block{most: 1 << (8 + 2*(sizes>>4&7)), first: true, linked: flags&32 == 0}
		for {
			if len(src) < 4 {
				return errBroken
			}
			size := le.Uint32(src)
			src = src[4:]
			if size == 0 {
				break
			}
			b.stored, size = size>>31 == 1, size&(1<<31-1)
			if uint64(size) > uint64(len(src)) {
				return errBroken
			}
			b.data, src = src[:size], src[size:]
			if err := f(b); err != nil {
				return err
			}
			b.first = false
			if flags&16 != 0 { // the checksum of the block
				if len(src) < 4 {
					return errBroken
				}
				src = src[4:]
			}
		}
		if flags&4 != 0 { // the checksum of the content
			if len(src) < 4 {
				return errBroken
			}
			src = src[4:]
		}
	}
	return nil
}

// size returns how many bytes b becomes.
func (b lz4Block) size() (int64, error) {
	if b.stored {
		return int64(len(b.data)), b.fits(int64(len(b.data)))
	}
	var n int64
	p := b.data
	// length adds what follows a length of 15 in a token.
	length := func(nibble byte) bool {
		n += int64(nibble)
		for more := nibble == 15; more; {
			if len(p) == 0 {
				return false
			}
			n += int64(p[0])
			more = p[0] == 255
			p = p[1:]
		}
		return true
	}
	for len(p) > 0 {
		token := p[0]
		p = p[1:]
		before := n
		if !length(token >> 4) {
			return 0, errBroken
		}
		literals := n - before
		if literals > int64(len(p)) {
			return 0, errBroken
		}
		if p = p[literals:]; len(p) == 0 {
			break // The last sequence refers to nothing.
		}
		if len(p) < 2 {
			return 0, errBroken
		}
		p = p[2:]
		n += 4
		if !length(token & 15) {
			return 0, errBroken
		}
	}
	return n, b.fits(n)
}

func (b lz4Block) fits(n int64) error {
	if n > b.most {
		return errBroken
	}
	return nil
}

// unpack appends b unpacked to dst, which holds what came before it.
func (b lz4Block) unpack(dst []byte) ([]byte, error) {
	n, err := b.size()
	if err != nil {
		return dst, err
	}
	if n > int64(cap(dst)-len(dst)) {
		return dst, errFull
	}
	all := dst[:len(dst)+int(n)]
	to := all[len(dst):]
	if b.stored {
		copy(to, b.data)
		return all, nil
	}
	var got int
	if b.linked && !b.first {
		got, err = lz4.UncompressBlockWithDict(b.data, to, dst[max(0, len(dst)-lz4Window):])
	} else {
		got, err = lz4.UncompressBlock(b.data, to)
	}
	if err == nil && got != len(to) {
		err = errBroken
	}
	return all, err
}
