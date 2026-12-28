// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package testrun

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
)

// typeEventStream is the media type of Server-Sent Events.
const typeEventStream = "text/event-stream"

// stream runs an sse case: it sends the request, checks the status and the
// headers of its response, and reads the stream until it has compared the
// events that the case expects. Closing the response ends the stream there.
func (p *prepared) stream(ctx context.Context) []string {
	resp, fails := p.send(ctx, p.req.method)
	if resp == nil {
		return fails
	}
	defer func() { _ = resp.Body.Close() }()
	fails = p.checkHead(resp)
	if resp.StatusCode != p.exp.status || (resp.StatusCode != http.StatusOK && len(p.exp.events) == 0) {
		// No stream is expected of another status.
		return fails
	}
	if got := resp.Header.Get("Content-Type"); mediaType(got) != typeEventStream {
		return append(fails, fmt.Sprintf("content-type is %q, want %s", p.secrets.hide(got), typeEventStream))
	}
	events := newEventReader(resp.Body, p.held)
	for i, want := range p.exp.events {
		got, err := events.next()
		if err == nil {
			err = ended(ctx)
		}
		if err != nil {
			return append(fails, p.streamEnded(ctx, i, err))
		}
		if unmet := p.checkEvent(fmt.Sprintf("events[%d]", i), want, got); len(unmet) > 0 {
			// The events after one that differs are not those expected
			// after it, and a live stream may never send them.
			return append(fails, unmet...)
		}
	}
	return fails
}

// streamEnded is the failure of a stream that gave n events of those expected
// before err.
func (p *prepared) streamEnded(ctx context.Context, n int, err error) string {
	came := fmt.Sprintf("%d of %d events", n, len(p.exp.events))
	switch {
	case timedOut(ctx):
		return came + " came within " + bound()
	case errors.Is(err, io.EOF):
		return "the stream ended after " + came
	case errors.Is(err, errTooLarge):
		return fmt.Sprintf("events[%d] is larger than %s", n, formatSize(p.held))
	default:
		return "reading the stream failed after " + came + ": " + p.secrets.hide(err.Error())
	}
}

// checkEvent returns where got differs from want, at path.
func (p *prepared) checkEvent(path string, want event, got streamEvent) []string {
	var fails []string
	for _, f := range []struct {
		name string
		want *string
		got  string
	}{
		{"event", want.event, got.event},
		{"id", want.id, got.id},
		{"data", want.data, got.data},
	} {
		if f.want != nil && *f.want != f.got {
			fails = append(fails, fmt.Sprintf("%s.%s is %q, want %q", path, f.name, p.secrets.hide(f.got), *f.want))
		}
	}
	if !want.hasJSON {
		return fails
	}
	data, ok := oneJSON([]byte(got.data))
	if !ok {
		return append(fails, path+".data is not one JSON value")
	}
	return append(fails, p.secrets.subset(path+".json", want.json, data)...)
}

// mediaType returns the media type of a Content-Type value, without its
// parameters and in lower case; "" when it has none.
func mediaType(v string) string {
	t, _, err := mime.ParseMediaType(v)
	if err != nil && !errors.Is(err, mime.ErrInvalidMediaParameter) {
		return ""
	}
	return t
}

// streamEvent is one event of a stream: its type, message unless it names
// one, its own id and its data.
type streamEvent struct{ event, id, data string }

// eventReader reads the events of a text/event-stream response as the HTML
// Standard interprets one: lines end in CR, LF or CRLF, a blank line
// completes an event, an event without data is none, a comment and an unknown
// field mean nothing, and an event that the end of the stream cuts short is
// dropped.
type eventReader struct {
	r    *bufio.Reader
	held int64
	// started reports that the byte order mark a stream may start with is
	// behind.
	started bool
	// carriage reports that the last line ended in CR: an LF that comes next
	// belongs to that line ending, which the reader does not wait for.
	carriage bool
}

// newEventReader returns the reader of the events of r, each of at most held
// bytes.
func newEventReader(r io.Reader, held int64) *eventReader {
	return &eventReader{r: bufio.NewReader(r), held: held}
}

// next returns the next event, or io.EOF at the end of the stream. An event
// of more than held bytes, or a line of that many, is errTooLarge.
func (r *eventReader) next() (streamEvent, error) {
	e := streamEvent{event: "message"}
	var data []byte
	var size int64
	for {
		line, err := r.line()
		if err != nil {
			return streamEvent{}, err
		}
		if len(line) == 0 {
			if data == nil {
				// Without data nothing is dispatched, and the fields so far
				// are forgotten.
				e, size = streamEvent{event: "message"}, 0
				continue
			}
			e.data = string(bytes.TrimSuffix(data, []byte("\n")))
			return e, nil
		}
		name, value, _ := bytes.Cut(line, []byte(":"))
		value = bytes.TrimPrefix(value, []byte(" "))
		switch string(name) {
		case "event":
			if e.event = string(value); e.event == "" {
				e.event = "message"
			}
		case "id":
			if !bytes.ContainsRune(value, 0) {
				e.id = string(value)
			}
		case "data":
			data = append(append(data, value...), '\n')
		default:
			// A comment, retry or an unknown field, of which nothing is
			// kept.
			continue
		}
		if size += int64(len(line)); size > r.held {
			return streamEvent{}, errTooLarge
		}
	}
}

// line returns the next line without its ending. A last line without one is
// none: the stream ended inside it.
func (r *eventReader) line() ([]byte, error) {
	if !r.started {
		r.started = true
		if mark, _ := r.r.Peek(1); len(mark) == 1 && mark[0] == 0xEF {
			if mark, _ = r.r.Peek(3); bytes.Equal(mark, []byte("\ufeff")) {
				_, _ = r.r.Discard(3)
			}
		}
	}
	var line []byte
	for {
		b, err := r.r.ReadByte()
		if err != nil {
			return nil, err
		}
		after := r.carriage
		r.carriage = b == '\r'
		switch {
		case b == '\n' && after:
			// The rest of a CRLF.
			continue
		case b == '\n' || b == '\r':
			return line, nil
		case int64(len(line)) >= r.held:
			return nil, errTooLarge
		}
		line = append(line, b)
	}
}
