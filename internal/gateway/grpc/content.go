// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package grpc

import (
	"bytes"
	"io"

	"github.com/ravindu-rev/ruralz/internal/gateway/body"
)

// content is the body of a response that the Node made of that of an Upstream. It
// stands in memory, which is given back once it was read to its end or closed.
type content struct {
	r    bytes.Reader
	held body.Account
	// message holds the message that the content is part of, nil when it has memory of
	// its own, which held is charged with.
	message *body.Buffer
	// end is what a reader finds behind the last byte in the place of io.EOF, nil for
	// that.
	end error
}

var _ io.ReadCloser = (*content)(nil)

// Read implements io.Reader.
func (c *content) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if err != nil {
		c.free()
		if c.end != nil {
			err = c.end
		}
	}
	return n, err
}

// Close implements io.Closer.
func (c *content) Close() error {
	c.free()
	return nil
}

// free gives the memory back. Another request may have it from here on.
func (c *content) free() {
	c.r.Reset(nil)
	c.held.ReleaseAll()
	if c.message != nil {
		c.message.Release()
		c.message = nil
	}
}
