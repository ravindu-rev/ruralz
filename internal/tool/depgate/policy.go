// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import "slices"

// target is one binary built for one platform.
type target struct {
	binary, goos, goarch string
}

// name is the artifact name "<binary>_<os>_<arch>", which is also the
// directory of the target's notices.
func (t target) name() string { return t.binary + "_" + t.goos + "_" + t.goarch }

// targets lists every binary on every platform it ships for
// (docs/engineering/01-tech-stack-and-libraries.md, "Static builds"): the
// servers on linux/amd64 and linux/arm64 (production) and darwin/arm64 and
// darwin/amd64 (development only, still released as archives), the CLI on
// those plus windows/amd64, and the Helm chart's helper on the two
// platforms of the ruralz-control image, the only place it ships in.
func targets() []target {
	server := [][2]string{{"linux", "amd64"}, {"linux", "arm64"}, {"darwin", "arm64"}, {"darwin", "amd64"}}
	helper := [][2]string{{"linux", "amd64"}, {"linux", "arm64"}}
	cli := [][2]string{{"linux", "amd64"}, {"linux", "arm64"}, {"darwin", "arm64"}, {"darwin", "amd64"}, {"windows", "amd64"}}
	var out []target
	for _, bin := range []string{"ruralzd", "ruralz-control"} {
		for _, p := range server {
			out = append(out, target{bin, p[0], p[1]})
		}
	}
	for _, p := range cli {
		out = append(out, target{"ruralz", p[0], p[1]})
	}
	for _, p := range helper {
		out = append(out, target{chartHelper, p[0], p[1]})
	}
	return out
}

// chartHelper is the program the Helm chart runs beside ruralz-control.
const chartHelper = "ruralz-control-kube"

// allowedLicenses pass G2 without review.
func allowedLicenses() []string {
	return []string{"Apache-2.0", "MIT", "BSD-2-Clause", "BSD-3-Clause", "ISC"}
}

// licenseAddenda are the per-ecosystem addenda to allowedLicenses (ADR-0002,
// "Non-Go license gate"): license terms that the SPDX expression of a
// crate a Rust PDK ships ("cargo"), of an npm package Ruralz Console ships
// ("npm") or of what a C# Plugin links ("nuget") may resolve to besides the
// G2 list. An entry is a license identifier, or "<license> WITH
// <exception>" for that pair; copyleft and source-available licenses never
// qualify, and MPL-2.0 only through mplExceptions.
func licenseAddenda() map[string][]string {
	return map[string][]string{
		ecosystemCargo: {"Unicode-3.0"},
		ecosystemNPM:   nil,
		// The C++ libraries of LLVM, and the C library's allocator, which its
		// author gave to the public domain.
		ecosystemNuGet: {"Apache-2.0 WITH LLVM-exception", "CC0-1.0"},
	}
}

// mplExceptions are the MPL-2.0 components admitted by name: used
// unmodified, notices kept, patches to MPL-2.0 files published under
// MPL-2.0. Keyed by module path, or "cargo:<crate>" and "npm:<package>",
// because version selection may raise versions.
func mplExceptions() []string {
	return []string{
		"github.com/hashicorp/raft",
		"github.com/hashicorp/raft-boltdb/v2",
		"github.com/hashicorp/go-immutable-radix",
		"github.com/hashicorp/golang-lru",
		// The subscription client that the planner of graphql-go-tools'
		// graphql_datasource links reads event streams with it. No binary
		// calls that client (ADR-0012).
		"github.com/r3labs/sse/v2",
	}
}

// licenseElections map dual-licensed components to the license Ruralz
// elects, recorded in NOTICE: Go modules by path, crates and npm packages
// as "cargo:<crate>" and "npm:<package>", whose elected license term must
// be one the package's SPDX expression offers.
func licenseElections() map[string]string {
	return map[string]string{
		"github.com/eclipse/paho.golang": "EDL-1.0",
	}
}

// licenseOverrides map components without a readable license to a
// reviewed license. A Go module's key is its module path, for the texts at
// the module root, or "<module path>/<directory>" for the texts of a
// nested directory that governs some linked packages, and its value an
// SPDX identifier. A crate's key is "cargo:<crate>" and an npm package's
// "npm:<package>", and the value a reviewed SPDX expression, which the
// gate reads instead of whatever the manifest declares.
func licenseOverrides() map[string]string {
	return map[string]string{
		// LICENSE is Apache-2.0; license.go is the Go source of the
		// OpenAPI License object, not a license text.
		"github.com/go-openapi/spec": "Apache-2.0",
		// COPYING.md licenses the module by file: go-git links the root and
		// internal/consts packages, whose files are BSD-3-Clause, and none
		// of the MPL-2.0 ones.
		"github.com/cyphar/filepath-securejoin": "BSD-3-Clause",
		// LICENSE is Apache-2.0 and covers the code; LICENSE.docs, the
		// CC-BY-SA-4.0 of the documentation, covers nothing a binary links.
		"github.com/opencontainers/go-digest": "Apache-2.0",
		// Two modules of graphql-go-tools' planner ship no license text. The
		// repository of the first holds the MIT text, which moduleTexts has,
		// for the same code; each file of the second names its license.
		"github.com/jensneuse/abstractlogger": "MIT",
		"github.com/wundergraph/go-arena":     "Apache-2.0",
	}
}

// moduleTexts map the Go modules that ship without the license text that each
// copy has to carry to the directory of licenses/ that holds it, as the
// module's repository publishes it. licenseOverrides names the license.
func moduleTexts() map[string]string {
	return map[string]string{"github.com/jensneuse/abstractlogger": "abstractlogger"}
}

// ownCrates are the crates of this repository that another of its Cargo
// workspaces builds from their path: the engine of the TypeScript PDK builds
// on the Rust PDK. They are Ruralz's own, not third-party ones.
func ownCrates() []string {
	return []string{"ruralz-pdk"}
}

// nativeBuilders are the crates that build scripts compile C and C++ with. A
// crate with one of them among its build-dependencies ships code that its
// license expression need not cover, so it needs a review in
// nativeReviews.
func nativeBuilders() []string {
	return []string{"cc", "cmake"}
}

// nativeReview is what a review found in a crate that builds native code.
type nativeReview struct {
	// texts is the directory of licenses/ that holds the crate's own legal
	// texts when its package carries none, or "".
	texts string
	// bundled is the software of others that ships with the crate.
	bundled []bundledSoftware
}

// bundledSoftware is third-party software that ships in an artifact without
// being a package of its dependency graph.
type bundledSoftware struct {
	name, version string
	// license is the SPDX expression a review gave it, which G2 applies to.
	license string
	// source says where its source is available; "" when it is the source of
	// the crate that brings it.
	source string
	// dir is the directory of that crate, as a slash path, that holds legal
	// texts of it, or "".
	dir string
	// texts is the directory of licenses/ that holds the others, or "".
	texts string
}

// nativeReviews are the reviews of the crates that build native code, by
// "<crate>@<version>": a new version of a crate can bring other sources, so
// it needs a review of its own.
func nativeReviews() map[string]nativeReview {
	return map[string]nativeReview{
		// For wasm32-unknown-unknown the build script compiles quickjs/ and
		// links vendor/wasi-libc/lib/libc.a, a file of wasi-sdk 24. Of
		// wasi-libc the engine links musl's functions and the project's own.
		// Its heap keeps the public domain dlmalloc out, and nothing of
		// cloudlibc is reached without a WASI import.
		"rquickjs-sys@0.15.0": {
			texts: "rquickjs",
			bundled: []bundledSoftware{
				{
					// quickjs/libunicode-table.h holds data of Unicode.
					name: "QuickJS-ng", version: "0.18.0", license: "MIT AND Unicode-3.0",
					dir: "quickjs", texts: "quickjs-ng",
				},
				{
					name: "wasi-libc", version: "wasi-sdk-24", license: "(Apache-2.0 WITH LLVM-exception OR Apache-2.0 OR MIT) AND MIT",
					source: "https://github.com/WebAssembly/wasi-libc at commit b9ef79d7dbd47c6c5bafdae760823467c2f60b70", texts: "wasi-libc",
				},
			},
		},
	}
}

// rustLibraries are the reviews of what a Rust toolchain links into a module
// that it builds, by the toolchain's version: the standard library, whose
// core/src/unicode holds data of Unicode, and of the crates that library is
// built with the one the module reaches, its allocator.
func rustLibraries() map[string][]bundledSoftware {
	return map[string][]bundledSoftware{
		"1.100.1": {
			{
				name: "Rust standard library", version: "1.100.1", license: "(MIT OR Apache-2.0) AND Unicode-3.0",
				source: "https://static.rust-lang.org/dist/rust-src-1.100.1.tar.xz", texts: "rust",
			},
			{
				name: "dlmalloc", version: "0.2.14", license: "MIT OR Apache-2.0",
				source: "https://static.crates.io/crates/dlmalloc/0.2.14/download", texts: "dlmalloc",
			},
		},
	}
}

// compilerLibraries are the reviews of what the compiler of a C# Plugin links
// into it, by the version of the package compilerPackage: the runtime and the
// libraries of .NET, under the license that the package declares. The notices
// of .NET name what these hold of others, which a Plugin links in part.
func compilerLibraries() map[string][]bundledSoftware {
	return map[string][]bundledSoftware{
		"10.0.0-rc.1.26357.1": {
			{
				name: ".NET runtime and libraries", version: "10.0.0-rc.1.26357.1", license: "MIT",
				source: "https://github.com/dotnet/runtimelab at commit 9954350a58ede8b8eaaeb24112ca4f1e78cc527c", texts: "dotnet",
			},
		},
	}
}

// wasiLibraries are the reviews of what a WASI SDK links into a C# Plugin, by
// its version: of wasi-libc the project's own functions, musl's, those of
// cloudlibc and the allocator, and of LLVM the libraries of C++ and the
// functions that its compiler calls.
func wasiLibraries() map[string][]bundledSoftware {
	const libc = "https://github.com/WebAssembly/wasi-libc at commit ac020b86fd44bafe60aa4fa12f407d16e3731329"
	return map[string][]bundledSoftware{
		"29.0": {
			{
				name: "wasi-libc", version: "wasi-sdk-29", license: "(Apache-2.0 WITH LLVM-exception OR Apache-2.0 OR MIT) AND MIT",
				source: libc, texts: "wasi-libc",
			},
			{
				name: "cloudlibc", version: "wasi-sdk-29", license: "BSD-2-Clause",
				source: libc + " (libc-bottom-half/cloudlibc/)", texts: "cloudlibc",
			},
			{
				name: "dlmalloc", version: "2.8.6", license: "CC0-1.0",
				source: libc + " (dlmalloc/)", texts: "dlmalloc-c",
			},
			{
				name: "LLVM libc++, libc++abi and compiler-rt", version: "21.1.4", license: "Apache-2.0 WITH LLVM-exception",
				source: "https://github.com/llvm/llvm-project at commit 222fc11f2b8f25f6a0f4976272ef1bb7bf49521d", texts: "llvm",
			},
		},
	}
}

// cryptoDelegation lists golang.org/x/crypto packages that delegate to the
// Go Cryptographic Module in FIPS mode. No research row names one yet, and
// nothing links x/crypto in M0, so the list is empty.
func cryptoDelegation() []string {
	return nil
}

// cryptoExceptions are G3 exception rows by module path: a module named
// here passes with its own packages and the golang.org/x/crypto packages
// it alone links.
func cryptoExceptions() map[string]string {
	return map[string]string{
		"github.com/quic-go/quic-go": "accepted outside FIPS builds",
		// sigstore-go's verification links these (ADR-0017).
		"github.com/sigstore/sigstore":                      "accepted outside FIPS builds",
		"github.com/sigstore/sigstore-go":                   "accepted outside FIPS builds",
		"github.com/sigstore/rekor-tiles/v2":                "accepted outside FIPS builds",
		"github.com/secure-systems-lab/go-securesystemslib": "accepted outside FIPS builds",
		"github.com/youmark/pkcs8":                          "accepted outside FIPS builds",
		// The SigV4a key derivation of OPA's providers.aws.sign_req, a
		// built-in outside the authz.opa allowlist (ADR-0019).
		"github.com/open-policy-agent/opa": "accepted outside FIPS builds",
		// go-git's SSH transport and its commit signatures link these into
		// ruralz-control. It checks OpenPGP signatures with go-crypto itself,
		// which ruralz links too, with the store code of ruralz control restore.
		"github.com/go-git/go-git/v5":     "accepted outside FIPS builds",
		"github.com/ProtonMail/go-crypto": "accepted outside FIPS builds",
		"github.com/cloudflare/circl":     "accepted outside FIPS builds",
		"github.com/skeema/knownhosts":    "accepted outside FIPS builds",
		"github.com/xanzy/ssh-agent":      "accepted outside FIPS builds",
		// azidentity's client certificate credential reads PKCS #12 files;
		// the azure-key-vault signer links it into ruralz-control alone.
		"github.com/Azure/azure-sdk-for-go/sdk/azidentity": "accepted outside FIPS builds",
		// The SigV4a key derivation and Google's Secure Session Agent, which
		// the SDKs of the aws-kms and gcp-kms signers link into
		// ruralz-control alone.
		"github.com/aws/aws-sdk-go-v2/internal/v4a": "accepted outside FIPS builds",
		"github.com/google/s2a-go":                  "accepted outside FIPS builds",
		// The curve keys of NATS, X25519 with XSalsa20 and Poly1305, which
		// no sign-in uses, lie in the package that signs the nonce of a
		// server with crypto/ed25519.
		"github.com/nats-io/nkeys": "accepted outside FIPS builds",
	}
}

// controlStoreModules, the libraries of the Control Store's drivers, must
// never be linked into ruralzd (P2, ADR-0006).
func controlStoreModules() []string {
	return []string{"github.com/hashicorp/raft", "github.com/jackc/pgx"}
}

// jwxModules must never be linked into ruralz: the offline Policy checks
// every binary links through checks.Table() import no module cmd/ruralz
// does not link, and the auth.jwt Filter, whose check lives in a package
// of its own for that reason, links jwx
// (docs/engineering/01-tech-stack-and-libraries.md, "Dependency graph").
func jwxModules() []string {
	return []string{"github.com/lestrrat-go/jwx"}
}

// awsModules must never be linked into ruralz: the auth.upstream-sigv4
// Filter, whose check lives in a package of its own for that reason,
// links aws-sdk-go-v2 and smithy-go, while the offline Policy checks the
// CLI links import neither (docs/engineering/01-tech-stack-and-libraries.md,
// "Dependency graph"). ruralz-control's aws-kms Revision signer links the
// SDK there.
func awsModules() []string {
	return []string{"github.com/aws/aws-sdk-go-v2", "github.com/aws/smithy-go"}
}

// chartHelperModules must never be linked into the Helm chart's helper: it
// reads a replica's data directory, redeems join tokens and calls port 8090
// and the Kubernetes API, so it opens no Control Store and links none of the
// JOSE and AWS modules of the Filters and the Revision signers
// (docs/engineering/01-tech-stack-and-libraries.md, "Dependency graph").
func chartHelperModules() []string {
	return slices.Concat(controlStoreModules(), jwxModules(), awsModules())
}

// gatewayOnlyModules must never be linked into any binary but ruralzd: the
// MaxMind DB reader serves the authz.geoip Filter, which only ruralzd
// links, while the offline Policy checks ruralz and ruralz-control link
// import its check package alone
// (docs/engineering/01-tech-stack-and-libraries.md, "Library catalog" and
// "Dependency graph").
func gatewayOnlyModules() []string {
	return []string{"github.com/oschwald/maxminddb-golang"}
}

// advisoryFloors are minimum versions forced by security advisories.
func advisoryFloors() map[string]string {
	return map[string]string{
		"github.com/gorilla/websocket":        "v1.5.3",
		"oras.land/oras-go/v2":                "v2.6.4",
		"github.com/sigstore/sigstore-go":     "v1.2.1",
		"github.com/lestrrat-go/jwx/v4":       "v4.5.0",
		"github.com/hashicorp/raft-boltdb/v2": "v2.4.2",
		"github.com/jackc/pgx/v5":             "v5.14.1",
		"github.com/moby/go-archive":          "v0.3.0",
		"github.com/klauspost/compress":       "v1.20.2",
	}
}

// testSupportRoots are the trees of this module that no binary may link
// (docs/engineering/02-repository-layout-and-conventions.md, "Package
// layers"): test support, the CI tools and the suites under test/, as
// paths below the module path. Packages named "<parent>test" below their
// parent, such as internal/clock/clocktest, are test support too.
func testSupportRoots() []string {
	return []string{"internal/testkit", "internal/tool", "test"}
}

// testOnlyStandard are standard library test support packages; "testing"
// covers its subpackages too.
func testOnlyStandard() []string {
	return []string{"testing", "net/http/httptest"}
}

// testingLinkers are the third-party modules whose non-test packages
// import the standard library's testing package, which a binary may link
// through them alone: hashicorp/raft's exported test harness, testing.go,
// does in the raft package itself, which the Control Store links into
// ruralz-control and ruralz, and a helper for tests of graphql-go-tools'
// graphql_datasource does with testify's, in the package that plans GraphQL
// operations in every binary
// (docs/engineering/01-tech-stack-and-libraries.md "Dependency graph").
func testingLinkers() []string {
	return []string{"github.com/hashicorp/raft", "github.com/wundergraph/graphql-go-tools/v2", "github.com/stretchr/testify"}
}

// testOnlyModules are third-party modules admitted for tests only (the
// Library catalog row "Test tooling (not shipped)"); a path covers the
// modules below it. go.yaml.in/yaml/v3 is not one: cel-go's common/env
// links it into both binaries, and the yamlv3 depguard rule confines this
// module's own imports of it to the YAML profile's tests.
func testOnlyModules() []string {
	return []string{"github.com/testcontainers", "github.com/nats-io/nats-server", "github.com/nats-io/jwt"}
}
