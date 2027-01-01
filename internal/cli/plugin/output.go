// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package plugin

import (
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"syscall"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
)

// A project may come from somebody else, and the build of one in Go, or of a filter that
// is built already, runs none of its code. So what the project holds decides nothing
// outside its folder (docs/reference/01-cli-and-api-surface.md "Plugin verbs in detail"):
// the CLI writes into a project through write alone.

// buildDir is the folder of a project that build writes into.
const buildDir = "build"

// errLeavesProject is the refusal of a path that leads out of the folder of its project.
var errLeavesProject = errors.New("the path leaves the project folder")

// outputPath is where build writes the file name: build/<name> under p's directory.
func (p *Project) outputPath(name string) string { return filepath.Join(p.Dir, buildDir, name) }

// write writes data as the file name of p's folder build/, which it makes when it is
// missing. A link in the place of the file is replaced and not followed, and one in the
// place of the folder is followed to a folder of the project alone. An error names the file
// and exits 2.
func (p *Project) write(name string, data []byte) error {
	if err := writeBuilt(p.Dir, name, data); err != nil {
		return command.NoResultf("ruralz plugin: cannot write %s: %w", p.outputPath(name), err)
	}
	return nil
}

// writeBuilt is write for the project in dir. The file takes its name once it is complete,
// so nobody reads a part of it.
func writeBuilt(dir, name string, data []byte) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	folder, err := makeBuildDir(root, dir)
	if err != nil {
		return err
	}
	part := filepath.Join(folder, "."+name+"."+rand.Text())
	f, err := root.OpenFile(part, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if closed := f.Close(); err == nil {
		err = closed
	}
	if err == nil {
		err = root.Rename(part, filepath.Join(folder, name))
	}
	if err != nil {
		_ = root.Remove(part)
	}
	return err
}

// makeBuildDir makes the folder build/ of the project in dir, which root has open, unless
// there is one, and returns its path in root: for a link, the path of the folder that it
// leads to.
func makeBuildDir(root *os.Root, dir string) (string, error) {
	err := root.MkdirAll(buildDir, 0o750)
	if _, system := errors.AsType[syscall.Errno](err); err == nil || system {
		return buildDir, err
	}
	// What the system has no error number for is the refusal of a path that leaves the root,
	// for which a root takes each absolute link, one to a folder of the project as well.
	if folder, err := linkedFolder(dir, buildDir); err == nil && filepath.IsLocal(folder) {
		return folder, nil
	}
	return "", errLeavesProject
}

// linkedFolder returns the path from the folder dir to the one that the link name in it
// leads to.
func linkedFolder(dir, name string) (string, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	if dir, err = filepath.EvalSymlinks(dir); err != nil {
		return "", err
	}
	at := filepath.Join(dir, name)
	if to, err := os.Readlink(at); err == nil && filepath.IsAbs(to) {
		at = to // EvalSymlinks does not follow a junction of Windows.
	}
	if at, err = filepath.EvalSymlinks(at); err != nil {
		return "", err
	}
	return filepath.Rel(dir, at)
}
