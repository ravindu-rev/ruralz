// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"bytes"
	"errors"
	"io"
	"iter"
	"time"
)

const (
	// windowBytes is how much of the log is read at once.
	windowBytes = 64 << 10
	// headBytes is how much of the log tells what kind of file it is.
	headBytes = 512
	// prefixBytes is how much of a line is searched for the prefix of a
	// kubelet's log file. It takes up to 45 bytes, and more only with tags
	// that Kubernetes does not define yet.
	prefixBytes = 128
)

// window reads a log through a buffer of fixed size: line by line, and each
// line in pieces, so that no line is ever held whole.
type window struct {
	src io.Reader
	// buf holds from pos to end what was read of src and not yet returned.
	buf      []byte
	pos, end int
	// err is why src gives no more, io.EOF at its end.
	err error
	// line is the number of the line being read, from 1, and more says that
	// it may have another piece.
	line int64
	more bool
}

// start reads the first bytes of the log, unpacks one that is compressed
// with gzip, leaves out a byte order mark and refuses a log that is no UTF-8
// text, whose records the command would otherwise skip as lines of another
// kind.
func (w *window) start() error {
	head, err := w.head()
	if err == nil && isGzip(head) {
		head, err = w.unpack()
	}
	if err != nil {
		return err
	}
	from := func(i int) []byte { return head[min(i, len(head)):] }
	zstd := []byte{0x28, 0xb5, 0x2f, 0xfd}
	switch {
	case isGzip(head):
		return errors.New("it is compressed with gzip twice: decompress it first")
	// The Collector's file exporter puts the length of a compressed batch,
	// four bytes, before it.
	case bytes.HasPrefix(head, zstd), bytes.HasPrefix(from(4), zstd):
		return errors.New("it is compressed with zstd: decompress it first")
	case bytes.HasPrefix(head, []byte{0xff, 0xfe}), bytes.HasPrefix(head, []byte{0xfe, 0xff}):
		return errors.New("it is UTF-16 text: convert it to UTF-8 first")
	// The first record of each file in an archive would be lost behind its
	// header.
	case bytes.HasPrefix(from(257), []byte("ustar")) && bytes.IndexByte(head, 0) >= 0:
		return errors.New("it is a tar archive: unpack it first")
	case bytes.IndexByte(head[:min(8, len(head))], 0) >= 0:
		return errors.New("it is binary, not lines of JSON")
	case bytes.HasPrefix(head, []byte("\ufeff")):
		w.pos = len("\ufeff")
	}
	return nil
}

// head reads the first part of the log into the buffer and returns its first
// bytes.
func (w *window) head() ([]byte, error) {
	n, err := io.ReadAtLeast(w.src, w.buf, headBytes)
	switch {
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		w.err = io.EOF
	case err != nil:
		return nil, err
	}
	w.end = n
	return w.buf[:min(n, headBytes)], nil
}

// unpack goes on with the text of the gzip data that the log holds, whose
// first part is in the buffer, and returns the first bytes of that text.
func (w *window) unpack() ([]byte, error) {
	packed := io.Reader(bytes.NewReader(bytes.Clone(w.buf[:w.end])))
	if w.err == nil {
		packed = io.MultiReader(packed, w.src)
	}
	text, err := gunzip(packed)
	if err != nil {
		return nil, err
	}
	w.src, w.err = text, nil
	return w.head()
}

// fill reads more of the log behind what is left in the buffer, and reports
// whether there was any.
func (w *window) fill() bool {
	w.pos, w.end = 0, copy(w.buf, w.buf[w.pos:w.end])
	from := w.end
	for w.err == nil && w.end == from {
		var n int
		n, w.err = w.src.Read(w.buf[w.end:])
		w.end += n
	}
	return w.end > from
}

// next goes on to the next line and reports whether there is one.
func (w *window) next() bool {
	for w.more {
		_ = w.piece()
	}
	if w.pos == w.end && !w.fill() {
		return false
	}
	w.line, w.more = w.line+1, true
	return true
}

// piece returns the next piece of the line, which is there until the next
// call, or nil after the last one. The end of the line, \n or \r\n, is in
// none of them.
func (w *window) piece() []byte {
	for w.more {
		text := w.buf[w.pos:w.end]
		if i := bytes.IndexByte(text, '\n'); i >= 0 {
			w.pos, w.more = w.pos+i+1, false
			text = bytes.TrimSuffix(text[:i], []byte("\r"))
		} else {
			// The next read shows whether a \r belongs to the line's end.
			if w.err == nil {
				text = bytes.TrimSuffix(text, []byte("\r"))
			}
			w.pos += len(text)
		}
		if len(text) > 0 {
			return text
		}
		if w.more && !w.fill() {
			w.more = w.pos < w.end
		}
	}
	return nil
}

// stream is an output stream of a container.
type stream int

// The streams that a kubelet's log file holds. A line without a prefix is of
// none.
const (
	noStream stream = iota
	stdout
	stderr
	streams
)

// prefix passes over what a container runtime puts before each line in the
// log file of a kubelet: the time, the stream and the tags, as in
// "2026-12-26T12:00:00.123456789Z stdout F ". part says that the first tag
// is P: the text of the line goes on in the next line of that stream. Any
// other line is of noStream, and nothing of it is passed over.
func (w *window) prefix() (from stream, part bool) {
	if c := w.buf[w.pos]; c < '0' || c > '9' {
		return noStream, false
	}
	for w.end-w.pos < prefixBytes && bytes.IndexByte(w.buf[w.pos:w.end], '\n') < 0 {
		if !w.fill() {
			break
		}
	}
	head, _, _ := bytes.Cut(w.buf[w.pos:min(w.end, w.pos+prefixBytes)], []byte("\n"))
	at, rest, _ := bytes.Cut(head, []byte(" "))
	name, rest, _ := bytes.Cut(rest, []byte(" "))
	tags, text, ended := bytes.Cut(rest, []byte(" "))
	if !ended {
		// A line without text may end with its tags. What does not end within
		// prefixBytes are no tags.
		if len(head) == prefixBytes {
			return noStream, false
		}
		tags = bytes.TrimSuffix(tags, []byte("\r"))
	}
	switch string(name) {
	case "stdout":
		from = stdout
	case "stderr":
		from = stderr
	}
	tag, _, _ := bytes.Cut(tags, []byte(":"))
	part = string(tag) == "P"
	if from == noStream || !part && string(tag) != "F" {
		return noStream, false
	}
	if _, err := time.Parse(time.RFC3339Nano, string(at)); err != nil {
		return noStream, false
	}
	w.pos += len(head) - len(text)
	return from, part
}

// readLines reads every line of w with readers that newReader returns. A
// line that a container runtime split into parts is read as the one line it
// was. One whose last part is missing at the end of the log ends there.
func readLines(w *window, newReader func() *lineReader) {
	var joiners [streams]*joiner
	defer func() {
		for _, j := range joiners {
			if j != nil {
				j.stop()
			}
		}
	}()
	whole, piece := newReader(), w.piece
	for w.next() {
		from, part := w.prefix()
		if !part && (joiners[from] == nil || !joiners[from].open) {
			whole.line = w.line
			whole.read(piece)
			continue
		}
		if joiners[from] == nil {
			joiners[from] = newJoiner(newReader())
		}
		joiners[from].add(w, part)
	}
}

// joiner reads the lines of one stream that come in parts. Its reader runs
// as a coroutine, which waits where a part ends until the next one is there.
// So no part is ever held, and lines of the other stream may come between
// them.
type joiner struct {
	r *lineReader
	// open says that the reader is within a line.
	open bool
	// text is the next piece of the line for the reader, or nil at its end.
	text []byte
	// resume has the reader take text, up to where it waits for more. stop
	// ends the line, if there is one, and the reader.
	resume func() (struct{}, bool)
	stop   func()
}

// newJoiner returns a joiner whose reader r waits for its first line. The
// caller has to stop it.
func newJoiner(r *lineReader) *joiner {
	j := &joiner{r: r}
	j.resume, j.stop = iter.Pull(j.run)
	_, _ = j.resume()
	return j
}

// run is the coroutine of the reader. It calls wait before each piece, which
// reports false once the log has ended.
func (j *joiner) run(wait func(struct{}) bool) {
	log, line := true, true
	next := func() []byte {
		if line {
			log = wait(struct{}{})
			line = log && j.text != nil
		}
		if !line {
			return nil
		}
		return j.text
	}
	for ; log; line = true {
		j.r.read(next)
		for line {
			_ = next()
		}
	}
}

// add reads the line of w, which is a part of the joiner's line, and the last
// one unless part is set.
func (j *joiner) add(w *window, part bool) {
	for text := w.piece(); text != nil; text = w.piece() {
		if !j.open {
			j.open, j.r.line = true, w.line
		}
		j.text = text
		_, _ = j.resume()
	}
	if !part && j.open {
		j.open, j.text = false, nil
		_, _ = j.resume()
	}
}
