// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestClassify(t *testing.T) {
	cases := map[string]string{
		"Apache License\nVersion 2.0, January 2004":                                                               "Apache-2.0",
		"Permission is hereby granted, free of charge, to any person":                                             "MIT",
		"Redistribution and use in source and binary forms ... Neither the name of Google":                        "BSD-3-Clause",
		"Redistribution and use in source and binary forms, with or without\nmodification, are permitted":         "BSD-2-Clause",
		"Permission to use, copy, modify, and/or distribute this software for any purpose with or without fee":    "ISC",
		"Mozilla Public License Version 2.0":                                                                      "MPL-2.0",
		"GNU GENERAL PUBLIC LICENSE Version 3":                                                                    "GPL",
		"GNU AFFERO GENERAL PUBLIC LICENSE":                                                                       "AGPL",
		"GNU LESSER GENERAL PUBLIC LICENSE":                                                                       "LGPL",
		"Server Side Public License":                                                                              "SSPL",
		"Business Source License 1.1":                                                                             "BUSL",
		"Redis Source Available License 2.0":                                                                      "RSAL",
		"Eclipse Public License - v 2.0":                                                                          "EPL",
		"Eclipse Distribution License - v 1.0 ... Redistribution and use in source and binary forms":              "EDL-1.0",
		"All rights reserved.":                                                                                    "unknown",
		"This GNU General Public License text also says Permission is hereby granted, free of charge, somewhere.": "GPL",
	}
	for text, want := range cases {
		if got := classify(text); got != want {
			t.Errorf("classify(%q) = %s, want %s", text, got, want)
		}
	}
}

// mplDefinitions is the opening and section 1.12 of the MPL-2.0 text as
// hashicorp's modules ship it, curly quotes and line breaks included.
const mplDefinitions = "Copyright IBM Corp. 2013, 2026\n\nMozilla Public License, version 2.0\n\n1. Definitions\n\n" +
	"1.12. “Secondary License”\n\n      means either the GNU General Public License, Version 2.0, the GNU Lesser\n" +
	"      General Public License, Version 2.1, the GNU Affero General Public\n" +
	"      License, Version 3.0, or any later versions of those licenses.\n"

// TestClassifyMPLText is the regression test of the MPL-2.0 text of
// raft, raft-boltdb/v2, go-immutable-radix and golang-lru reading as
// AGPL: its Secondary License definition names the GNU licenses. The text
// classifies as MPL-2.0, and a GNU license text in the same file still
// fails.
func TestClassifyMPLText(t *testing.T) {
	if got := classify(mplDefinitions); got != "MPL-2.0" {
		t.Errorf("classify(the MPL-2.0 text) = %s, want MPL-2.0", got)
	}
	withAGPL := mplDefinitions + "\nGNU AFFERO GENERAL PUBLIC LICENSE\nVersion 3, 19 November 2007\n"
	if got := classify(withAGPL); got != "AGPL" {
		t.Errorf("classify(MPL-2.0 beside an AGPL text) = %s, want AGPL", got)
	}
	if got := classify("The GNU Affero General Public License, Version 3.0, or any later versions of those licenses"); got != "AGPL" {
		t.Errorf("classify(a GNU text quoting the clause without MPL) = %s, want AGPL", got)
	}
}

// eplDefinitions is the opening and the Secondary License definition of the
// EPL-2.0 text as paho.golang ships it in LICENSE, its notice that offers the
// EDL-1.0 as well included.
const eplDefinitions = "Eclipse Public License - v 2.0 (EPL-2.0)\n\nThis program and the accompanying materials\n" +
	"are made available under the terms of the Eclipse Public License v2.0\nand Eclipse Distribution License v1.0 which accompany this distribution.\n\n" +
	"1. DEFINITIONS\n\n\"Secondary License\" means either the GNU General Public License,\n" +
	"Version 2.0, or any later versions of that license, including any\nexceptions or additional permissions as identified by the initial\nContributor.\n"

// TestClassifyEPLText: an EPL-2.0 text, whose Secondary License definition
// names the GNU GPL, classifies as EPL, and a GNU license text in the same file
// still fails.
func TestClassifyEPLText(t *testing.T) {
	if got := classify(eplDefinitions); got != "EPL" {
		t.Errorf("classify(the EPL-2.0 text) = %s, want EPL", got)
	}
	if got := classify(eplDefinitions + "\nGNU GENERAL PUBLIC LICENSE\nVersion 2, June 1991\n"); got != "GPL" {
		t.Errorf("classify(EPL-2.0 beside a GPL text) = %s, want GPL", got)
	}
	if got := classify("The GNU General Public License, Version 2.0, or any later versions of that license"); got != "GPL" {
		t.Errorf("classify(a GNU text quoting the clause without EPL) = %s, want GPL", got)
	}
}

func TestLegalKind(t *testing.T) {
	cases := map[string]string{
		"LICENSE": kindLicense, "license.txt": kindLicense, "LICENSE-APACHE": kindLicense, "LICENCE": kindLicense, //nolint:misspell // LICENCE is a real file name spelling.
		"COPYING": kindLicense, "UNLICENSE": kindLicense, "PATENTS": kindPatents, "NOTICE": kindNotice,
		"NOTICE.txt": kindNotice, "README.md": "", "go.mod": "", "licenses.go": kindLicense,
		"epl-v20": kindLicense, "edl-v10": kindLicense, "EPL-v20.html": kindLicense, "epl.go": "",
	}
	for name, want := range cases {
		if got := legalKind(name); got != want {
			t.Errorf("legalKind(%q) = %q, want %q", name, got, want)
		}
	}
}

// TestReadLegal covers the directory reader: license, patent and notice
// files only, sorted, with CRLF and a byte order mark normalized away.
func TestReadLegal(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"LICENSE-MIT":    "Permission is hereby granted, free of charge\r\n\r\n",
		"LICENSE-APACHE": "\ufeffApache License\nVersion 2.0",
		"NOTICE":         "Copyright Example Authors",
		"PATENTS":        "Additional IP Rights Grant",
		"README.md":      "GNU General Public License",
	}
	for name, text := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(dir, "LICENSES"), 0o750); err != nil {
		t.Fatal(err)
	}
	got, err := readLegal(dir)
	if err != nil {
		t.Fatal(err)
	}
	want := []legalText{
		{Rel: "LICENSE-APACHE", Kind: kindLicense, Text: "Apache License\nVersion 2.0\n"},
		{Rel: "LICENSE-MIT", Kind: kindLicense, Text: "Permission is hereby granted, free of charge\n"},
		{Rel: "NOTICE", Kind: kindNotice, Text: "Copyright Example Authors\n"},
		{Rel: "PATENTS", Kind: kindPatents, Text: "Additional IP Rights Grant\n"},
	}
	if !slices.Equal(got, want) {
		t.Errorf("readLegal = %+v\nwant %+v", got, want)
	}
	if _, err := readLegal(filepath.Join(dir, "missing")); err == nil {
		t.Error("missing directory not reported")
	}
}

// fakeFS maps directories (slash paths) to their legal texts; the
// directory "broken" fails.
func fakeFS(dirs map[string][]legalText) dirReader {
	return func(dir string) ([]legalText, error) {
		dir = filepath.ToSlash(dir)
		if dir == "broken" {
			return nil, errors.New("read error")
		}
		return dirs[dir], nil
	}
}

func lic(text string) []legalText {
	return []legalText{{Rel: "LICENSE", Kind: kindLicense, Text: text + "\n"}}
}

const (
	mitText = "Permission is hereby granted, free of charge"
	gplText = "GNU General Public License"
	mplText = "Mozilla Public License Version 2.0"
	bsdText = "Redistribution and use in source and binary forms. Neither the name of"
	iscText = "Permission to use, copy, modify, and/or distribute this software for any purpose with or without fee is hereby granted"
)

func mod(path, version string) *goModule {
	return &goModule{Path: path, Version: version, Dir: path}
}

func pkg(importPath string, m *goModule) goPackage {
	return goPackage{ImportPath: importPath, Dir: filepath.FromSlash(importPath), Module: m}
}

func TestAnalyze(t *testing.T) {
	read := fakeFS(map[string][]legalText{
		"example.com/mit":                     lic(mitText),
		"example.com/gpl":                     lic(gplText),
		"example.com/dual":                    append(lic(mitText), legalText{Rel: "LICENSE-GPL", Kind: kindLicense, Text: gplText}),
		"example.com/mpl":                     lic(mplText),
		"github.com/hashicorp/raft":           lic(mplText),
		"github.com/eclipse/paho.golang":      {{Rel: "LICENSE", Kind: kindLicense, Text: eplDefinitions}, {Rel: "edl-v10", Kind: kindLicense, Text: "Eclipse Distribution License"}},
		"github.com/gorilla/websocket":        lic("Redistribution and use in source and binary forms"),
		"example.com/crypto":                  lic(mitText),
		"golang.org/x/crypto":                 lic(bsdText),
		"github.com/quic-go/quic-go":          lic(mitText),
		"example.com/replacement":             lic(mitText),
		"github.com/hashicorp/raft-boltdb/v2": lic(mplText),
		"github.com/klauspost/compress":       lic(bsdText),
	})
	pkgs := []goPackage{
		{ImportPath: "fmt", Standard: true},
		{ImportPath: "github.com/ravindu-rev/ruralz/internal/cli", Module: &goModule{Path: "github.com/ravindu-rev/ruralz", Main: true}},
		pkg("example.com/mit/a", mod("example.com/mit", "v1.0.0")),
		pkg("example.com/mit/b", mod("example.com/mit", "v1.0.0")),
		pkg("example.com/gpl", mod("example.com/gpl", "v1.0.0")),
		pkg("example.com/dual", mod("example.com/dual", "v1.0.0")),
		pkg("example.com/mpl", mod("example.com/mpl", "v1.0.0")),
		pkg("github.com/hashicorp/raft", mod("github.com/hashicorp/raft", "v1.8.0")),
		pkg("github.com/hashicorp/raft-boltdb/v2", mod("github.com/hashicorp/raft-boltdb/v2", "v2.4.1")),
		pkg("github.com/eclipse/paho.golang/paho", mod("github.com/eclipse/paho.golang", "v0.23.0")),
		pkg("github.com/gorilla/websocket", mod("github.com/gorilla/websocket", "v1.5.1")),
		pkg("github.com/klauspost/compress/zstd", mod("github.com/klauspost/compress", "v1.19.1")),
		pkg("example.com/crypto/sign", mod("example.com/crypto", "v1.0.0")),
		pkg("golang.org/x/crypto/chacha20", mod("golang.org/x/crypto", "v0.40.0")),
		pkg("github.com/quic-go/quic-go/internal/handshake/crypto", mod("github.com/quic-go/quic-go", "v0.63.0")),
		{ImportPath: "example.com/replaced", Dir: "example.com/replacement", Module: &goModule{Path: "example.com/replaced", Version: "v1.0.0", Replace: mod("example.com/replacement", "")}},
		{ImportPath: "example.com/nodir", Module: &goModule{Path: "example.com/nodir", Version: "v1.0.0"}},
		pkg("example.com/nolicense", mod("example.com/nolicense", "v1.0.0")),
	}
	got, err := analyze(target{"ruralzd", "linux", "amd64"}, pkgs, read)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"example.com/gpl: license GPL is not allowed",
		"example.com/dual: licenses GPL, MIT include GPL, which is not allowed; a module licensed under any one of them needs an election",
		"example.com/mpl: license MPL-2.0 is not allowed",
		"github.com/hashicorp/raft: ruralzd never links Raft",
		"github.com/hashicorp/raft-boltdb/v2: ruralzd never links Raft",
		"github.com/hashicorp/raft-boltdb/v2 v2.4.1 is below the advisory floor v2.4.2",
		"github.com/gorilla/websocket v1.5.1 is below the advisory floor v1.5.3",
		"github.com/klauspost/compress v1.19.1 is below the advisory floor v1.20.2",
		"example.com/crypto/sign: cryptography outside Go crypto",
		"golang.org/x/crypto/chacha20: golang.org/x/crypto package off the FIPS delegation allowlist",
		"example.com/nodir: module source not downloaded",
		"example.com/nolicense: no license text found",
	}
	joined := strings.Join(got.findings, "\n")
	for _, w := range want {
		if !strings.Contains(joined, w) {
			t.Errorf("missing finding %q in:\n%s", w, joined)
		}
	}
	if len(got.findings) != len(want) {
		t.Errorf("got %d findings, want %d:\n%s", len(got.findings), len(want), joined)
	}
	for _, g := range got.findings {
		if !strings.HasPrefix(g, "ruralzd linux/amd64: ") {
			t.Errorf("finding lacks its target: %q", g)
		}
	}
	// Every linked third-party module is reported once, sorted, with its
	// classified licenses; the paho election is recorded.
	var paths []string
	for _, m := range got.modules {
		paths = append(paths, m.Path)
		switch m.Path {
		case "example.com/mit":
			if !slices.Equal(m.IDs, []string{"MIT"}) || len(m.Texts) != 1 {
				t.Errorf("example.com/mit notice = %+v", m)
			}
		case "github.com/eclipse/paho.golang":
			if m.Election != "EDL-1.0" || !slices.Equal(m.IDs, []string{"EDL-1.0", "EPL"}) {
				t.Errorf("paho notice = %+v", m)
			}
		case "example.com/replaced":
			if m.ReplacePath != "example.com/replacement" || m.ReplaceVersion != "" {
				t.Errorf("replaced notice = %+v", m)
			}
		}
	}
	if !slices.IsSorted(paths) || len(paths) != 15 {
		t.Errorf("modules = %v, want 15 sorted paths", paths)
	}
	// Raft is allowed outside ruralzd.
	other, err := analyze(target{"ruralz-control", "linux", "amd64"}, pkgs[:8], read)
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range other.findings {
		if strings.Contains(g, "never links Raft") || strings.Contains(g, "hashicorp/raft: license") {
			t.Errorf("unexpected finding for ruralz-control: %q", g)
		}
	}
	if _, err := analyze(target{"ruralz", "linux", "amd64"}, []goPackage{{ImportPath: "x", Module: &goModule{Path: "x", Dir: "broken"}}}, fakeFS(nil)); err == nil {
		t.Error("read error not reported")
	}
}

// TestAnalyzeJWXDenylist: ruralz never links jwx, at any major version,
// since the offline Policy checks it links import no module the CLI does
// not link (Dependency graph); ruralzd and ruralz-control link it freely,
// and the modules jwx links are not jwx.
func TestAnalyzeJWXDenylist(t *testing.T) {
	read := fakeFS(map[string][]legalText{
		"github.com/lestrrat-go/jwx/v4": lic(mitText),
		"github.com/lestrrat-go/jwx":    lic(mitText),
		"github.com/lestrrat-go/dsig":   lic(mitText),
	})
	jwx := []goPackage{
		pkg("github.com/lestrrat-go/jwx/v4/jws", mod("github.com/lestrrat-go/jwx/v4", "v4.5.0")),
		pkg("github.com/lestrrat-go/jwx/v4/jwk", mod("github.com/lestrrat-go/jwx/v4", "v4.5.0")),
	}
	old := []goPackage{pkg("github.com/lestrrat-go/jwx/jws", mod("github.com/lestrrat-go/jwx", "v1.2.29"))}
	dsig := []goPackage{pkg("github.com/lestrrat-go/dsig", mod("github.com/lestrrat-go/dsig", "v1.4.0"))}
	for _, tt := range []struct {
		name   string
		target target
		pkgs   []goPackage
		want   string
	}{
		{"ruralz links jwx v4", target{"ruralz", "windows", "amd64"}, jwx, "ruralz windows/amd64: github.com/lestrrat-go/jwx/v4: ruralz never links jwx"},
		{"ruralz links jwx v1", target{"ruralz", "linux", "arm64"}, old, "ruralz linux/arm64: github.com/lestrrat-go/jwx: ruralz never links jwx"},
		{"ruralz links dsig alone", target{"ruralz", "linux", "amd64"}, dsig, ""},
		{"ruralzd", target{"ruralzd", "linux", "amd64"}, jwx, ""},
		{"ruralz-control", target{"ruralz-control", "darwin", "arm64"}, jwx, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := analyze(tt.target, tt.pkgs, read)
			if err != nil {
				t.Fatal(err)
			}
			if tt.want == "" {
				if len(got.findings) != 0 {
					t.Errorf("findings = %q, want none", got.findings)
				}
				return
			}
			if len(got.findings) != 1 || !strings.HasPrefix(got.findings[0], tt.want) {
				t.Errorf("findings = %q, want one starting %q", got.findings, tt.want)
			}
		})
	}
}

// TestAnalyzeAWSDenylist: ruralz never links the AWS SDK or smithy-go,
// whose signer only the auth.upstream-sigv4 Filter uses, since the offline
// Policy checks it links import no module the CLI does not link;
// ruralzd and ruralz-control link them freely.
func TestAnalyzeAWSDenylist(t *testing.T) {
	read := fakeFS(map[string][]legalText{
		"github.com/aws/aws-sdk-go-v2":             lic(mitText),
		"github.com/aws/aws-sdk-go-v2/service/kms": lic(mitText),
		"github.com/aws/smithy-go":                 lic(mitText),
	})
	signer := []goPackage{pkg("github.com/aws/aws-sdk-go-v2/aws/signer/v4", mod("github.com/aws/aws-sdk-go-v2", "v1.47.8"))}
	kms := []goPackage{pkg("github.com/aws/aws-sdk-go-v2/service/kms", mod("github.com/aws/aws-sdk-go-v2/service/kms", "v1.62.5"))}
	smithy := []goPackage{pkg("github.com/aws/smithy-go/middleware", mod("github.com/aws/smithy-go", "v1.28.8"))}
	for _, tt := range []struct {
		name   string
		target target
		pkgs   []goPackage
		want   string
	}{
		{"ruralz links the signer", target{"ruralz", "darwin", "arm64"}, signer, "ruralz darwin/arm64: github.com/aws/aws-sdk-go-v2: ruralz never links the AWS SDK"},
		{"ruralz links a service client", target{"ruralz", "windows", "amd64"}, kms, "ruralz windows/amd64: github.com/aws/aws-sdk-go-v2/service/kms: ruralz never links the AWS SDK"},
		{"ruralz links smithy-go", target{"ruralz", "linux", "amd64"}, smithy, "ruralz linux/amd64: github.com/aws/smithy-go: ruralz never links the AWS SDK"},
		{"ruralzd", target{"ruralzd", "linux", "arm64"}, signer, ""},
		{"ruralz-control", target{"ruralz-control", "linux", "amd64"}, kms, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := analyze(tt.target, tt.pkgs, read)
			if err != nil {
				t.Fatal(err)
			}
			if tt.want == "" {
				if len(got.findings) != 0 {
					t.Errorf("findings = %q, want none", got.findings)
				}
				return
			}
			if len(got.findings) != 1 || !strings.HasPrefix(got.findings[0], tt.want) {
				t.Errorf("findings = %q, want one starting %q", got.findings, tt.want)
			}
		})
	}
}

// TestAnalyzeControlStoreDrivers: ruralzd links none of the libraries of the
// Control Store's drivers, which ruralz-control, and ruralz for its restore,
// link freely.
func TestAnalyzeControlStoreDrivers(t *testing.T) {
	for _, module := range []string{"github.com/hashicorp/raft", "github.com/hashicorp/raft-boltdb/v2", "github.com/jackc/pgx/v5"} {
		for _, binary := range []string{"ruralzd", "ruralz-control", "ruralz"} {
			got, err := analyze(target{binary, "linux", "amd64"}, []goPackage{pkg(module, mod(module, "v9.0.0"))}, fakeFS(map[string][]legalText{module: lic(mitText)}))
			if err != nil {
				t.Fatal(err)
			}
			refused := slices.ContainsFunc(got.findings, func(f string) bool { return strings.Contains(f, module+": ruralzd never links Raft or pgx") })
			if want := binary == "ruralzd"; refused != want || !want && len(got.findings) != 0 {
				t.Errorf("%s that links %s: findings = %q, want it refused: %v", binary, module, got.findings, want)
			}
		}
	}
}

// TestAnalyzeChartHelper: the Helm chart's helper links no Raft, no pgx, no jwx
// and no AWS SDK, at any major version or as a module below them, and links
// client-go freely.
func TestAnalyzeChartHelper(t *testing.T) {
	kube := target{"ruralz-control-kube", "linux", "arm64"}
	for _, tt := range []struct {
		module string
		denied bool
	}{
		{"github.com/hashicorp/raft", true},
		{"github.com/hashicorp/raft-boltdb/v2", true},
		{"github.com/jackc/pgx/v5", true},
		{"github.com/lestrrat-go/jwx/v4", true},
		{"github.com/aws/aws-sdk-go-v2/service/kms", true},
		{"github.com/aws/smithy-go", true},
		{"github.com/oschwald/maxminddb-golang/v2", true},
		{"k8s.io/client-go", false},
	} {
		t.Run(tt.module, func(t *testing.T) {
			got, err := analyze(kube, []goPackage{pkg(tt.module, mod(tt.module, "v9.0.0"))}, fakeFS(map[string][]legalText{tt.module: lic(mitText)}))
			if err != nil {
				t.Fatal(err)
			}
			switch {
			case !tt.denied && len(got.findings) != 0:
				t.Errorf("findings = %q, want none", got.findings)
			case tt.denied && (len(got.findings) != 1 || !strings.HasPrefix(got.findings[0], "ruralz-control-kube linux/arm64: "+tt.module+": ")):
				t.Errorf("findings = %q, want one for %s", got.findings, tt.module)
			}
		})
	}
}

// TestAnalyzeGatewayOnly: only ruralzd links the MaxMind DB reader, which
// the authz.geoip Filter alone uses; ruralz and ruralz-control linking it,
// at any major version, is a finding.
func TestAnalyzeGatewayOnly(t *testing.T) {
	read := fakeFS(map[string][]legalText{
		"github.com/oschwald/maxminddb-golang/v2": lic(iscText),
		"github.com/oschwald/maxminddb-golang":    lic(iscText),
	})
	v2 := []goPackage{pkg("github.com/oschwald/maxminddb-golang/v2", mod("github.com/oschwald/maxminddb-golang/v2", "v2.9.0"))}
	v1 := []goPackage{pkg("github.com/oschwald/maxminddb-golang", mod("github.com/oschwald/maxminddb-golang", "v1.13.1"))}
	for _, tt := range []struct {
		name   string
		target target
		pkgs   []goPackage
		want   string
	}{
		{"ruralzd", target{"ruralzd", "linux", "amd64"}, v2, ""},
		{"ruralz", target{"ruralz", "windows", "amd64"}, v2, "ruralz windows/amd64: github.com/oschwald/maxminddb-golang/v2: only ruralzd links the MaxMind DB reader"},
		{"ruralz-control", target{"ruralz-control", "linux", "arm64"}, v2, "ruralz-control linux/arm64: github.com/oschwald/maxminddb-golang/v2: only ruralzd links the MaxMind DB reader"},
		{"ruralz, v1", target{"ruralz", "darwin", "arm64"}, v1, "ruralz darwin/arm64: github.com/oschwald/maxminddb-golang: only ruralzd links the MaxMind DB reader"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := analyze(tt.target, tt.pkgs, read)
			if err != nil {
				t.Fatal(err)
			}
			if tt.want == "" {
				if len(got.findings) != 0 {
					t.Errorf("findings = %q, want none", got.findings)
				}
				return
			}
			if len(got.findings) != 1 || !strings.HasPrefix(got.findings[0], tt.want) {
				t.Errorf("findings = %q, want one starting %q", got.findings, tt.want)
			}
		})
	}
}

// TestDenied covers the module match of the denylists: a root, a later
// major version or a path below it, and a sibling module named after it,
// never a module that only shares a prefix.
func TestDenied(t *testing.T) {
	roots := []string{"github.com/hashicorp/raft", "github.com/lestrrat-go/jwx"}
	cases := map[string]bool{
		"github.com/hashicorp/raft":           true,
		"github.com/hashicorp/raft-boltdb/v2": true,
		"github.com/lestrrat-go/jwx/v4":       true,
		"github.com/lestrrat-go/jwx":          true,
		"github.com/lestrrat-go/jwxtra":       false,
		"github.com/lestrrat-go/dsig":         false,
		"github.com/hashicorp/rafty":          false,
		"github.com/hashicorp/go-hclog":       false,
	}
	for path, want := range cases {
		if got := denied(path, roots); got != want {
			t.Errorf("denied(%q) = %v, want %v", path, got, want)
		}
	}
}

// TestAnalyzeNestedLicense: a linked package inside a directory with its
// own license text is governed by that text, which G2 checks and the
// notices include; packages without one fall back to the module root.
func TestAnalyzeNestedLicense(t *testing.T) {
	read := fakeFS(map[string][]legalText{
		"example.com/m":                    append(lic(mitText), legalText{Rel: "NOTICE", Kind: kindNotice, Text: "Example notice\n"}),
		"example.com/m/third_party/gplish": lic(gplText),
		"example.com/m/third_party/bsdish": lic(bsdText),
	})
	m := mod("example.com/m", "v1.2.0")
	pkgs := []goPackage{
		pkg("example.com/m/a/b", m),
		pkg("example.com/m/third_party/gplish/x", m),
		pkg("example.com/m/third_party/bsdish", m),
	}
	got, err := analyze(target{"ruralz", "linux", "amd64"}, pkgs, read)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.findings) != 1 || !strings.Contains(got.findings[0], "example.com/m (third_party/gplish): license GPL is not allowed (G2)") {
		t.Errorf("findings = %q, want one for the nested GPL text", got.findings)
	}
	if len(got.modules) != 1 {
		t.Fatalf("modules = %+v", got.modules)
	}
	var rels []string
	for _, x := range got.modules[0].Texts {
		rels = append(rels, x.Rel)
	}
	if want := []string{"LICENSE", "NOTICE", "third_party/bsdish/LICENSE", "third_party/gplish/LICENSE"}; !slices.Equal(rels, want) {
		t.Errorf("texts = %v, want %v", rels, want)
	}
	if want := []string{"BSD-3-Clause", "GPL", "MIT"}; !slices.Equal(got.modules[0].IDs, want) {
		t.Errorf("IDs = %v, want %v", got.modules[0].IDs, want)
	}
}

// TestCheckLicenseOverride: a reviewed override replaces the classified
// texts of its key, a module root or a nested directory.
func TestCheckLicenseOverride(t *testing.T) {
	ids, override, finding := checkLicense("example.com/m", "example.com/m", lic("All rights reserved."))
	if finding == "" || override != "" || !slices.Equal(ids, []string{"unknown"}) {
		t.Errorf("unknown text: ids %v, override %q, finding %q", ids, override, finding)
	}
	if _, _, finding := checkLicense("example.com/m", "example.com/m", nil); !strings.Contains(finding, "no license text found") {
		t.Errorf("no text: finding %q", finding)
	}
	if _, _, finding := checkLicense("github.com/hashicorp/raft", "github.com/hashicorp/raft", lic(mplText)); finding != "" {
		t.Errorf("MPL-2.0 exception: finding %q", finding)
	}
}

// TestModuleWithoutTexts covers a Go module that ships no license text: its
// reviewed license admits it, and the text its repository has enters the
// notices once, however many packages of the module are linked. One without a
// text of its own in licenses/ says that its license was reviewed.
func TestModuleWithoutTexts(t *testing.T) {
	logger := mod("github.com/jensneuse/abstractlogger", "v0.0.4")
	arena := mod("github.com/wundergraph/go-arena", "v1.3.0")
	pkgs := []goPackage{pkg(logger.Path, logger), pkg(logger.Path+"/zap", logger), pkg(arena.Path, arena)}
	got, err := analyze(target{"ruralz", "linux", "amd64"}, pkgs, fakeFS(nil))
	if err != nil {
		t.Fatal(err)
	}
	if len(got.findings) != 0 || len(got.modules) != 2 {
		t.Fatalf("analyze = %d modules with the findings %q, want 2 without one", len(got.modules), got.findings)
	}
	for i, want := range []struct {
		license string
		texts   int
		says    string
	}{
		{"MIT", 1, "License: MIT (reviewed)\nSource: https://proxy.golang.org/github.com/jensneuse/abstractlogger/@v/v0.0.4.zip\n" + textRule + "\nLICENSE:\n\nMIT License\n\nCopyright (c) 2023 Jens Neuse\n"},
		{"Apache-2.0", 0, "License: Apache-2.0 (reviewed)\nSource: https://proxy.golang.org/github.com/wundergraph/go-arena/@v/v1.3.0.zip\n" + textRule + "\nThe module ships no license text; its license was reviewed as stated above.\n"},
	} {
		m := got.modules[i]
		if m.Override != want.license || len(m.Texts) != want.texts {
			t.Errorf("%s has the license %q and %d texts, want %s and %d", m.Path, m.Override, len(m.Texts), want.license, want.texts)
		}
		var b strings.Builder
		writeSection(&b, m)
		if !strings.Contains(b.String(), want.says) {
			t.Errorf("the notices of %s lack %q:\n%s", m.Path, want.says, b.String())
		}
	}
}

// TestCheckLicenseSeveralLicenses: texts naming several licenses pass
// through an election that names one of them, or when every one is
// allowed; one disallowed license without an election is a finding, since
// the texts cannot tell a choice from files under different licenses.
func TestCheckLicenseSeveralLicenses(t *testing.T) {
	edl := legalText{Rel: "edl-v10", Kind: kindLicense, Text: "Eclipse Distribution License - v 1.0 ... Redistribution and use in source and binary forms"}
	epl := legalText{Rel: "epl-v20", Kind: kindLicense, Text: "Eclipse Public License - v 2.0"}
	gpl := legalText{Rel: "LICENSE-GPL", Kind: kindLicense, Text: gplText}
	bsd := legalText{Rel: "LICENSE.BSD", Kind: kindLicense, Text: bsdText}
	mpl := legalText{Rel: "LICENSE.MPL", Kind: kindLicense, Text: mplText}
	tests := []struct {
		name, module string
		texts        []legalText
		want         string // a substring of the finding; "" passes
	}{
		{name: "an election naming one of the licenses", module: "github.com/eclipse/paho.golang", texts: []legalText{edl, epl}},
		{name: "an election naming no license of the module", module: "github.com/eclipse/paho.golang", texts: []legalText{epl, gpl}, want: "elected license EDL-1.0 is not among the module's licenses EPL, GPL"},
		{name: "every license allowed", module: "example.com/m", texts: append(lic(mitText), legalText{Rel: "LICENSE-APACHE", Kind: kindLicense, Text: "Apache License Version 2.0, January 2004"})},
		{name: "an allowed and a refused license without an election", module: "example.com/m", texts: append(lic(mitText), gpl), want: "licenses GPL, MIT include GPL, which is not allowed"},
		{name: "per-file BSD and MPL-2.0 without an exception", module: "example.com/securejoin", texts: []legalText{bsd, mpl}, want: "include MPL-2.0, which is not allowed"},
		{name: "per-file BSD and MPL-2.0 with an MPL-2.0 exception", module: "github.com/hashicorp/raft", texts: []legalText{bsd, mpl}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, _, finding := checkLicense(tc.module, tc.module, tc.texts)
			switch {
			case tc.want == "" && finding != "":
				t.Errorf("checkLicense = finding %q, want a pass", finding)
			case tc.want != "" && !strings.Contains(finding, tc.want):
				t.Errorf("checkLicense = finding %q, want one containing %q", finding, tc.want)
			}
		})
	}
}

func TestAnalyzeTestSupport(t *testing.T) {
	main := &goModule{Path: "github.com/ravindu-rev/ruralz", Main: true}
	inMain := func(rel string) goPackage {
		return goPackage{ImportPath: main.Path + "/" + rel, Module: main}
	}
	read := fakeFS(map[string][]legalText{
		"github.com/testcontainers/testcontainers-go":               lic(mitText),
		"github.com/testcontainers/testcontainers-go/modules/redis": lic(mitText),
		"github.com/nats-io/nats-server/v2":                         lic(mitText),
		"github.com/nats-io/jwt/v2":                                 lic(mitText),
		"github.com/nats-io/nats.go":                                lic(mitText),
		"go.yaml.in/yaml/v3":                                        lic(mitText),
	})
	// go.yaml.in/yaml/v3 ships: cel-go's common/env links it into both
	// binaries (docs/engineering/01-tech-stack-and-libraries.md).
	denied := []goPackage{
		inMain("internal/testkit/proc"),
		inMain("internal/tool/depgate"),
		inMain("test/conformance/config"),
		inMain("internal/clock/clocktest"),
		inMain("internal/statestore/statestoretest/redisserver"),
		{ImportPath: "testing", Standard: true},
		{ImportPath: "testing/fstest", Standard: true},
		{ImportPath: "net/http/httptest", Standard: true},
		pkg("github.com/testcontainers/testcontainers-go", mod("github.com/testcontainers/testcontainers-go", "v0.44.0")),
		pkg("github.com/testcontainers/testcontainers-go/modules/redis", mod("github.com/testcontainers/testcontainers-go/modules/redis", "v0.44.0")),
		pkg("github.com/nats-io/nats-server/v2/server", mod("github.com/nats-io/nats-server/v2", "v2.15.4")),
		pkg("github.com/nats-io/jwt/v2", mod("github.com/nats-io/jwt/v2", "v2.9.1")),
	}
	allowed := []goPackage{
		pkg("go.yaml.in/yaml/v3", mod("go.yaml.in/yaml/v3", "v3.0.5")),
		pkg("github.com/nats-io/nats.go", mod("github.com/nats-io/nats.go", "v1.56.0")),
		inMain("internal/cli/test"),
		inMain("internal/signing/attest"),
		inMain("internal/testdata"),
		inMain("cmd/ruralzd"),
		{ImportPath: "internal/synctest", Standard: true},
		{ImportPath: "net/http", Standard: true},
	}
	for _, p := range denied {
		got, err := analyze(target{"ruralzd", "linux", "amd64"}, []goPackage{p}, read)
		if err != nil {
			t.Fatal(err)
		}
		if len(got.findings) != 1 || !strings.Contains(got.findings[0], "never linked into a binary") {
			t.Errorf("%s: findings %q, want the test support denial", p.ImportPath, got.findings)
		}
	}
	for _, p := range allowed {
		got, err := analyze(target{"ruralzd", "linux", "amd64"}, []goPackage{p}, read)
		if err != nil {
			t.Fatal(err)
		}
		if len(got.findings) != 0 {
			t.Errorf("%s: unexpected findings %q", p.ImportPath, got.findings)
		}
	}
}

// TestTestingLinkedThroughItsLinkers checks the one exception to the
// standard library test support denial: testing linked because only
// packages of a testingLinkers module, hashicorp/raft or graphql-go-tools
// with testify, import it passes, and the same package imported by any other
// package is denied, go-abnf, which imported it before v0.5.5, included.
func TestTestingLinkedThroughItsLinkers(t *testing.T) {
	read := fakeFS(map[string][]legalText{
		"github.com/hashicorp/raft":                  lic(mplText),
		"github.com/pandatix/go-abnf":                lic(mitText),
		"github.com/wundergraph/graphql-go-tools/v2": lic(mitText),
		"github.com/stretchr/testify":                lic(mitText),
		"example.com/other":                          lic(mitText),
	})
	planner := pkg("github.com/wundergraph/graphql-go-tools/v2/pkg/engine/datasource/graphql_datasource", mod("github.com/wundergraph/graphql-go-tools/v2", "v2.38.0"))
	planner.Imports = []string{"testing", "github.com/stretchr/testify/assert"}
	testify := pkg("github.com/stretchr/testify/assert", mod("github.com/stretchr/testify", "v1.12.1"))
	testify.Imports = []string{"testing", "net/http/httptest"}
	httptest := goPackage{ImportPath: "net/http/httptest", Standard: true, Imports: []string{"testing"}}
	other := pkg("example.com/other", mod("example.com/other", "v1.0.0"))
	other.Imports = []string{"net/http/httptest"}
	raft := pkg("github.com/hashicorp/raft", mod("github.com/hashicorp/raft", "v1.8.0"))
	raft.Imports = []string{"testing"}
	abnf := pkg("github.com/pandatix/go-abnf", mod("github.com/pandatix/go-abnf", "v0.5.3"))
	abnf.Imports = []string{"testing"}
	std := goPackage{ImportPath: "testing", Standard: true}
	cases := []struct {
		name   string
		pkgs   []goPackage
		denied bool
	}{
		{"only hashicorp/raft imports testing", []goPackage{raft, std}, false},
		{"only graphql-go-tools and testify import testing and httptest", []goPackage{planner, testify, std, httptest}, false},
		{"another module imports httptest, which imports testing", []goPackage{raft, other, std, httptest}, true},
		{"another module imports testing too", []goPackage{raft, abnf, std}, true},
		{"only another module imports testing", []goPackage{abnf, std}, true},
	}
	for _, c := range cases {
		got, err := analyze(target{"ruralz-control", "linux", "amd64"}, c.pkgs, read)
		if err != nil {
			t.Fatal(err)
		}
		denied := slices.ContainsFunc(got.findings, func(f string) bool { return strings.Contains(f, ": standard library test support") })
		if denied != c.denied {
			t.Errorf("%s: findings %q, want the testing denial %v", c.name, got.findings, c.denied)
		}
	}
}

// TestXCryptoLinkedForExceptions checks the G3 rule for golang.org/x/crypto
// packages a module with a G3 exception row links: one imported only by
// such modules, directly or through other x/crypto packages linked that
// way, passes under that row; one any other package imports too is a
// finding, as is a "crypto" package of a module without a row.
func TestXCryptoLinkedForExceptions(t *testing.T) {
	read := fakeFS(map[string][]legalText{
		"github.com/youmark/pkcs8":     lic(mitText),
		"github.com/nats-io/nkeys":     lic("Apache License Version 2.0"),
		"golang.org/x/crypto":          lic(bsdText),
		"example.com/other":            lic(mitText),
		"github.com/sigstore/sigstore": lic("Apache License Version 2.0"),
	})
	xc := func(path string, imports ...string) goPackage {
		p := pkg(path, mod("golang.org/x/crypto", "v0.58.0"))
		p.Imports = imports
		return p
	}
	excepted := pkg("github.com/youmark/pkcs8", mod("github.com/youmark/pkcs8", "v0.0.0-20240726163527-a2c0da244d78"))
	excepted.Imports = []string{"golang.org/x/crypto/scrypt"}
	other := pkg("example.com/other", mod("example.com/other", "v1.0.0"))
	other.Imports = []string{"golang.org/x/crypto/scrypt"}
	cryptoutils := pkg("github.com/sigstore/sigstore/pkg/cryptoutils", mod("github.com/sigstore/sigstore", "v1.10.8"))
	nkeys := pkg("github.com/nats-io/nkeys", mod("github.com/nats-io/nkeys", "v0.5.1"))
	nkeys.Imports = []string{"golang.org/x/crypto/nacl/box"}
	scrypt := xc("golang.org/x/crypto/scrypt", "golang.org/x/crypto/pbkdf2")
	pbkdf2 := xc("golang.org/x/crypto/pbkdf2")
	unused := xc("golang.org/x/crypto/chacha20")
	cases := []struct {
		name   string
		pkgs   []goPackage
		denied []string
	}{
		{"only an excepted module links them", []goPackage{excepted, scrypt, pbkdf2, cryptoutils}, nil},
		{"the sign-in to NATS links its curve keys", []goPackage{nkeys, xc("golang.org/x/crypto/nacl/box", "golang.org/x/crypto/nacl/secretbox"), xc("golang.org/x/crypto/nacl/secretbox")}, nil},
		{"another module links one too", []goPackage{excepted, other, scrypt, pbkdf2}, []string{"golang.org/x/crypto/scrypt", "golang.org/x/crypto/pbkdf2"}},
		{"nothing imports it", []goPackage{unused}, []string{"golang.org/x/crypto/chacha20"}},
	}
	for _, c := range cases {
		got, err := analyze(target{"ruralzd", "linux", "amd64"}, c.pkgs, read)
		if err != nil {
			t.Fatal(err)
		}
		var denied []string
		for _, f := range got.findings {
			if strings.Contains(f, "FIPS delegation allowlist") || strings.Contains(f, "G3 exception row") {
				denied = append(denied, strings.Split(strings.TrimPrefix(f, "ruralzd linux/amd64: "), ":")[0])
			}
		}
		slices.Sort(denied)
		want := slices.Clone(c.denied)
		slices.Sort(want)
		if !slices.Equal(denied, want) {
			t.Errorf("%s: G3 findings for %q, want %q (all findings %q)", c.name, denied, want, got.findings)
		}
	}
}

func TestIsTestSupport(t *testing.T) {
	cases := map[string]bool{
		"internal/testkit":                     true,
		"internal/testkit/loadgen":             true,
		"internal/tool/releasekit":             true,
		"test":                                 true,
		"test/conformance/config":              true,
		"internal/clock/clocktest":             true,
		"internal/cel/celtest":                 true,
		"internal/gateway/handler/handlertest": true,
		"internal/statestore/statestoretest/x": true,
		"internal/testkitx":                    false,
		"internal/cli/test":                    false,
		"internal/signing/attest":              false,
		"testdata":                             false,
		"internal/gateway/handler":             false,
	}
	for rel, want := range cases {
		if got := isTestSupport(rel); got != want {
			t.Errorf("isTestSupport(%q) = %v, want %v", rel, got, want)
		}
	}
}

func TestDecodePackages(t *testing.T) {
	stream := `{"ImportPath":"fmt","Standard":true}
{"ImportPath":"example.com/a","Dir":"/m/a","Module":{"Path":"example.com/a","Version":"v1.2.3","Dir":"/m/a"}}`
	pkgs, err := decodePackages(strings.NewReader(stream))
	if err != nil {
		t.Fatal(err)
	}
	if len(pkgs) != 2 || !pkgs[0].Standard || pkgs[1].Module.Version != "v1.2.3" || pkgs[1].Dir != "/m/a" {
		t.Fatalf("pkgs = %+v", pkgs)
	}
	if _, err := decodePackages(strings.NewReader("{")); err == nil {
		t.Error("bad JSON accepted")
	}
}

func TestCompareSemver(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"v1.5.3", "v1.5.3", 0},
		{"v1.5.2", "v1.5.3", -1},
		{"v1.10.0", "v1.9.9", 1},
		{"v2.0.0-rc.1", "v2.0.0", -1},
		{"v2.0.0", "v2.0.0-rc.1", 1},
		{"v0.0.0-20260101000000-abcdef123456", "v0.0.1", -1},
		{"v1.2.3+incompatible", "v1.2.3", 0},
	}
	for _, c := range cases {
		if got := compareSemver(c.a, c.b); got != c.want {
			t.Errorf("compareSemver(%s, %s) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}

// TestTargets: every binary on every platform it ships for, the darwin
// server archives (development only) included, and the Helm chart's helper
// on the platforms of the ruralz-control image alone.
func TestTargets(t *testing.T) {
	n := map[string]int{}
	var names []string
	for _, tg := range targets() {
		n[tg.binary]++
		names = append(names, tg.name())
	}
	if n["ruralzd"] != 4 || n["ruralz-control"] != 4 || n["ruralz"] != 5 || n["ruralz-control-kube"] != 2 {
		t.Errorf("targets per binary = %v", n)
	}
	for _, want := range []string{
		"ruralzd_linux_amd64", "ruralzd_linux_arm64", "ruralzd_darwin_arm64", "ruralzd_darwin_amd64", "ruralz_windows_amd64",
		"ruralz-control-kube_linux_amd64", "ruralz-control-kube_linux_arm64",
	} {
		if !slices.Contains(names, want) {
			t.Errorf("targets lack %s: %v", want, names)
		}
	}
}

func TestEscapeModule(t *testing.T) {
	cases := map[string]string{
		"github.com/BurntSushi/toml": "github.com/!burnt!sushi/toml",
		"v1.2.3":                     "v1.2.3",
		"v0.0.0-2026-ABC":            "v0.0.0-2026-!a!b!c",
	}
	for in, want := range cases {
		if got := escapeModule(in); got != want {
			t.Errorf("escapeModule(%q) = %q, want %q", in, got, want)
		}
	}
}

func testStd() standardLibrary {
	return standardLibrary{Version: "go1.27.3", Texts: []legalText{
		{Rel: "LICENSE", Kind: kindLicense, Text: "Copyright The Go Authors.\n\n" + bsdText + "\n"},
		{Rel: "PATENTS", Kind: kindPatents, Text: "Additional IP Rights Grant (Patents)\n"},
	}}
}

// TestRenderThirdParty covers THIRD_PARTY_LICENSES: the Go standard
// library section, a section per module with its source address, the
// MPL-2.0 source statement only when an MPL-2.0 module is linked, and
// byte-identical output for identical input.
func TestRenderThirdParty(t *testing.T) {
	tg := target{"ruralzd", "linux", "amd64"}
	modules := []moduleNotice{
		{Path: "github.com/BurntSushi/toml", Version: "v1.4.0", IDs: []string{"MIT"}, Texts: lic(mitText)},
		{Path: "github.com/hashicorp/raft", Version: "v1.8.0", IDs: []string{"MPL-2.0"}, Texts: lic(mplText)},
		{Path: "example.com/old", Version: "v1.0.0", ReplacePath: "example.com/new", ReplaceVersion: "v1.0.1", IDs: []string{"Apache-2.0"}, Override: "Apache-2.0"},
	}
	got := renderThirdParty(tg, testStd(), modules, nil)
	for _, want := range []string{
		"THIRD_PARTY_LICENSES for ruralzd on linux/amd64\n",
		"  Go standard library and runtime go1.27.3: BSD-3-Clause\n",
		"  github.com/BurntSushi/toml v1.4.0: MIT\n",
		sectionRule + "\nGo standard library and runtime go1.27.3\nLicense: BSD-3-Clause\nSource: https://go.dev/dl/go1.27.3.src.tar.gz\n",
		"PATENTS:\n\nAdditional IP Rights Grant (Patents)\n",
		sectionRule + "\ngithub.com/BurntSushi/toml v1.4.0\nLicense: MIT\nSource: https://proxy.golang.org/github.com/!burnt!sushi/toml/@v/v1.4.0.zip\n",
		"MPL-2.0 components are used unmodified.",
		"MPL-2.0 Source Code Form: the Source address above.\n",
		"Replaced by: example.com/new v1.0.1\nLicense: Apache-2.0 (reviewed)\nSource: https://proxy.golang.org/example.com/new/@v/v1.0.1.zip\n",
		"The module ships no license text; its license was reviewed as stated above.\n",
		"LICENSE:\n\n" + mitText + "\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("THIRD_PARTY_LICENSES lacks %q:\n%s", want, got)
		}
	}
	if again := renderThirdParty(tg, testStd(), modules, nil); again != got {
		t.Error("rendering is not deterministic")
	}
	plain := renderThirdParty(tg, testStd(), modules[:1], nil)
	if strings.Contains(plain, "MPL-2.0") {
		t.Errorf("no MPL-2.0 module, yet the file mentions MPL-2.0:\n%s", plain)
	}
	none := renderThirdParty(tg, testStd(), nil, nil)
	if !strings.HasSuffix(none, "PATENTS:\n\nAdditional IP Rights Grant (Patents)\n\n") {
		t.Errorf("standard library only: unexpected end:\n%s", none)
	}
}

// TestRenderNotice: the repository NOTICE unchanged without upstream
// notices or elections; otherwise followed by the modules' NOTICE texts
// and the elections (ADR-0002).
func TestRenderNotice(t *testing.T) {
	tg := target{"ruralz", "darwin", "arm64"}
	repo := "Ruralz\nCopyright 2026 Revington\r\n"
	if got := renderNotice(tg, repo, []moduleNotice{{Path: "example.com/m", Version: "v1.0.0", Texts: lic(mitText)}}, nil); got != "Ruralz\nCopyright 2026 Revington\n" {
		t.Errorf("plain NOTICE = %q", got)
	}
	modules := []moduleNotice{
		{Path: "example.com/m", Version: "v1.0.0", Texts: append(lic(mitText), legalText{Rel: "NOTICE", Kind: kindNotice, Text: "Example Corp product\n"})},
		{Path: "github.com/eclipse/paho.golang", Version: "v0.23.0", IDs: []string{"EDL-1.0", "EPL"}, Election: "EDL-1.0"},
	}
	got := renderNotice(tg, repo, modules, nil)
	for _, want := range []string{
		"Ruralz\nCopyright 2026 Revington\n\n" + sectionRule + "\nThird-party notices\n",
		"ruralz on darwin/arm64 includes third-party software",
		textRule + "\nexample.com/m v1.0.0\n" + textRule + "\nNOTICE:\n\nExample Corp product\n",
		"github.com/eclipse/paho.golang v0.23.0 is offered under EDL-1.0 or EPL; Ruralz elects EDL-1.0.\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("NOTICE lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, mitText) {
		t.Error("NOTICE reproduces a license text; those belong in THIRD_PARTY_LICENSES")
	}
}

func TestWriteNotices(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "notices")
	tg := target{"ruralz", "windows", "amd64"}
	results := map[target]analysis{tg: {modules: []moduleNotice{{Path: "example.com/m", Version: "v1.0.0", IDs: []string{"MIT"}, Texts: lic(mitText)}}}}
	if err := writeNotices(dir, []target{tg}, results, testStd(), "Ruralz\n", nil); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{thirdPartyName, noticeName} {
		data, err := os.ReadFile(filepath.Join(dir, "ruralz_windows_amd64", name)) //nolint:gosec // The test reads its own output.
		if err != nil || len(data) == 0 {
			t.Errorf("%s: %v, %d bytes", name, err, len(data))
		}
	}
	// A second run into the same directory is refused: no stale notice
	// survives.
	if err := writeNotices(dir, []target{tg}, results, testStd(), "Ruralz\n", nil); err == nil || !strings.Contains(err.Error(), "not empty") {
		t.Errorf("non-empty directory: err = %v", err)
	}
}

func TestRunMainUsage(t *testing.T) {
	for _, args := range [][]string{{"extra"}, {"-unknown"}} {
		var stderr bytes.Buffer
		if code := runMain(t.Context(), args, strings.NewReader(""), &bytes.Buffer{}, &stderr); code != 2 {
			t.Errorf("runMain(%q) = %d, want 2 (%s)", args, code, stderr.String())
		}
	}
}

// TestRepositoryPasses runs every gate on the real tree, then writes the
// notices of every target and checks their shape.
func TestRepositoryPasses(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	dir := filepath.Join(t.TempDir(), "notices")
	var stdout, stderr bytes.Buffer
	if code := runMain(t.Context(), []string{"-C", root, "-notices", dir}, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("depgate exit %d:\n%s", code, stderr.String())
	}
	notice, err := os.ReadFile(filepath.Join(root, "NOTICE")) //nolint:gosec // The repository NOTICE under test.
	if err != nil {
		t.Fatal(err)
	}
	for _, tg := range targets() {
		tp, err := os.ReadFile(filepath.Join(dir, tg.name(), thirdPartyName)) //nolint:gosec // The test reads its own output.
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(tp, []byte("\n"+sectionRule+"\n"+stdHeading+" go1.")) {
			t.Errorf("%s: THIRD_PARTY_LICENSES has no Go standard library section", tg.name())
		}
		n, err := os.ReadFile(filepath.Join(dir, tg.name(), noticeName)) //nolint:gosec // The test reads its own output.
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.HasPrefix(n, bytes.TrimRight(notice, "\n")) {
			t.Errorf("%s: NOTICE does not start with the repository NOTICE", tg.name())
		}
	}
}
