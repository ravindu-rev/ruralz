// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
)

// answer is what a provider has answered, as the client gets it: events for a
// stream, scanned for a document that passes while it is read, and document for an
// answer that the Node holds.
type answer interface {
	io.ReadCloser
	// result returns what the provider has said so far, and why nothing follows:
	// nil as long as it goes on, and io.EOF behind a whole answer. It is there after
	// Close too, for the attempt may be settled later. reported is the failure that
	// the provider itself has named.
	result() (*dialect.Outcome, error)
	reported() *dialect.Failure
	// commit says who gets to know what becomes of the answer. ended is called as soon
	// as the end of it is there, with io.EOF behind a whole one and errClosed for one
	// that nobody reads so far, and closed when nobody reads it any more.
	commit(ended func(over error), closed func())
}

// errClosed is why nothing follows of an answer that was closed before its end.
var errClosed = errors.New("ai: nobody reads the rest of the answer")

// fate is who has to know what becomes of an answer.
type fate struct {
	ended  func(over error)
	closed func()
}

// commit implements answer.
func (f *fate) commit(ended func(over error), closed func()) { f.ended, f.closed = ended, closed }

// end says that the answer is over, and why nothing follows.
func (f *fate) end(over error) {
	if f.ended != nil {
		f.ended(over)
	}
}

// close says that nobody reads the answer any more.
func (f *fate) close() {
	if closed := f.closed; closed != nil {
		f.closed = nil
		closed()
	}
}

// tagPiece is how much of an answer whose stored IDs get tags is read at once: the
// Scanner makes a copy of each piece that has one.
const tagPiece = 4 << 10

// scanned is an answer that is one JSON document and that goes to the client as it
// comes, for nothing has to see it whole: a dialect.Scanner reads along
// (docs/architecture/06-ai-llm-gateway.md "Streaming final-usage chunk").
type scanned struct {
	fate
	clock  clock.Clock
	memory *body.Account
	raw    io.ReadCloser
	// scan is nil once Close has let go of it, and saw and broke are what it has said
	// by then, of the answer and of a failure in it.
	scan  *dialect.Scanner
	saw   dialect.Outcome
	broke *dialect.Failure
	// tagged says that stored IDs get tags, which makes other bytes of the answer.
	tagged bool
	off    func() bool

	// left is what the client still gets of the last piece, and first when the
	// first one with more than blank lines came.
	left  []byte
	first time.Time
	// over is why nothing follows, and said what the client's side learns of it.
	over, said error
	// charged is what the account holds for the answer.
	charged int64
}

// reserve has the account hold n bytes more, as a dialect.Memory.
func (s *scanned) reserve(n int64) error {
	if err := s.memory.Reserve(n); err != nil {
		return err
	}
	s.charged += n
	return nil
}

// errNoObject reports an answer that is none of its API, such as the page of a proxy:
// all of them answer with a JSON object.
var errNoObject = fmt.Errorf("%w: the answer is no JSON object", dialect.ErrMalformed)

// start reads the answer up to the first bytes of its document, which commit it, and
// returns how many blank ones before them the client does not get. More than most of
// those are too many, and s.over says then, as for any other failure and for anything
// but a document, that there is no answer.
func (s *scanned) start(most int64) (blank int64) {
	if err := s.reserve(minBuffer); err != nil {
		s.finish(err)
		return 0
	}
	piece := make([]byte, minBuffer)
	for s.over == nil {
		if s.left = s.feed(piece); s.first.IsZero() {
			if blank, s.left = blank+int64(len(s.left)), nil; blank > most {
				s.finish(filter.ErrTooLarge)
			}
		} else if len(s.left) > 0 {
			break
		}
	}
	return blank
}

// feed reads the next piece of the answer into p and returns what the client gets
// for it.
func (s *scanned) feed(p []byte) []byte {
	n, err := s.raw.Read(p)
	if s.first.IsZero() && begun(p[:n]) {
		if unblank(p[:n])[0] != '{' {
			s.finish(errNoObject)
			return nil
		}
		s.first = s.clock.Now()
	}
	out, failed := s.scan.FeedWith(p[:n], s.reserve)
	switch {
	case failed != nil:
		s.finish(failed)
		return nil
	case errors.Is(err, io.EOF):
		if err = s.scan.CloseWith(s.reserve); err == nil {
			err = io.EOF
		}
		s.finish(err)
	case err != nil:
		s.finish(err)
	}
	return out
}

// finish notes why nothing follows.
func (s *scanned) finish(err error) {
	if s.over != nil {
		return
	}
	s.over, s.said = err, ending(err, s.off())
	s.end(err)
}

// Read implements io.Reader.
func (s *scanned) Read(b []byte) (int, error) {
	if len(b) == 0 {
		return 0, nil
	}
	for len(s.left) == 0 {
		// The copy of the next piece takes the memory of the last one.
		s.left = nil
		if s.over != nil {
			return 0, s.said
		}
		piece := b
		if s.tagged {
			piece = b[:min(len(b), tagPiece)]
		}
		if s.left = s.feed(piece); len(s.left) > 0 && same(s.left, b) {
			n := len(s.left)
			s.left = nil
			return n, nil
		}
	}
	n := copy(b, s.left)
	s.left = s.left[n:]
	return n, nil
}

// Close implements io.Closer.
func (s *scanned) Close() error {
	s.finish(errClosed)
	err := s.raw.Close()
	if s.scan != nil {
		s.saw, s.broke = s.scan.Outcome, s.scan.Failure
	}
	s.left, s.scan = nil, nil
	s.memory.Release(s.charged)
	s.charged = 0
	s.close()
	return err
}

// result implements answer.
func (s *scanned) result() (*dialect.Outcome, error) {
	if s.scan == nil {
		return &s.saw, s.over
	}
	return &s.scan.Outcome, s.over
}

// reported implements answer.
func (s *scanned) reported() *dialect.Failure {
	if s.scan == nil {
		return s.broke
	}
	return s.scan.Failure
}

// document is an answer that the Node holds whole.
type document struct {
	fate
	r     *bytes.Reader
	out   *dialect.Outcome
	first time.Time
	// form is the framing of a stream that the Node has read to its end.
	form dialect.Framing
	// memory holds charged bytes for what r reads, or buffer has it. under is what
	// the answer was read from, when that is still open.
	memory  *body.Account
	charged int64
	buffer  *body.Buffer
	under   io.Closer
}

// Read implements io.Reader.
func (d *document) Read(b []byte) (int, error) {
	if d.r == nil {
		return 0, errClosed
	}
	return d.r.Read(b)
}

// past ends the attempt behind b, the body of the response that reads d, while all of
// d is still there to read.
func (d *document) past(b io.Reader) {
	r := d.r
	d.r = bytes.NewReader(nil)
	past(b)
	d.r = r
}

// Close implements io.Closer.
func (d *document) Close() (err error) {
	if d.r == nil {
		return nil
	}
	d.r = nil
	if d.under != nil {
		err = d.under.Close()
	}
	if d.buffer != nil {
		d.buffer.Release()
	}
	if d.charged > 0 {
		d.memory.Release(d.charged)
	}
	d.close()
	return err
}

// result implements answer.
func (d *document) result() (*dialect.Outcome, error) { return d.out, io.EOF }

// reported implements answer. A document that says so is none.
func (*document) reported() *dialect.Failure { return nil }

// joined is a body that a Policy has made of another one, which closes with it.
type joined struct {
	io.ReadCloser
	under io.Closer
}

// Close implements io.Closer.
func (j *joined) Close() error { return errors.Join(j.ReadCloser.Close(), j.under.Close()) }

// resize makes the fields of h those of a body of n bytes that the Node has made,
// or of one whose length nobody knows yet for a negative n.
func resize(h http.Header, n int64) {
	for _, name := range [...]string{"Content-Encoding", "Content-Digest", "Repr-Digest", "Digest", "Content-Md5", "Etag"} {
		delete(h, name)
	}
	if n < 0 {
		delete(h, "Content-Length")
		return
	}
	h["Content-Length"] = []string{strconv.FormatInt(n, 10)}
}
