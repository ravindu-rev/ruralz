// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package revocation

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"time"

	"github.com/ravindu-rev/ruralz/internal/nodedir"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/ulid"
)

// A Feed stores what it holds in the data directory's RevocationFile
// (docs/architecture/08-security-and-identity.md "Revocation"), one JSON
// object a line: a header, then each signed entry and high-water mark in
// the order the Node took them. An update is one append and one fsync; the
// last line of a sequence counts, and the newest mark. Nothing unsigned
// but the header says anything, so whoever changes the file can make the
// Node ask Ruralz Control for entries again, but not take one from it
// unseen.
const (
	// fileFormat names the file's format in its header.
	fileFormat = "ruralz.revocations.v1"
	// maxLine bounds a line. The longest item signs well within it.
	maxLine = 64 << 10
	// batchLines and batchBytes bound how much of the file is in memory
	// at once while it is read.
	batchLines = 4096
	batchBytes = 4 << 20
	// minRewrite is the size under which the file is never rewritten to
	// shed the lines that no longer count: 1 MiB (target).
	minRewrite = 1 << 20
	// maxPending bounds the lines that wait for the file, 4 MiB (target).
	maxPending = 4 << 20
	// retryInterval spaces the attempts to write after a failure.
	retryInterval = 10 * time.Second
)

var (
	// errLines reports lines of the file that are not where the Feed wrote
	// or read them.
	errLines = errors.New("revocation: stored lines are missing")
	// errForeign reports a file of another Cluster's feed or of no feed.
	errForeign = errors.New("revocation: the file belongs to another cluster or is of another format")
)

// fileLine is any line of the file.
type fileLine struct {
	Format  string           `json:"format,omitempty"`
	ID      string           `json:"id,omitempty"`
	Cluster string           `json:"cluster,omitempty"`
	Entry   *signed.Envelope `json:"entry,omitempty"`
	Mark    *signed.Envelope `json:"mark,omitempty"`
}

// encodeLine returns a line with its line feed.
func encodeLine(l fileLine) []byte {
	b, err := json.Marshal(l)
	if err != nil {
		// Strings and byte slices always encode.
		return nil
	}
	return append(b, '\n')
}

// entryLine returns the line of a signed entry.
func entryLine(env signed.Envelope) []byte { return encodeLine(fileLine{Entry: &env}) }

// markLine returns the line of a high-water mark.
func markLine(env signed.Envelope) []byte { return encodeLine(fileLine{Mark: &env}) }

// store is a Feed's view of its file.
type store struct {
	// owner is set while this process holds the data directory, and so
	// writes the file; another process follows it.
	owner bool
	// header is the file's first line. It names the file by an ID of its
	// own, so that a follower notices a rewritten one.
	header []byte
	// size is the length of the complete lines read or written so far.
	// What stands behind them is an append that a crash interrupted, or
	// one under way.
	size int64
	// rewrite asks for a new file that holds only the lines that count.
	rewrite bool
	// pending are the lines the file lacks, bytes their length and last
	// the id of the newest one.
	pending []pendingLine
	bytes   int
	last    int64
	// failing is set while writes fail, and retryAt is when to try again.
	failing bool
	retryAt time.Time
	// unusable is set while the file cannot be read or is not this feed's.
	unusable bool
	// untrusted is set when lines were passed over because the Feed did not
	// trust the key that signed them.
	untrusted bool
}

// pendingLine is a line on its way to the file: a mark's, or that of the
// record at seq whose off is -id.
type pendingLine struct {
	seq  uint64
	id   int64
	data []byte
}

// queue adds a line for the record at seq, zero for a mark, and returns
// its id.
func (s *store) queue(seq uint64, data []byte) int64 {
	s.last++
	s.pending = append(s.pending, pendingLine{seq: seq, id: s.last, data: data})
	s.bytes += len(data)
	return s.last
}

// written forgets the lines that waited.
func (s *store) written() { s.pending, s.bytes = nil, 0 }

// outgrown reports whether the file is worth a rewrite: past minRewrite,
// and more than twice the size of the lines that count.
func (s *store) outgrown(records []record, mark int) bool {
	if s.size <= minRewrite {
		return false
	}
	counts := int64(len(s.header) + mark)
	for _, r := range records {
		counts += int64(r.size)
	}
	return s.size > 2*counts
}

// holdLocked finds out whether this process writes the file. While it does
// not, it reads what the holder wrote; when it begins to, it reads once
// more, so it adds to all the last holder left. Callers hold mu.
func (f *Feed) holdLocked(ctx context.Context) {
	if f.lock() == nil {
		f.file.owner = false
		f.followLocked(ctx)
		return
	}
	if !f.file.owner {
		f.followLocked(ctx)
		f.file.owner = true
	}
}

// followLocked reads the lines the file has beyond the ones known, all of
// them when it is another file than before. Callers hold mu.
func (f *Feed) followLocked(ctx context.Context) {
	file, err := f.dir.OpenFile(nodedir.RevocationFile)
	if errors.Is(err, fs.ErrNotExist) {
		f.forgetLocked()
		return
	}
	if err == nil {
		defer func() { _ = file.Close() }()
		err = f.readLocked(ctx, file)
	}
	if on := err != nil; on != f.file.unusable {
		f.file.unusable = on
		if on {
			// Without the lines Sequence stays behind the mark, so Ruralz
			// Control sends the entries again, and the next write replaces
			// the file.
			f.log.WarnContext(ctx, msgFeedUnread, catalog.KeyComponent, FeedName, catalog.KeyError, err)
		}
	}
}

// forgetLocked records that the file no longer holds any line. Callers
// hold mu.
func (f *Feed) forgetLocked() {
	if f.file.size == 0 {
		return
	}
	for i := range f.records {
		if r := &f.records[i]; r.size > 0 {
			r.off, r.size = 0, 0
		}
	}
	f.file.header, f.file.size, f.file.untrusted = nil, 0, false
}

// placedLine is a line of the file and its place there.
type placedLine struct {
	off  int64
	size int
	data []byte // nil when the line is too long to be one of a Feed
}

// next returns the next complete lines of r, at most a batch, and io.EOF
// or another error after the last.
func (s *store) next(r *bufio.Reader) ([]placedLine, error) {
	var out []placedLine
	for held := 0; len(out) < batchLines && held < batchBytes; {
		data, err := r.ReadSlice('\n')
		size, whole := len(data), true
		for errors.Is(err, bufio.ErrBufferFull) {
			data, err = r.ReadSlice('\n')
			size, whole = size+len(data), false
		}
		if err != nil {
			return out, err
		}
		l := placedLine{off: s.size, size: size}
		if whole {
			l.data = bytes.Clone(data)
		}
		s.size += int64(size)
		held += len(l.data)
		out = append(out, l)
	}
	return out, nil
}

// storedLine is a line after verification: an entry, or a mark that waits
// for its turn.
type storedLine struct {
	entry openedEntry
	mark  *signed.Envelope
}

// openLine reads one line and verifies the entry it holds.
func openLine(cluster string, keys keySet, data []byte) storedLine {
	var l fileLine
	if data == nil || json.Unmarshal(data, &l) != nil || (l.Entry == nil) == (l.Mark == nil) {
		return storedLine{entry: openedEntry{err: fmt.Errorf("%w: not a line of the feed", ErrEntry)}}
	}
	if l.Mark != nil {
		return storedLine{mark: l.Mark}
	}
	return storedLine{entry: openEntry(cluster, signed.Time{}, keys, *l.Entry)}
}

// readLocked takes the lines of file that are not known yet: each entry
// verified again, and the newest mark that verifies. Callers hold mu.
func (f *Feed) readLocked(ctx context.Context, file *os.File) error {
	r := bufio.NewReaderSize(file, maxLine)
	header, err := r.ReadSlice('\n')
	if errors.Is(err, io.EOF) || errors.Is(err, bufio.ErrBufferFull) {
		header, err = nil, nil // Not a header.
	}
	if err != nil {
		return err
	}
	if !bytes.Equal(header, f.file.header) || header == nil {
		f.forgetLocked()
		var l fileLine
		if json.Unmarshal(header, &l) != nil || l.Format != fileFormat || l.Cluster != f.cluster {
			return errForeign
		}
		f.file.header, f.file.size = bytes.Clone(header), int64(len(header))
	} else if _, err := file.Seek(f.file.size, io.SeekStart); err != nil {
		return err
	} else {
		r.Reset(file)
	}

	var in []record
	damaged := 0
	for err == nil {
		var lines []placedLine
		lines, err = f.file.next(r)
		stored := make([]storedLine, len(lines))
		inParallel(len(lines), func(i int) { stored[i] = openLine(f.cluster, f.keys, lines[i].data) })
		f.readMarkLocked(ctx, stored)
		for i, l := range stored {
			switch {
			case l.mark != nil:
			case l.entry.err == nil:
				rec := f.recordLocked(ctx, l.entry)
				rec.off, rec.size = lines[i].off, lines[i].size
				in = append(in, rec)
			case errors.Is(l.entry.err, errUntrusted):
				f.file.untrusted = true
			default:
				damaged++
			}
		}
	}
	if damaged > 0 {
		f.log.WarnContext(ctx, msgFeedDamaged, catalog.KeyComponent, FeedName, catalog.KeyCount, damaged)
	}
	trusted := f.trustedLocked()
	slices.SortFunc(in, func(a, b record) int {
		switch {
		case a.seq != b.seq:
			return cmp.Compare(a.seq, b.seq)
		case a.off == b.off:
			return 0
		case a.off < b.off && stays(a, b, trusted), a.off > b.off && !stays(b, a, trusted):
			return -1
		default:
			return 1
		}
	})
	f.mergeLocked(merge(nil, in, trusted))
	f.settleLocked()
	if !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

// readMarkLocked puts the last mark among lines that verifies in force
// when it is newer than the one there. Callers hold mu.
func (f *Feed) readMarkLocked(ctx context.Context, lines []storedLine) {
	for _, l := range slices.Backward(lines) {
		if l.mark == nil {
			continue
		}
		if _, ok := f.keys[l.mark.KeyID]; !ok {
			f.file.untrusted = true
			continue
		}
		if m, err := openMark(f.cluster, f.keys, *l.mark); err == nil {
			// An error only tells that the Node holds a mark of a later
			// store epoch.
			_, _ = f.adoptLocked(ctx, m, *l.mark, f.clk.Now())
			return
		}
	}
}

// storeLocked writes what the file lacks while this process holds the data
// directory. A failure leaves the entries enforced, raises
// revocation_write_failed and is tried again. Callers hold mu.
func (f *Feed) storeLocked(ctx context.Context, now time.Time) {
	s := &f.file
	l := f.lock()
	if s.owner && l != nil && !now.Before(s.retryAt) && (s.rewrite || len(s.pending) > 0) {
		var err error
		if s.rewrite || s.size == 0 {
			err = f.rewriteLocked(l, now)
		} else {
			err = f.appendLocked(l)
		}
		if errors.Is(err, errLines) || errors.Is(err, nodedir.ErrShortFile) || errors.Is(err, fs.ErrNotExist) {
			// Something else cut or removed the file. What waits begins a
			// new one.
			f.forgetLocked()
			err = f.rewriteLocked(l, now)
		}
		switch {
		case errors.Is(err, nodedir.ErrReleased):
			// The next holder of the data directory writes from here on.
			s.owner = false
		case err != nil:
			s.retryAt = now.Add(retryInterval)
			f.failLocked(ctx, err)
		default:
			f.failLocked(ctx, nil)
		}
	}
	if s.bytes > maxPending {
		// The entries stay enforced; a restart asks for them again.
		for _, p := range s.pending {
			if r := f.waitingLocked(p); r != nil {
				r.off = 0
			}
		}
		s.written()
	}
}

// failLocked reports the outcome of a write once per state. Callers hold
// mu.
func (f *Feed) failLocked(ctx context.Context, err error) {
	if on := err != nil; on != f.file.failing {
		f.file.failing = on
		if f.status != nil {
			f.status.SetDegraded(catalog.ReasonRevocationWriteFailed, FeedName, on)
		}
		if on {
			f.log.WarnContext(ctx, msgWriteFailed, catalog.KeyComponent, FeedName, catalog.KeyError, err)
			return
		}
		f.log.InfoContext(ctx, msgWriteResumed, catalog.KeyComponent, FeedName)
	}
}

// waitingLocked returns the record that waits for the pending line p, nil
// for a mark and for a record that another replaced since. Callers hold
// mu.
func (f *Feed) waitingLocked(p pendingLine) *record {
	if p.seq == 0 {
		return nil
	}
	r := f.findLocked(p.seq)
	if r == nil || r.off != -p.id {
		return nil
	}
	return r
}

// appendLocked adds the pending lines to the file. Callers hold mu.
func (f *Feed) appendLocked(l *nodedir.Lock) error {
	type place struct {
		r    *record
		off  int64
		size int
	}
	var places []place
	buf := make([]byte, 0, f.file.bytes)
	for _, p := range f.file.pending {
		r := f.waitingLocked(p)
		if p.seq != 0 && r == nil {
			continue
		}
		places = append(places, place{r: r, off: f.file.size + int64(len(buf)), size: len(p.data)})
		buf = append(buf, p.data...)
	}
	if err := l.AppendFile(nodedir.RevocationFile, f.file.size, buf); err != nil {
		return err
	}
	for _, p := range places {
		if p.r != nil {
			p.r.off, p.r.size = p.off, p.size
		}
	}
	f.file.size += int64(len(buf))
	f.file.written()
	return nil
}

// rewriteLocked replaces the file by one with only the lines that count:
// those of the records, copied from the old file or from the ones pending,
// and the mark's. Callers hold mu.
func (f *Feed) rewriteLocked(l *nodedir.Lock, now time.Time) error {
	id, err := ulid.New(now, nil)
	if err != nil {
		return fmt.Errorf("revocation: %w", err)
	}
	header := encodeLine(fileLine{Format: fileFormat, ID: id.String(), Cluster: f.cluster})
	pending := make(map[int64][]byte, len(f.file.pending))
	for _, p := range f.file.pending {
		pending[p.id] = p.data
	}
	var old *os.File
	if f.file.size > 0 {
		if old, err = f.dir.OpenFile(nodedir.RevocationFile); err != nil {
			return err
		}
		defer func() { _ = old.Close() }()
	}
	offs := make([]int64, len(f.records))
	sizes := make([]int, len(f.records))
	var size int64
	err = l.RewriteFile(nodedir.RevocationFile, func(w io.Writer) error {
		b := bufio.NewWriterSize(w, maxLine)
		put := func(line []byte) error {
			n, err := b.Write(line)
			size += int64(n)
			return err
		}
		size = 0
		if err := put(header); err != nil {
			return err
		}
		line := make([]byte, 0, maxLine)
		for i, r := range f.records {
			switch {
			case r.size > 0:
				line = slices.Grow(line[:0], r.size)[:r.size]
				if _, err := old.ReadAt(line, r.off); err != nil {
					return fmt.Errorf("%w: %w", errLines, err)
				}
			case r.off < 0:
				line = append(line[:0], pending[-r.off]...)
			default:
				continue
			}
			offs[i], sizes[i] = size, len(line)
			if err := put(line); err != nil {
				return err
			}
		}
		if m := f.mark.Load(); m != nil {
			if err := put(m.line); err != nil {
				return err
			}
		}
		return b.Flush()
	})
	if err != nil {
		return err
	}
	for i := range f.records {
		f.records[i].off, f.records[i].size = offs[i], sizes[i]
	}
	f.file.header, f.file.size, f.file.rewrite = header, size, false
	f.file.written()
	return nil
}
