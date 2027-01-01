// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

// Package backupstream is the stream of a Control Store backup, which every
// driver writes and restores (docs/architecture/04-control-plane-and-gitops.md
// "Backup, restore and postgres"), so a backup of one driver restores into
// the other: a header, the state machine's snapshot in chunks, every content
// object it references, and an end frame with the counts, so a truncated
// stream never restores. ruralz control backup encrypts and signs the
// stream; this package writes and reads it in the clear.
package backupstream

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"sync"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/frame"
)

// Frame types, and the largest snapshot chunk.
const (
	frameHeader      = "header"
	frameSnapshot    = "snapshot"
	frameSnapshotEnd = "snapshotEnd"
	frameObject      = "object"
	frameEnd         = "end"
	snapshotPart     = 1 << 20
)

// bufferSize is the size of the stream's buffers.
const bufferSize = 64 << 10

// streamFrame is one frame header; a snapshot chunk's or object's bytes
// follow it.
type streamFrame struct {
	T             string                `json:"t"`
	Index         uint64                `json:"index,omitempty"`
	Version       *controlstore.Version `json:"version,omitempty"`
	BinaryVersion string                `json:"binaryVersion,omitempty"`
	Digest        *controlstore.Digest  `json:"digest,omitempty"`
	Kind          controlstore.Kind     `json:"kind,omitempty"`
	Format        string                `json:"format,omitempty"`
	Size          int64                 `json:"size,omitempty"`
	Objects       int                   `json:"objects,omitempty"`
}

// source is a backup being taken: the state at one index, and the content
// objects it references.
type source struct {
	snap    *controlstore.Snapshot
	refs    []controlstore.Digest
	info    controlstore.BackupInfo
	get     func(context.Context, controlstore.Digest) (controlstore.Object, error)
	once    sync.Once
	release func()
}

// Open returns the backup of the state snap that a binary of the product
// version binaryVersion takes. get returns a content object, which the
// caller holds until release runs, once, at Close.
func Open(snap *controlstore.Snapshot, binaryVersion string,
	get func(context.Context, controlstore.Digest) (controlstore.Object, error), release func(),
) controlstore.BackupSource {
	b := &source{snap: snap, get: get, release: release}
	var version controlstore.Version
	snap.View(func(v controlstore.View) {
		version, _ = v.Version()
		b.refs = v.References()
	})
	b.info = controlstore.BackupInfo{Index: snap.Index(), Version: version, BinaryVersion: binaryVersion, Objects: len(b.refs)}
	return b
}

// WriteTo writes the whole stream of src to w, closes src and returns what
// the backup holds.
func WriteTo(ctx context.Context, w io.Writer, src controlstore.BackupSource) (controlstore.BackupInfo, error) {
	defer src.Close()
	if err := src.WriteTo(ctx, w); err != nil {
		return controlstore.BackupInfo{}, err
	}
	return src.Info(), nil
}

// Info describes the backup.
func (b *source) Info() controlstore.BackupInfo { return b.info }

// View reads the backed-up state.
func (b *source) View(fn func(controlstore.View)) { b.snap.View(fn) }

// Close releases the pinned content.
func (b *source) Close() { b.once.Do(b.release) }

// WriteTo writes the stream; failures are RZ-CP-015.
func (b *source) WriteTo(ctx context.Context, w io.Writer) error {
	if err := b.write(ctx, w); err != nil {
		return controlstore.Errorf(controlstore.ErrBackup, "backup at index %d: %w", b.info.Index, err)
	}
	return nil
}

// write writes the header, the snapshot in chunks, every referenced object
// and the end frame.
func (b *source) write(ctx context.Context, w io.Writer) error {
	bw := bufio.NewWriterSize(w, bufferSize)
	version := b.info.Version
	if err := frame.WriteHeader(bw, streamFrame{T: frameHeader, Index: b.info.Index, Version: &version, BinaryVersion: b.info.BinaryVersion}); err != nil {
		return err
	}
	cw := &chunkWriter{w: bw}
	if _, err := b.snap.WriteTo(cw); err != nil {
		return err
	}
	if err := cw.flush(); err != nil {
		return err
	}
	if err := frame.WriteHeader(bw, streamFrame{T: frameSnapshotEnd}); err != nil {
		return err
	}
	for _, d := range b.refs {
		if err := ctx.Err(); err != nil {
			return err
		}
		o, err := b.get(ctx, d)
		if err != nil {
			return err
		}
		if err := frame.WriteHeader(bw, streamFrame{T: frameObject, Digest: &d, Kind: o.Kind, Format: o.Format, Size: int64(len(o.Data))}); err != nil {
			return err
		}
		if _, err := bw.Write(o.Data); err != nil {
			return err
		}
	}
	if err := frame.WriteHeader(bw, streamFrame{T: frameEnd, Objects: len(b.refs)}); err != nil {
		return err
	}
	return bw.Flush()
}

// Target is the empty Control Store that a restore fills.
type Target interface {
	// Begin prepares the target, once the state to restore is read and
	// before the first object.
	Begin(ctx context.Context) error
	// Put stores one content object from r, refusing bytes that do not
	// hash to d.
	Put(ctx context.Context, d controlstore.Digest, h controlstore.ObjectHeader, r io.Reader) error
	// Commit writes the restored state, which the target serves from then
	// on: every object it references was put before.
	Commit(ctx context.Context, snap *controlstore.Snapshot) error
}

// RestoreOptions are what a restore changes and checks.
type RestoreOptions struct {
	// Plan is what the restore changes before the replica serves.
	Plan controlstore.RestorePlan
	// Binary is the restoring binary's version: a backup of a Control
	// Store version above it is refused.
	Binary controlstore.Version
	// Check, when set, inspects the restored state after the whole stream
	// is read and before Commit; an error fails the restore.
	Check func(*controlstore.Snapshot) error
}

// Restore reads a backup from r into t under the restore rules
// (controlstore.Snapshot.Rebase) and describes what it restored. The caller
// undoes what t wrote when it fails.
func Restore(ctx context.Context, r io.Reader, o RestoreOptions, t Target) (controlstore.BackupInfo, error) {
	none := controlstore.BackupInfo{}
	br := bufio.NewReaderSize(r, bufferSize)
	var hdr streamFrame
	if err := frame.ReadHeader(br, &hdr); err != nil || hdr.T != frameHeader || hdr.Version == nil {
		return none, fmt.Errorf("not a Control Store backup: %w", err)
	}
	if hdr.Version.Compare(o.Binary) > 0 {
		return none, fmt.Errorf("the backup's Control Store version %s is above this binary's %s", hdr.Version, o.Binary)
	}
	sr := &snapshotReader{br: br}
	snap, err := controlstore.ReadSnapshot(sr, o.Binary)
	if err != nil {
		return none, err
	}
	if err := sr.drain(); err != nil {
		return none, err
	}
	if snap.Index() != hdr.Index {
		return none, fmt.Errorf("the snapshot is at index %d, the header says %d", snap.Index(), hdr.Index)
	}
	rebased, err := snap.Rebase(o.Plan)
	if err != nil {
		return none, err
	}
	if err := t.Begin(ctx); err != nil {
		return none, err
	}
	stored, err := restoreObjects(ctx, br, t)
	if err != nil {
		return none, err
	}
	var refs []controlstore.Digest
	var version controlstore.Version
	rebased.View(func(v controlstore.View) {
		refs = v.References()
		version, _ = v.Version()
	})
	if err := lacks(refs, stored); err != nil {
		return none, err
	}
	if o.Check != nil {
		if err := o.Check(rebased); err != nil {
			return none, err
		}
	}
	if err := t.Commit(ctx, rebased); err != nil {
		return none, err
	}
	return controlstore.BackupInfo{Index: rebased.Index(), Version: version, BinaryVersion: hdr.BinaryVersion, Objects: len(stored)}, nil
}

// restoreObjects puts every object of the stream into t, up to the end
// frame, and returns their digests.
func restoreObjects(ctx context.Context, br *bufio.Reader, t Target) (map[controlstore.Digest]bool, error) {
	stored := map[controlstore.Digest]bool{}
	for objects := 0; ; objects++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var f streamFrame
		if err := frame.ReadHeader(br, &f); err != nil {
			return nil, fmt.Errorf("truncated backup: %w", err)
		}
		if f.T == frameEnd {
			if f.Objects != objects {
				return nil, fmt.Errorf("the backup holds %d objects, its end frame counts %d", objects, f.Objects)
			}
			return stored, nil
		}
		if f.T != frameObject || f.Digest == nil {
			return nil, fmt.Errorf("unexpected backup frame %q", f.T)
		}
		if stored[*f.Digest] {
			return nil, fmt.Errorf("the backup holds object %s twice", f.Digest)
		}
		h := controlstore.ObjectHeader{Kind: f.Kind, Format: f.Format, Size: f.Size}
		if err := h.Validate(); err != nil {
			return nil, fmt.Errorf("object %s: malformed header: %w", f.Digest, err)
		}
		if err := t.Put(ctx, *f.Digest, h, io.LimitReader(br, f.Size)); err != nil {
			return nil, err
		}
		stored[*f.Digest] = true
	}
}

// lacks returns an error when an object of refs is not among stored.
func lacks(refs []controlstore.Digest, stored map[controlstore.Digest]bool) error {
	var missing []controlstore.Digest
	for _, d := range refs {
		if !stored[d] {
			missing = append(missing, d)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("the backup lacks %d referenced objects, first %s", len(missing), missing[0])
	}
	return nil
}

// chunkWriter frames the snapshot into chunks of at most snapshotPart bytes
// as it is written, so a backup never holds the whole snapshot in memory.
type chunkWriter struct {
	w   io.Writer
	buf []byte
}

// Write buffers p, emitting every full chunk.
func (c *chunkWriter) Write(p []byte) (int, error) {
	c.buf = append(c.buf, p...)
	for len(c.buf) >= snapshotPart {
		if err := c.emit(c.buf[:snapshotPart]); err != nil {
			return 0, err
		}
		c.buf = append(c.buf[:0], c.buf[snapshotPart:]...)
	}
	return len(p), nil
}

// flush emits the last partial chunk.
func (c *chunkWriter) flush() error {
	if len(c.buf) == 0 {
		return nil
	}
	err := c.emit(c.buf)
	c.buf = c.buf[:0]
	return err
}

// emit writes one snapshot frame.
func (c *chunkWriter) emit(b []byte) error {
	if err := frame.WriteHeader(c.w, streamFrame{T: frameSnapshot, Size: int64(len(b))}); err != nil {
		return err
	}
	_, err := c.w.Write(b)
	return err
}

// snapshotReader yields the snapshot chunks of a backup stream until its
// snapshotEnd frame.
type snapshotReader struct {
	br   *bufio.Reader
	left int64
	done bool
}

// Read reads the current chunk, moving to the next frame at its end.
func (s *snapshotReader) Read(p []byte) (int, error) {
	for s.left == 0 {
		if s.done {
			return 0, io.EOF
		}
		var f streamFrame
		if err := frame.ReadHeader(s.br, &f); err != nil {
			return 0, err
		}
		switch f.T {
		case frameSnapshot:
			if f.Size <= 0 || f.Size > snapshotPart {
				return 0, fmt.Errorf("%w: snapshot chunk of %d bytes", frame.ErrMalformed, f.Size)
			}
			s.left = f.Size
		case frameSnapshotEnd:
			s.done = true
		default:
			return 0, fmt.Errorf("%w: frame %q inside the snapshot", frame.ErrMalformed, f.T)
		}
	}
	if int64(len(p)) > s.left {
		p = p[:s.left]
	}
	n, err := s.br.Read(p)
	s.left -= int64(n)
	return n, err
}

// drain consumes the rest of the snapshot section.
func (s *snapshotReader) drain() error {
	_, err := io.Copy(io.Discard, s)
	return err
}
