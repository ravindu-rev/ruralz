// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
)

// gzipped is text as gzip compresses it.
func gzipped(t testing.TB, text string) string {
	t.Helper()
	var b bytes.Buffer
	z, err := gzip.NewWriterLevel(&b, gzip.BestCompression)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(z, text); err != nil {
		t.Fatal(err)
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// archived is a tar archive of the file name, which holds text.
func archived(t testing.TB, name, text string) string {
	t.Helper()
	var b bytes.Buffer
	w := tar.NewWriter(&b)
	if err := w.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(text))}); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(w, text); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// TestCostGzipBreaksOff: a compressed log that is cut off anywhere, as by a
// copy that did not end, exits 2 without totals, since those of its first
// part would look whole. So does one that was damaged.
func TestCostGzipBreaksOff(t *testing.T) {
	const cutOff, damaged = "its gzip data breaks off in the middle", "its gzip data is damaged"
	whole := gzipped(t, costLog(t))
	want := func(t *testing.T, what, log, reason string) {
		t.Helper()
		for how, src := range map[string]io.Reader{"at once": strings.NewReader(log), "byte by byte": iotest.OneByteReader(strings.NewReader(log))} {
			runWith(t, Options{Stdin: src}, nil, "ai", "cost").want(t, what+", read "+how, command.ExitNoResult, "",
				"ruralz ai cost: cannot read standard input: "+reason+"\n")
		}
	}
	// Two bytes are the least that tells a compressed file.
	for n := 2; n < len(whole); n++ {
		want(t, "cut", whole[:n], cutOff)
	}
	want(t, "a second part that is cut", whole+whole[:len(whole)-1], cutOff)
	want(t, "text behind the data", whole+costLog(t), damaged)
	want(t, "another method of compression", "\x1f\x8b\x07"+whole[3:], damaged)
	for name, at := range map[string]int{"checksum": len(whole) - 8, "length": len(whole) - 1} {
		b := []byte(whole)
		b[at] ^= 1
		want(t, "a wrong "+name, string(b), damaged)
	}
	// The first three bits of the data name a kind of block that there is not.
	want(t, "a broken block", whole[:10]+"\x07"+whole[11:], damaged)

	path := writeFile(t, "access.log.gz", whole[:len(whole)/2])
	run(t, nil, "ai", "cost", writeFile(t, "good.log", costLog(t)), path).want(t, "a file that is cut", command.ExitNoResult, "",
		"ruralz ai cost: cannot read "+path+": "+cutOff+"\n")
}

// TestCostGzipReadFails: a read that fails below the compressed data keeps
// its own reason.
func TestCostGzipReadFails(t *testing.T) {
	whole := gzipped(t, costLog(t))
	for name, src := range map[string]io.Reader{
		"in the header": io.MultiReader(strings.NewReader(whole[:5]), iotest.ErrReader(errFull)),
		"in the data":   io.MultiReader(strings.NewReader(whole[:len(whole)/2]), iotest.ErrReader(errFull)),
		"at the end":    io.MultiReader(strings.NewReader(whole), iotest.ErrReader(errFull)),
	} {
		runWith(t, Options{Stdin: src}, nil, "ai", "cost").want(t, name, command.ExitNoResult, "",
			"ruralz ai cost: cannot read standard input: no space left on device\n")
	}
}

// noise returns n bytes, the same in every run, that do not compress.
func noise(n int) string {
	b := make([]byte, n)
	_, _ = rand.NewChaCha8([32]byte{}).Read(b) // It never fails.
	return string(b)
}

// again is a file that holds part again and again: n times, or without end
// when n is negative. read counts the bytes that were read of it, and probe,
// when it is set, runs at the start of each part.
type again struct {
	part  string
	n     int
	rest  string
	read  int64
	probe func()
}

func (a *again) Read(p []byte) (int, error) {
	if a.rest == "" {
		if a.n == 0 {
			return 0, io.EOF
		}
		a.n--
		a.rest = a.part
		if a.probe != nil {
			a.probe()
		}
	}
	n := copy(p, a.rest)
	a.rest = a.rest[n:]
	a.read += int64(n)
	return n, nil
}

// TestCostGzipEndless: compressed data that unpacks to far more than a log
// does ends the command once 64 MiB are unpacked, whether or not there is an
// end to it.
func TestCostGzipEndless(t *testing.T) {
	const reason = "it unpacks to more than 250 times its size, as no access log does"
	src := &again{part: gzipped(t, strings.Repeat("x", 1<<20)), n: -1}
	runWith(t, Options{Stdin: src}, nil, "ai", "cost").want(t, "data without end", command.ExitNoResult, "",
		"ruralz ai cost: cannot read standard input: "+reason+"\n")
	if most := int64(65*len(src.part) + windowBytes); src.read > most {
		t.Errorf("the command read %d bytes of the data, want at most %d, which unpack to 65 MiB", src.read, most)
	}
	path := writeFile(t, "access.log.gz", strings.Repeat(src.part, 65))
	run(t, nil, "ai", "cost", path).want(t, "a file", command.ExitNoResult, "", "ruralz ai cost: cannot read "+path+": "+reason+"\n")
}

// TestGunzipBounds: the text may have 64 MiB however well it was compressed,
// and beyond that 250 times the size that the compressed log had so far.
func TestGunzipBounds(t *testing.T) {
	const mib = 1 << 20
	dense := gzipped(t, strings.Repeat("x", mib))
	// Noise does not compress, so it adds as much to both sizes.
	loose := gzipped(t, noise(8<<10)+strings.Repeat("x", mib-8<<10))
	if r := mib / len(dense); r <= maxRatio {
		t.Fatalf("the dense part unpacks to %d times its size, want more than %d", r, maxRatio)
	}
	if r := mib / len(loose); r >= maxRatio || r < 50 {
		t.Fatalf("the loose part unpacks to %d times its size, want from 50 up to %d", r, maxRatio)
	}
	for _, tt := range []struct {
		name string
		log  *again
		// text is how much is read before the bound, or the whole of it.
		text int64
		err  error
	}{
		{"64 MiB of dense data", &again{part: dense, n: 64}, 64 * mib, nil},
		{"more dense data", &again{part: dense, n: 65}, 64 * mib, errEndless},
		{"more loose data", &again{part: loose, n: 80}, 80 * mib, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			text, err := gunzip(tt.log)
			if err != nil {
				t.Fatal(err)
			}
			n, err := io.Copy(io.Discard, text)
			if !errors.Is(err, tt.err) || n > tt.text || n < tt.text-mib {
				t.Errorf("read %d bytes of text, %v, want %d and %v", n, err, tt.text, tt.err)
			}
		})
	}
}

// TestGzipDocument holds the bounds that the CLI reference states to those
// of the command.
func TestGzipDocument(t *testing.T) {
	want := fmt.Sprintf("unpacks to more than %d MiB and more than %d times its own size (target)", freeText>>20, maxRatio)
	if !strings.Contains(section(t, referenceDoc, "AI verbs in detail"), want) {
		t.Errorf("%s does not say that a log is refused which %s", referenceDoc, want)
	}
}

// TestReadGzipMemory: a compressed log takes as little memory as a plain
// one, however long its text is.
func TestReadGzipMemory(t *testing.T) {
	const lines, parts, id = 10_000, 10, "4bf92f3577b34da6a3ce929d0e0e4736"
	line := consumerLine("acme", call(t, 2000, 512, "0.01368")) + "\n" + processLine + "\n"
	if !strings.Contains(line, id) {
		t.Fatalf("no trace ID %s in %s", id, line)
	}
	var part strings.Builder
	for ids := hex.EncodeToString([]byte(noise(lines * len(id) / 2))); ids != ""; ids = ids[len(id):] {
		part.WriteString(strings.Replace(line, id, ids[:len(id)], 1))
	}
	size := part.Len()
	var peak uint64
	probes := 0
	src := &again{part: gzipped(t, part.String()), n: parts, probe: func() {
		peak = max(peak, heapInUse())
		probes++
	}}
	part.Reset()
	before := heapInUse()
	log, totals := &accessLog{}, newTotals("")
	if err := log.read(t.Context(), "access.log.gz", src, totals.add); err != nil {
		t.Fatal(err)
	}
	if totals.requests != lines*parts || log.skipped != lines*parts || log.damaged != 0 {
		t.Errorf("read %d requests, skipped %d lines and found %d damaged, want %d, %d and none", totals.requests, log.skipped, log.damaged, lines*parts, lines*parts)
	}
	if probes != parts || peak > before+2<<20 {
		t.Errorf("reading %d MiB of compressed text takes %d KiB where %d KiB were in use before it, at one of %d probes; want at most 2 MiB more",
			size*parts>>20, peak>>10, before>>10, probes)
	}
}
