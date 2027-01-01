// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package rest

import (
	"net"
	"sync"

	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/errcode"
)

// budget bounds what the requests of a replica hold at a time, all of them
// together and those of one client address, so that a client can hold no more
// than its share of what every other one needs too.
type budget struct {
	// of names what is held, in the answer to a request that is shed.
	of string
	// most is for all requests, and each for those of one address.
	most, each int64

	mu   sync.Mutex
	held int64
	// by is what each address holds, without those that hold nothing.
	by map[string]int64
}

func newBudget(of string, most, each int64) *budget {
	return &budget{of: of, most: most, each: each, by: map[string]int64{}}
}

// take reserves n for a request from address, or returns why there is no room
// for it, RZ-CP-010.
func (b *budget) take(address string, n int64) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch {
	case b.held+n > b.most:
		return errcode.Errorf(controlstream.CodeShed, "this replica has no room for more %s now; try again", b.of)
	case b.by[address]+n > b.each:
		return errcode.Errorf(controlstream.CodeShed, "this replica has no room for more %s from one address now; try again", b.of)
	}
	b.held += n
	b.by[address] += n
	return nil
}

// give returns n that a request from address took.
func (b *budget) give(address string, n int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.held -= n
	if b.by[address] -= n; b.by[address] == 0 {
		delete(b.by, address)
	}
}

// addressOf returns a client's address without its port, by which a replica
// counts what one client does and holds.
func addressOf(source string) string {
	host, _, err := net.SplitHostPort(source)
	if err != nil {
		return source
	}
	return host
}
