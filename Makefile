# Copyright 2026 Revington
# SPDX-License-Identifier: Apache-2.0
#
# The PR pipeline (.github/workflows/pr.yml,
# docs/engineering/02-repository-layout-and-conventions.md, "CI stages")
# runs these targets, and `make help` lists them. Before opening a pull
# request run what it runs:
#   make lint dco supply-chain test integration console
# make integration needs a local redis-server, the programs of PostgreSQL 15 or
# newer, on PATH or where RURALZ_TEST_POSTGRES_BIN says, and Docker for the
# container kinds of the State Store and of PostgreSQL, the message brokers, the
# OCI registry and the Autobahn test suite. make lint, test, supply-chain and
# integration, and make generate and the release targets, also need rustup,
# which installs the toolchain that the rust-toolchain.toml of each Cargo
# workspace, and of the TypeScript PDK's engine, pins; the Plugin ABI suite
# skips a PDK whose toolchain is missing unless
# RURALZ_TEST_PDK_TOOLCHAINS=required, as in CI.

SHELL := bash
.SHELLFLAGS := -eu -o pipefail -c
.DEFAULT_GOAL := help

MODULE := github.com/ravindu-rev/ruralz
BIN := $(CURDIR)/bin
DIST := $(CURDIR)/dist
GOLANGCI_LINT := $(BIN)/golangci-lint
GOVULNCHECK := $(BIN)/govulncheck
ACTIONLINT := $(BIN)/actionlint
SHELLCHECK := $(BIN)/shellcheck
BUF := $(BIN)/buf
PROTOC_GEN_GO := $(BIN)/protoc-gen-go
PROTOC_GEN_CONNECT_GO := $(BIN)/protoc-gen-connect-go
PROTOC_GEN_PDK := $(BIN)/protoc-gen-ruralz-pdk
PROMTOOL := $(BIN)/promtool
COSIGN := $(BIN)/cosign
SYFT := $(BIN)/syft
TINYGO := $(BIN)/tinygo
# Node.js, with the npm of its release beside it.
NODE := $(BIN)/node
NPM := $(BIN)/npm
PNPM := $(BIN)/pnpm
WASI_SDK := $(BIN)/wasi-sdk
HELM := $(BIN)/helm
SCORECARD := $(BIN)/scorecard
H2SPEC := $(BIN)/h2spec
H3SPEC := $(BIN)/h3spec
DOTNET := $(BIN)/dotnet

# The Go PDK, a module of its own.
GO_PDK := sdk/go

# The Rust PDK and the Rust conformance guests, each a Cargo workspace whose
# rust-toolchain.toml pins the toolchain and its wasm32 targets; rustup
# reads it from the directory cargo runs in, so recipes cd there. The
# guests build only for the wasm32 targets.
RUST_PDK := sdk/rust
RUST_WORKSPACES := $(RUST_PDK) examples/plugins test/conformance/plugin/testdata/rust
# The Go example Plugins, each a module of its own built for wasip1.
GO_EXAMPLES := $(wildcard examples/plugins/*/go)
RUST_TARGETS := wasm32-unknown-unknown wasm32v1-none
# What the Rust PDK ships, for depgate: the crates it links for any wasm32
# target with every feature a Plugin can enable.
RUST_PDK_METADATA = (cd $(RUST_PDK) && cargo metadata --locked --format-version 1 --all-features $(addprefix --filter-platform ,$(RUST_TARGETS)))

# The filters of the proxy-wasm corpus, a Cargo workspace on the Rust SDK of that
# ABI from crates.io, and the targets that this SDK builds for. Its
# rust-toolchain.toml pins the toolchain of the others, to which rustup adds
# the WASI target on first use.
FILTERS := test/conformance/plugin/proxywasm/testdata/filters
FILTER_TARGETS := wasm32-unknown-unknown wasm32-wasip1

# The TypeScript PDK, an npm package, and the crate of its engine, whose
# directory holds the toolchain and the settings that cargo builds it with, so
# recipes cd there too.
TS_PDK := sdk/typescript
TS_ENGINE := $(TS_PDK)/engine
TS_ENGINE_TARGET := wasm32-unknown-unknown
# What the TypeScript PDK ships, for depgate: the crates its engine links.
TS_PDK_METADATA = (cd $(TS_ENGINE) && cargo metadata --locked --format-version 1 --filter-platform $(TS_ENGINE_TARGET))

# The C# PDK, a NuGet package. depgate reads what a Plugin built with it links
# from the package's own files. CS_PACKAGES holds every other package that a
# build of it or of a Plugin restores, and CS_WASI_SDK what the compiler of a
# Plugin links with.
CS_PDK := sdk/dotnet
CS_PACKAGES := $(BIN)/nuget-packages
CS_WASI_SDK := $(BIN)/dotnet-wasi-sdk

BINARIES := ruralzd ruralz-control ruralz-control-kube ruralz
# Production platforms of every binary, and the extra CLI platforms (ADR-0001).
PLATFORMS := linux/amd64 linux/arm64
CLI_PLATFORMS := darwin/arm64 darwin/amd64 windows/amd64
# Development-only platforms of the servers: the release builds them for
# the darwin server archives; make build does not.
SERVERS := ruralzd ruralz-control
SERVER_DEV_PLATFORMS := darwin/arm64 darwin/amd64

# Build metadata embedded with -ldflags -X and printed by `ruralz version`.
# There is no build date, so rebuilding a tag reproduces identical binaries.
# No "#" inside a function call: GNU Make 3.81, the make of macOS, reads it
# as the start of a comment.
VERSION ?= $(patsubst v%,%,$(shell git describe --tags --match 'v[0-9]*' --dirty 2>/dev/null || echo v0.0.0-dev))
COMMIT ?= $(shell git rev-parse HEAD 2>/dev/null || echo unknown)
FLAVOR ?= default
# The release flags of make build and the release targets, as ldflags gives
# them for a version and a commit. -s -w drop the symbol table and DWARF;
# stack traces and pprof keep working through pclntab, and rebuilds stay
# reproducible.
ldflags = -s -w \
	-X $(MODULE)/internal/buildinfo.version=$(1) \
	-X $(MODULE)/internal/buildinfo.commit=$(2) \
	-X $(MODULE)/internal/buildinfo.flavor=$(FLAVOR)
LDFLAGS := $(call ldflags,$(VERSION),$(COMMIT))

# make dco checks the non-merge commits of DCO_RANGE, by default the
# branch's commits that origin/main lacks. The PR pipeline passes the
# change's range; recipes read it from the environment and never splice
# it into the shell command line.
DCO_RANGE ?= origin/main..HEAD
export DCO_RANGE

# make lint runs buf breaking against BREAKING_MAIN, by default origin/main,
# and the newest release tags of the two newest release lines
# (docs/engineering/02-repository-layout-and-conventions.md, "buf rules").
# Recipes read it from the environment.
BREAKING_MAIN ?= origin/main
export BREAKING_MAIN

# The protobuf code buf generate writes with the local plugins of
# buf.gen.yaml, and the PDK constants pdkgen writes beside it. PROTO_OUT
# names every output directory of buf.gen.yaml, which bufcheck compares
# with buf generate's output; PROTO_GENERATED matches the generated files
# in them, whose stale copies make generate reports with the other
# generated trees, and leaves out the hand-written tests beside them.
PROTO_OUT := internal/gen/proto sdk/go/abi sdk/rust/src/abi sdk/typescript/src/abi sdk/dotnet/src/Ruralz.Pdk/Abi
PROTO_GENERATED := 'internal/gen/proto/*.pb.go' 'internal/gen/proto/*.connect.go' 'sdk/go/abi/*.go' 'sdk/rust/src/abi/*.rs' 'sdk/typescript/src/abi/*.ts' 'sdk/dotnet/src/Ruralz.Pdk/Abi/*.cs'

# The Helm chart (docs/operations/01-deployment-topologies.md, "T4"): its
# copy of deploy/grafana, which Helm needs inside the chart and make
# generate writes, and the values files of its tests, with each of which
# make lint lints it.
CHART := deploy/helm
CHART_GRAFANA := $(CHART)/files/grafana
CHART_VALUES := $(wildcard test/integration/chart/testdata/values/*.yaml)

# make test, test-race and test-nocgo. UNIT_TIMEOUT bounds each package. The
# slowest, the release tooling's, builds five release binaries: 20 minutes on
# four busy cores with an empty build cache, and in CI the cache never holds
# those builds.
UNIT_TIMEOUT ?= 30m

# make integration. RURALZ_TEST_STATESTORE (process, container or
# process,container) selects the flavors of the State Store's servers and of
# the Control Store's PostgreSQL, the container one with the message brokers,
# the OCI registry and the Autobahn test suite. RURALZ_TEST_REDIS_SERVER and
# RURALZ_TEST_POSTGRES_BIN, the directory with initdb, pg_ctl and postgres, name
# the programs of the process one where they are not on PATH
# (docs/engineering/03-testing-and-quality-strategy.md, "Integration tests").
# RURALZ_TEST_KUBERNETES=apiserver adds the official API servers of Kubernetes,
# which make kubernetes then installs, to the Helm chart suite and the golden
# tests of the CRDs ("API servers of Kubernetes" there).
# INTEGRATION_TIMEOUT bounds each package. The slowest, the State Store suite,
# takes 20 minutes beside the others on four cores, and longer on the slower
# ones of CI.
# The packages of a run share the container by which testcontainers removes
# what a killed test leaves behind. By default it ends 10 s after the last
# package that uses it, and a package that starts a container while Docker
# removes that one fails, so here it waits INTEGRATION_TIMEOUT for the next.
INTEGRATION_TIMEOUT ?= 45m

# What go list prints of a package for make integration, which tests those with
# a file that the integration tag adds. The race tests of every other package are
# the same with the tag and without it, and make test-race runs them.
TEST_FILES := {{.ImportPath}} {{.TestGoFiles}} {{.XTestGoFiles}}

# Where make released puts the programs, the Helm chart, its document and the CRDs
# of the previous release.
RELEASED_DIR := $(DIST)/released

# The release. NOTICES_DIR receives depgate's per-artifact NOTICE and
# THIRD_PARTY_LICENSES, which the archives and the images ship; IMAGE_DIR
# each image build's OCI layout, SBOM_DIR Syft's scan of each platform
# image, both in a directory of the image's name, CHART_DIR the OCI layout
# of the Helm chart, SCORECARD_DIR the OpenSSF Scorecard result and PDK_DIR
# the packages of the Plugin PDKs. RELEASE_PART=image runs steps 1 and 2
# (binaries, notices, images), RELEASE_PART=chart step 3,
# RELEASE_PART=scorecard step 4, RELEASE_PART=package steps 5 to 7 on what
# those parts left in dist/ and RELEASE_PART=pdk step 8, as the jobs of
# those names in release-build.yml do; empty runs every step. An empty
# NOTES_FROM starts the notes at the previous release of NOTES_TO, the
# highest vX.Y.Z tag it contains besides its own, or at the repository root
# for the first release (root names it too). These inputs can come from
# workflow inputs, so recipes read them from the environment.
RELEASE_DIR ?= $(DIST)/release
NOTICES_DIR ?= $(DIST)/notices
IMAGE_DIR ?= $(DIST)/image
SBOM_DIR ?= $(DIST)/sbom
CHART_DIR ?= $(DIST)/chart
SCORECARD_DIR ?= $(DIST)/scorecard
PDK_DIR ?= $(DIST)/pdk
# The container images, each a final stage of deploy/container/Dockerfile
# and an entry of releasekit's imageSpecs, which its tests hold equal.
IMAGES := ruralzd ruralz-control
IMAGE_REGISTRY := ghcr.io/ravindu-rev
IMAGE_PLATFORMS := linux/amd64 linux/arm64
# The repository on GitHub whose OpenSSF Scorecard a release publishes.
SCORECARD_REPO := github.com/ravindu-rev/ruralz
# The placeholder that make console overwrites with Ruralz Console's build,
# and the license list pnpm reports for depgate.
CONSOLE_INDEX := internal/console/dist/index.html
CONSOLE_LICENSES := $(DIST)/console-licenses.json
RELEASE_PART ?=
NOTES_FROM ?=
NOTES_TO ?= HEAD
export NOTES_FROM NOTES_TO

# TEST_FLAGS adds go test flags to the integration suites, such as -run X
# -v.
TEST_FLAGS ?=

.PHONY: help tools kubernetes lint fmt dco generate build test test-race test-nocgo \
	supply-chain integration integration-suites integration-packages released pdk-typescript pdk-dotnet dotnet-compiler-copy filters console \
	release-dry-run release release-binaries release-image release-chart release-scorecard release-package release-pdk clean

help: ## List targets
	@grep -E '^[a-z0-9-]+:.*## ' $(MAKEFILE_LIST) | awk -F':.*## ' '{printf "  %-20s %s\n", $$1, $$2}'

tools: $(GOLANGCI_LINT) $(GOVULNCHECK) $(ACTIONLINT) $(SHELLCHECK) $(BUF) $(PROTOC_GEN_GO) $(PROTOC_GEN_CONNECT_GO) $(PROTOC_GEN_PDK) $(PROMTOOL) $(TINYGO) $(NODE) $(PNPM) $(WASI_SDK)/bin/clang $(HELM) $(H2SPEC) $(H3SPEC) ## Install the pinned, checksum-verified developer tools into bin/

# The API servers, some 380 MB, which make tools leaves out: a run of make
# integration that asks for them installs them.
kubernetes: ## Install the pinned kube-apiserver, etcd and kubectl of each Kubernetes version that the integration tests run against into bin/
	bash scripts/install-tools.sh kubernetes

$(GOLANGCI_LINT): scripts/install-tools.sh
	bash scripts/install-tools.sh golangci-lint

$(GOVULNCHECK): scripts/install-tools.sh
	bash scripts/install-tools.sh govulncheck

$(ACTIONLINT): scripts/install-tools.sh
	bash scripts/install-tools.sh actionlint

$(SHELLCHECK): scripts/install-tools.sh
	bash scripts/install-tools.sh shellcheck

$(BUF): scripts/install-tools.sh
	bash scripts/install-tools.sh buf

# The protoc plugins follow the go.mod versions of their modules, so a
# go.mod change sends make to the installer, which rebuilds a plugin only
# when its version moved.
$(PROTOC_GEN_GO): scripts/install-tools.sh go.mod
	bash scripts/install-tools.sh protoc-gen-go

$(PROTOC_GEN_CONNECT_GO): scripts/install-tools.sh go.mod
	bash scripts/install-tools.sh protoc-gen-connect-go

# The PDK constants' plugin is the repository's own internal/tool/pdkgen,
# built from the checkout whenever its source or the protobuf module moves.
$(PROTOC_GEN_PDK): $(wildcard internal/tool/pdkgen/*.go) go.mod go.sum
	go build -o $@ ./internal/tool/pdkgen

$(PROMTOOL): scripts/install-tools.sh
	bash scripts/install-tools.sh promtool

$(COSIGN): scripts/install-tools.sh
	bash scripts/install-tools.sh cosign

$(TINYGO): scripts/install-tools.sh
	bash scripts/install-tools.sh tinygo

$(NODE): scripts/install-tools.sh
	bash scripts/install-tools.sh node

$(PNPM): scripts/install-tools.sh
	bash scripts/install-tools.sh pnpm

$(WASI_SDK)/bin/clang: scripts/install-tools.sh $(TS_ENGINE)/wasi-sdk-version
	bash scripts/install-tools.sh wasi-sdk

# The tools of make pdk-dotnet, some 450 MB to download, which make tools leaves
# out too. On macOS, where the compiler of C# Plugins does not run, the last rule
# installs nothing and succeeds.
$(DOTNET): scripts/install-tools.sh $(CS_PDK)/global.json
	bash scripts/install-tools.sh dotnet

$(CS_PACKAGES)/go.mod: scripts/install-tools.sh
	bash scripts/install-tools.sh nuget-packages

$(CS_WASI_SDK)/go.mod: scripts/install-tools.sh $(CS_PDK)/build/Ruralz.Pdk.targets
	bash scripts/install-tools.sh dotnet-wasi-sdk

$(HELM): scripts/install-tools.sh
	bash scripts/install-tools.sh helm

$(SCORECARD): scripts/install-tools.sh
	bash scripts/install-tools.sh scorecard

# On a platform that their releases lack, these two install nothing and
# succeed: the protocol suite skips their cases there.
$(H2SPEC): scripts/install-tools.sh
	bash scripts/install-tools.sh h2spec

$(H3SPEC): scripts/install-tools.sh
	bash scripts/install-tools.sh h3spec

lint: $(GOLANGCI_LINT) $(ACTIONLINT) $(SHELLCHECK) $(BUF) $(PROTOC_GEN_GO) $(PROTOC_GEN_CONNECT_GO) $(PROTOC_GEN_PDK) $(HELM) ## golangci-lint with .golangci.yml (config check, gofumpt and goimports diff, linters) on the module, on the Go PDK for the host and wasip1 and on the Go example Plugins for wasip1, cargo fmt and clippy on the Rust workspaces (cargo fmt alone on the engine of the TypeScript PDK, whose clippy needs a C compiler, and on the filters of the proxy-wasm corpus, whose clippy needs their SDK), actionlint with the pinned shellcheck on the workflows, then the buf rules checks: buf format, buf lint, buf breaking against BREAKING_MAIN and the newest release tags, and the generated protobuf code against buf generate; and helm lint --strict on the chart with each test values file
	$(GOLANGCI_LINT) config verify
	$(GOLANGCI_LINT) fmt --diff ./...
	$(GOLANGCI_LINT) run ./...
	cd sdk/go && $(GOLANGCI_LINT) fmt --diff ./...
	cd sdk/go && $(GOLANGCI_LINT) run ./...
	cd sdk/go && GOOS=wasip1 GOARCH=wasm $(GOLANGCI_LINT) run ./...
	for d in $(GO_EXAMPLES); do (cd $$d && $(GOLANGCI_LINT) fmt --diff ./... && GOOS=wasip1 GOARCH=wasm $(GOLANGCI_LINT) run ./...); done
	for ws in $(RUST_WORKSPACES) $(TS_ENGINE) $(FILTERS); do (cd $$ws && cargo fmt --check); done
	cd $(RUST_PDK) && cargo clippy --locked --all-targets --all-features -- -D warnings
	for ws in $(RUST_WORKSPACES); do for t in $(RUST_TARGETS); do \
		(cd $$ws && cargo clippy --locked --release --all-features --target $$t -- -D warnings); \
	done; done
	$(ACTIONLINT) -shellcheck=$(SHELLCHECK)
	$(BUF) format --diff --exit-code
	$(BUF) lint
	go run ./internal/tool/bufcheck breaking -buf $(BUF) -main "$$BREAKING_MAIN"
	go run ./internal/tool/bufcheck generate -buf $(BUF) $(addprefix -out ,$(PROTO_OUT))
	for values in $(CHART_VALUES); do echo "helm lint $$values"; $(HELM) lint --strict --quiet $(CHART) --values "$$values"; done

fmt: $(GOLANGCI_LINT) $(BUF) ## Rewrite files with gofumpt and goimports, the Rust workspaces with cargo fmt, and the protos with buf format
	$(GOLANGCI_LINT) fmt ./...
	cd sdk/go && $(GOLANGCI_LINT) fmt ./...
	for d in $(GO_EXAMPLES); do (cd $$d && $(GOLANGCI_LINT) fmt ./...); done
	for ws in $(RUST_WORKSPACES) $(TS_ENGINE) $(FILTERS); do (cd $$ws && cargo fmt); done
	$(BUF) format --write

dco: ## DCO sign-off of every non-merge commit of DCO_RANGE (default origin/main..HEAD), Dependabot's commits aside
	go run ./internal/tool/commitcheck dco -range "$$DCO_RANGE"

# Generated trees: the JSON Schema, the Kubernetes CustomResourceDefinitions
# and the served-feature table (schemagen), the alert rules and dashboards
# generated from the telemetry catalog (telemetrygen) with the chart's copy
# of deploy/grafana, and the REST API's types and operations in Ruralz
# Console (consolegen), whose stale copies the unit tests fail on; the
# protobuf code, whose stale copy make lint fails on; and the legal files
# each Plugin PDK publishes, the repository's LICENSE and depgate's NOTICE
# and THIRD_PARTY_LICENSES, whose stale copies the unit tests and make
# supply-chain fail on.
PDK_LEGAL := $(foreach pdk,$(GO_PDK) $(RUST_PDK) $(TS_PDK) $(CS_PDK),$(addprefix $(pdk)/,LICENSE NOTICE THIRD_PARTY_LICENSES))
GENERATED := api/schema/ruralz deploy/crds internal/config/registry/planned_gen.go deploy/grafana $(CHART_GRAFANA) console/src/api/schema.gen.ts $(PROTO_GENERATED) $(PDK_LEGAL)

generate: $(BUF) $(PROTOC_GEN_GO) $(PROTOC_GEN_CONNECT_GO) $(PROTOC_GEN_PDK) ## Regenerate the JSON Schema, CRDs, served-feature table, alert rules and dashboards, the chart's copy of deploy/grafana, Ruralz Console's REST types, the protobuf code and the legal files of the Plugin PDKs, and fail where they differ from the index
	go generate ./...
	rm -rf $(CHART_GRAFANA)
	cp -R deploy/grafana $(CHART_GRAFANA)
	go run ./internal/tool/bufcheck generate -write -buf $(BUF) $(addprefix -out ,$(PROTO_OUT))
	rm -rf $(DIST)/pdk-notices
	go run ./internal/tool/depgate -gomod $(GO_PDK) -notices $(DIST)/pdk-notices/go
	$(RUST_PDK_METADATA) | go run ./internal/tool/depgate -cargo - -notices $(DIST)/pdk-notices/rust
	$(TS_PDK_METADATA) | go run ./internal/tool/depgate -cargo - -npm $(TS_PDK) -notices $(DIST)/pdk-notices/typescript
	go run ./internal/tool/depgate -nuget $(CS_PDK) -notices $(DIST)/pdk-notices/dotnet
	cp LICENSE $(DIST)/pdk-notices/go/NOTICE $(DIST)/pdk-notices/go/THIRD_PARTY_LICENSES $(GO_PDK)/
	cp LICENSE $(DIST)/pdk-notices/rust/NOTICE $(DIST)/pdk-notices/rust/THIRD_PARTY_LICENSES $(RUST_PDK)/
	cp LICENSE $(DIST)/pdk-notices/typescript/NOTICE $(DIST)/pdk-notices/typescript/THIRD_PARTY_LICENSES $(TS_PDK)/
	cp LICENSE $(DIST)/pdk-notices/dotnet/NOTICE $(DIST)/pdk-notices/dotnet/THIRD_PARTY_LICENSES $(CS_PDK)/
	git diff --exit-code -- $(GENERATED) || { echo "generated files are stale: commit the output of 'make generate'" >&2; exit 1; }
	untracked=$$(git ls-files --others --exclude-standard -- $(GENERATED)); \
	if [[ -n "$$untracked" ]]; then echo "untracked generated files: $$untracked" >&2; exit 1; fi

build: ## Cross-build every binary for linux/amd64 and linux/arm64 and the CLI for darwin and windows, with CGO_ENABLED=0, -trimpath and the release -ldflags (G1)
	for bin in $(BINARIES); do for p in $(PLATFORMS); do \
		os=$${p%/*}; arch=$${p#*/}; out=$(DIST)/$${os}_$${arch}/$$bin; \
		echo "build $$out"; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch go build -trimpath -ldflags '$(LDFLAGS)' -o $$out ./cmd/$$bin; \
	done; done
	for p in $(CLI_PLATFORMS); do \
		os=$${p%/*}; arch=$${p#*/}; ext=; [[ $$os == windows ]] && ext=.exe; \
		out=$(DIST)/$${os}_$${arch}/ruralz$$ext; \
		echo "build $$out"; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch go build -trimpath -ldflags '$(LDFLAGS)' -o $$out ./cmd/ruralz; \
	done

# The unit tests in two halves, which the PR pipeline runs side by side.
test: test-race test-nocgo ## Unit tests: make test-race, then make test-nocgo

test-race: ## The race tests with cgo, of the module and of the Go PDK
	CGO_ENABLED=1 go test -race -shuffle=on -tags netgo,osusergo -timeout $(UNIT_TIMEOUT) ./...
	cd sdk/go && CGO_ENABLED=1 go test -race -shuffle=on ./...

# This half measures the coverage: under the race detector the counters are
# atomic, and hot code takes up to eight times as long. Its tests run on two
# processors, whatever the machine has: goroutines meet in another order then
# than in the race tests, which have all of them.
test-nocgo: ## The tests in the shipped CGO_ENABLED=0 configuration, of the module with its coverage and of the Go PDK; then the Rust PDK's tests
	CGO_ENABLED=0 go test -cpu 2 -shuffle=on -cover -timeout $(UNIT_TIMEOUT) ./...
	cd sdk/go && CGO_ENABLED=0 go test -shuffle=on ./...
	cd $(RUST_PDK) && cargo test --locked --all-features

# releasekit pdk-next reads the whole history and every tag, which a
# contributor's shallow clone lacks, so it is skipped there; in CI a shallow
# clone fails.
supply-chain: $(GOVULNCHECK) ## go mod verify and govulncheck on the module and the Go PDK, then depgate: licenses (G2), crypto (G3), the Raft, pgx, jwx, AWS SDK and MaxMind DB reader denylists of the binaries that must not link them, no test support in a binary, advisory floors; then the modules and crates the Plugin PDKs ship and what a C# Plugin links, against the legal files they publish, and releasekit pdk-next: a changed PDK raises its version
	go mod verify
	$(GOVULNCHECK) ./...
	go run ./internal/tool/depgate
	cd sdk/go && go mod verify
	cd sdk/go && $(GOVULNCHECK) ./...
	go run ./internal/tool/depgate -gomod $(GO_PDK) -check $(GO_PDK)
	$(RUST_PDK_METADATA) | go run ./internal/tool/depgate -cargo - -check $(RUST_PDK)
	$(TS_PDK_METADATA) | go run ./internal/tool/depgate -cargo - -npm $(TS_PDK) -check $(TS_PDK)
	go run ./internal/tool/depgate -nuget $(CS_PDK) -check $(CS_PDK)
	if [[ -z "$${CI:-}" && $$(git rev-parse --is-shallow-repository) == true ]]; then \
		echo "supply-chain: skip releasekit pdk-next: a shallow clone lacks the release tags (git fetch --unshallow --tags)"; \
	else \
		go run ./internal/tool/releasekit pdk-next; \
	fi

# The promtool, tinygo, node, npm, dotnet, helm, scorecard, h2spec and h3spec of
# bin/ come first on PATH, for the alert rule tests, the conformance guests of the
# Go PDK, of the TypeScript PDK, which pdk-typescript builds, and of the C# PDK,
# which pdk-dotnet does, the packages npm makes and publishes, the chart's render
# tests, the test that releasekit reads what Scorecard writes and the protocol
# suite's external cases, and so do the directories of the API servers that
# RURALZ_TEST_KUBERNETES asks for. The suites build the filters of the
# proxy-wasm corpus offline, from the crates that filters has fetched.
# It has two halves that take about the same time, and the PR pipeline runs
# them in two jobs side by side
# (docs/engineering/02-repository-layout-and-conventions.md, "CI stages"): the
# suites of test/integration, and every other package with integration tests.
# What either half needs is made before the first test.
integration: pdk-typescript pdk-dotnet filters released integration-suites integration-packages ## make pdk-typescript, make pdk-dotnet, make filters and make released, then the integration tests, make integration-suites and make integration-packages

# The tests of a half: the packages of test/integration for 1, the others for 0.
define integration_tests
	if [[ -d "$(RELEASED_DIR)" ]]; then export RURALZ_TEST_RELEASED_DIR="$(RELEASED_DIR)"; fi; \
	export CGO_ENABLED=1; \
	without=$$(go list -tags netgo,osusergo -f '$(TEST_FILES)' ./...); \
	packages=$$(go list -tags integration,netgo,osusergo -f '$(TEST_FILES)' ./... | awk -v suites=$(1) 'NR == FNR { seen[$$0]; next } !($$0 in seen) && ($$1 ~ "/test/integration/") == suites { print $$1 }' <(echo "$$without") -); \
	PATH="$(BIN):$$PATH" RYUK_RECONNECTION_TIMEOUT=$(INTEGRATION_TIMEOUT) go test -race -shuffle=on -tags integration,netgo,osusergo -timeout $(INTEGRATION_TIMEOUT) $(TEST_FLAGS) $$packages
endef

integration-suites: $(PROMTOOL) $(TINYGO) $(HELM) $(if $(RURALZ_TEST_KUBERNETES),kubernetes) filters released ## make filters and make released, then the tests of test/integration behind the tag integration: the suites of Nodes, Ruralz Control, the State Store, the message brokers and the example Plugins, the topology suite with its upgrade from the previous release, and the Helm chart suite with the pinned Helm
	$(call integration_tests,1)

integration-packages: $(PROMTOOL) $(COSIGN) $(TINYGO) $(HELM) $(SCORECARD) $(H2SPEC) $(H3SPEC) $(if $(RURALZ_TEST_KUBERNETES),kubernetes) pdk-typescript pdk-dotnet filters ## make pdk-typescript, make pdk-dotnet and make filters, then the tests of every other package with some behind the tag integration: the conformance suites (the Plugin ABI suite building each PDK's guests and the filters of the proxy-wasm corpus, the protocol suite running h2spec and h3spec), the drivers of the State Store and of the Control Store, the CLI, the alert rule tests, the cosign interoperability test and the release tooling with the pinned Helm and Scorecard
	$(call integration_tests,0)

# What the topology suite and the Helm chart suite upgrade to the files under
# test (docs/engineering/03-testing-and-quality-strategy.md, "Topology suite"
# and "Helm chart suite"), from the highest vX.Y.Z tag that HEAD contains
# besides its own: its programs, built with the version of that tag and the
# servers with the controllable clock, its chart in chart/, in values/ the values
# files that tested it, and topologies.md, the document that says how to install it.
# A contributor's clone can lack the tags, and the upgrades are skipped then; in CI
# that fails.
released: ## The programs of the previous release, from its tag, with the controllable clock, and its Helm chart and CRDs, for the upgrades in the topology suite and the Helm chart suite
	rm -rf $(RELEASED_DIR)
	tag=$$(git tag --list 'v*' --merged HEAD --no-contains HEAD --sort=-version:refname | awk '/^v[0-9]+[.][0-9]+[.][0-9]+$$/ && !n++'); \
	if [[ -z "$$tag" ]]; then \
		if [[ -n "$${CI:-}" ]]; then echo "released: this clone has no release tag before its commit" >&2; exit 1; fi; \
		echo "released: skip: this clone has no release tag before its commit (git fetch --unshallow --tags)"; exit 0; \
	fi; \
	version=$${tag#v}; commit=$$(git rev-parse --verify "$$tag^{commit}"); \
	src=$(RELEASED_DIR)/src; mkdir -p "$$src"; \
	git archive --format=tar "$$commit" | tar -x -C "$$src" -f -; \
	cp -R "$$src/$(CHART)" "$(RELEASED_DIR)/chart"; \
	cp -R "$$src/test/integration/chart/testdata/values" "$(RELEASED_DIR)/values"; \
	cp "$$src/deploy/crds/ruralz-crds.yaml" "$(RELEASED_DIR)/crds.yaml"; \
	cp "$$src/docs/operations/01-deployment-topologies.md" "$(RELEASED_DIR)/topologies.md"; \
	for bin in ruralzd ruralz-control ruralz-control-kube ruralz; do \
		tags=; [[ $$bin == ruralzd || $$bin == ruralz-control ]] && tags=ruralz_testclock; \
		echo "released: build $$bin $$version"; \
		CGO_ENABLED=0 go build -C "$$src" -trimpath -tags "$$tags" -ldflags "$(call ldflags,$$version,$$commit)" -o "$(RELEASED_DIR)/$$bin" ./cmd/$$bin; \
	done
	rm -rf $(RELEASED_DIR)/src

# The TypeScript PDK (docs/engineering/02-repository-layout-and-conventions.md,
# "TypeScript PDK toolchain"): tsc's JavaScript and declarations and the
# engine, in $(TS_PDK)/dist, which its package, the CLI's tests and the
# conformance suite read. The clang of bin/ compiles the C sources of the
# engine. Prettier also checks the TypeScript guests of the Plugin ABI suite
# and the script with which the CLI bundles a Plugin.
RUN_TS_PNPM := PATH="$(BIN):$$PATH" $(PNPM) --dir $(TS_PDK)
TS_FORMATTED := . ../../test/conformance/plugin/testdata/typescript ../../internal/cli/plugin/typescript/bundle.mjs
TS_ENGINE_CARGO := CC_wasm32_unknown_unknown="$(WASI_SDK)/bin/clang" AR_wasm32_unknown_unknown="$(WASI_SDK)/bin/llvm-ar" cargo

pdk-typescript: $(NODE) $(PNPM) $(WASI_SDK)/bin/clang ## The TypeScript PDK: the frozen pnpm install, the Prettier check, clippy and the build of its engine with the pinned Rust toolchain and WASI SDK, tsc into sdk/typescript/dist/ and its tests on Node.js
	$(RUN_TS_PNPM) install --frozen-lockfile
	$(RUN_TS_PNPM) exec prettier --config .prettierrc.json --check $(TS_FORMATTED)
	cd $(TS_ENGINE) && $(TS_ENGINE_CARGO) clippy --locked --release --target-dir $(DIST)/engine -- -D warnings
	cd $(TS_ENGINE) && $(TS_ENGINE_CARGO) build --locked --release --target-dir $(DIST)/engine
	rm -rf $(TS_PDK)/dist
	$(RUN_TS_PNPM) exec tsc
	install -m 0644 $(DIST)/engine/$(TS_ENGINE_TARGET)/release/engine.wasm $(TS_PDK)/dist/engine.wasm
	echo "pdk-typescript: the engine is $$(($$(wc -c <$(TS_PDK)/dist/engine.wasm))) bytes"
	cd $(TS_PDK) && $(NODE) --test

# The C# PDK (docs/engineering/02-repository-layout-and-conventions.md, "C# PDK
# toolchain"): the assemblies of its library and of its source generator, the
# package that releasekit makes of them, and a Plugin that is built from that
# package alone. No build asks a feed: a package comes from CS_PACKAGES or is the
# PDK's own. All output stays in $(CS_PDK)/bin: what the builds write, the home
# of the .NET SDK, and in packages/ every package that a Plugin restores, which
# the CLI's tests and the conformance suite build their Plugins with. The check
# of the white space covers the C# guests of the Plugin ABI suite too.
CS_BUILT := $(CURDIR)/$(CS_PDK)/bin
RUN_DOTNET := DOTNET_CLI_TELEMETRY_OPTOUT=1 DOTNET_NOLOGO=1 DOTNET_CLI_WORKLOAD_UPDATE_NOTIFY_DISABLE=true \
	DOTNET_ADD_GLOBAL_TOOLS_TO_PATH=false DOTNET_GENERATE_ASPNET_CERTIFICATE=false \
	DOTNET_CLI_HOME="$(CS_BUILT)/home" NUGET_PACKAGES="$(CS_BUILT)/packages" WASI_SDK_PATH="$(CS_WASI_SDK)" $(DOTNET)
CS_RELEASE := --configuration Release --disable-build-servers
CS_FORMATTED := . ../../test/conformance/plugin/testdata/csharp

pdk-dotnet: $(DOTNET) $(CS_PACKAGES)/go.mod $(CS_WASI_SDK)/go.mod ## The C# PDK: the check of its white space, the build of its library, source generator and tests with the pinned .NET SDK and packages, the tests, the package into sdk/dotnet/bin/package/, whose digest is the one that the CLI pins, and a Plugin built from it, except on macOS, where its compiler does not run
	rm -rf $(addprefix $(CS_PDK)/bin/,obj out package packages/ruralz.pdk)
	for dir in $(CS_FORMATTED); do (cd $(CS_PDK) && $(RUN_DOTNET) format whitespace $$dir --folder --verify-no-changes --exclude bin); done
	cd $(CS_PDK) && $(RUN_DOTNET) build src/Ruralz.Pdk $(CS_RELEASE)
	cd $(CS_PDK) && $(RUN_DOTNET) build test $(CS_RELEASE)
	cd $(CS_PDK) && $(RUN_DOTNET) bin/out/Ruralz.Pdk.Tests/Release/net10.0/Ruralz.Pdk.Tests.dll
	go run ./internal/tool/releasekit pack-nuget -out $(CS_PDK)/bin/package
	if [[ "$$(uname -s)" == Darwin ]]; then echo "pdk-dotnet: skip the Plugin: its compiler does not run on macOS"; exit 0; fi; \
	(cd $(CS_PDK) && $(RUN_DOTNET) publish package-test $(CS_RELEASE) -p:RuralzModulePath="$(CS_BUILT)/package-test.wasm"); \
	echo "pdk-dotnet: a Plugin is $$(($$(wc -c <$(CS_PDK)/bin/package-test.wasm))) bytes before ruralz plugin build links it"

# The copy of the compiler of C# Plugins, which an owner uploads as a release of
# its own, once for each version of the compiler
# (docs/engineering/04-release-versioning-and-compatibility.md, "Release
# runbook"). scripts/install-tools.sh asks that release for a package that its
# feed does not give.
CS_COPY := $(DIST)/dotnet-compiler

dotnet-compiler-copy: $(CS_PACKAGES)/go.mod ## The copy of the compiler of C# Plugins, for the release that an owner makes of it: the packages that scripts/install-tools.sh pins, a README.md that says where they come from and under which licenses, and SHA256SUMS, into dist/dotnet-compiler/; uploads nothing
	rm -rf $(CS_COPY)
	go run ./internal/tool/releasekit compiler-copy -packages $(CS_PACKAGES) -out $(CS_COPY)

filters: ## The filters of the proxy-wasm corpus: their crates from crates.io, as Cargo.lock pins them, and clippy for each target
	cd $(FILTERS) && cargo fetch --locked $(addprefix --target ,$(FILTER_TARGETS))
	for t in $(FILTER_TARGETS); do \
		(cd $(FILTERS) && cargo clippy --locked --offline --release --target $$t --target-dir $(DIST)/filters -- -D warnings); \
	done

# Ruralz Console (docs/engineering/02-repository-layout-and-conventions.md,
# "Ruralz Console toolchain"). The pinned Node.js of bin/ comes first on
# PATH, where pnpm finds it for the tools it runs. The build overwrites the
# committed placeholder page in internal/console/dist, which make clean
# puts back.
RUN_PNPM := PATH="$(BIN):$$PATH" $(PNPM) --dir console

console: $(NODE) $(PNPM) ## Ruralz Console: the frozen pnpm install, the licenses of the npm packages it ships (G2), tsc, ESLint, the Prettier check, Vitest, the Vite build into internal/console/dist/ and the test of its Go handler over that build
	$(RUN_PNPM) install --frozen-lockfile
	$(RUN_PNPM) licenses list --prod --json | go run ./internal/tool/depgate -pnpm -
	$(RUN_PNPM) exec tsc --noEmit
	$(RUN_PNPM) exec eslint --max-warnings 0 .
	$(RUN_PNPM) exec prettier --check .
	$(RUN_PNPM) exec vitest run
	$(RUN_PNPM) exec vite build
	go test ./internal/console

# The release (docs/engineering/04-release-versioning-and-compatibility.md,
# "Packaging and audit"), in five parts that release-dry-run and release
# run in order, or one of them with RELEASE_PART:
#   image    the binaries of every release platform (the servers also for
#            darwin, development only), ruralz-control with Ruralz Console
#            built once console/ exists; depgate -notices DIR, which runs
#            depgate's gates first, then each artifact's NOTICE and
#            THIRD_PARTY_LICENSES in DIR/<binary>_<os>_<arch>/; then, when
#            Docker is present, each image of IMAGES for linux/amd64 and
#            linux/arm64 from its stage of deploy/container/Dockerfile with
#            SOURCE_DATE_EPOCH at the commit time, timestamps rewritten and
#            BuildKit's cache, provenance and SBOM off, into the OCI layout
#            IMAGE_DIR/<image>, which releasekit image checks. release also
#            pushes them untagged by digest, checks that the registry holds
#            each layout's index digest and signs those digests with cosign
#            (keyless, the OIDC identity of release-build.yml). Without
#            Docker the dry run records no image.
#   chart    releasekit chart, which packages deploy/helm with the product
#            version in its Chart.yaml as an OCI artifact in the layout
#            CHART_DIR. release takes only committed files, pushes the
#            chart untagged by digest with releasekit push-chart, as the
#            user and with the token of GITHUB_ACTOR and GH_TOKEN, since
#            Helm pushes only under a tag, and signs the digest with cosign.
#   scorecard
#            every check of the pinned Scorecard on the repository
#            SCORECARD_REPO, which it reads through the GitHub API with the
#            token of GH_TOKEN or GITHUB_TOKEN, into SCORECARD_DIR, then
#            releasekit scorecard, which refuses what is no result of that
#            repository; its score stops nothing. Without a token the dry
#            run records no result.
#   package  releasekit package (archives, the chart, schema files and
#            other file assets, the OpenSSF Scorecard result,
#            release-manifest.json with the digests of the images and the
#            chart); Syft's SBOM of each archive and scan of each platform
#            image, which releasekit sbom merges into the SBOM of each
#            image; releasekit notes, releasekit
#            checksums, releasekit verify of the directory, the images and,
#            with the pinned Helm, the chart, and sha256sum -c. release
#            then signs SHA256SUMS with cosign and audits again.
#   pdk      depgate over what each Plugin PDK ships, against the legal
#            files it publishes; cargo package of the Rust PDK, which
#            builds the crate from the package alone; make pdk-typescript
#            and npm pack of the TypeScript PDK; make pdk-dotnet, which
#            packages the C# PDK; releasekit pdk-package, which packages the
#            Go PDK as the module proxy serves it and audits the four
#            packages in PDK_DIR. release takes only committed files and also
#            asks crates.io, npm and nuget.org whether they can take the
#            crate, the npm package and the NuGet package; neither target
#            publishes anything.
# Before package, $(DIST)/<os>_<arch>/ holds ruralzd and ruralz-control for
# linux/amd64, linux/arm64, darwin/arm64 and darwin/amd64 (development
# only), ruralz for those and windows/amd64 (ruralz.exe), and for linux
# ruralz-control-kube, which only the ruralz-control image carries.
release_parts = $(if $(RELEASE_PART),release-$(RELEASE_PART),release-image release-chart release-scorecard release-package release-pdk)

release-dry-run: ## The release without publishing or signing: binaries, notices, images (with Docker), the Helm chart, the OpenSSF Scorecard (with a token in GH_TOKEN), archives, SBOMs, notes, checksums, audit, and the packages of the Plugin PDKs; RELEASE_PART=image|chart|scorecard|package|pdk runs one part
	case "$(RELEASE_PART)" in "" | image | chart | scorecard | package | pdk) ;; *) echo "release: RELEASE_PART=$(RELEASE_PART) is not image, chart, scorecard, package or pdk" >&2; exit 2 ;; esac
	$(MAKE) --no-print-directory -j1 $(release_parts) RELEASE_MODE=dry-run

release: ## The release build of release-build.yml: the dry run's steps with the images and the Helm chart pushed untagged by digest, cosign signing their digests and SHA256SUMS, a second audit and the answers of crates.io, npm and nuget.org on the PDKs' packages; RELEASE_PART as for release-dry-run
	case "$(RELEASE_PART)" in "" | image | chart | scorecard | package | pdk) ;; *) echo "release: RELEASE_PART=$(RELEASE_PART) is not image, chart, scorecard, package or pdk" >&2; exit 2 ;; esac
	$(MAKE) --no-print-directory -j1 $(release_parts) RELEASE_MODE=release

# The binaries of step 1. Once Ruralz Console exists, ruralz-control embeds
# its production build and lists its npm packages in its notices, so a
# Console that does not build, or whose packages the pinned pnpm cannot
# list, fails here instead of shipping without either. make console writes
# the build over the committed placeholder CONSOLE_INDEX, so
# Go would stamp every binary as built from a modified checkout, which
# releasekit package refuses for a release: the build runs with a copy of
# the Git index that skips that one file, any other change still showing,
# and the file is put back afterwards.
release-binaries:
	rm -rf $(DIST)/console-build $(CONSOLE_LICENSES)
	if [[ -f console/package.json ]]; then \
		mkdir -p $(DIST)/console-build; \
		cp -p $(CONSOLE_INDEX) $(DIST)/console-build/index.html; \
		trap 'cp -p $(DIST)/console-build/index.html $(CONSOLE_INDEX)' EXIT; \
		$(MAKE) --no-print-directory console; \
		$(RUN_PNPM) licenses list --prod --json >$(CONSOLE_LICENSES); \
		cp "$$(git rev-parse --git-path index)" $(DIST)/console-build/index; \
		export GIT_INDEX_FILE=$(DIST)/console-build/index; \
		git update-index --skip-worktree $(CONSOLE_INDEX); \
	fi; \
	$(MAKE) --no-print-directory build; \
	for bin in $(SERVERS); do for p in $(SERVER_DEV_PLATFORMS); do \
		os=$${p%/*}; arch=$${p#*/}; out=$(DIST)/$${os}_$${arch}/$$bin; \
		echo "build $$out (development only)"; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch go build -trimpath -ldflags '$(LDFLAGS)' -o $$out ./cmd/$$bin; \
	done; done

# Steps 1 and 2 of the release; run through release-dry-run or release.
release-image: release-binaries
	rm -rf $(NOTICES_DIR) $(IMAGE_DIR) $(DIST)/image-metadata
	pnpm=; if [[ -f $(CONSOLE_LICENSES) ]]; then pnpm=$(CONSOLE_LICENSES); fi; \
	go run ./internal/tool/depgate -notices $(NOTICES_DIR) $${pnpm:+-pnpm "$$pnpm"}
	if ! docker info >/dev/null 2>&1 || ! docker buildx version >/dev/null 2>&1; then \
		if [[ "$(RELEASE_MODE)" == release ]]; then echo "release: no Docker daemon or buildx: the release pushes its images" >&2; exit 1; fi; \
		echo "release-dry-run: skip the images: no Docker daemon or buildx, so no image is recorded, which package refuses for a release"; \
		exit 0; \
	fi; \
	epoch=$$(git log -1 --format=%ct $(COMMIT)); \
	builder=; \
	if [[ $$(docker buildx inspect 2>/dev/null | awk '/^Driver:/ { print $$2; exit }') == docker ]]; then \
		docker buildx inspect ruralz-release >/dev/null 2>&1 || docker buildx create --name ruralz-release --driver docker-container >/dev/null; \
		builder="--builder ruralz-release"; \
	fi; \
	platforms=$$(tr ' ' , <<<"$(IMAGE_PLATFORMS)"); \
	mkdir -p $(IMAGE_DIR) $(DIST)/image-metadata; \
	pushed=(); \
	for image in $(IMAGES); do \
		repository=$(IMAGE_REGISTRY)/$$image; layout=$(IMAGE_DIR)/$$image; metadata=$(DIST)/image-metadata/$$image.json; \
		outputs=(--output "type=oci,dest=$$layout,tar=false,rewrite-timestamp=true"); same=; \
		if [[ "$(RELEASE_MODE)" == release ]]; then \
			outputs+=(--output "type=image,name=$$repository,push-by-digest=true,name-canonical=true,push=true,oci-mediatypes=true,rewrite-timestamp=true"); same=$$metadata; \
		fi; \
		echo "image: building $$repository $(VERSION) for $$platforms at SOURCE_DATE_EPOCH=$$epoch"; \
		docker buildx build $$builder --no-cache --file deploy/container/Dockerfile --target $$image \
			--platform "$$platforms" --provenance=false --sbom=false \
			--build-arg SOURCE_DATE_EPOCH=$$epoch --build-arg VERSION=$(VERSION) --build-arg COMMIT=$(COMMIT) \
			--metadata-file "$$metadata" "$${outputs[@]}" .; \
		digest=$$(go run ./internal/tool/releasekit image -dir "$$layout" $${same:+-metadata "$$same"}); \
		if [[ "$(RELEASE_MODE)" != release ]]; then \
			echo "image: built $$repository@$$digest"; \
			continue; \
		fi; \
		docker buildx imagetools inspect "$$repository@$$digest" >/dev/null; \
		echo "image: pushed $$repository@$$digest untagged"; \
		pushed+=("$$repository@$$digest"); \
	done; \
	if [[ "$(RELEASE_MODE)" == release ]]; then \
		bash scripts/install-tools.sh cosign; \
		for ref in "$${pushed[@]}"; do $(COSIGN) sign --yes "$$ref"; done; \
	fi

# Step 3 of the release; run through release-dry-run or release. A dry run
# packages the chart as the checkout holds it, a release only what its
# commit holds.
release-chart:
	rm -rf $(CHART_DIR)
	digest=$$(go run ./internal/tool/releasekit chart -version $(VERSION) -commit $(COMMIT) -out $(CHART_DIR)); \
	echo "chart: packaged $(CHART) $(VERSION) as $$digest"
	if [[ "$(RELEASE_MODE)" == release ]]; then \
		bash scripts/install-tools.sh cosign; \
		ref=$$(go run ./internal/tool/releasekit push-chart -chart $(CHART_DIR)); \
		echo "chart: pushed $$ref untagged"; \
		$(COSIGN) sign --yes "$$ref"; \
	fi

# Step 4 of the release; run through release-dry-run or release. Scorecard
# exits with a failure also when a single check has no result, so the recipe
# only prints its status: releasekit scorecard decides by the file.
release-scorecard:
	rm -f $(SCORECARD_DIR)/scorecard.json
	if [[ -z "$${GH_TOKEN:-$${GITHUB_TOKEN:-}}" ]]; then \
		if [[ "$(RELEASE_MODE)" == release ]]; then echo "release: no GH_TOKEN: the release measures its repository through the GitHub API" >&2; exit 1; fi; \
		echo "release-dry-run: skip the OpenSSF Scorecard: no GH_TOKEN for the GitHub API, so no result is recorded, which package refuses for a release"; \
		exit 0; \
	fi; \
	bash scripts/install-tools.sh scorecard; \
	mkdir -p $(SCORECARD_DIR); \
	$(SCORECARD) --repo=$(SCORECARD_REPO) --format=json --show-details --output $(SCORECARD_DIR)/scorecard.json || echo "scorecard: exit status $$?"; \
	go run ./internal/tool/releasekit scorecard -result $(SCORECARD_DIR)/scorecard.json

# Steps 5 to 7 of the release; run through release-dry-run or release.
release-package:
	bash scripts/install-tools.sh syft helm
	rm -rf $(RELEASE_DIR) $(SBOM_DIR)
	images=; if [[ -d $(IMAGE_DIR) ]]; then images=$(IMAGE_DIR); fi; \
	card=; if [[ -f $(SCORECARD_DIR)/scorecard.json ]]; then card=$(SCORECARD_DIR)/scorecard.json; fi; \
	go run ./internal/tool/releasekit package -dist $(DIST) -notices $(NOTICES_DIR) -chart $(CHART_DIR) -out $(RELEASE_DIR) \
		-version $(VERSION) -commit $(COMMIT) $${images:+-image "$$images"} $${card:+-scorecard "$$card"}
	export SYFT_CHECK_FOR_APP_UPDATE=false; \
	for a in $(RELEASE_DIR)/*.tar.gz $(RELEASE_DIR)/*.zip; do \
		[[ -e $$a ]] || continue; \
		$(SYFT) scan "file:$$a" -q -o "cyclonedx-json@1.7=$$a.cdx.json"; \
	done; \
	if [[ -d $(IMAGE_DIR) ]]; then \
		for image in $(IMAGES); do \
			mkdir -p $(SBOM_DIR)/$$image; \
			for p in $(IMAGE_PLATFORMS); do \
				$(SYFT) scan "oci-dir:$(IMAGE_DIR)/$$image" --platform "$$p" -q -o "cyclonedx-json@1.7=$(SBOM_DIR)/$$image/$${p/\//_}.cdx.json"; \
			done; \
		done; \
		go run ./internal/tool/releasekit sbom -manifest $(RELEASE_DIR)/release-manifest.json -scans $(SBOM_DIR); \
	fi
	go run ./internal/tool/releasekit notes -version $(VERSION) -from "$$NOTES_FROM" -to "$$NOTES_TO" \
		-manifest $(RELEASE_DIR)/release-manifest.json -out $(RELEASE_DIR)/NOTES.md
	go run ./internal/tool/releasekit checksums -dir $(RELEASE_DIR)
	images=; if [[ -d $(IMAGE_DIR) ]]; then images=$(IMAGE_DIR); fi; \
	go run ./internal/tool/releasekit verify -manifest $(RELEASE_DIR)/release-manifest.json \
		-dist $(DIST) -notices $(NOTICES_DIR) -helm $(HELM) $${images:+-image "$$images"}
	cd $(RELEASE_DIR) && sha256sum -c --quiet SHA256SUMS
	if [[ "$(RELEASE_MODE)" == release ]]; then \
		bash scripts/install-tools.sh cosign; \
		$(COSIGN) sign-blob --yes --bundle $(RELEASE_DIR)/SHA256SUMS.sigstore.json $(RELEASE_DIR)/SHA256SUMS; \
		images=; if [[ -d $(IMAGE_DIR) ]]; then images=$(IMAGE_DIR); fi; \
		go run ./internal/tool/releasekit verify -manifest $(RELEASE_DIR)/release-manifest.json \
			-dist $(DIST) -notices $(NOTICES_DIR) -helm $(HELM) $${images:+-image "$$images"}; \
	fi

# Step 8 of the release; run through release-dry-run or release. A dry run
# packages the PDKs as the checkout holds them, a release only what its
# commit holds. The Go PDK's package is a module proxy: GOPROXY can name
# file://$(PDK_DIR)/go. npm packs what make pdk-typescript just built, and
# runs no script of the package. make pdk-dotnet packages the C# PDK itself.
release-pdk:
	rm -rf $(PDK_DIR) $(DIST)/crate $(DIST)/npm
	go run ./internal/tool/depgate -gomod $(GO_PDK) -check $(GO_PDK)
	$(RUST_PDK_METADATA) | go run ./internal/tool/depgate -cargo - -check $(RUST_PDK)
	$(TS_PDK_METADATA) | go run ./internal/tool/depgate -cargo - -npm $(TS_PDK) -check $(TS_PDK)
	go run ./internal/tool/depgate -nuget $(CS_PDK) -check $(CS_PDK)
	dirty=--allow-dirty; if [[ "$(RELEASE_MODE)" == release ]]; then dirty=; fi; \
	cd $(RUST_PDK) && cargo package --locked $$dirty --all-features --target $(firstword $(RUST_TARGETS)) --target-dir $(DIST)/crate
	$(MAKE) --no-print-directory pdk-typescript
	mkdir -p $(DIST)/npm
	cd $(TS_PDK) && $(NPM) pack --ignore-scripts --no-update-notifier --pack-destination $(DIST)/npm
	$(MAKE) --no-print-directory pdk-dotnet
	crates=($(DIST)/crate/package/*.crate); npms=($(DIST)/npm/*.tgz); nugets=($(CS_PDK)/bin/package/*.nupkg); \
	go run ./internal/tool/releasekit pdk-package -version $(VERSION) -commit $(COMMIT) -crate "$${crates[0]}" -npm "$${npms[0]}" -nuget "$${nugets[0]}" -out $(PDK_DIR)
	if [[ "$(RELEASE_MODE)" == release ]]; then \
		crates=($(PDK_DIR)/*.crate); npms=($(PDK_DIR)/*.tgz); nugets=($(PDK_DIR)/*.nupkg); \
		go run ./internal/tool/releasekit publish-crate -check -crate "$${crates[0]}"; \
		go run ./internal/tool/releasekit publish-npm -check -package "$${npms[0]}"; \
		go run ./internal/tool/releasekit publish-nuget -check -package "$${nugets[0]}"; \
	fi

clean: ## Remove build output, that of the TypeScript PDK, of the C# PDK and of Ruralz Console included, whose placeholder page it puts back
	rm -rf $(DIST) $(TS_PDK)/dist $(CS_PDK)/bin internal/console/dist/assets
	git checkout --quiet -- internal/console/dist/index.html
