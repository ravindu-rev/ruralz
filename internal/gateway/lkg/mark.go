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

// Mark reads sequence.json. ok is false when the file is absent, the
// absent mark 0; a file that does not parse, carries a format other than
// Format, an empty Environment, a sequence that is not a canonical
// decimal within uint64 or a digest that is not sha256:<64 hex> matches
// ErrMarkInvalid. Other I/O errors are returned as they are.
func (s *Store) Mark() (m Mark, ok bool, err error) {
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
// pointers are written; the caller writes it after the candidate of the
// Revision the mark's manifest carried, once that Revision activated. Its
// failures are the Store's write failures: they raise lkg_write_failed
// until a write succeeds.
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
