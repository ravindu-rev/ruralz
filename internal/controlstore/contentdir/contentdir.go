// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package contentdir keeps one replica's content objects on its own disk,
// by digest, whatever the Control Store driver
// (docs/architecture/04-control-plane-and-gitops.md "Control Store and high
// availability"): a replica serves its Nodes from here, also while no other
// replica and no database answers.
package contentdir

import (
	"bufio"
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// Dir is this replica's content objects on disk, by digest:
// sha256/<first two hex>/<64 hex>, each a header line and the object's
// bytes. Every object verifies itself against its file name when read, and
// a mismatched one is removed and counts as missing, so the replica fetches
// it again. Objects the state machine releases are deleted, unless a backup
// pins the directory: then they wait until the last pin goes, and stay if a
// later entry referenced them again. Its methods are safe for concurrent
// use.
type Dir struct {
	dir        string
	referenced func(controlstore.Digest) bool

	mu       sync.Mutex
	local    map[controlstore.Digest]struct{}
	pins     int
	deferred map[controlstore.Digest]struct{}
}

// Open opens the content directory dir, creating it when needed, removes
// leftover temporary files and indexes the objects it holds. referenced
// tells whether committed state references an object. The walk runs inside an
// os.Root of the directory, so a link planted under it never sends a
// removal outside.
func Open(dir string, referenced func(controlstore.Digest) bool) (*Dir, error) {
	root := filepath.Join(dir, "sha256")
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, fmt.Errorf("controlstore: content directory: %w", err)
	}
	r, err := os.OpenRoot(root)
	if err != nil {
		return nil, fmt.Errorf("controlstore: content directory: %w", err)
	}
	defer func() { _ = r.Close() }()
	c := &Dir{dir: root, referenced: referenced, local: map[controlstore.Digest]struct{}{}, deferred: map[controlstore.Digest]struct{}{}}
	err = fs.WalkDir(r.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		name := d.Name()
		if strings.HasSuffix(name, ".tmp") {
			return r.Remove(p)
		}
		dg, ok := parseObjectName(name)
		if !ok || path.Base(path.Dir(p)) != name[:2] {
			return nil
		}
		c.local[dg] = struct{}{}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("controlstore: index content: %w", err)
	}
	return c, nil
}

// parseObjectName reads a stored object's file name.
func parseObjectName(name string) (controlstore.Digest, bool) {
	var d controlstore.Digest
	if len(name) != 2*len(d) || strings.ToLower(name) != name {
		return d, false
	}
	if _, err := hex.Decode(d[:], []byte(name)); err != nil {
		return d, false
	}
	return d, true
}

// Path returns an object's file.
func (c *Dir) Path(d controlstore.Digest) string {
	h := hex.EncodeToString(d[:])
	return filepath.Join(c.dir, h[:2], h)
}

// Has reports whether the object is stored.
func (c *Dir) Has(d controlstore.Digest) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.local[d]
	return ok
}

// Missing returns the digests of ds that are not stored.
func (c *Dir) Missing(ds []controlstore.Digest) []controlstore.Digest {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []controlstore.Digest
	for _, d := range ds {
		if _, ok := c.local[d]; !ok {
			out = append(out, d)
		}
	}
	return out
}

// Put stores an object durably: a temporary file, synced, renamed into
// place, and the directory synced. Storing a stored object checks that
// its kind and format agree, but for a pinned file, whose bytes may be those
// of any other object: whichever is stored first serves both
// (controlstore.Object.Is).
func (c *Dir) Put(o controlstore.Object) error {
	if err := o.Validate(); err != nil {
		return err
	}
	d := o.Digest()
	if c.Has(d) {
		h, err := c.header(d)
		if err == nil {
			if (h.Kind != o.Kind || h.Format != o.Format) && h.Kind != controlstore.KindPinned && o.Kind != controlstore.KindPinned {
				return fmt.Errorf("%w: object %s is stored as %s %s, not %s %s", controlstore.ErrInvalid, d, h.Kind, h.Format, o.Kind, o.Format)
			}
			return nil
		}
	}
	return c.Write(d, o.Header(), bytes.NewReader(o.Data))
}

// Write stores an object from r, verifying that its bytes hash to d.
func (c *Dir) Write(d controlstore.Digest, h controlstore.ObjectHeader, r io.Reader) error {
	final := c.Path(d)
	dir := filepath.Dir(final)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("controlstore: content directory: %w", err)
	}
	f, err := os.CreateTemp(dir, filepath.Base(final)+".*.tmp")
	if err != nil {
		return fmt.Errorf("controlstore: store %s: %w", d, err)
	}
	tmp := f.Name()
	ok := false
	defer func() {
		if !ok {
			_ = f.Close()
			_ = os.Remove(tmp)
		}
	}()
	line, err := json.Marshal(h)
	if err != nil {
		return err
	}
	bw := bufio.NewWriterSize(f, 64<<10)
	if _, err := bw.Write(append(line, '\n')); err != nil {
		return fmt.Errorf("controlstore: store %s: %w", d, err)
	}
	sum := controlstore.NewDigestReader(io.LimitReader(r, h.Size+1))
	n, err := io.Copy(bw, sum)
	if err != nil {
		return fmt.Errorf("controlstore: store %s: %w", d, err)
	}
	if n != h.Size || sum.Digest() != d {
		return fmt.Errorf("%w: object bytes do not hash to %s", controlstore.ErrInvalid, d)
	}
	if err := bw.Flush(); err != nil {
		return fmt.Errorf("controlstore: store %s: %w", d, err)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("controlstore: store %s: %w", d, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("controlstore: store %s: %w", d, err)
	}
	if err := os.Rename(tmp, final); err != nil {
		return fmt.Errorf("controlstore: store %s: %w", d, err)
	}
	ok = true
	if err := syncDir(dir); err != nil {
		return fmt.Errorf("controlstore: store %s: %w", d, err)
	}
	c.mu.Lock()
	c.local[d] = struct{}{}
	delete(c.deferred, d)
	c.mu.Unlock()
	return nil
}

// header reads a stored object's header.
func (c *Dir) header(d controlstore.Digest) (controlstore.ObjectHeader, error) {
	f, err := os.Open(c.Path(d))
	if err != nil {
		return controlstore.ObjectHeader{}, err
	}
	defer func() { _ = f.Close() }()
	h, _, err := readHeader(bufio.NewReader(f))
	return h, err
}

// readHeader reads the header line.
func readHeader(r *bufio.Reader) (controlstore.ObjectHeader, int, error) {
	line, err := r.ReadSlice('\n')
	if err != nil {
		return controlstore.ObjectHeader{}, 0, fmt.Errorf("%w: object header: %w", controlstore.ErrInvalid, err)
	}
	var h controlstore.ObjectHeader
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&h); err != nil || h.Size < 0 {
		return controlstore.ObjectHeader{}, 0, fmt.Errorf("%w: object header", controlstore.ErrInvalid)
	}
	return h, len(line), nil
}

// Get returns a stored object after verifying it. A stored object whose
// bytes do not hash to its name is removed and reported missing.
func (c *Dir) Get(d controlstore.Digest) (controlstore.Object, error) {
	data, err := os.ReadFile(c.Path(d))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			c.forget(d)
			return controlstore.Object{}, fmt.Errorf("%w: content %s", controlstore.ErrNotFound, d)
		}
		return controlstore.Object{}, fmt.Errorf("controlstore: read %s: %w", d, err)
	}
	h, n, err := readHeader(bufio.NewReader(bytes.NewReader(data)))
	body := data[min(n, len(data)):]
	if err != nil || int64(len(body)) != h.Size || controlstore.Sum(body) != d {
		c.Remove(d)
		return controlstore.Object{}, fmt.Errorf("%w: content %s failed its digest check", controlstore.ErrNotFound, d)
	}
	return controlstore.Object{Kind: h.Kind, Format: h.Format, Data: body}, nil
}

// forget drops an object from the index.
func (c *Dir) forget(d controlstore.Digest) {
	c.mu.Lock()
	delete(c.local, d)
	c.mu.Unlock()
}

// Remove deletes an object.
func (c *Dir) Remove(d controlstore.Digest) {
	c.forget(d)
	_ = os.Remove(c.Path(d))
}

// Release deletes objects no record references any longer, or defers them
// while a backup pins the directory.
func (c *Dir) Release(ds []controlstore.Digest) {
	if len(ds) == 0 {
		return
	}
	c.mu.Lock()
	if c.pins > 0 {
		for _, d := range ds {
			c.deferred[d] = struct{}{}
		}
		c.mu.Unlock()
		return
	}
	c.mu.Unlock()
	for _, d := range ds {
		c.Remove(d)
	}
}

// Sweep deletes every object that committed state does not reference. A driver
// calls it before anything stores an object that no entry references yet,
// once it loaded a state without the entries that released the others.
func (c *Dir) Sweep() {
	c.mu.Lock()
	all := slices.Collect(maps.Keys(c.local))
	c.mu.Unlock()
	var drop []controlstore.Digest
	for _, d := range all {
		if !c.referenced(d) {
			drop = append(drop, d)
		}
	}
	c.Release(drop)
}

// Pinned reports whether a backup holds the objects.
func (c *Dir) Pinned() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.pins > 0
}

// Pin holds every object until the returned function runs: a backup at
// one index never misses an object that a later entry released.
func (c *Dir) Pin() func() {
	c.mu.Lock()
	c.pins++
	c.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			c.mu.Lock()
			c.pins--
			var drop []controlstore.Digest
			if c.pins == 0 {
				for d := range c.deferred {
					drop = append(drop, d)
				}
				c.deferred = map[controlstore.Digest]struct{}{}
			}
			c.mu.Unlock()
			slices.SortFunc(drop, func(a, b controlstore.Digest) int { return slices.Compare(a[:], b[:]) })
			for _, d := range drop {
				if !c.referenced(d) {
					c.Remove(d)
				}
			}
		})
	}
}
