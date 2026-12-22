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
// crate a Rust PDK ships ("cargo") or of an npm package Ruralz Console
// ships ("npm") may resolve to besides the G2 list. An entry is a license
// identifier, or "<license> WITH <exception>" for that pair; copyleft and
// source-available licenses never qualify, and MPL-2.0 only through
// mplExceptions.
func licenseAddenda() map[string][]string {
	return map[string][]string{
		ecosystemCargo: {"Unicode-3.0"},
		ecosystemNPM:   nil,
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
		"github.com/secure-systems-lab/go-securesystemslib": "accepted outside FIPS builds",
		"github.com/youmark/pkcs8":                          "accepted outside FIPS builds",
		"github.com/google/certificate-transparency-go":     "accepted outside FIPS builds",
		// The SigV4a key derivation of OPA's providers.aws.sign_req, a
		// built-in outside the authz.opa allowlist (ADR-0019).
		"github.com/open-policy-agent/opa": "accepted outside FIPS builds",
		// go-git's SSH transport and its commit signatures link these into
		// ruralz-control alone, which verifies OpenPGP commit signatures
		// with go-crypto itself.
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
	}
}

// raftModules must never be linked into ruralzd (P2, ADR-0006).
func raftModules() []string {
	return []string{"github.com/hashicorp/raft"}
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
	return slices.Concat(raftModules(), jwxModules(), awsModules())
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
// through them alone: go-abnf's exported fuzz helpers do, and
// prometheus/common's expfmt links go-abnf from v0.73; hashicorp/raft's
// exported test harness, testing.go, does in the raft package itself,
// which the Control Store links into ruralz-control
// (docs/engineering/01-tech-stack-and-libraries.md "Dependency graph").
func testingLinkers() []string {
	return []string{"github.com/pandatix/go-abnf", "github.com/hashicorp/raft"}
}

// testOnlyModules are third-party modules admitted for tests only (the
// Library catalog row "Test tooling (not shipped)"); a path covers the
// modules below it. go.yaml.in/yaml/v3 is not one: cel-go's common/env
// links it into both binaries, and the yamlv3 depguard rule confines this
// module's own imports of it to the YAML profile's tests.
func testOnlyModules() []string {
	return []string{"github.com/testcontainers"}
}
