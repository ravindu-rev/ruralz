// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/nodedir"
	"github.com/ravindu-rev/ruralz/internal/ulid"
)

// Files of a replica's data directory.
const (
	// Dir is the directory of the driver in the data directory.
	Dir = "postgres"
	// markerFile holds the marker.
	markerFile = "applied.json"
	// lockFile is locked while a process uses the data directory.
	lockFile = "lock"
	// contentDir holds the content objects, as under the raft driver.
	contentDir = "content"
)

// markerFormat is the format of markerFile.
const markerFormat = "ruralz.control.applied.v1"

// marker is what a replica keeps of the log on its own disk: how far it
// applied it. The replica writes it before it lets anybody see what it
// applied, so it can tell when the database went back behind that.
type marker struct {
	Format string `json:"format"`
	// Store is the ID of the deployment.
	Store string `json:"storeId"`
	Index uint64 `json:"index"`
	// Digest is the chain's digest at Index.
	Digest controlstore.Digest `json:"digest"`
	// TermID is the ID of the term that wrote the entry at Index, empty for
	// the state that a restore left.
	TermID string `json:"termId,omitempty"`
	// Highest is the highest term the replica has seen.
	Highest uint64 `json:"highestTerm"`
	// Process is the ID of the last process of the replica. That of the next
	// one is above it.
	Process ulid.ULID `json:"process"`
}

// at returns the marker's position.
func (m marker) at() position { return position{Index: m.Index, Digest: m.Digest} }

// HasMarker reports whether the data directory dir belongs to a replica
// that applied the log of a database.
func HasMarker(dir string) (bool, error) {
	_, ok, err := readMarker(dir)
	return ok, err
}

// readMarker reads the marker of the data directory dir; false when there is
// none.
func readMarker(dir string) (marker, bool, error) {
	path := filepath.Join(dir, Dir, markerFile)
	b, err := os.ReadFile(path) //nolint:gosec // G304: a fixed name under the operator's data directory.
	if errors.Is(err, fs.ErrNotExist) {
		return marker{}, false, nil
	}
	if err != nil {
		return marker{}, false, fmt.Errorf("controlstore: %w", err)
	}
	var m marker
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		return marker{}, false, fmt.Errorf("controlstore: %s: %w", path, err)
	}
	if m.Format != markerFormat || m.Store == "" || m.Process.IsZero() {
		return marker{}, false, fmt.Errorf("controlstore: %s is no %s", path, markerFormat)
	}
	return m, true, nil
}

// writeMarker replaces the marker of the data directory dir durably.
func writeMarker(dir string, m marker) error {
	m.Format = markerFormat
	b, err := json.Marshal(m)
	if err != nil {
		return fmt.Errorf("controlstore: %w", err)
	}
	sub := filepath.Join(dir, Dir)
	if err := os.MkdirAll(sub, nodedir.DirPerm); err != nil {
		return fmt.Errorf("controlstore: %w", err)
	}
	if err := nodedir.WriteFileAtomic(sub, markerFile, append(b, '\n'), nodedir.FilePerm); err != nil {
		return fmt.Errorf("controlstore: %w", err)
	}
	return nil
}

// lockDir keeps every other process away from the data directory dir. It
// reports false on a platform without file locks.
func lockDir(dir string) (unlock func(), locked bool, err error) {
	sub := filepath.Join(dir, Dir)
	if err := os.MkdirAll(sub, nodedir.DirPerm); err != nil {
		return nil, false, fmt.Errorf("controlstore: data directory: %w", err)
	}
	release, err := nodedir.TryLockFile(filepath.Join(sub, lockFile))
	switch {
	case errors.Is(err, errors.ErrUnsupported):
		return func() {}, false, nil
	case errors.Is(err, nodedir.ErrLocked):
		return nil, false, fmt.Errorf("controlstore: another process uses the data directory %s", dir)
	case err != nil:
		return nil, false, fmt.Errorf("controlstore: data directory: %w", err)
	}
	return release, true, nil
}
