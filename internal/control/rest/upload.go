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
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/gitops"
	"github.com/ravindu-rev/ruralz/internal/control/sourcetree"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/netaddr"
	"github.com/ravindu-rev/ruralz/internal/portlimit"
)

// Bounds of request bodies (target)
// (docs/architecture/04-control-plane-and-gitops.md "API summary").
const (
	// MaxBody bounds the body of an operation that takes no source files and
	// no event of a forge.
	MaxBody = 1 << 20
	// maxSignInBody bounds that of an operation which needs no credential, as
	// it brings one: a sign-in, and the enrollment of an account.
	maxSignInBody = 16 << 10
	// uploadTime is how long the body of an upload may take to arrive, that of
	// an operation that lets it be longer than MaxBody. Any other has
	// portlimit.BodyTime.
	uploadTime = 2 * time.Minute
	// maxPushBody bounds a pushed Bundle: the 64 MiB of source files the
	// configuration loader reads of one, with room for their JSON escapes.
	maxPushBody = 96 << 20
	// maxEditBody bounds the files an edit in the Bundle editor changes.
	maxEditBody = 8 << 20
	// maxHeld bounds the bodies with source files held at a time, whose
	// requests hold them until they are answered, and heldShare those of one
	// source address, which has room for the longest push.
	maxHeld   = 2 * heldShare
	heldShare = maxPushBody
)

// upload reports whether the operation takes source files or the event of a
// forge.
func (op Operation) upload() bool { return op.MaxBody > MaxBody }

// bodyTime returns how long the operation's request body may take to arrive.
func (op Operation) bodyTime() time.Duration {
	if op.upload() {
		return uploadTime
	}
	return portlimit.BodyTime
}

// receiveBody has the body of r arrive within the size and the time of its
// operation. What a request brings to an operation that reads no body is read
// past, so that neither the operation nor the leader sees it.
func (op Operation) receiveBody(w http.ResponseWriter, r *http.Request) error {
	body := portlimit.BodyOf(r)
	if op.MaxBody == 0 {
		err := body.Discard()
		r.Body, r.ContentLength, r.TransferEncoding = http.NoBody, 0, nil
		return op.bodyFailure(err)
	}
	if r.ContentLength > op.MaxBody {
		return &http.MaxBytesError{Limit: op.MaxBody}
	}
	if body != nil {
		body.Within(op.bodyTime())
		r.Body = &received{ReadCloser: http.MaxBytesReader(w, body, op.MaxBody), op: op}
	}
	return nil
}

// bodyFailure returns the error that ended a request's body as its answer
// tells of it. It is the client's, RZ-CP-025, and stays a *http.MaxBytesError
// for a body past its size limit. io.EOF, the end of a whole body, is none.
func (op Operation) bodyFailure(err error) error {
	var tooLarge *http.MaxBytesError
	switch {
	case err == nil, errors.Is(err, io.EOF), errors.As(err, &tooLarge):
		return err
	case errors.Is(err, portlimit.ErrLong):
		return &http.MaxBytesError{Limit: portlimit.MaxUnread}
	case errors.Is(err, portlimit.ErrLate):
		return errcode.Errorf(access.CodeInvalid, "the request body did not arrive within %s", op.bodyTime())
	}
	return errcode.Errorf(access.CodeInvalid, "the request body broke off: %w", err)
}

// received is a request's body as its operation reads it, with the errors of
// bodyFailure.
type received struct {
	io.ReadCloser
	op Operation
	// failed is the error the body ended with, io.EOF for a whole one.
	failed error
}

// Read reads the body.
func (b *received) Read(p []byte) (int, error) {
	if b.failed != nil {
		return 0, b.failed
	}
	n, err := b.ReadCloser.Read(p)
	b.failed = b.op.bodyFailure(err)
	return n, b.failed
}

// clientFailed reports whether err is the failure of a request's body as
// received.Read returns it, or another fault of the request.
func clientFailed(err error) bool {
	var tooLarge *http.MaxBytesError
	code, _ := errcode.CodeOf(err)
	return code == access.CodeInvalid || errors.As(err, &tooLarge)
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
	from := netaddr.SourceOf(req.source)
	if err := s.held.take(from, size); err != nil {
		return nil, err
	}
	done = func() { s.held.give(from, size) }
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
