// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package transcode

import (
	"context"
	"sync"

	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor"
)

// Shared is a descriptor set with its [Transcoder], which the first one that
// needs it makes for all who share the set: its rules are compiled once, however
// many Routes transcode by them, and not at all where none does. It is safe for
// concurrent use.
type Shared struct {
	set *descriptor.Set

	// mu guards what follows, of which at most one is there.
	mu  sync.Mutex
	t   *Transcoder
	err error
}

// Share returns the Shared of set.
func Share(set *descriptor.Set) *Shared { return &Shared{set: set} }

// Set returns the descriptor set.
func (s *Shared) Set() *descriptor.Set { return s.set }

// Transcoder returns the Transcoder of the set, or the error of a rule that breaks
// the specification, as [New] does, the same one at every call. The end of ctx is an
// error too, of which the next call knows nothing.
func (s *Shared) Transcoder(ctx context.Context) (*Transcoder, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.t != nil || s.err != nil {
		return s.t, s.err
	}
	t, err := New(ctx, s.set)
	if err != nil && ctx.Err() != nil {
		return nil, err
	}
	s.t, s.err = t, err
	return t, err
}
