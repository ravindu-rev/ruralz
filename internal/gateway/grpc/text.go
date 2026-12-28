// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package grpc

import (
	"bytes"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
)

const (
	// textBytes is how much of the text form of gRPC-Web is read or written at
	// once, and wireBytes how much of the binary form that is.
	textBytes = 4 << 10
	wireBytes = textBytes / 4 * 3
)

// textReader reads the body of a request in the text form of gRPC-Web, which is
// base64 of what the binary form has. A client may write it in pieces, each with
// the padding that it needs
// (https://github.com/grpc/grpc/blob/master/doc/PROTOCOL-WEB.md).
type textReader struct {
	r io.Reader
	// text takes what is read of r, behind the part of it that stood for less than
	// three bytes the last time, kept long.
	text []byte
	kept int
	// wire takes what the text stands for, data is what is left of that, and err
	// what comes after it.
	wire, data []byte
	err        error
}

var _ io.Reader = (*textReader)(nil)

// newTextReader returns a textReader of r.
func newTextReader(r io.Reader) *textReader {
	return &textReader{r: r, text: make([]byte, textBytes), wire: make([]byte, wireBytes)}
}

// Read implements io.Reader. Text that is no base64 is a fault of the client.
func (t *textReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for len(t.data) == 0 {
		if t.err != nil {
			return 0, t.err
		}
		t.fill()
	}
	n := copy(p, t.data)
	t.data = t.data[n:]
	return n, nil
}

// fill reads more text and decodes as much of it as is whole.
func (t *textReader) fill() {
	n, err := t.r.Read(t.text[t.kept:])
	n += t.kept
	whole, size := n-n%4, 0
	for at := 0; at < whole; {
		end := whole
		if i := bytes.IndexByte(t.text[at:whole], '='); i >= 0 {
			// The padding ends a piece.
			end = at + i - i%4 + 4
		}
		m, fault := decode(t.wire[size:], t.text[at:end])
		size += m
		if fault != nil {
			err = errNoText()
			break
		}
		at = end
	}
	t.kept = copy(t.text, t.text[whole:n])
	if errors.Is(err, io.EOF) && t.kept > 0 {
		err = errNoText()
	}
	t.data, t.err = t.wire[:size], err
}

// decode writes what text, base64 with padding at its end alone, stands for to dst
// and returns how much that is, up to the first four characters that are no base64.
// base64 has no line breaks unless its user says so (RFC 4648 section 3.3), and the
// decoder of the standard library reads past them.
func decode(dst, text []byte) (int, error) {
	i := bytes.IndexAny(text, "\r\n")
	if i < 0 {
		return base64.StdEncoding.Decode(dst, text)
	}
	n, err := base64.StdEncoding.Decode(dst, text[:i-i%4])
	if err == nil {
		err = base64.CorruptInputError(i)
	}
	return n, err
}

// errNoText is the fault of a body in the text form that is none.
func errNoText() error { return malformed("the body is no base64, as its content type says it is") }

// textWriter writes an answer of gRPC-Web in the text form, for connect-go, which
// writes the binary one: what stands between two flushes is one piece of base64.
type textWriter struct {
	http.ResponseWriter
	// media is the content type of the answer.
	media string
	// wire holds the bytes that no text went out for yet, and text is the memory
	// for that.
	wire, text []byte
	// began is set once the header section went out.
	began bool
	err   error
}

var _ http.Flusher = (*textWriter)(nil)

// newTextWriter returns a textWriter to w, whose content type is media.
func newTextWriter(w http.ResponseWriter, media string) *textWriter {
	return &textWriter{ResponseWriter: w, media: media, wire: make([]byte, 0, wireBytes), text: make([]byte, textBytes)}
}

// WriteHeader implements http.ResponseWriter.
func (t *textWriter) WriteHeader(status int) {
	t.begin()
	t.ResponseWriter.WriteHeader(status)
}

// begin names the content type of the answer, before anything of it goes out.
func (t *textWriter) begin() {
	if !t.began {
		t.began = true
		t.Header()[headerContentType] = []string{t.media}
	}
}

// Write implements io.Writer. Its error may be that of an earlier write.
func (t *textWriter) Write(p []byte) (int, error) {
	t.begin()
	for rest := p; len(rest) > 0; {
		n := copy(t.wire[len(t.wire):cap(t.wire)], rest)
		t.wire, rest = t.wire[:len(t.wire)+n], rest[n:]
		if len(t.wire) == cap(t.wire) {
			t.send()
		}
	}
	if t.err != nil {
		return 0, t.err
	}
	return len(p), nil
}

// send writes the text of the bytes at hand. It has padding when they are no
// multiple of three, which ends the piece.
func (t *textWriter) send() {
	if len(t.wire) == 0 || t.err != nil {
		t.wire = t.wire[:0]
		return
	}
	n := base64.StdEncoding.EncodedLen(len(t.wire))
	base64.StdEncoding.Encode(t.text, t.wire)
	t.wire = t.wire[:0]
	_, t.err = t.ResponseWriter.Write(t.text[:n])
}

// Flush implements http.Flusher.
func (t *textWriter) Flush() {
	t.begin()
	t.send()
	if f, ok := t.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}
