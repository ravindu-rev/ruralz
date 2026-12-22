// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package revocation

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"slices"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// FileName names a File in logs, shutdown errors and as the holder of its
// degraded state.
const FileName = "revocation file"

// Limits and times of RURALZ_REVOCATION_FILE
// (docs/architecture/08-security-and-identity.md "Revocation").
const (
	// MaxFileBytes is the most a file may hold, 64 MiB (target): MaxEntries
	// entries of over 600 bytes each.
	MaxFileBytes = 64 << 20
	// pollInterval is how often a File looks at its path, 1 s (target).
	pollInterval = time.Second
	// racyWindow is how close to a read the file's modification time must
	// be for the next poll to read it again: a second change of the same
	// size within the file system's timestamp granularity looks like none.
	racyWindow = 2 * time.Second
	// fileDepth bounds the nesting of the file's JSON.
	fileDepth = 8
)

// ErrFile reports a RURALZ_REVOCATION_FILE that cannot be used.
var ErrFile = errors.New("revocation: unusable revocation file")

// Log messages (static, sloglint).
const (
	msgFileLoaded = "revocation file loaded"
	msgFileStale  = "revocation file unusable; the last valid list stays enforced"
)

// FileOptions configures OpenFile.
type FileOptions struct {
	// Path is RURALZ_REVOCATION_FILE, an absolute path.
	Path string
	// Clock times the polls and expiry; nil means clock.Real().
	Clock clock.Clock
	// Logger receives loads and unusable files; nil discards them.
	Logger *slog.Logger
	// Status receives revocation_file_stale; nil reports none.
	Status emit.NodeStatus
}

// File is the revocation list of a file-mode Node: the entries of the file
// RURALZ_REVOCATION_FILE names, read again when it changes. It is a List,
// so the auth Filters ask it directly. The entries are not signed, so
// whoever writes the file decides what the Node refuses.
type File struct {
	*List
	path   string
	clk    clock.Clock
	log    *slog.Logger
	status emit.NodeStatus

	// What follows belongs to OpenFile, then to Run.

	// seen is the file as the last poll saw it, and read as the last read
	// did, whatever that found.
	seen, read stamp
	// racy is set while the last read was too close to the file's
	// modification time to trust its stamp.
	racy bool
	// sum is the digest of the content in force.
	sum [sha256.Size]byte
	// failure says why the file cannot be used, empty while it can.
	failure string
	// polled, set by tests before Run, runs after each poll, and afterRead
	// after each read of the file and before its second stamp.
	polled, afterRead func()
}

// OpenFile returns the list of the file o.Path. A file that cannot be read
// or is not valid is an error matching ErrFile, since a Node must not
// start without the revocations its operator wrote down. The caller runs
// Run and passes the File wherever an identity.Revoker goes.
func OpenFile(ctx context.Context, o FileOptions) (*File, error) {
	f := &File{path: o.Path, clk: o.Clock, log: o.Logger, status: o.Status}
	if f.clk == nil {
		f.clk = clock.Real()
	}
	if f.log == nil {
		f.log = slog.New(slog.DiscardHandler)
	}
	f.List = newList(f.clk)
	f.seen = stampOf(f.path)
	data, err := readFile(f.path)
	f.read, f.racy = f.seen, f.seen.racyAt(f.clk.Now())
	if err := f.take(ctx, data, err); err != nil {
		return nil, err
	}
	return f, nil
}

// Name returns FileName.
func (f *File) Name() string { return FileName }

// Run looks at the file every second until ctx is done, then returns nil.
func (f *File) Run(ctx context.Context) error {
	t := f.clk.NewTimer(pollInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C():
		}
		f.poll(ctx)
		if f.polled != nil {
			f.polled()
		}
		t.Reset(pollInterval)
	}
}

// poll reads the file when it changed since the last read. Another file at
// the path, such as one renamed into place, is read at once; a file that
// changes in place once a poll sees no further change, so a writer that
// takes its time is not caught half way.
func (f *File) poll(ctx context.Context) {
	now := stampOf(f.path)
	settled := now.equal(f.seen) || !now.sameFile(f.seen)
	f.seen = now
	if now.equal(f.read) && !f.racy || !settled {
		return
	}
	data, err := readFile(f.path)
	if f.afterRead != nil {
		f.afterRead()
	}
	if after := stampOf(f.path); !after.equal(now) {
		// It changed while it was read: a later poll reads it.
		f.seen = after
		return
	}
	f.read, f.racy = now, now.racyAt(f.clk.Now())
	f.report(ctx, f.take(ctx, data, err))
}

// take makes the entries of a read the list. One that cannot be used
// changes nothing.
func (f *File) take(ctx context.Context, data []byte, err error) error {
	if err != nil {
		return fmt.Errorf("%w: %w", ErrFile, err)
	}
	sum := sha256.Sum256(data)
	if sum == f.sum {
		return nil
	}
	items, err := ParseFile(data)
	if err != nil {
		return err
	}
	entries := make([]entry, len(items))
	for i, item := range items {
		entries[i] = entryOf(item)
	}
	f.replace(entries)
	f.sum = sum
	f.log.InfoContext(ctx, msgFileLoaded, catalog.KeyComponent, FileName, catalog.KeyPath, f.path, catalog.KeyCount, len(entries))
	return nil
}

// report raises revocation_file_stale while the last read could not be
// used, and logs each reason once.
func (f *File) report(ctx context.Context, err error) {
	failure := ""
	if err != nil {
		failure = err.Error()
	}
	if on := failure != ""; on != (f.failure != "") && f.status != nil {
		f.status.SetDegraded(catalog.ReasonRevocationFileStale, FileName, on)
	}
	if failure != "" && failure != f.failure {
		f.log.WarnContext(ctx, msgFileStale, catalog.KeyComponent, FileName, catalog.KeyPath, f.path, catalog.KeyError, err)
	}
	f.failure = failure
}

// ParseFile reads the content of a RURALZ_REVOCATION_FILE strictly:
//
//	{"entries":[{"item":ITEM,"reason":"optional text"}, ...]}
//
// Each item is in the form ParseItem reads. An error matches ErrFile and
// names the first entry that is wrong.
func ParseFile(data []byte) ([]Item, error) {
	if len(data) > MaxFileBytes {
		return nil, fmt.Errorf("%w: it holds more than %d bytes", ErrFile, MaxFileBytes)
	}
	if err := jsonval.Validate(data, jsonval.ScanOptions{MaxDepth: fileDepth}); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrFile, err)
	}
	top, err := object(data, "entries")
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrFile, err)
	}
	var raw []json.RawMessage
	if err := json.Unmarshal(top["entries"], &raw); err != nil || raw == nil {
		return nil, fmt.Errorf("%w: entries is a required array", ErrFile)
	}
	if len(raw) > MaxEntries {
		return nil, fmt.Errorf("%w: %d entries, over the most of %d", ErrFile, len(raw), MaxEntries)
	}
	items, errs := make([]Item, len(raw)), make([]error, len(raw))
	inParallel(len(raw), func(i int) { items[i], errs[i] = parseFileEntry(raw[i]) })
	if i := slices.IndexFunc(errs, func(err error) bool { return err != nil }); i >= 0 {
		return nil, fmt.Errorf("%w: entries[%d]: %w", ErrFile, i, errs[i])
	}
	return items, nil
}

// parseFileEntry reads one entry of the file.
func parseFileEntry(b []byte) (Item, error) {
	e, err := object(b, "item", "reason")
	if err != nil {
		return Item{}, err
	}
	if e["item"] == nil {
		return Item{}, errors.New("item is a required object")
	}
	if e["reason"] != nil {
		var reason string
		if err := json.Unmarshal(e["reason"], &reason); err != nil || len(reason) > MaxText {
			return Item{}, fmt.Errorf("reason is a string of at most %d bytes", MaxText)
		}
	}
	return ParseItem(e["item"])
}

// object reads a JSON object that has no members but names.
func object(b []byte, names ...string) (map[string]json.RawMessage, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(b, &m); err != nil || m == nil {
		return nil, errors.New("not a JSON object")
	}
	for _, name := range slices.Sorted(keysOf(m)) {
		if !slices.Contains(names, name) {
			return nil, fmt.Errorf("unknown member %s", clip(name))
		}
	}
	return m, nil
}

// stamp is what one look sees of the file, through symbolic links: its
// identity, size, modification time and mode, or that it is not there. The
// zero stamp has seen nothing.
type stamp struct {
	info fs.FileInfo
	err  string
}

// stampOf stamps path.
func stampOf(path string) stamp {
	info, err := os.Stat(path)
	if err != nil {
		return stamp{err: err.Error()}
	}
	return stamp{info: info}
}

// sameFile reports whether s and o saw one file, whatever its content.
func (s stamp) sameFile(o stamp) bool {
	return s.err == o.err && (s.info == nil) == (o.info == nil) && (s.info == nil || os.SameFile(s.info, o.info))
}

// equal reports whether s and o saw one file unchanged.
func (s stamp) equal(o stamp) bool {
	return s.sameFile(o) && (s.info == nil ||
		s.info.Size() == o.info.Size() && s.info.ModTime().Equal(o.info.ModTime()) && s.info.Mode() == o.info.Mode())
}

// racyAt reports whether a read at now may have missed a change: the file
// changed within racyWindow of it, or in the future.
func (s stamp) racyAt(now time.Time) bool {
	return s.info != nil && now.Sub(s.info.ModTime()) < racyWindow
}

// readFile reads the regular file at path, at most a byte more than
// MaxFileBytes. A FIFO or a device there is refused without waiting for
// it.
func readFile(path string) ([]byte, error) {
	f, err := openNoBlock(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("not a regular file (mode %s)", fi.Mode().Type())
	}
	return io.ReadAll(io.LimitReader(f, MaxFileBytes+1))
}
