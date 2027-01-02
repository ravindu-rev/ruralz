// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package regional

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/nodedir"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// What a relay keeps under its data directory.
const (
	// contentDir holds the objects that it fetched.
	contentDir = "content"
	// keptDir holds the file knownFile.
	keptDir   = "regional"
	knownFile = "known.json"
)

const (
	// maxKnown bounds the file (target): it has room for some hundred thousand
	// removed replicas.
	maxKnown = 16 << 20
	// progressEvery is how often at most the file is written for the progress of
	// the state alone (target).
	progressEvery = time.Minute
)

// knownRecord is what the file holds.
type knownRecord struct {
	// Relay is the relay that wrote it. One that joined anew is another one, and
	// does not go by it.
	Relay controlstore.ServerID `json:"relay"`
	Known controlstore.Known    `json:"known"`
}

// memory keeps on disk what a relay knows of its deployment, so that a restart
// does not make it forget which replicas were removed, or take a state from
// before its last one. Its methods are safe for concurrent use.
type memory struct {
	dir   string
	relay controlstore.ServerID
	clk   clock.Clock
	log   *slog.Logger

	mu sync.Mutex
	// kept is what the file says, and at when it was written.
	kept controlstore.Known
	at   time.Time
	// failed is the error that the last write gave, "" for none.
	failed string
}

// recall reads the file. Without one that it can read the relay starts like one
// that never ran, and says so once.
func (m *memory) recall() controlstore.Known {
	m.mu.Lock()
	defer m.mu.Unlock()
	known, err := m.read()
	switch {
	case errors.Is(err, fs.ErrNotExist):
		m.log.Info("the relay knows nothing of its deployment yet")
	case err != nil:
		m.log.Warn("the relay cannot read what it knew of its deployment, and starts like a new one", slog.String(catalog.KeyError, err.Error()))
	}
	m.kept = known
	return known
}

// read reads and checks the file.
func (m *memory) read() (controlstore.Known, error) {
	path := filepath.Join(m.dir, keptDir, knownFile)
	f, err := os.Open(path) //nolint:gosec // G304: a fixed name under the operator's data directory.
	if err != nil {
		return controlstore.Known{}, err
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, maxKnown+1))
	if err != nil {
		return controlstore.Known{}, err
	}
	if len(b) > maxKnown {
		return controlstore.Known{}, fmt.Errorf("%s is over %d bytes", path, maxKnown)
	}
	var rec knownRecord
	if err := json.Unmarshal(b, &rec); err != nil {
		return controlstore.Known{}, fmt.Errorf("%s: %w", path, err)
	}
	if rec.Relay != m.relay {
		return controlstore.Known{}, fmt.Errorf("%s is of the relay %q", path, rec.Relay)
	}
	ids := slices.Clone(rec.Known.Revoked)
	for _, r := range rec.Known.Members {
		ids = append(ids, r.ServerID)
	}
	for _, r := range rec.Known.Pending {
		ids = append(ids, r.ServerID)
	}
	for _, id := range ids {
		if err := id.Validate(); err != nil {
			return controlstore.Known{}, fmt.Errorf("%s: %w", path, err)
		}
	}
	return rec.Known, nil
}

// keep writes what the mirror knows, if it is something else than the file says:
// at once when that names other replicas or a state that does not follow on the
// last one, and for its progress alone every progressEvery, or with last, when the
// relay stops.
func (m *memory) keep(mirror *controlstore.Mirror, last bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	known, now := mirror.Known(), m.clk.Now()
	same := slices.Equal(known.Members, m.kept.Members) && slices.Equal(known.Pending, m.kept.Pending) && slices.Equal(known.Revoked, m.kept.Revoked)
	follows := known.Position.Epoch == m.kept.Position.Epoch && !known.Position.Before(m.kept.Position)
	if same && (known.Position == m.kept.Position || follows && !last && now.Sub(m.at) < progressEvery) {
		return
	}
	if err := m.write(known); err != nil {
		if m.failed != err.Error() {
			m.failed = err.Error()
			m.log.Error("the relay cannot keep what it knows of its deployment, so after a restart it may take a replica that was removed", slog.String(catalog.KeyError, m.failed))
		}
		return
	}
	m.kept, m.at, m.failed = known, now, ""
}

// write replaces the file.
func (m *memory) write(known controlstore.Known) error {
	b, err := json.Marshal(knownRecord{Relay: m.relay, Known: known})
	if err != nil {
		return err
	}
	if len(b) > maxKnown {
		return fmt.Errorf("%d bytes are over %d", len(b), maxKnown)
	}
	dir := filepath.Join(m.dir, keptDir)
	if err := os.MkdirAll(dir, nodedir.DirPerm); err != nil {
		return err
	}
	return nodedir.WriteFileAtomic(dir, knownFile, b, nodedir.FilePerm)
}
