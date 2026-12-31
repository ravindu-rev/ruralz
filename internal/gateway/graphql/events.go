// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"context"
	"errors"
	"io"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream/sse"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	gql "github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// The names of the events of GraphQL over Server-Sent Events: a result, and the end of
// the operation.
const (
	eventNext     = "next"
	eventComplete = "complete"
)

var (
	errCoded = errors.New("the event stream has a content coding that nobody asked for")
	errShort = errors.New("the event stream ended before its operation was complete")
)

// overEvents hands on the events of a service that answers a subscription with an event
// stream, in the distinct connections mode of GraphQL over Server-Sent Events: a next
// event has a result, complete ends the operation, and what comes under another name is
// for nobody.
func (f *feed) overEvents(ctx context.Context) error {
	if sse.Coded(f.u.Header) {
		return &gql.Error{Code: gql.CodeResult, Message: "the service answered with events that nobody can read", Cause: errCoded}
	}
	if err := f.listen(); err != nil {
		return err
	}
	if err := f.begin(ctx); err != nil {
		return err
	}
	var split sse.Splitter
	for {
		p, err := f.half.Scan(ctx, f.u.Body, &split)
		if err != nil {
			return f.cut(ctx, err)
		}
		// A client drops an event whose blank line never came.
		if !p.Plain && sse.Tail(p.Data) == "" {
			if !f.hold.enter() {
				return errLeft
			}
			if over, err := f.serverEvent(ctx, p.Data); over || err != nil {
				return err
			}
			f.half.Done()
			f.hold.leave()
			continue
		}
		f.half.Done()
	}
}

// serverEvent hands on the event b, and reports whether that ends the operation. The data
// of one with several data lines is a copy, for which there may be no memory.
func (f *feed) serverEvent(ctx context.Context, b []byte) (over bool, err error) {
	if sse.Joined(b) && !f.half.Grab(jsonval.AllocSize(int64(len(b)), false)) {
		return false, errRoom
	}
	switch e := sse.Parse(b); {
	case string(e.Name) == eventComplete:
		return true, nil
	case string(e.Name) == eventNext && e.HasData:
		return false, f.event(ctx, e.Data)
	default:
		return false, nil
	}
}

// cut returns err, why the event stream does not go on, with its code: that of the
// service that let go of it, unless something of the Node ended the read.
func (f *feed) cut(ctx context.Context, err error) error {
	if _, coded := errcode.CodeOf(err); coded || ctx.Err() != nil {
		return err
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		err = errShort
	}
	return errcode.Wrap(resilience.CodeAfterCommit, err)
}
