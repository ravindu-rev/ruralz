// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package sse

import (
	"bytes"
	"strconv"
	"time"
)

// Event is one event with its fields.
type Event struct {
	// Name is the event field; empty means message.
	Name []byte
	// Data is the value of the data field, its lines joined with LF. An
	// event without the field, HasData false, never reaches the code of a
	// client.
	Data    []byte
	HasData bool
	// ID is the id field, which HasID tells from none: an empty one resets
	// the client's last event ID.
	ID    []byte
	HasID bool
	// Retry is the retry field, 0 for none.
	Retry time.Duration
}

// Parse returns the event of a chunk Splitter cut. Its fields point into b,
// but for the Data of an event with several data lines (Joined). As the format says,
// a field other than those of Event is ignored, and so are an id with a NUL
// byte and a retry that is not a decimal number.
func Parse(b []byte) Event {
	var (
		e      Event
		joined bool
	)
	for len(b) > 0 {
		var line []byte
		line, b = cutLine(b)
		name, value, _ := bytes.Cut(line, []byte{':'})
		value = bytes.TrimPrefix(value, []byte{' '})
		switch string(name) {
		case "event":
			e.Name = value
		case "data":
			switch {
			case !e.HasData:
				e.Data, e.HasData = value, true
			default:
				if !joined {
					// What comes behind this line has room in the same array.
					e.Data, joined = append(make([]byte, 0, len(e.Data)+len("\n")+len(value)+len(b)), e.Data...), true
				}
				e.Data = append(append(e.Data, '\n'), value...)
			}
		case "id":
			if bytes.IndexByte(value, 0) < 0 {
				e.ID, e.HasID = value, true
			}
		case "retry":
			if ms, err := strconv.ParseUint(string(value), 10, 32); err == nil {
				e.Retry = time.Duration(ms) * time.Millisecond
			}
		}
	}
	return e
}

// Joined reports whether the event of a chunk Splitter cut has several data
// lines. Parse copies what they hold then, into an array that is shorter than the chunk.
func Joined(b []byte) bool {
	found := false
	for len(b) > 0 {
		var line []byte
		line, b = cutLine(b)
		if name, _, _ := bytes.Cut(line, []byte{':'}); string(name) != "data" {
			continue
		}
		if found {
			return true
		}
		found = true
	}
	return false
}

// cutLine returns the first line of b without its end, and what follows it.
func cutLine(b []byte) (line, rest []byte) {
	i := bytes.IndexAny(b, lineEnds)
	if i < 0 {
		return b, nil
	}
	line, rest = b[:i], b[i+1:]
	if b[i] == '\r' && len(rest) > 0 && rest[0] == '\n' {
		rest = rest[1:]
	}
	return line, rest
}

// Append appends the event to dst as a client reads it, with the blank line
// that ends it. Each line of Data takes a data field of its own. Name and ID
// hold no line end.
func (e *Event) Append(dst []byte) []byte {
	if len(e.Name) > 0 {
		dst = append(append(append(dst, "event: "...), e.Name...), '\n')
	}
	if e.HasID {
		dst = append(append(append(dst, "id: "...), e.ID...), '\n')
	}
	if e.Retry > 0 {
		dst = appendRetry(dst, e.Retry)
	}
	if e.HasData {
		for line, rest := cutLine(e.Data); ; line, rest = cutLine(rest) {
			dst = append(append(append(dst, "data: "...), line...), '\n')
			if rest == nil {
				break
			}
		}
	}
	return append(dst, '\n')
}

// appendRetry appends a retry field of d.
func appendRetry(dst []byte, d time.Duration) []byte {
	return append(strconv.AppendInt(append(dst, "retry: "...), d.Milliseconds(), 10), '\n')
}
