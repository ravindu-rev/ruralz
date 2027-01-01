// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package peernet

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/frame"
)

// Content-class requests and statuses.
const (
	contentPut = "put"
	contentGet = "get"

	statusOK      = "ok"
	statusMissing = "missing"
	statusError   = "error"
)

// contentRequest is one content-class request; a put's object bytes
// follow it.
type contentRequest struct {
	Op     string              `json:"op"`
	Digest controlstore.Digest `json:"digest"`
	Kind   controlstore.Kind   `json:"kind,omitempty"`
	Format string              `json:"format,omitempty"`
	Size   int64               `json:"size,omitempty"`
}

// contentResponse answers one request; a found object's bytes follow a
// get's.
type contentResponse struct {
	Status string            `json:"status"`
	Detail string            `json:"detail,omitempty"`
	Kind   controlstore.Kind `json:"kind,omitempty"`
	Format string            `json:"format,omitempty"`
	Size   int64             `json:"size,omitempty"`
}

// Content is what the other side of a connection of the content class may do
// with the objects of this replica.
type Content struct {
	// Get returns an object, or ErrNotFound.
	Get func(ctx context.Context, d controlstore.Digest) (controlstore.Object, error)
	// Put stores an object from r, which it reads to its end, and verifies
	// its digest. Nil for a peer that stores nothing here.
	Put func(d controlstore.Digest, header controlstore.ObjectHeader, r io.Reader) error
}

// ServeContent serves one connection of the content class: puts from the
// replica storing an object on a quorum, and gets from a process fetching an
// object that it lacks.
func ServeContent(ctx context.Context, pc *controlstore.PeerConn, c Content) {
	br := bufio.NewReaderSize(pc, chunk)
	bw := bufio.NewWriterSize(pc, chunk)
	for {
		var req contentRequest
		if err := frame.ReadHeader(br, &req); err != nil {
			return
		}
		resp, body := c.answer(ctx, req, br)
		if err := frame.WriteHeader(bw, resp); err != nil {
			return
		}
		if _, err := bw.Write(body); err != nil {
			return
		}
		// Where a put failed, the rest of its object may still be on its way.
		if err := bw.Flush(); err != nil || req.Op != contentGet && resp.Status != statusOK {
			return
		}
	}
}

// answer does what one request asks, reading the object of a put from r.
func (c Content) answer(ctx context.Context, req contentRequest, r io.Reader) (contentResponse, []byte) {
	failed := func(detail string) (contentResponse, []byte) {
		return contentResponse{Status: statusError, Detail: detail}, nil
	}
	switch req.Op {
	case contentGet:
		o, err := c.Get(ctx, req.Digest)
		switch {
		case errors.Is(err, controlstore.ErrNotFound):
			return contentResponse{Status: statusMissing}, nil
		case err != nil:
			return failed(err.Error())
		default:
			return contentResponse{Status: statusOK, Kind: o.Kind, Format: o.Format, Size: int64(len(o.Data))}, o.Data
		}
	case contentPut:
		if c.Put == nil {
			return failed("this peer stores nothing here")
		}
		header := controlstore.ObjectHeader{Kind: req.Kind, Format: req.Format, Size: req.Size}
		if header.Validate() != nil {
			return failed("malformed object header")
		}
		if err := c.Put(req.Digest, header, io.LimitReader(r, req.Size)); err != nil {
			return failed(err.Error())
		}
		return contentResponse{Status: statusOK}, nil
	default:
		return failed("unknown op")
	}
}

// Push stores objects on the replica at address.
func (n *Net) Push(ctx context.Context, address string, objs []controlstore.Object) error {
	tc, id, err := n.dial(ctx, address, controlstore.ClassContent)
	if err != nil {
		return err
	}
	defer n.release(tc)
	defer hangUp(ctx, tc)()
	failed := func(err error) error { return fmt.Errorf("controlstore: store content on %s: %w", address, err) }
	// Storing an object may take the peer longer than ioTimeout, and what
	// was written may still be on its way over a slow link.
	pc := n.awaitedBeside(tc, id.ServerID)
	br := bufio.NewReaderSize(pc, chunk)
	bw := bufio.NewWriterSize(&budgetWriter{ctx: ctx, w: pc, budget: n.budgets.of(id.ServerID)}, chunk)
	for _, o := range objs {
		req := contentRequest{Op: contentPut, Digest: o.Digest(), Kind: o.Kind, Format: o.Format, Size: int64(len(o.Data))}
		if err := frame.WriteHeader(bw, req); err != nil {
			return failed(err)
		}
		if _, err := bw.Write(o.Data); err != nil {
			return failed(err)
		}
		if err := bw.Flush(); err != nil {
			return failed(err)
		}
		var resp contentResponse
		if err := frame.ReadHeader(br, &resp); err != nil {
			return failed(err)
		}
		if resp.Status != statusOK {
			return fmt.Errorf("controlstore: %s refused %s: %s", address, req.Digest, resp.Detail)
		}
	}
	return nil
}

// Fetch has the replica at address send one object, which store reads to its
// end and verifies. ErrNotFound when that replica does not hold it.
func (n *Net) Fetch(ctx context.Context, address string, d controlstore.Digest, store func(header controlstore.ObjectHeader, r io.Reader) error) error {
	tc, _, err := n.dial(ctx, address, controlstore.ClassContent)
	if err != nil {
		return err
	}
	defer n.release(tc)
	defer hangUp(ctx, tc)()
	failed := func(err error) error { return fmt.Errorf("controlstore: fetch content from %s: %w", address, err) }
	// Another replica may hold the object, whether this one lives or not.
	pc := n.awaited(tc)
	br := bufio.NewReaderSize(pc, chunk)
	if err := frame.WriteHeader(pc, contentRequest{Op: contentGet, Digest: d}); err != nil {
		return failed(err)
	}
	var resp contentResponse
	if err := frame.ReadHeader(br, &resp); err != nil {
		return failed(err)
	}
	switch resp.Status {
	case statusOK:
	case statusMissing:
		return fmt.Errorf("%w: %s does not hold %s", controlstore.ErrNotFound, address, d)
	default:
		return fmt.Errorf("controlstore: %s: %s", address, resp.Detail)
	}
	header := controlstore.ObjectHeader{Kind: resp.Kind, Format: resp.Format, Size: resp.Size}
	if header.Validate() != nil {
		return fmt.Errorf("%w: %s sent a malformed object header", controlstore.ErrInvalid, address)
	}
	if err := store(header, io.LimitReader(br, resp.Size)); err != nil {
		return failed(err)
	}
	return nil
}
