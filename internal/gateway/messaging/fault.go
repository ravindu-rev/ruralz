// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package messaging

import (
	"fmt"

	"github.com/ravindu-rev/ruralz/internal/goroutine"
)

// Try returns what f does, and a panic in it as Panicked does. It is for a client whose
// other connections and messages go on without what f is about
// (docs/architecture/03-data-plane.md "Goroutines").
func (c *Connection) Try(f func() error) (err error) {
	defer goroutine.Catch(func(p goroutine.Fault) { err = c.Panicked(p) })
	return f()
}

// Panicked tells OnRecover of f, which the client has recovered from, and returns the
// error of what f was about, for the state of the connection and whoever publishes. It
// holds the goroutine.Fault, and its text has the type of the value alone, which may be a
// part of a message. Who recovers a panic calls Panicked once, and nobody who gets the
// error has to tell of it.
func (c *Connection) Panicked(f goroutine.Fault) error {
	if c.OnRecover != nil {
		c.OnRecover(f)
	}
	return fmt.Errorf("the client %w", f.Err())
}
