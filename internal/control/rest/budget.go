// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package rest

import (
	"sync"

	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/netaddr"
)

// budget bounds what the requests of a replica hold at a time, all of them
// together and those of one source, so that a client can hold no more than its
// share of what every other one needs too.
type budget struct {
	// of names what is held, in the answer to a request that is shed.
	of string
	// most is for all requests, and each for those of one source.
	most, each int64

	mu   sync.Mutex
	held int64
	// by is what each source holds, without those that hold nothing.
	by map[netaddr.Source]int64
}

func newBudget(of string, most, each int64) *budget {
	return &budget{of: of, most: most, each: each, by: map[netaddr.Source]int64{}}
}

// take reserves n for a request from a source, or returns why there is no room
// for it, RZ-CP-010.
func (b *budget) take(from netaddr.Source, n int64) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch {
	case b.held+n > b.most:
		return errcode.Errorf(controlstream.CodeShed, "this replica has no room for more %s now; try again", b.of)
	case b.by[from]+n > b.each:
		return errcode.Errorf(controlstream.CodeShed, "this replica has no room for more %s from one address now; try again", b.of)
	}
	b.held += n
	b.by[from] += n
	return nil
}

// give returns n that a request from a source took.
func (b *budget) give(from netaddr.Source, n int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.held -= n
	if b.by[from] -= n; b.by[from] == 0 {
		delete(b.by, from)
	}
}
