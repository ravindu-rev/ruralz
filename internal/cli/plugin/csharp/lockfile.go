// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package csharp

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// PDKVersion returns the version of the PDK that the project in dir builds
// with, the one its packages.lock.json resolves.
func PDKVersion(dir string) (string, error) {
	file := filepath.Join(dir, lockFile)
	data, err := os.ReadFile(file) //nolint:gosec // G304: the lock file of the user's project.
	if err != nil {
		return "", err
	}
	// The packages of each target framework, by the id of a package, which
	// NuGet reads in any case.
	var lock struct {
		Dependencies map[string]map[string]struct {
			Resolved string `json:"resolved"`
		} `json:"dependencies"`
	}
	if err := json.Unmarshal(data, &lock); err != nil {
		return "", fmt.Errorf("%s: %w", file, err)
	}
	for _, framework := range slices.Sorted(maps.Keys(lock.Dependencies)) {
		for id, p := range lock.Dependencies[framework] {
			if strings.EqualFold(id, PDK) && p.Resolved != "" {
				return p.Resolved, nil
			}
		}
	}
	return "", fmt.Errorf("%s resolves no %s", file, PDK)
}
