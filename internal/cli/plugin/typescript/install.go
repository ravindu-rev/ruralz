// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package typescript

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
)

// install installs the packages of p, which misses missing. No package runs a
// script of its own: esbuild's makes its command start faster, and no other
// has one.
func install(ctx context.Context, p Project, missing []string) error {
	if _, err := os.Stat(filepath.Join(p.Dir, "package.json")); err != nil {
		return command.NoResultf("a TypeScript Plugin project has a package.json, which depends on %s: %w", strings.Join(missing, " and "), err)
	}
	args, err := installer(p.Dir)
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, args[0], args[1:]...) //nolint:gosec // G204: the package manager on PATH on the user's project.
	cmd.Dir, cmd.Stdout, cmd.Stderr = p.Dir, p.Stderr, p.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("the install of its packages: %w", err)
	}
	return nil
}

// installer returns the command that installs the packages of the project in
// dir, development packages too: exactly those of its lockfile, with the
// package manager that wrote it. Without a lockfile it is npm, which comes
// with Node.js, or else pnpm, and either writes one.
func installer(dir string) ([]string, error) {
	npm := func(verb string) []string {
		return []string{"npm", verb, "--include=dev", "--ignore-scripts", "--no-audit", "--no-fund", "--no-update-notifier"}
	}
	pnpm := func(flags ...string) []string {
		return append([]string{"pnpm", "install", "--prod=false", "--ignore-scripts"}, flags...)
	}
	for _, l := range []struct {
		file string
		args []string
	}{
		{"package-lock.json", npm("ci")},
		{"npm-shrinkwrap.json", npm("ci")},
		{"pnpm-lock.yaml", pnpm("--frozen-lockfile")},
		{"yarn.lock", nil},
		{"bun.lock", nil},
		{"bun.lockb", nil},
	} {
		if _, err := os.Stat(filepath.Join(dir, l.file)); errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if l.args == nil {
			return nil, command.NoResultf("the packages of %s are not installed: install them with the package manager that wrote its %s", dir, l.file)
		}
		path, err := exec.LookPath(l.args[0])
		if err != nil {
			return nil, command.NoResultf("%s is not on PATH: it installs the packages of %s", l.args[0], filepath.Join(dir, l.file))
		}
		return append([]string{path}, l.args[1:]...), nil
	}
	for _, args := range [][]string{npm("install"), pnpm()} {
		if path, err := exec.LookPath(args[0]); err == nil {
			return append([]string{path}, args[1:]...), nil
		}
	}
	return nil, command.NoResultf("npm is not on PATH: npm or pnpm installs the packages of a TypeScript Plugin")
}
