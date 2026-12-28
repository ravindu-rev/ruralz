// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package mcpclient

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
)

// Event is one event of a stream.
type Event struct {
	// ID and Type are the fields id and event, "" when the event has none.
	ID, Type string
	Data     string
}

// Stream is an event stream that is open. One goroutine reads it at a time.
type Stream struct {
	resp *http.Response
	r    *bufio.Reader
}

func newStream(resp *http.Response) *Stream {
	return &Stream{resp: resp, r: bufio.NewReader(io.LimitReader(resp.Body, maxBody))}
}

// Header returns the header section of the response.
func (s *Stream) Header() http.Header { return s.resp.Header }

// Close ends the stream.
func (s *Stream) Close() error { return s.resp.Body.Close() }

// Next returns the next event with data, io.EOF at the end of the stream and
// io.ErrUnexpectedEOF for one that ends inside an event.
func (s *Stream) Next() (Event, error) { return next(s.r) }

// next reads the next event with data from r. It takes the line ends LF and
// CRLF, and leaves comments and events without data out.
func next(r *bufio.Reader) (Event, error) {
	var e Event
	var data []string
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			if errors.Is(err, io.EOF) && (line != "" || data != nil) {
				return Event{}, io.ErrUnexpectedEOF
			}
			return Event{}, err
		}
		line = strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
		if line == "" {
			if data == nil {
				e = Event{}
				continue
			}
			e.Data = strings.Join(data, "\n")
			return e, nil
		}
		name, value, _ := strings.Cut(line, ":")
		value = strings.TrimPrefix(value, " ")
		switch name {
		case "data":
			data = append(data, value)
		case "event":
			e.Type = value
		case "id":
			e.ID = value
		default:
		}
	}
}

// response reads the event stream body, which answers one request: messages of
// the server, then the response as the last one.
func response(body []byte) (last Message, before []Message, err error) {
	r := bufio.NewReader(bytes.NewReader(body))
	var all []Message
	for {
		e, err := next(r)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return Message{}, nil, breach("the event stream ends inside an event")
		}
		if e.Data == "" {
			// An event that only gives the client an ID to resume after.
			continue
		}
		if e.Type != "" && e.Type != "message" {
			return Message{}, nil, breach("the event stream has an event of type %q: %s", e.Type, e.Data)
		}
		var m Message
		if err := json.Unmarshal([]byte(e.Data), &m); err != nil {
			return Message{}, nil, breach("an event is %q: %v", e.Data, err)
		}
		all = append(all, m)
	}
	if len(all) == 0 {
		return Message{}, nil, breach("the event stream ends without a response")
	}
	before, last = all[:len(all)-1], all[len(all)-1]
	for _, m := range before {
		if m.Method == "" {
			return Message{}, nil, breach("the event stream goes on after a response: %+v", m)
		}
	}
	return last, before, nil
}
