// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package adminclient

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"strconv"
	"sync"

	"github.com/ravindu-rev/ruralz/internal/adminapi"
	"github.com/ravindu-rev/ruralz/internal/cli/command"
)

// ConfigDump returns the Node's /config/dump document exactly as
// received, at most MaxConfigDumpBytes: the active Revision in
// ruralz.canonical.v1 form with its full digest and Last-Known-Good
// digest. A Node with no active Revision answers 503 RZ-RT-024, a
// ProblemError. Checking the document is the caller's.
func (c *Client) ConfigDump(ctx context.Context) ([]byte, error) {
	resp, fl, err := c.roundTrip(ctx, c.endpoint(PathConfigDump, ""), nil, false)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	defer fl.finish()
	if err := fl.check(ctx, resp, ok200); err != nil {
		return nil, err
	}
	return fl.body(ctx, resp, PathConfigDump, c.limits.dump)
}

// Snapshots returns the Node's /debug/snapshots answer, whose body is at
// most MaxSnapshotsBytes: its live snapshots, the pending and
// Last-Known-Good digests and the last rejected load. Unknown members are
// ignored.
func (c *Client) Snapshots(ctx context.Context) (adminapi.Snapshots, error) {
	resp, fl, err := c.roundTrip(ctx, c.endpoint(PathSnapshots, ""), nil, false)
	if err != nil {
		return adminapi.Snapshots{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	defer fl.finish()
	if err := fl.check(ctx, resp, ok200); err != nil {
		return adminapi.Snapshots{}, err
	}
	b, err := fl.body(ctx, resp, PathSnapshots, c.limits.snapshots)
	if err != nil {
		return adminapi.Snapshots{}, err
	}
	var s adminapi.Snapshots
	if err := json.Unmarshal(b, &s); err != nil {
		return adminapi.Snapshots{}, command.NoResultf("%s: the /debug/snapshots body does not decode: %w", fl.op, err)
	}
	return s, nil
}

// Readiness is one /readyz answer: Ready for 200, else a 503 whose
// reasons say why.
type Readiness struct {
	// Ready reports a 200 answer.
	Ready bool
	// Readyz is the decoded body; unknown members are ignored.
	adminapi.Readyz
}

// Readyz returns the Node's /readyz answer, whose body is at most
// MaxReadyzBytes. A 503 with the /readyz body is an answer, not an
// error; other statuses and problem documents are errors.
func (c *Client) Readyz(ctx context.Context) (Readiness, error) {
	resp, fl, err := c.roundTrip(ctx, c.endpoint(PathReadyz, ""), nil, false)
	if err != nil {
		return Readiness{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	defer fl.finish()
	if err := fl.check(ctx, resp, readyzBody); err != nil {
		return Readiness{}, err
	}
	b, err := fl.body(ctx, resp, PathReadyz, c.limits.readyz)
	if err != nil {
		return Readiness{}, err
	}
	var r adminapi.Readyz
	if err := json.Unmarshal(b, &r); err != nil {
		return Readiness{}, command.NoResultf("%s: the /readyz body does not decode: %w", fl.op, err)
	}
	return Readiness{Ready: resp.StatusCode == http.StatusOK, Readyz: r}, nil
}

// readyzBody accepts the /readyz answers: 200, and 503 unless it is a
// problem document.
func readyzBody(resp *http.Response) bool {
	switch resp.StatusCode {
	case http.StatusOK:
		return true
	case http.StatusServiceUnavailable:
		return !isProblem(resp.Header)
	default:
		return false
	}
}

// TestMessage gives m to one of the Node's event sources, as ruralz test run
// does for a case, and calls tell for each line of the answer as it comes: how
// far m is each time that it has to wait, and at last what became of it. It
// returns nil only after that last line. The end of ctx calls m off. The
// connection and header deadlines apply; what the event source does with m
// has no deadline. A Node that does not take m answers with a ProblemError.
func (c *Client) TestMessage(ctx context.Context, m *adminapi.TestMessage, tell func(adminapi.TestOutcome)) error {
	body, err := json.Marshal(m)
	if err != nil {
		return command.NoResultf("encode the message: %w", err)
	}
	resp, fl, err := c.roundTrip(ctx, c.endpoint(PathTestMessages, ""), body, true)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	defer fl.finish()
	if err := fl.check(ctx, resp, ok200); err != nil {
		return err
	}
	in := &answerReader{r: http.MaxBytesReader(nil, resp.Body, c.limits.testAnswer)}
	lines := json.NewDecoder(in)
	for {
		var o adminapi.TestOutcome
		if err := lines.Decode(&o); err != nil {
			return fl.answerFailure(ctx, err, in.err)
		}
		tell(o)
		if o.Result != "" {
			return nil
		}
	}
}

// answerReader reads r and keeps the error that it ended with, by which a
// connection that broke is told from a body that does not decode.
type answerReader struct {
	r   io.Reader
	err error
}

func (a *answerReader) Read(p []byte) (int, error) {
	n, err := a.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		a.err = err
	}
	return n, err
}

// answerFailure classifies err, with which an answer of /test/messages did
// not decode before its last line; read is why it could not be read, nil where
// it could.
func (fl *inflight) answerFailure(ctx context.Context, err, read error) error {
	_, long := errors.AsType[*http.MaxBytesError](read)
	switch {
	case ctx.Err() != nil:
		return canceled(ctx, fl.op)
	case long:
		return command.NoResultf("%s: the %s body exceeds %s", fl.op, PathTestMessages, size(fl.c.limits.testAnswer))
	case read != nil || errors.Is(err, io.ErrUnexpectedEOF):
		return command.NoResultf("%s: the %s body broke off: %w", fl.op, PathTestMessages, err)
	case errors.Is(err, io.EOF):
		return command.NoResultf("%s: the %s body ended without what became of the message", fl.op, PathTestMessages)
	default:
		return command.NoResultf("%s: the %s body does not decode: %w", fl.op, PathTestMessages, err)
	}
}

// Tap subscribes to the Node's /tap stream with ?sample= set to sample,
// a rate in (0, 1]. The connection and header deadlines apply; the stream
// has no deadline. A refused subscription is a ProblemError: 503
// RZ-RT-019 at the subscriber limit, 401 without a valid credential.
func (c *Client) Tap(ctx context.Context, sample float64) (*TapStream, error) {
	if math.IsNaN(sample) || sample <= 0 || sample > 1 {
		return nil, command.Usagef("the /tap sample rate %v is not in (0, 1]", sample)
	}
	q := "sample=" + strconv.FormatFloat(sample, 'g', -1, 64)
	resp, fl, err := c.roundTrip(ctx, c.endpoint(PathTap, q), nil, true)
	if err != nil {
		return nil, err
	}
	if err := fl.check(ctx, resp, ok200); err != nil {
		_ = resp.Body.Close()
		fl.finish()
		return nil, err
	}
	return newTapStream(resp, fl), nil
}

// errLineTooLarge marks a /tap line over its bound.
var errLineTooLarge = errors.New("tap line over its bound")

// tapReadBuffer is the read buffer of a /tap stream; longer lines are
// assembled from several reads up to the line bound.
const tapReadBuffer = 64 << 10

// TapStream is one /tap subscription. Next returns its lines and Close
// ends it; only Close may be called while Next waits.
type TapStream struct {
	fl        *inflight
	body      io.ReadCloser
	r         *bufio.Reader
	limit     int64
	line      []byte
	err       error // the final error of Next
	closeOnce sync.Once
}

// newTapStream hands the response body of an accepted subscription to
// its stream, which closes it.
func newTapStream(resp *http.Response, fl *inflight) *TapStream {
	return &TapStream{fl: fl, body: resp.Body, r: bufio.NewReaderSize(resp.Body, tapReadBuffer), limit: fl.c.limits.tapLine}
}

// Next returns the stream's next line without its newline: an event or a
// {"dropped":N} notice, as adminapi.TapEvent and adminapi.TapDropped
// decode them. Canceling ctx ends the wait and the stream. An error is
// final: a stream the Node ended wraps ErrStreamEnded, and a line over
// MaxTapLineBytes, its newline included, exits 2.
func (s *TapStream) Next(ctx context.Context) ([]byte, error) {
	if s.err != nil {
		return nil, s.err
	}
	stop := context.AfterFunc(ctx, func() { s.fl.cancel(context.Cause(ctx)) })
	defer stop()
	line, err := s.readLine()
	if err != nil {
		s.err = s.fl.streamFailure(ctx, err, s.limit)
		return nil, s.err
	}
	return line, nil
}

// readLine reads one line, its newline included in the bound, and
// returns a copy without the newline; io.EOF at a line boundary,
// io.ErrUnexpectedEOF inside a line.
func (s *TapStream) readLine() ([]byte, error) {
	s.line = s.line[:0]
	for {
		frag, err := s.r.ReadSlice('\n')
		if int64(len(s.line))+int64(len(frag)) > s.limit {
			return nil, errLineTooLarge
		}
		s.line = append(s.line, frag...)
		switch {
		case err == nil:
			return bytes.Clone(s.line[:len(s.line)-1]), nil
		case errors.Is(err, bufio.ErrBufferFull):
			// A line longer than the read buffer: read on.
		case errors.Is(err, io.EOF) && len(s.line) == 0:
			return nil, io.EOF
		case errors.Is(err, io.EOF):
			return nil, io.ErrUnexpectedEOF
		default:
			return nil, err
		}
	}
}

// Close ends the subscription and closes its connection; it is idempotent
// and may be called while Next waits.
func (s *TapStream) Close() error {
	s.closeOnce.Do(func() {
		s.fl.finish()
		_ = s.body.Close()
	})
	return nil
}

// streamFailure classifies a failed read of the stream: the end of the
// caller's context first, then a line over its bound, then the Node
// ending the stream.
func (fl *inflight) streamFailure(ctx context.Context, err error, limit int64) error {
	switch {
	case ctx.Err() != nil:
		return canceled(ctx, fl.op)
	case errors.Is(err, errLineTooLarge):
		return command.NoResultf("%s: a /tap line exceeds %s", fl.op, size(limit))
	case errors.Is(err, io.EOF):
		return command.NoResultf("%s: %w", fl.op, ErrStreamEnded)
	default:
		return command.NoResultf("%s: %w: %w", fl.op, ErrStreamEnded, err)
	}
}
