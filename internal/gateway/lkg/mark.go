// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package lkg

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"strconv"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/nodedir"
)

// SequenceFile is the high-water mark of OCI Revision sequences in file
// mode (docs/architecture/03-data-plane.md "Last-Known-Good files"): the
// highest signed sequence a Revision the Node activated carried, and the
// digest of the manifest that carried it.
const SequenceFile = "sequence.json"

// maxSequenceDigits bounds a sequence's decimal form: uint64's 20 digits.
const maxSequenceDigits = 20

// ErrMarkInvalid reports a sequence.json that does not parse, carries an
// unknown format or a member out of its form. The OCI source refuses
// every pull while it holds one and raises oci_sequence_mark_invalid.
var ErrMarkInvalid = errors.New("lkg: the OCI sequence mark is invalid")

// Mark is the content of sequence.json.
type Mark struct {
	// Environment is the Environment the sequences belong to.
	Environment string
	// Sequence is the highest sequence activated.
	Sequence uint64
	// Manifest is the digest of the manifest that carried it.
	Manifest revision.Digest
}

// markFile is the JSON of sequence.json. Members are written in this
// order; readers ignore unknown members.
type markFile struct {
	Format      string `json:"format"`
	Environment string `json:"environment"`
	Sequence    string `json:"sequence"`
	Digest      string `json:"digest"`
	WrittenAt   string `json:"writtenAt"`
}

// Admits reports whether a Revision at sequence seq from manifest passes
// the high-water mark m: above it, or equal to it on the manifest that set
// it, so racing pushes that drew one sequence cannot replay each other.
// The absent mark, without a manifest, admits every sequence.
// signing.BindRevision applies the same rule when it pulls.
func (m Mark) Admits(seq uint64, manifest revision.Digest) bool {
	return m.Manifest.IsZero() || seq > m.Sequence || (seq == m.Sequence && manifest == m.Manifest)
}

// Mark returns the Node's high-water mark: the higher of sequence.json and
// the mark Hold recorded, so a mark the Node activated but has not
// written, or failed to write, refuses lower sequences all the same. ok is
// false when there is neither, the absent mark 0. A sequence.json that
// does not parse, carries a format other than Format, an empty
// Environment, a sequence that is not a canonical decimal within uint64
// or a digest that is not sha256:<64 hex> matches ErrMarkInvalid, whatever
// is held; other I/O errors are returned as they are. A file naming
// another Environment than the held mark is returned as it is, for the
// caller to refuse.
func (s *Store) Mark() (m Mark, ok bool, err error) {
	m, ok, err = s.readMark()
	if err != nil {
		return Mark{}, false, err
	}
	if held, holds := s.Held(); holds && (!ok || (held.Environment == m.Environment && held.Sequence >= m.Sequence)) {
		return held, true, nil
	}
	return m, ok, nil
}

// Hold records m as the mark of a Revision the Node activated, kept in
// memory until the process ends, so Mark answers it before sequence.json
// names it. A mark at or below the one held changes nothing: the mark
// only rises.
func (s *Store) Hold(m Mark) {
	s.markMu.Lock()
	defer s.markMu.Unlock()
	if !s.holds || m.Sequence > s.held.Sequence {
		s.held, s.holds = m, true
	}
}

// Held returns the mark Hold recorded, false before any.
func (s *Store) Held() (Mark, bool) {
	s.markMu.Lock()
	defer s.markMu.Unlock()
	return s.held, s.holds
}

// readMark reads sequence.json alone, as Mark describes it.
func (s *Store) readMark() (Mark, bool, error) {
	path := s.Path(SequenceFile)
	data, err := readFile(path, maxPointerBytes)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return Mark{}, false, nil
	case errors.Is(err, errTooLarge):
		return Mark{}, false, fmt.Errorf("%w: %s: %w", ErrMarkInvalid, path, err)
	case err != nil:
		return Mark{}, false, fmt.Errorf("lkg: read %s: %w", path, err)
	}
	var f markFile
	if err := json.Unmarshal(data, &f); err != nil {
		return Mark{}, false, fmt.Errorf("%w: %s is not JSON: %w", ErrMarkInvalid, path, err)
	}
	if f.Format != Format {
		return Mark{}, false, fmt.Errorf("%w: %s has format %q, want %q", ErrMarkInvalid, path, f.Format, Format)
	}
	if f.Environment == "" {
		return Mark{}, false, fmt.Errorf("%w: %s names no Environment", ErrMarkInvalid, path)
	}
	seq, err := parseSequence(f.Sequence)
	if err != nil {
		return Mark{}, false, fmt.Errorf("%w: %s: sequence: %w", ErrMarkInvalid, path, err)
	}
	d, err := revision.Parse(f.Digest)
	if err != nil {
		return Mark{}, false, fmt.Errorf("%w: %s: digest: %w", ErrMarkInvalid, path, err)
	}
	return Mark{Environment: f.Environment, Sequence: seq, Manifest: d}, true, nil
}

// WriteMark writes m to sequence.json through lock, atomically, as the
// pointers are written; the caller writes it once the Revision the mark's
// manifest carried activated, before that Revision's candidate, so the
// candidate never names a Revision above the mark on disk. Its failures
// are the Store's write failures: they raise lkg_write_failed until a
// write succeeds.
func (s *Store) WriteMark(lock *nodedir.Lock, m Mark) error {
	if lock == nil {
		return ErrNotHolder
	}
	if m.Environment == "" || m.Manifest.IsZero() {
		return fmt.Errorf("lkg: write %s: a mark without an Environment or a manifest", SequenceFile)
	}
	data, err := json.Marshal(markFile{
		Format: Format, Environment: m.Environment, Sequence: strconv.FormatUint(m.Sequence, 10),
		Digest: m.Manifest.String(), WrittenAt: s.clk.Now().UTC().Format(time.RFC3339Nano),
	})
	if err != nil {
		return fmt.Errorf("lkg: encode the mark: %w", err)
	}
	data = append(data, '\n')
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := lock.WriteFile(rel(SequenceFile), data); err != nil {
		if !errors.Is(err, nodedir.ErrReleased) {
			s.setFailing(true)
		}
		return fmt.Errorf("lkg: write %s: %w", SequenceFile, err)
	}
	s.setFailing(false)
	return nil
}

// parseSequence parses a sequence: decimal digits without a sign or a
// leading zero (0 itself is "0"), within uint64.
func parseSequence(v string) (uint64, error) {
	if v == "" || len(v) > maxSequenceDigits || (len(v) > 1 && v[0] == '0') {
		return 0, fmt.Errorf("%q is not a canonical decimal", v)
	}
	for i := 0; i < len(v); i++ {
		if v[i] < '0' || v[i] > '9' {
			return 0, fmt.Errorf("%q is not a canonical decimal", v)
		}
	}
	n, err := strconv.ParseUint(v, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%q is out of range", v)
	}
	return n, nil
}
