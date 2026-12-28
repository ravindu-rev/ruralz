// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package resolver

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/secret"
)

// TestFromFile: a local file gives the value of a reference of any provider,
// whole or the member its key names, under the size cap and the checks of
// the use, and no failure repeats what the file holds.
func TestFromFile(t *testing.T) {
	const canary = "canary-9f27c1d4e6"
	dir := t.TempDir()
	file := func(name, content string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	whole, object := file("whole", canary+"\n"), file("object", `{"other": 1, "api": "`+canary+`"}`)
	large := file("large", "")
	if err := os.Truncate(large, MaxValueBytes+1); err != nil {
		t.Fatal(err)
	}
	refuses := func([]byte) error { return errors.New("not one of " + canary) }
	for _, tc := range []struct {
		name string
		path string
		use  secret.Use
		want string
		err  error
	}{
		{"the whole file", whole, secret.Use{Ref: secret.Ref{Provider: "env", Name: "RURALZ_SECRET_X"}}, canary + "\n", nil},
		{"the member of a key", object, secret.Use{Ref: secret.Ref{Provider: "vault", Name: "kv/llm", Key: "api"}}, canary, nil},
		{"a key that the file does not hold", object, secret.Use{Ref: secret.Ref{Provider: "vault", Name: "kv/llm", Key: "none"}}, "", errJSONMissing},
		{"a key of a file that is no object", whole, secret.Use{Ref: secret.Ref{Provider: "file", Name: "/x", Key: "api"}}, "", errJSONNotObject},
		{"no file", filepath.Join(dir, "none"), secret.Use{}, "", errNotExist},
		{"a directory", dir, secret.Use{}, "", errNotRegular},
		{"a file over the size cap", large, secret.Use{}, "", errTooLargeValue},
		{"a value of the wrong kind", whole, secret.Use{Kind: secret.KindPEMCertificate}, "", errNoCertificate},
		{"a value the consumer refuses", whole, secret.Use{Check: refuses}, "", errWithheld},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v, err := FromFile(tc.path, tc.use)
			if !errors.Is(err, tc.err) || string(v.Reveal()) != tc.want {
				t.Fatalf("FromFile = a value of %d bytes, %v; want one of %d, %v", v.Len(), err, len(tc.want), tc.err)
			}
			if err != nil && strings.Contains(err.Error(), canary) {
				t.Error("the error repeats the content of the file")
			}
		})
	}
}
