// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package nodedir

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"time"
)

// AdminFormat is the format marker of admin.json.
const AdminFormat = "ruralz.admin.v1"

// MaxAdminBytes bounds an admin.json read.
const MaxAdminBytes = 4 << 10

// Errors of admin.json.
var (
	// ErrNoAdmin reports a missing admin.json: the admin API of a lock holder
	// does not listen yet, or no longer; the error also matches
	// fs.ErrNotExist.
	ErrNoAdmin = errors.New("nodedir: no admin address recorded")
	// ErrAdminInvalid reports an admin.json that does not parse, has another
	// format, or lacks an address or its time.
	ErrAdminInvalid = errors.New("nodedir: unreadable admin address record")
)

// Admin is the record ruralz.admin.v1 in admin.json: where the admin API of the
// lock holder listens. The holder writes it once it listens there, and replaces
// or removes it before it leaves (Lock.WriteAdmin). A client that reads the same
// record before and after it connects is therefore connected to the holder, not
// to another process on that port. Members are written in this order; readers
// ignore members they do not know, so later members are additive.
type Admin struct {
	// Format is AdminFormat.
	Format string `json:"format"`
	// Addresses are where its sockets listen, one or more.
	Addresses []netip.AddrPort `json:"addresses"`
	// Since is when the holder wrote the record, by its clock: it tells two
	// records with the same addresses apart.
	Since time.Time `json:"since"`
}

// Equal reports whether a and b are the same record.
func (a Admin) Equal(b Admin) bool {
	return a.Format == b.Format && slices.Equal(a.Addresses, b.Addresses) && a.Since.Equal(b.Since)
}

// Validate checks the members a reader relies on: the format, one address or
// more, each with a port, and a time that RFC 3339 can express in UTC.
func (a Admin) Validate() error {
	year := a.Since.UTC().Year()
	switch {
	case a.Format != AdminFormat:
		return fmt.Errorf("%w: format %q, want %q", ErrAdminInvalid, a.Format, AdminFormat)
	case len(a.Addresses) == 0:
		return fmt.Errorf("%w: no addresses", ErrAdminInvalid)
	case slices.ContainsFunc(a.Addresses, func(at netip.AddrPort) bool { return !at.IsValid() || at.Port() == 0 }):
		return fmt.Errorf("%w: an address without its host or port", ErrAdminInvalid)
	case a.Since.IsZero() || year < 0 || year > 9999:
		return fmt.Errorf("%w: no time in since", ErrAdminInvalid)
	}
	return nil
}

// Encode returns the admin.json bytes: one compact JSON object, its time in
// UTC, and "\n".
func (a Admin) Encode() ([]byte, error) {
	if err := a.Validate(); err != nil {
		return nil, err
	}
	a.Since = a.Since.UTC()
	data, err := json.Marshal(a)
	if err != nil {
		return nil, fmt.Errorf("nodedir: %w", err)
	}
	return append(data, '\n'), nil
}

// DecodeAdmin parses admin.json bytes and validates the record.
func DecodeAdmin(data []byte) (Admin, error) {
	var a Admin
	if err := json.Unmarshal(data, &a); err != nil {
		return Admin{}, fmt.Errorf("%w: %w", ErrAdminInvalid, err)
	}
	if err := a.Validate(); err != nil {
		return Admin{}, err
	}
	return a, nil
}

// ReadAdminAt reads admin.json under root as ReadHolderAt reads holder.json: a
// missing record matches ErrNoAdmin and fs.ErrNotExist, and one it cannot use
// ErrAdminInvalid.
func ReadAdminAt(root string) (Admin, error) {
	return readRecord(root, AdminFile, MaxAdminBytes, DecodeAdmin, ErrNoAdmin, ErrAdminInvalid)
}
