// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package backupstream

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
)

// CheckEmpty returns an error unless the data directory dir, which a restore
// is to fill, is absent or holds nothing but files named in keep.
func CheckEmpty(dir string, keep []string) error {
	if dir == "" {
		return errors.New("no data directory")
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !e.Type().IsRegular() || !slices.Contains(keep, e.Name()) {
			return fmt.Errorf("%s is not an empty Control Store", dir)
		}
	}
	return nil
}

// Clear removes everything that a failed restore wrote to the data directory
// dir, leaving the files named in keep, and dir itself when nothing else is
// left.
func Clear(dir string, keep []string) error {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	kept := 0
	for _, e := range entries {
		if e.Type().IsRegular() && slices.Contains(keep, e.Name()) {
			kept++
			continue
		}
		if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
			return err
		}
	}
	if kept == 0 {
		return os.Remove(dir)
	}
	return nil
}
