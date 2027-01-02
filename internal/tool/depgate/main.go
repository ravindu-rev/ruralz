// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Command depgate runs the dependency gates of `make supply-chain`, which
// the PR pipeline's ci job runs, over the packages each binary links, per
// shipped platform (`go list -deps -test=false` with CGO_ENABLED=0), the
// same gates over the Go PDK, and the non-Go license gate over the crates a
// Rust PDK ships, the engine an npm PDK ships, what a Plugin built with a
// NuGet PDK links and the npm packages Ruralz Console ships, as
// docs/engineering/01-tech-stack-and-libraries.md fixes:
//
//		depgate [-C DIR] [-notices DIR] [-pnpm FILE]
//		depgate [-C DIR] [-notices DIR | -check DIR] -gomod DIR | -cargo FILE [-npm DIR] | -nuget DIR
//
//	  - G2 license gate: Apache-2.0, MIT, BSD-2-Clause, BSD-3-Clause or ISC;
//	    MPL-2.0 only for the named modules; EDL-1.0 where elected. A linked
//	    package is governed by the license texts of the nearest directory,
//	    from its own up to its module root, that holds one;
//	  - G3 crypto denylist: golang.org/x/crypto only on the delegation
//	    allowlist, and no other non-standard package with "crypto" in its
//	    path unless it has an exception row;
//	  - the ruralzd Raft and pgx denylist (P2: the gateway never links the
//	    Control Store);
//	  - the ruralz jwx denylist: the offline Policy checks every binary
//	    links import no module the CLI does not link, so the CLI links no
//	    JOSE;
//	  - the Raft, pgx, jwx and AWS SDK denylists of ruralz-control-kube, the
//	    Helm chart's helper, which opens no Control Store and runs neither a
//	    Filter nor a signer;
//	  - the MaxMind DB reader denylist of every binary but ruralzd, whose
//	    authz.geoip Filter alone uses github.com/oschwald/maxminddb-golang;
//	  - advisory version floors;
//	  - no test support in any binary: this module's internal/testkit,
//	    internal/tool and test/ trees and its "<name>test" packages, the
//	    standard library's testing packages and the test-only modules.
//
// The targets are ruralzd and ruralz-control on linux/amd64, linux/arm64,
// darwin/arm64 and darwin/amd64, ruralz on those and windows/amd64, and
// ruralz-control-kube on linux/amd64 and linux/arm64.
// With -notices, once every gate passes, depgate writes each artifact's
// THIRD_PARTY_LICENSES and NOTICE (ADR-0002 release audit) into
// DIR/<binary>_<os>_<arch>/; DIR must be absent or empty. THIRD_PARTY_LICENSES
// reproduces the license texts of the Go standard library and of every
// linked module with the address of its source, stating where MPL-2.0
// source is available; NOTICE is the repository NOTICE followed by the
// linked modules' NOTICE texts and the license elections.
//
// -gomod DIR gates a Go PDK instead of the binaries: the module in DIR,
// over the packages it links for wasip1/wasm, a Plugin's platform. A PDK's
// package, be it a Go module, a Rust crate, an npm package or a NuGet package,
// carries NOTICE and THIRD_PARTY_LICENSES of its own: -notices DIR writes them
// into DIR, which must be absent or empty, and -check DIR compares the ones
// committed in the package's directory DIR with them.
//
// The non-Go license gate (ADR-0002) reads recorded output, from a file
// or, for "-", standard input, and never runs cargo or pnpm. It applies G2
// to the SPDX license expression each package's manifest declares: OR
// resolves when one operand does, AND when every one does, a license when
// the G2 list, the ecosystem's addendum, a named MPL-2.0 exception or the
// package's election admits it, and "<license> WITH <exception>" only when
// one of them names that pair. A package without an expression, or with
// one that does not parse, is a finding until a reviewed override names
// it.
//
//   - -cargo FILE reads a Rust PDK's `cargo metadata --format-version 1`
//     output and gates the crates the PDK ships, its normal dependencies
//     without proc-macro crates, build-dependencies and dev-dependencies,
//     instead of the Go binaries. A crate that builds native code ships more
//     than its manifest declares, so each version of one needs a review, whose
//     findings the gate covers and the notices list too.
//   - -npm DIR with -cargo gates the npm package of an engine-based PDK in DIR,
//     whose engine the crates build: besides the crates and what they bring, the
//     libraries of the pinned Rust toolchain, reviewed per version, and a
//     package.json that depends on no other package.
//   - -nuget DIR gates the C# PDK, the NuGet package whose files DIR holds. A
//     package declares one license for all that it brings, so the gate reads no
//     manifest of others: the package depends on the exact version of its
//     compiler alone, and what that version and the pinned WASI SDK link into a
//     Plugin has a review per version.
//   - -pnpm FILE reads Ruralz Console's `pnpm licenses list --prod --json`
//     output and gates the packages it reports besides the Go binaries;
//     ruralz-control, which embeds the Console, lists them in its notices.
//
// Exit status: 0 pass, 1 findings, 2 usage or I/O error.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	code := runMain(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

// runMain parses the flags, runs the gates and returns the exit status.
func runMain(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("depgate", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var o options
	fs.StringVar(&o.dir, "C", ".", "module root")
	fs.StringVar(&o.notices, "notices", "", "write each artifact's THIRD_PARTY_LICENSES and NOTICE under this directory once the gates pass")
	fs.StringVar(&o.check, "check", "", "compare the THIRD_PARTY_LICENSES and NOTICE committed in this package directory of a PDK with what -notices would write; with -gomod, -cargo or -nuget")
	fs.StringVar(&o.npm, "npm", "", "with -cargo: the crates build the engine that the npm package in this directory ships; gate and title that package")
	fs.StringVar(&o.gomod, "gomod", "", "gate the modules a Go PDK links, the module in this directory, instead of the Go binaries")
	fs.StringVar(&o.nuget, "nuget", "", "gate what a Plugin links that the C# PDK builds, the NuGet package in this directory, instead of the Go binaries")
	fs.StringVar(&o.cargo, "cargo", "", "gate the crates a Rust PDK ships, from this file of `cargo metadata --format-version 1` output (- for standard input), instead of the Go binaries")
	fs.StringVar(&o.pnpm, "pnpm", "", "gate also the npm packages Ruralz Console ships, from this file of `pnpm licenses list --prod --json` output (- for standard input); ruralz-control's notices list them")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "depgate: unexpected arguments %q\n", fs.Args())
		return 2
	}
	var gated []string
	for _, f := range []struct{ name, value string }{{"-cargo", o.cargo}, {"-gomod", o.gomod}, {"-nuget", o.nuget}, {"-pnpm", o.pnpm}} {
		if f.value != "" {
			gated = append(gated, f.name)
		}
	}
	switch {
	case len(gated) > 1:
		_, _ = fmt.Fprintf(stderr, "depgate: %s gate different artifacts; give one of them\n", strings.Join(gated, " and "))
		return 2
	case o.npm != "" && o.cargo == "":
		_, _ = fmt.Fprintln(stderr, "depgate: -npm names the package whose engine the crates of -cargo build; give -cargo with it")
		return 2
	case o.check != "" && o.cargo == "" && o.gomod == "" && o.nuget == "":
		_, _ = fmt.Fprintln(stderr, "depgate: -check compares the committed notices of a PDK; give -gomod, -cargo or -nuget with it")
		return 2
	case o.check != "" && o.notices != "":
		_, _ = fmt.Fprintln(stderr, "depgate: -check compares the notices that -notices writes; give one of them")
		return 2
	}
	o.stdin = stdin
	findings, summary, err := run(ctx, o)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "depgate:", err)
		return 2
	}
	for _, f := range findings {
		_, _ = fmt.Fprintln(stderr, f)
	}
	if len(findings) > 0 {
		_, _ = fmt.Fprintf(stderr, "depgate: %d finding(s)\n", len(findings))
		return 1
	}
	for _, line := range summary {
		_, _ = fmt.Fprintln(stdout, line)
	}
	return 0
}
