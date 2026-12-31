// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package estimate

import (
	"crypto/rand"
	"fmt"
	"io"
	"math"
	randv2 "math/rand/v2"
	"time"
	"unicode/utf8"
)

// blockBytes is how much text a sample of one KiB stands for: 16 KiB (target), or more
// where there is no time for so many samples
// (docs/architecture/06-ai-llm-gateway.md "Authoritative usage and estimates").
const blockBytes = 16 << 10

// samples counts the text of an Input that is not encoded whole. It cuts the text into
// blocks and encodes one KiB of each, which stands for all of the block. A lot decides
// which KiB that is, so no client can foresee it.
type samples struct {
	random *randv2.Rand
	// cost is how long the encoding of a sample takes, by the last few.
	cost time.Duration
	// size is how long the open block becomes, and seen how much of it has come, in
	// whole KiB.
	size, seen int64
	// next is the KiB that comes in, of which n bytes are there, and drawn the one of the
	// open block that the lot has fallen on.
	next, drawn *window
	n           int
}

// window is one KiB of text.
type window struct {
	text [step]byte
	// ends has a bit for each byte with which a part of the request ends.
	ends [step / 64]uint64
}

// begin starts the samples. What the text before them took says how long one takes.
func (in *Input) begin() error {
	start := in.clock.Now()
	in.counter.flush() // The piece that the limit cuts ends there.
	in.spend(start)
	random := in.options.Random
	if random == nil {
		random = rand.Reader
	}
	var seed [32]byte
	if _, err := io.ReadFull(random, seed[:]); err != nil {
		in.err = fmt.Errorf("estimate: the places of the samples: %w", err)
		return in.err
	}
	in.samples = &samples{
		random: randv2.New(randv2.NewChaCha8(seed)), //nolint:gosec // G404: ChaCha8 with a random seed is a cryptographic generator.
		cost:   (cpuBudget - in.cpu) * step / time.Duration(max(in.encoded, step)),
		next:   new(window),
		drawn:  new(window),
	}
	in.open()
	return nil
}

// open starts a block. The time left has to do for one sample of each block up to the end
// of the text, so where it is short the blocks are longer. Once it is spent, one last
// block takes all the rest.
func (in *Input) open() {
	s := in.samples
	s.seen, s.size = 0, math.MaxInt64
	if in.cpu > 0 {
		affordable := max(int64(in.cpu/max(s.cost, 1)), 1)
		s.size = max((in.left/affordable+step-1)/step*step, blockBytes)
	}
}

// sample counts text that is not encoded whole.
func (in *Input) sample(text []byte) error {
	if in.samples == nil && in.begin() != nil {
		return in.err
	}
	s := in.samples
	for {
		n := copy(s.next.text[s.n:], text)
		s.n, text = s.n+n, text[n:]
		if s.n < step {
			return nil
		}
		// The lot falls on the first KiB, then on the second with a chance of 1/2, on the
		// third with one of 1/3, and so on. So wherever the block ends, each of its KiB has
		// had the same chance.
		s.seen += step
		if s.random.Int64N(s.seen/step) == 0 {
			s.next, s.drawn = s.drawn, s.next
		}
		s.clear()
		if s.seen == s.size {
			if in.settle(); in.check() != nil {
				return in.err
			}
		}
	}
}

// clear makes room for the next KiB.
func (s *samples) clear() { s.n, s.next.ends = 0, [len(s.next.ends)]uint64{} }

// end marks that a part of the request ends here. The end of a KiB needs no mark.
func (s *samples) end() {
	if last := s.n - 1; last >= 0 {
		s.next.ends[last/64] |= 1 << (last % 64)
	}
}

// settle ends the open block: it encodes the sample and scales its count to the length of
// the block. A block of less than a KiB, as the last one may be, is encoded whole.
func (in *Input) settle() {
	s := in.samples
	if s == nil || in.err != nil || s.seen == 0 && s.n == 0 {
		return
	}
	of, from, to := s.next, 0, s.n
	if s.seen > 0 {
		of = s.drawn
		from, to = of.characters()
	}
	start, cpu, units := in.clock.Now(), in.cpu, in.counter.units
	of.write(in.counter, from, to)
	in.spend(start)
	s.cost = (3*s.cost + cpu - in.cpu) / 4
	block, sample := s.seen+int64(s.n), int64(to-from)
	in.counter.units = units + ((in.counter.units-units)*block+sample-1)/sample
	s.clear()
	in.open()
}

// characters returns where in w the first whole character starts and the last one ends.
func (w *window) characters() (from, to int) {
	for from < utf8.UTFMax-1 && !utf8.RuneStart(w.text[from]) {
		from++
	}
	last := step - 1
	for last > step-utf8.UTFMax && !utf8.RuneStart(w.text[last]) {
		last--
	}
	if utf8.FullRune(w.text[last:]) {
		return from, step
	}
	return from, last
}

// write has c count the bytes of w from the one at from to the one before to, and each
// part of the request there on its own.
func (w *window) write(c *counter, from, to int) {
	for i := from; i < to; i++ {
		if i == to-1 || w.ends[i/64]&(1<<(i%64)) != 0 {
			c.write(w.text[from : i+1])
			c.flush()
			from = i + 1
		}
	}
}
