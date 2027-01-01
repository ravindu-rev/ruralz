// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package relay

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/signing"
)

// Directories of the cache, and the prefix of a file still being written.
const (
	contentDir  = "sha256"
	listingsDir = "referrers"
	tempPrefix  = ".tmp-"
)

// maxListing bounds a listing's file: MaxSignatures descriptors fit well
// within it.
const maxListing = 1 << 20

// cache is the relay's disk cache: a file per manifest and blob, named by
// its digest, and a file per artifact with the last listing of its
// signatures. Nothing is synced: the directory shares its volume with the
// Control Store, and a file a crash cut short fails the digest check it gets
// before this process first serves it.
type cache struct {
	content, listings string

	mu sync.Mutex
	// checked holds the size of each file this process wrote or checked.
	checked map[revision.Digest]int64
	// sizes holds the size of every content file, by name; total is their
	// sum.
	sizes map[string]int64
	total int64
}

// openCache opens the cache in dir, creating it, and removes what a crash
// left half written.
func openCache(dir string) (*cache, error) {
	c := &cache{
		content: filepath.Join(dir, contentDir), listings: filepath.Join(dir, listingsDir),
		checked: map[revision.Digest]int64{}, sizes: map[string]int64{},
	}
	for _, d := range []string{c.content, c.listings} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, fmt.Errorf("relay: %w", err)
		}
		entries, err := os.ReadDir(d)
		if err != nil {
			return nil, fmt.Errorf("relay: %w", err)
		}
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), tempPrefix) {
				if err := os.Remove(filepath.Join(d, e.Name())); err != nil {
					return nil, fmt.Errorf("relay: %w", err)
				}
				continue
			}
			if d != c.content {
				continue
			}
			info, err := e.Info()
			if err != nil {
				return nil, fmt.Errorf("relay: %w", err)
			}
			c.resize(e.Name(), info.Size())
		}
	}
	return c, nil
}

// resize records the size of the content file name; c.mu is held or c is
// new.
func (c *cache) resize(name string, size int64) {
	c.total += size - c.sizes[name]
	if size == 0 {
		delete(c.sizes, name)
		return
	}
	c.sizes[name] = size
}

// bytes returns the size of the content files.
func (c *cache) bytes() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.total
}

// path returns the file of digest d.
func (c *cache) path(d revision.Digest) string { return filepath.Join(c.content, d.Hex()) }

// holds reports whether the file of d was written or checked by this
// process.
func (c *cache) holds(d revision.Digest) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.checked[d]
	return ok
}

// check reports whether the file of d is there and hashes to d, and
// removes one that does not.
func (c *cache) check(d revision.Digest) bool {
	if c.holds(d) {
		return true
	}
	f, err := os.Open(c.path(d))
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return false
	}
	if hex.EncodeToString(h.Sum(nil)) != d.Hex() {
		c.drop(d)
		return false
	}
	c.took(d, n)
	return true
}

// took records the file of d as one of n bytes that hashes to d.
func (c *cache) took(d revision.Digest, n int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.checked[d] = n
	c.resize(d.Hex(), n)
}

// drop removes the file of d.
func (c *cache) drop(d revision.Digest) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.checked, d)
	if err := os.Remove(c.path(d)); err == nil || errors.Is(err, fs.ErrNotExist) {
		c.resize(d.Hex(), 0)
	}
}

// put stores the content of d that write writes, which write has checked
// against d when it returns nil; on an error nothing is stored.
func (c *cache) put(d revision.Digest, write func(io.Writer) error) error {
	n, err := replace(c.content, d.Hex(), write)
	if err != nil {
		return err
	}
	c.took(d, n)
	return nil
}

// open opens the file of d for reading. A file that is gone, or whose size
// changed since it was checked, matches fs.ErrNotExist: it is fetched
// again.
func (c *cache) open(d revision.Digest) (*os.File, error) {
	c.mu.Lock()
	want, ok := c.checked[d]
	c.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("relay: %s: %w", d, fs.ErrNotExist)
	}
	f, err := os.Open(c.path(d))
	if err == nil {
		info, serr := f.Stat()
		if serr == nil && info.Mode().IsRegular() && info.Size() == want {
			return f, nil
		}
		_ = f.Close()
		err = fs.ErrNotExist
	}
	if errors.Is(err, fs.ErrNotExist) {
		c.drop(d)
	}
	return nil, fmt.Errorf("relay: %s: %w", d, err)
}

// read returns the content of d when it is in the cache and holds at most
// limit bytes.
func (c *cache) read(d revision.Digest, limit int64) ([]byte, bool) {
	if !c.check(d) {
		return nil, false
	}
	f, err := c.open(d)
	if err != nil {
		return nil, false
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	return b, err == nil && int64(len(b)) <= limit
}

// listing is the last answer of the registry about an artifact's
// signatures.
type listing struct {
	At         time.Time
	Signatures []signing.Descriptor
}

// storedListing is the file of a listing: the artifact and the OCI image
// index of its signatures.
type storedListing struct {
	Artifact string          `json:"artifact"`
	At       time.Time       `json:"at"`
	Index    json.RawMessage `json:"index"`
}

// listingFile names the listing file of the artifact name.
func listingFile(name string) string { return revision.Sum([]byte(name)).Hex() }

// loadListing returns the stored listing of the artifact name; false when
// there is none that reads.
func (c *cache) loadListing(name string) (listing, bool) {
	f, err := os.Open(filepath.Join(c.listings, listingFile(name)))
	if err != nil {
		return listing{}, false
	}
	defer func() { _ = f.Close() }()
	var s storedListing
	b, err := io.ReadAll(io.LimitReader(f, maxListing))
	if err != nil || json.Unmarshal(b, &s) != nil || s.Artifact != name {
		return listing{}, false
	}
	sigs, err := signing.ParseReferrers(s.Index)
	if err != nil {
		return listing{}, false
	}
	return listing{At: s.At, Signatures: sigs}, true
}

// storeListing stores the listing of the artifact name.
func (c *cache) storeListing(name string, l listing) error {
	index, err := signing.EncodeReferrers(l.Signatures)
	if err != nil {
		return err
	}
	b, err := json.Marshal(storedListing{Artifact: name, At: l.At, Index: index})
	if err != nil {
		return fmt.Errorf("relay: encode a listing: %w", err)
	}
	_, err = replace(c.listings, listingFile(name), func(w io.Writer) error {
		_, err := w.Write(b)
		return err
	})
	return err
}

// sweep removes every content file whose digest keep does not hold and
// every listing of an artifact names does not hold. Files still being
// written stay.
func (c *cache) sweep(keep map[revision.Digest]bool, names map[string]bool) error {
	contents, err := os.ReadDir(c.content)
	if err != nil {
		return fmt.Errorf("relay: %w", err)
	}
	var errs []error
	for _, e := range contents {
		if strings.HasPrefix(e.Name(), tempPrefix) {
			continue
		}
		d, err := revision.Parse("sha256:" + e.Name())
		if err != nil {
			// No name the cache gives.
			if err := os.Remove(filepath.Join(c.content, e.Name())); err != nil && !errors.Is(err, fs.ErrNotExist) {
				errs = append(errs, err)
			}
			c.mu.Lock()
			c.resize(e.Name(), 0)
			c.mu.Unlock()
			continue
		}
		if !keep[d] {
			c.drop(d)
		}
	}
	kept := make(map[string]bool, len(names))
	for name := range names {
		kept[listingFile(name)] = true
	}
	listings, err := os.ReadDir(c.listings)
	if err != nil {
		return errors.Join(append(errs, fmt.Errorf("relay: %w", err))...)
	}
	for _, e := range listings {
		if strings.HasPrefix(e.Name(), tempPrefix) || kept[e.Name()] {
			continue
		}
		if err := os.Remove(filepath.Join(c.listings, e.Name())); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// replace writes the file name of dir through write: a temporary file,
// renamed over name once write returned nil and removed otherwise. It returns
// the file's size.
func replace(dir, name string, write func(io.Writer) error) (int64, error) {
	f, err := os.CreateTemp(dir, tempPrefix+"*")
	if err != nil {
		return 0, fmt.Errorf("relay: %w", err)
	}
	tmp, replaced := f.Name(), false
	defer func() {
		if !replaced {
			_ = f.Close()
			_ = os.Remove(tmp)
		}
	}()
	if err := write(f); err != nil {
		return 0, err
	}
	n, err := f.Seek(0, io.SeekCurrent)
	if err != nil {
		return 0, fmt.Errorf("relay: %w", err)
	}
	if err := f.Close(); err != nil {
		return 0, fmt.Errorf("relay: %w", err)
	}
	if err := os.Rename(tmp, filepath.Join(dir, name)); err != nil { //nolint:gosec // G703: every name is a digest or a SHA-256 in hexadecimal.
		return 0, fmt.Errorf("relay: %w", err)
	}
	replaced = true
	return n, nil
}
