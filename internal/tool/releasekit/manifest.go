// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// manifestFormat identifies the release manifest format.
const manifestFormat = "ruralz.release.v1"

// manifest describes one release directory: what package built, which
// checksums, notes and images belong to it. verify audits the directory
// against it, and the release publishes it, listed in SHA256SUMS.
type manifest struct {
	// Format is manifestFormat.
	Format string `json:"format"`
	// Version is the product version without "v"; Commit the full commit.
	Version string `json:"version"`
	Commit  string `json:"commit"`
	// CommitTime is the commit's time in RFC 3339 UTC, the time of every
	// archive entry and of every file and directory of an image.
	CommitTime string `json:"commitTime"`
	// Toolchain is the go.mod toolchain every binary was built with.
	Toolchain string `json:"toolchain"`
	// Archives lists the archives in artifacts() order.
	Archives []archiveInfo `json:"archives"`
	// Schemas lists the JSON Schema files by name, and Files the other
	// file assets in fileAssets() order.
	Schemas []assetInfo `json:"schemas"`
	Files   []assetInfo `json:"files"`
	// Images is the container image plan the release workflow pushes, in
	// imageSpecs() order, with the digests the image build recorded.
	Images []imagePlan `json:"images"`
	// Chart is the Helm chart: its archive, a file of the directory, and
	// the OCI artifact the release workflow pushes.
	Chart chartInfo `json:"chart"`
	// Scorecard is the OpenSSF Scorecard result of the repository, a file
	// of the directory; null when the build measured none.
	Scorecard *scorecardInfo `json:"scorecard"`
	// Checksums, Signature and Notes name the other files of the
	// directory.
	Checksums string `json:"checksums"`
	Signature string `json:"signature"`
	Notes     string `json:"notes"`
}

// archiveInfo is one archive of the manifest.
type archiveInfo struct {
	Name    string `json:"name"`
	Binary  string `json:"binary"`
	OS      string `json:"os"`
	Arch    string `json:"arch"`
	Support string `json:"support"`
	Size    int64  `json:"size"`
	SHA256  string `json:"sha256"`
	// SBOM names the archive's CycloneDX SBOM, generated after package.
	SBOM string `json:"sbom"`
	// Entries are the archive's members in stored order.
	Entries []entryInfo `json:"entries"`
}

// Entry types.
const (
	entryFile = "file"
	entryDir  = "dir"
)

// entryInfo is one archive member of the manifest.
type entryInfo struct {
	Path string `json:"path"`
	// Type is "file" or "dir".
	Type string `json:"type"`
	// Mode is the octal permission, such as "0644".
	Mode string `json:"mode"`
	// Size and SHA256 describe a file's content; a directory has neither.
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// assetInfo is one file asset: a byte copy of the repository file Source.
type assetInfo struct {
	Name   string `json:"name"`
	Source string `json:"source"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// scorecardInfo is the OpenSSF Scorecard result of the repository.
type scorecardInfo struct {
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
	// Score is the repository's score of 10, which the Scorecard release
	// Tool measured at Date, in RFC 3339, on Commit, then the newest of the
	// default branch: the release's, or a later one.
	Score  float64 `json:"score"`
	Tool   string  `json:"tool"`
	Date   string  `json:"date"`
	Commit string  `json:"commit"`
}

// imagesRecorded reports whether the build recorded the release's images:
// it records all of them or, without Docker, none.
func (m *manifest) imagesRecorded() bool {
	for _, p := range m.Images {
		if p.recorded() {
			return true
		}
	}
	return false
}

// sha256Hex is the hex SHA-256 of data.
func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// entryOf describes a member for the manifest.
func entryOf(m member) entryInfo {
	if m.isDir() {
		return entryInfo{Path: m.Path, Type: entryDir, Mode: fmt.Sprintf("%04o", m.Mode.Perm())}
	}
	return entryInfo{Path: m.Path, Type: entryFile, Mode: fmt.Sprintf("%04o", m.Mode.Perm()), Size: int64(len(m.Data)), SHA256: sha256Hex(m.Data)}
}

// encodeManifest renders a manifest as indented JSON with a final newline.
func encodeManifest(m *manifest) ([]byte, error) {
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

// readManifest reads a manifest strictly: one JSON object, no unknown
// member.
func readManifest(path string) (*manifest, error) {
	m, _, err := loadManifest(path)
	return m, err
}

// loadManifest reads a manifest strictly and also returns its bytes, which
// SHA256SUMS covers: the manifest is published with the release.
func loadManifest(path string) (*manifest, []byte, error) {
	data, err := os.ReadFile(path) //nolint:gosec // The manifest path is the tool's own argument.
	if err != nil {
		return nil, nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var m manifest
	if err := dec.Decode(&m); err != nil {
		return nil, nil, fmt.Errorf("%s: %w", path, err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, nil, fmt.Errorf("%s: data after the manifest object", path)
	}
	return &m, data, nil
}

// parseCommitTime parses a manifest's commitTime: RFC 3339 in UTC, whole
// seconds.
func parseCommitTime(s string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil || !strings.HasSuffix(s, "Z") || t.Nanosecond() != 0 {
		return time.Time{}, fmt.Errorf("commitTime %q is not RFC 3339 UTC in whole seconds", s)
	}
	return t, nil
}

// readToolchain returns the toolchain line of go.mod (such as go1.27.3),
// the Go release every release binary is built with.
func readToolchain(root string) (string, error) {
	data, err := os.ReadFile(filepath.Join(root, "go.mod")) //nolint:gosec // go.mod of the repository root given on the command line.
	if err != nil {
		return "", err
	}
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) == 2 && f[0] == "toolchain" && regexp.MustCompile(`^go1\.[0-9]+(\.[0-9]+)?$`).MatchString(f[1]) {
			return f[1], nil
		}
	}
	return "", errors.New("go.mod has no toolchain line: release builds pin the newest Go patch with one")
}

// ensureEmptyDir creates dir, or accepts it when it exists and is empty,
// so no stale file of an earlier run survives in a release directory.
func ensureEmptyDir(dir string) error {
	entries, err := os.ReadDir(dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return os.MkdirAll(dir, 0o750)
	case err != nil:
		return err
	case len(entries) > 0:
		return fmt.Errorf("output directory %s is not empty", dir)
	}
	return nil
}
