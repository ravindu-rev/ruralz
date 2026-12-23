// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rest

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/gitops"
	"github.com/ravindu-rev/ruralz/internal/control/sourcetree"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/errcode"
)

// Bounds of request bodies (target)
// (docs/architecture/04-control-plane-and-gitops.md "API summary").
const (
	// uploadTime is how long a request's body may take to arrive.
	uploadTime = 2 * time.Minute
	// maxPushBody bounds a pushed Bundle: the 64 MiB of source files the
	// configuration loader reads of one, with room for their JSON escapes.
	maxPushBody = 96 << 20
	// maxEditBody bounds the files an edit in the Bundle editor changes.
	maxEditBody = 8 << 20
	// maxHeld bounds the bodies with source files held at a time, whose
	// requests hold them until they are answered.
	maxHeld = 2 * maxPushBody
)

// upload is a request's body that arrives within uploadTime. A failure to
// read it is the client's, RZ-CP-025, but for a body past its size limit,
// which stays a *http.MaxBytesError.
type upload struct {
	io.ReadCloser
	timer clock.Timer
	// late is true once the time limit passed.
	late atomic.Bool
	// failed is the error the body ended with, io.EOF for a whole one.
	failed error
}

// receiveWithin returns the body of r with its time limit, which ends with
// the body or with stop.
func (s *Server) receiveWithin(w http.ResponseWriter, r *http.Request) (body *upload, stop func()) {
	rc := http.NewResponseController(w)
	u := &upload{ReadCloser: r.Body}
	u.timer = s.o.Clock.AfterFunc(uploadTime, func() {
		u.late.Store(true)
		// A deadline in the past ends a read that waits for the client. A
		// response writer without deadlines leaves it to the connection's.
		_ = rc.SetReadDeadline(time.Unix(1, 0))
	})
	return u, func() { u.timer.Stop() }
}

// errLate is the error of a body that passed its time limit.
func errLate() error {
	return errcode.Errorf(access.CodeInvalid, "the request body did not arrive within %s", uploadTime)
}

// Read reads the body.
func (u *upload) Read(p []byte) (int, error) {
	if u.failed != nil {
		return 0, u.failed
	}
	n, err := u.ReadCloser.Read(p)
	if err == nil {
		return n, nil
	}
	var tooLarge *http.MaxBytesError
	switch {
	case !u.timer.Stop():
		u.failed = errLate()
	case errors.Is(err, io.EOF), errors.As(err, &tooLarge):
		u.failed = err
	default:
		u.failed = errcode.Errorf(access.CodeInvalid, "the request body broke off: %w", err)
	}
	return n, u.failed
}

// clientFailed reports whether err is the failure of a request's body as
// upload.Read returns it, or another fault of the request.
func clientFailed(err error) bool {
	var tooLarge *http.MaxBytesError
	code, _ := errcode.CodeOf(err)
	return code == access.CodeInvalid || errors.As(err, &tooLarge)
}

// budget counts the bytes of the request bodies that hold source files.
type budget struct {
	mu   sync.Mutex
	held int64
}

// take reserves n bytes, false when they do not fit into maxHeld.
func (b *budget) take(n int64) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.held+n > maxHeld {
		return false
	}
	b.held += n
	return true
}

// give returns n bytes.
func (b *budget) give(n int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.held -= n
}

// receive reads a request that carries source files: one JSON object, whose
// members it hands to member one by one, so only the files are held and not
// the text they arrive in. member decodes the value of the member name, or
// returns false for a name the operation does not know. The caller calls
// done once it holds the files no longer; until then they count against
// maxHeld, past which a request is shed, RZ-CP-010.
func (s *Server) receive(req *request, member func(dec *json.Decoder, name string) (bool, error)) (done func(), err error) {
	size := req.r.ContentLength
	if size < 0 {
		size = req.op.MaxBody
	}
	if !s.held.take(size) {
		return nil, errcode.Errorf(controlstream.CodeShed, "%s waits for other requests that carry source files; try again", req.op.Name)
	}
	done = func() { s.held.give(size) }
	if err := object(req.r.Body, member); err != nil {
		done()
		return nil, err
	}
	return done, nil
}

// object decodes one JSON object from body, handing its members to member.
func object(body io.Reader, member func(dec *json.Decoder, name string) (bool, error)) error {
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	seen := map[string]bool{}
	err := delimited(dec, '{', func() error {
		t, err := dec.Token()
		if err != nil {
			return err
		}
		name, _ := t.(string)
		if seen[name] {
			return fmt.Errorf("member %q is there twice", name)
		}
		seen[name] = true
		switch known, err := member(dec, name); {
		case err != nil:
			return fmt.Errorf("%s: %w", name, err)
		case !known:
			return fmt.Errorf("unknown field %q", name)
		}
		return nil
	})
	if err == nil {
		if _, err = dec.Token(); errors.Is(err, io.EOF) {
			return nil
		}
		if err == nil {
			err = errors.New("it holds more than one value")
		}
	}
	if clientFailed(err) {
		return err
	}
	if errors.Is(err, io.EOF) {
		err = io.ErrUnexpectedEOF
	}
	return errcode.Errorf(access.CodeInvalid, "the request body: %w", err)
}

// delimited decodes the members of a JSON object, or the elements of an
// array, that starts with open, calling each at every one.
func delimited(dec *json.Decoder, open json.Delim, each func() error) error {
	t, err := dec.Token()
	if err != nil {
		return err
	}
	if t != open {
		return fmt.Errorf("a JSON value that starts with %s is missing", open)
	}
	for dec.More() {
		if err := each(); err != nil {
			return err
		}
	}
	_, err = dec.Token()
	return err
}

// list decodes a JSON array of at most gitops.MaxFiles elements, as many
// files as a Bundle has.
func list[T any](dec *json.Decoder) ([]T, error) {
	var out []T
	err := delimited(dec, '[', func() error {
		if len(out) == gitops.MaxFiles {
			return fmt.Errorf("it holds more than %d files", gitops.MaxFiles)
		}
		var v T
		if err := dec.Decode(&v); err != nil {
			return err
		}
		out = append(out, v)
		return nil
	})
	return out, err
}

// edit is a file the Bundle editor changes, as JSON carries it: its new
// content as text or base64, or delete.
type edit gitops.EditedFile

// UnmarshalJSON decodes an edit.
func (e *edit) UnmarshalJSON(b []byte) error {
	var in struct {
		Path   string  `json:"path"`
		Text   *string `json:"text"`
		Base64 *string `json:"base64"`
		Delete bool    `json:"delete"`
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		return err
	}
	*e = edit{Path: in.Path, Delete: in.Delete}
	if in.Delete {
		if in.Text != nil || in.Base64 != nil {
			return fmt.Errorf("file %q is deleted and has content", in.Path)
		}
		return nil
	}
	var err error
	e.Data, err = sourcetree.Content(in.Path, in.Text, in.Base64)
	return err
}

// edits decodes the files of an edit.
func edits(dec *json.Decoder) ([]gitops.EditedFile, error) {
	in, err := list[edit](dec)
	out := make([]gitops.EditedFile, len(in))
	for i, e := range in {
		out[i] = gitops.EditedFile(e)
	}
	return out, err
}
