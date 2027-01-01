// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/frame"
)

// KEK is a key-encryption key, which every replica of the deployment holds.
// Of it this package uses only the keys that it derives.
type KEK interface {
	// ID names the key.
	ID() string
	// Derive returns an AES-256 key, another one for each purpose and salt.
	Derive(purpose string, salt []byte) ([]byte, error)
}

// Every letter between two processes is sealed with AES-256-GCM, so the
// database holds nothing of it that can be read, and only who holds the
// key-encryption key writes one that opens
// (docs/architecture/04-control-plane-and-gitops.md "Letters between the
// replicas").
//
// Each process seals under a key of its own, derived from the key-encryption
// key with the server ID and the ID of the process as the salt. The ID of a
// process is above those of all earlier processes of its replica, so no two
// share a key. The nonce is the number of the letter, which the process counts
// in 64 bits, so none repeats under a key. The 4 PiB that 2^36 letters of
// 64 KiB hold leave an attacker a chance of 2^-33 against the cipher, and a
// process that writes 1 MiB every second needs 136 years for them.
const (
	// letterPurpose is the purpose of the derived keys.
	letterPurpose = "letter"
	// letterFormat begins the additional data of a letter.
	letterFormat = "ruralz.letter.v1"
)

// keyring holds the key-encryption keys of a replica: its own first, then the
// one that it replaces, if there is one.
type keyring []KEK

// index returns the place of the key with the given ID, or -1.
func (r keyring) index(id string) int {
	return slices.IndexFunc(r, func(k KEK) bool { return k.ID() == id })
}

// cipher returns what seals the letters of a process under the key at i.
func (r keyring) cipher(i int, id controlstore.ServerID, process string) (cipher.AEAD, error) {
	key, err := r[i].Derive(letterPurpose, joined(string(id), process))
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("the key of letters: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("the key of letters: %w", err)
	}
	return aead, nil
}

// joined returns the fields one after another, each behind its length, so no
// two lists of fields give the same bytes.
func joined(fields ...string) []byte {
	var b []byte
	for _, f := range fields {
		b = binary.BigEndian.AppendUint64(b, uint64(len(f)))
		b = append(b, f...)
	}
	return b
}

// additional returns what the seal of l binds beside its body: the deployment
// and every other field of l. A letter that was changed, moved to another
// mailbox or copied from another deployment does not open.
func (l letter) additional(store string) []byte {
	b := joined(letterFormat, store, l.To, l.From, string(l.Sender), l.Key, l.Type, l.ID)
	b = binary.BigEndian.AppendUint64(b, l.Number)
	return binary.BigEndian.AppendUint64(b, l.Seq)
}

// nonce returns the nonce of l.
func (l letter) nonce(aead cipher.AEAD) []byte {
	n := make([]byte, aead.NonceSize())
	binary.BigEndian.PutUint64(n[len(n)-8:], l.Number)
	return n
}

// inside is the header within the sealed body of a letter; the payload
// follows it.
type inside struct {
	// Credit is how many bytes more the other side may send.
	Credit int `json:"credit,omitempty"`
	// Detail says why a stream was reset.
	Detail string `json:"detail,omitempty"`
}

// sealer seals the letters of this process.
type sealer struct {
	keys    keyring
	ciphers []cipher.AEAD
	id      controlstore.ServerID
	process string
	// number is that of the last letter. Only the writer uses it.
	number uint64
}

// newSealer returns the sealer of a process of the replica id.
func newSealer(keys keyring, id controlstore.ServerID, process string) (*sealer, error) {
	s := &sealer{keys: keys, id: id, process: process}
	for i := range keys {
		c, err := keys.cipher(i, id, process)
		if err != nil {
			return nil, err
		}
		s.ciphers = append(s.ciphers, c)
	}
	return s, nil
}

// seal returns the letter to a process of the deployment store that carries e
// and payload, under the key-encryption key at the place key.
func (s *sealer) seal(store string, key int, to string, e envelope, payload []byte) (letter, error) {
	var b bytes.Buffer
	if err := frame.WriteHeader(&b, inside{Credit: e.Credit, Detail: e.Detail}); err != nil {
		return letter{}, err
	}
	b.Write(payload)
	s.number++
	l := letter{
		To: to, From: s.process, Sender: s.id, Key: s.keys[key].ID(), Number: s.number,
		Type: e.Type, ID: e.ID, Seq: e.Seq,
	}
	l.Body = s.ciphers[key].Seal(nil, l.nonce(s.ciphers[key]), b.Bytes(), l.additional(store))
	return l, nil
}

// heardReplicas bounds the replicas that an opener remembers beside the
// members of the deployment.
const heardReplicas = 1024

// Why a letter is dropped.
var (
	errOtherMailbox  = errors.New("it is for another process")
	errOtherKey      = errors.New("it is sealed under a key-encryption key that neither keyEncryptionKeyFile nor previousKeyEncryptionKeyFile holds")
	errUnsealed      = errors.New("it does not open: it was changed, or comes from another deployment, or from nobody that holds the key-encryption key")
	errEarlier       = errors.New("its replica has started again since")
	errRepeated      = errors.New("it, or a later letter of its process, came before")
	errInsideUnknown = errors.New("what it holds is malformed")
)

// opener opens the letters to this process. Only the reader uses it.
type opener struct {
	keys    keyring
	store   string
	process string
	// members returns the replicas of the deployment.
	members func() []controlstore.Member
	// heard holds, for each replica, the newest of its processes that a letter
	// came from.
	heard map[controlstore.ServerID]*writer
}

// writer is a process that writes letters to this one.
type writer struct {
	process string
	// number is that of its last letter that arrived.
	number uint64
	// ciphers are its keys, by the place of the key-encryption key.
	ciphers []cipher.AEAD
}

// opened is what a letter says.
type opened struct {
	envelope
	// from is the process that wrote it, and sender its replica.
	from   string
	sender controlstore.ServerID
	// key is the place of the key-encryption key it was sealed under, which
	// the answer uses too.
	key     int
	payload []byte
}

// open opens a letter, or returns why it is dropped. A letter that opens
// counts once: each has to have a higher number than the one before it of the
// same process, and none is taken from a process once a later one of its
// replica was heard.
func (o *opener) open(l letter) (opened, error) {
	if l.To != o.process {
		return opened{}, errOtherMailbox
	}
	key := o.keys.index(l.Key)
	if key < 0 {
		return opened{}, errOtherKey
	}
	w := o.heard[l.Sender]
	if w == nil || w.process != l.From {
		w = &writer{process: l.From, ciphers: make([]cipher.AEAD, len(o.keys))}
	}
	if w.ciphers[key] == nil {
		var err error
		if w.ciphers[key], err = o.keys.cipher(key, l.Sender, l.From); err != nil {
			return opened{}, err
		}
	}
	plain, err := w.ciphers[key].Open(nil, l.nonce(w.ciphers[key]), l.Body, l.additional(o.store))
	if err != nil {
		return opened{}, errUnsealed
	}
	switch last := o.heard[l.Sender]; {
	case last != nil && l.From < last.process:
		return opened{}, errEarlier
	case l.Number <= w.number:
		return opened{}, errRepeated
	case last == nil && len(o.heard) >= heardReplicas:
		// What a replica that is no member writes has one effect at most, that
		// it becomes one, so what came from it may be forgotten.
		members := o.members()
		maps.DeleteFunc(o.heard, func(id controlstore.ServerID, _ *writer) bool {
			return !slices.ContainsFunc(members, func(m controlstore.Member) bool { return m.ServerID == id })
		})
	}
	w.number = l.Number
	o.heard[l.Sender] = w
	r := bytes.NewReader(plain)
	var in inside
	if err := frame.ReadHeader(r, &in); err != nil {
		return opened{}, errInsideUnknown
	}
	return opened{
		envelope: envelope{Type: l.Type, ID: l.ID, Seq: l.Seq, Credit: in.Credit, Detail: in.Detail},
		from:     l.From, sender: l.Sender, key: key, payload: plain[len(plain)-r.Len():],
	}, nil
}
