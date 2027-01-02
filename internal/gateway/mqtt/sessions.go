// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package mqtt

import (
	"crypto/sha256"
	"sync"
)

// Sessions knows the connection of each Key, so that there is one at a time (MQTT-3.1.4-3, in 3.1.1
// MQTT-3.1.4-2). The Servers that share it may belong to several listeners. It knows the
// connections of this Node alone: those of one device to two Nodes live side by side. Make one with
// NewSessions.
type Sessions struct {
	mu   sync.Mutex
	held map[sessionKey]*Conn
}

// sessionKey stands for a Key. A device may choose 64 KiB of one, which nobody holds for it.
type sessionKey [sha256.Size]byte

// NewSessions returns Sessions without a connection.
func NewSessions() *Sessions { return &Sessions{held: make(map[sessionKey]*Conn)} }

// take makes c the connection of k, and returns the one that was, nil for none.
func (s *Sessions) take(k sessionKey, c *Conn) *Conn {
	s.mu.Lock()
	defer s.mu.Unlock()
	old := s.held[k]
	s.held[k] = c
	return old
}

// leave takes c away from k, unless another connection has it by then.
func (s *Sessions) leave(k sessionKey, c *Conn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.held[k] == c {
		delete(s.held, k)
	}
}
