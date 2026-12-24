// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package enrollcred

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The parts of a credential the tests read.
const (
	minted  = "rznode1.c2VjcmV0LW1hdGVyaWFs"
	account = "aGVhZGVy.cGF5bG9hZA.c2lnbmF0dXJl"
)

func pin(digit string) string { return "sha256:" + strings.Repeat(digit, 64) }

// files writes files into a new directory and returns the path of its
// token.
func files(t *testing.T, contents map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range contents {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return filepath.Join(dir, "token")
}

// TestRead reads both kinds of credential, a service account token's with
// the fingerprints beside it.
func TestRead(t *testing.T) {
	for name, tc := range map[string]struct {
		files map[string]string
		token string
		pins  Pins
		ok    bool
		want  string
	}{
		"a minted token": {
			files: map[string]string{"token": minted + "\n"},
			token: minted,
		},
		"a minted token beside fingerprints": {
			// Its own fingerprints pin the dial.
			files: map[string]string{"token": minted, ServerCAFile: pin("1"), TrustRootFile: pin("2")},
			token: minted,
		},
		"a service account token": {
			files: map[string]string{"token": account, ServerCAFile: pin("a") + "\n", TrustRootFile: " " + pin("0")},
			token: account, pins: Pins{ServerCA: pin("a"), TrustRoot: pin("0")}, ok: true,
		},
		"no file":                  {files: map[string]string{}, want: "no such file"},
		"an empty file":            {files: map[string]string{"token": "\n"}, want: "does not hold one token"},
		"two tokens":               {files: map[string]string{"token": minted + "\n" + minted}, want: "does not hold one token"},
		"a control byte":           {files: map[string]string{"token": minted + "\x00a"}, want: "does not hold one token"},
		"a file over the limit":    {files: map[string]string{"token": strings.Repeat("a", MaxTokenBytes+1)}, want: "over 16384 bytes"},
		"no server CA fingerprint": {files: map[string]string{"token": account, TrustRootFile: pin("2")}, want: ServerCAFile},
		"no root fingerprint":      {files: map[string]string{"token": account, ServerCAFile: pin("2")}, want: TrustRootFile},
		"a fingerprint in capitals": {
			files: map[string]string{"token": account, ServerCAFile: pin("A"), TrustRootFile: pin("2")},
			want:  "does not hold sha256: and 64 lower-case hex digits",
		},
		"a fingerprint without its algorithm": {
			files: map[string]string{"token": account, ServerCAFile: pin("a"), TrustRootFile: strings.Repeat("2", 64)},
			want:  TrustRootFile + " does not hold",
		},
		"a fingerprint file over the limit": {
			files: map[string]string{"token": account, ServerCAFile: strings.Repeat(" ", 1025), TrustRootFile: pin("2")},
			want:  "over 1024 bytes",
		},
	} {
		t.Run(name, func(t *testing.T) {
			c, err := Read(files(t, tc.files))
			if tc.want != "" {
				if !errors.Is(err, ErrCredential) || !strings.Contains(err.Error(), tc.want) || c != (Credential{}) {
					t.Errorf("Read = %v, %v; want ErrCredential naming %q", c, err, tc.want)
				}
				if err != nil && (strings.Contains(err.Error(), minted) || strings.Contains(err.Error(), account)) {
					t.Errorf("the error holds the token: %v", err)
				}
				return
			}
			pins, ok := c.Pins()
			if err != nil || c.Token() != tc.token || ok != tc.ok || pins != tc.pins {
				t.Errorf("Read = %q with %+v (%v), %v; want %q with %+v (%v)", c.Token(), pins, ok, err, tc.token, tc.pins, tc.ok)
			}
		})
	}
}

// TestReadRefusesOtherFiles reads nothing but regular files.
func TestReadRefusesOtherFiles(t *testing.T) {
	if _, err := Read(t.TempDir()); !errors.Is(err, ErrCredential) || !strings.Contains(err.Error(), "not a regular file") {
		t.Errorf("Read of a directory = %v, want ErrCredential", err)
	}
}

// project writes a projected volume as the kubelet does: the files in a
// directory of their own, which ..data links to and through which the
// volume's names link.
func project(t *testing.T, volume, version string, contents map[string]string) {
	t.Helper()
	dir := filepath.Join(volume, version)
	if err := os.Mkdir(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	for name, content := range contents {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(projectionLink, name), filepath.Join(volume, name)); err != nil && !errors.Is(err, os.ErrExist) {
			t.Fatal(err)
		}
	}
	next := filepath.Join(volume, "..data_tmp")
	if err := os.Symlink(version, next); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(next, filepath.Join(volume, projectionLink)); err != nil {
		t.Fatal(err)
	}
}

// TestReadProjectedVolume starts over when the kubelet replaces the files
// while they are read, so a token and its fingerprints are of one
// projection.
func TestReadProjectedVolume(t *testing.T) {
	version := func(n int) map[string]string {
		p := pin(fmt.Sprintf("%x", n))
		return map[string]string{"token": fmt.Sprintf("a%d.b.c", n), ServerCAFile: p, TrustRootFile: p}
	}
	for name, tc := range map[string]struct{ swaps, reads, last int }{
		"at rest":                   {swaps: 0, reads: 1, last: 0},
		"replaced once":             {swaps: 1, reads: 2, last: 1},
		"replaced during each read": {swaps: 9, reads: maxReads, last: maxReads},
	} {
		t.Run(name, func(t *testing.T) {
			volume := t.TempDir()
			project(t, volume, "..v0", version(0))
			reads := 0
			c, err := readStable(filepath.Join(volume, "token"), func(path string, limit int64) (string, error) {
				s, err := content(path, limit)
				if filepath.Base(path) == "token" {
					if reads++; reads <= tc.swaps {
						v := fmt.Sprintf("..v%d", reads)
						project(t, volume, v, version(reads))
					}
				}
				return s, err
			})
			pins, _ := c.Pins()
			want := version(tc.last)
			if err != nil || reads != tc.reads || pins != (Pins{ServerCA: want[ServerCAFile], TrustRoot: want[TrustRootFile]}) {
				t.Fatalf("Read = %+v, %v after %d reads; want the fingerprints of projection %d after %d", pins, err, reads, tc.last, tc.reads)
			}
			if tc.swaps < maxReads && c.Token() != want["token"] {
				t.Errorf("Read = %q, want the token of projection %d", c.Token(), tc.last)
			}
		})
	}
}

// TestCredentialHidesToken prints a credential's kind and never its token.
func TestCredentialHidesToken(t *testing.T) {
	for name, want := range map[string]string{minted: "minted token", account: "service account token"} {
		c, err := Read(files(t, map[string]string{"token": name, ServerCAFile: pin("a"), TrustRootFile: pin("b")}))
		if err != nil {
			t.Fatal(err)
		}
		var log bytes.Buffer
		slog.New(slog.NewJSONHandler(&log, nil)).LogAttrs(t.Context(), slog.LevelInfo, "credential", slog.Any("credential", c))
		inJSON, err := json.Marshal(c) //nolint:staticcheck // SA9005: that it holds nothing is what the test checks.
		if err != nil {
			t.Fatal(err)
		}
		texts := []string{log.String(), string(inJSON), fmt.Sprint(c), fmt.Sprintf("%#v", c), fmt.Sprintf("%+v", c), fmt.Sprintf("%s", c), fmt.Sprintf("%x", c)}
		for _, text := range texts {
			if strings.Contains(text, name) {
				t.Errorf("%q holds the token", text)
			}
		}
		if !strings.Contains(log.String(), want) || fmt.Sprint(c) != want {
			t.Errorf("the credential prints as %q and logs as %s, want %q", fmt.Sprint(c), log.String(), want)
		}
	}
	if got := (Credential{}).String(); got != "no token" {
		t.Errorf("the zero Credential prints as %q", got)
	}
}

// TestIsServiceAccountToken tells the two kinds of token apart by their
// form.
func TestIsServiceAccountToken(t *testing.T) {
	for token, want := range map[string]bool{account: true, minted: false, "": false, "a.b.c.d": false} {
		if got := IsServiceAccountToken(token); got != want {
			t.Errorf("IsServiceAccountToken(%q) = %v, want %v", token, got, want)
		}
	}
}
