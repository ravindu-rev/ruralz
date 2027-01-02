#!/usr/bin/env bash
# Copyright 2026 Revington
# SPDX-License-Identifier: Apache-2.0
#
# Installs the pinned CI tools into bin/ (`make tools`), or only the tools
# named as arguments. Tools never enter go.mod: release binaries and
# archives are checked against a pinned digest before anything is
# installed, and govulncheck and the protoc plugins are built with
# `go install`, which the Go checksum database verifies
# (docs/engineering/02-repository-layout-and-conventions.md,
# docs/engineering/01-tech-stack-and-libraries.md "CI tooling").
#
#   golangci-lint  make lint: lint and format
#   govulncheck    make supply-chain
#   actionlint     make lint: workflow lint, running the pinned shellcheck
#                  on the workflows' run steps, the same version on every
#                  host
#   buf            make lint and make generate: the buf rules checks and
#                  the protobuf code generation
#   protoc-gen-go, protoc-gen-connect-go
#                  buf's local plugins, built from the module at the go.mod
#                  version of google.golang.org/protobuf and of
#                  connectrpc.com/connect, so generated code and runtime
#                  move together
#   promtool       make integration: the alert rule tests (from the
#                  Prometheus release archive)
#   cosign, syft   the release: keyless signing and CycloneDX SBOMs
#   scorecard      the release: the repository's OpenSSF Scorecard; make
#                  integration: the test that releasekit reads its result
#   tinygo         make integration: builds the Go PDK's conformance guests
#                  (the whole release tree in bin/tinygo-<version>/, run
#                  through the bin/tinygo wrapper, since TinyGo finds its
#                  root from its own path)
#   node, pnpm     make console and make pdk-typescript: Node.js runs the
#                  toolchains of Ruralz Console and of the TypeScript PDK,
#                  which pnpm installs from their pnpm-lock.yaml; of the
#                  release archive only the node binary and the npm it ships
#                  are installed (bin/node-<version>/, run through the
#                  bin/npm wrapper), which packages the PDK and publishes
#                  it; pnpm is its native executable, which needs no Node.js
#   wasi-sdk       make pdk-typescript: the C compiler of the TypeScript
#                  PDK's engine, clang with its libraries and headers
#                  (bin/wasi-sdk/) and without the SDK's own C library,
#                  which the engine does not link. Its version is that of
#                  sdk/typescript/engine/wasi-sdk-version, since another
#                  compiler makes another engine
#   dotnet         make pdk-dotnet: the .NET SDK that sdk/dotnet/global.json
#                  pins (bin/dotnet-<version>/, run through the bin/dotnet
#                  wrapper), which builds the C# PDK and the Plugins of its
#                  tests
#   nuget-packages make pdk-dotnet: every NuGet package that a build of the C#
#                  PDK or of a Plugin restores (bin/nuget-packages/), the
#                  compiler NativeAOT-LLVM among them, so that no build asks a
#                  feed. What the feed of a package does not give comes from
#                  the copy of the compiler, a release of this repository
#                  (docs/engineering/02-repository-layout-and-conventions.md
#                  "C# PDK toolchain"); make dotnet-compiler-copy: the files of
#                  that release
#   dotnet-wasi-sdk
#                  make pdk-dotnet: the WASI SDK that this compiler links a
#                  Plugin with, and its C library (bin/dotnet-wasi-sdk/), at
#                  the version that sdk/dotnet/build/Ruralz.Pdk.targets names
#   helm           make lint and make integration: the lint and the render
#                  tests of the chart in deploy/helm/; the release: the audit
#                  of the packaged chart
#   h2spec, h3spec make integration: the external HTTP/2 cases, and those of
#                  QUIC and HTTP/3, that the protocol suite runs
#   kubernetes     make kubernetes, and make integration where
#                  RURALZ_TEST_KUBERNETES is set: the kube-apiserver, etcd and
#                  kubectl that the Helm chart suite and the golden tests of the
#                  CRDs run against (bin/kubernetes-<version>/ for each version),
#                  from the archives that the Kubernetes project publishes for
#                  tests
#
# Pins cover linux and darwin on amd64 and arm64, but for h2spec, which is
# released for amd64 alone, and h3spec, for linux on amd64 and darwin on
# arm64: elsewhere nothing is installed, and the protocol suite skips their
# cases. Nor is the dotnet-wasi-sdk on darwin, where the compiler that needs it
# does not run. The SHA-256 values come from each release's checksums file; the
# releases of shellcheck, TinyGo, the WASI SDK and h3spec have none, so their
# values are the digests GitHub records for the release assets, read when the
# version was pinned, pnpm's are those of the packages that matched the SHA-512
# integrity the npm registry signs then, those of Kubernetes of the archives that
# matched the SHA-512 of their project's index (envtest-releases.yaml of
# kubernetes-sigs/controller-tools) then, and h2spec's, which nobody publishes,
# those of the archives read when the version was pinned, as are those of the
# NuGet packages. Of the .NET SDK, Microsoft's index of its releases
# (releases.json of dotnet/core) has the SHA-512, which is its pin.
# TOOLS_BIN overrides the install directory (default bin/).
set -euo pipefail

GOLANGCI_LINT_VERSION=2.15.0
GOVULNCHECK_VERSION=v1.8.0
ACTIONLINT_VERSION=1.7.12
SHELLCHECK_VERSION=0.11.0
BUF_VERSION=1.73.0
PROMETHEUS_VERSION=3.15.0
COSIGN_VERSION=3.1.3
SYFT_VERSION=1.52.0
TINYGO_VERSION=0.45.0
NODE_VERSION=26.15.1
PNPM_VERSION=12.18.0
HELM_VERSION=4.3.3
SCORECARD_VERSION=5.7.0
H2SPEC_VERSION=2.6.0
H3SPEC_VERSION=0.1.15
# The oldest version that the chart's kubeVersion takes, and the newest one.
KUBERNETES_VERSIONS="1.30.0 1.38.0"

# pin <tool> <os>-<arch> prints the digest of that tool's release asset, its
# SHA-256 or, where the release states that one alone, its SHA-512.
pin() {
  case "$1 $2" in
    "golangci-lint linux-amd64") echo 9b7fe6a6bf6334b98decf8d86b11415ea7889afdabdd1959fdce23af2a9ebcea ;;
    "golangci-lint linux-arm64") echo b4d8f17068b35ee6060cc2f69a16fb48740d706fbba81661c318649c114a6998 ;;
    "golangci-lint darwin-amd64") echo 767b899a28285e88ded2823d5dcc4bc5ef681173eb2d80f029a7b17ee4ece3b8 ;;
    "golangci-lint darwin-arm64") echo d1e409481a8ca846c4bc97e781eb5cb1bd5c23353a0b3977a1cbda1b1b6447d5 ;;
    "actionlint linux-amd64") echo 8aca8db96f1b94770f1b0d72b6dddcb1ebb8123cb3712530b08cc387b349a3d8 ;;
    "actionlint linux-arm64") echo 325e971b6ba9bfa504672e29be93c24981eeb1c07576d730e9f7c8805afff0c6 ;;
    "actionlint darwin-amd64") echo 5b44c3bc2255115c9b69e30efc0fecdf498fdb63c5d58e17084fd5f16324c644 ;;
    "actionlint darwin-arm64") echo aba9ced2dee8d27fecca3dc7feb1a7f9a52caefa1eb46f3271ea66b6e0e6953f ;;
    "shellcheck linux-amd64") echo b7af85e41cc99489dcc21d66c6d5f3685138f06d34651e6d34b42ec6d54fe6f6 ;;
    "shellcheck linux-arm64") echo 68a8133197a50beb8803f8d42f9908d1af1c5540d4bb05fdfca8c1fa47decefc ;;
    "shellcheck darwin-amd64") echo c2c15e08df0e8fbc374c335b230a7ee958c313fa5714817a59aa59f1aa594f51 ;;
    "shellcheck darwin-arm64") echo 339b930feb1ea764467013cc1f72d09cd6b869ebf1013296ba9055ab2ffbd26f ;;
    "buf linux-amd64") echo 8f2986298ad08f0cc1bf999b9797b7c383adf32d7edf0f73d6f1e1a701baeac1 ;;
    "buf linux-arm64") echo 902b75267db7f4391e99b7fa0756050e5354234cc0437ef50eee9c788950c7a3 ;;
    "buf darwin-amd64") echo ff78d0ebf34180ebfa81d370275851ec630fcb088bf33e213fd723d0fd7444a6 ;;
    "buf darwin-arm64") echo 6e6df0fef4522e4e43dfe7c341873c3f2c29ceb45a9dfa5e0bad5580b8b2022f ;;
    "promtool linux-amd64") echo 2a542df32eac02ee17b9d844fb2aa1de00dafa5476579ba8a3ba862e9d572ea0 ;;
    "promtool linux-arm64") echo f1f90ec08e849d494ca66c611470afc50192f0355f1a61c33f2cbde02d067823 ;;
    "promtool darwin-amd64") echo 2d79e744c2d7e505db936fbc898e05abc74fcb6e437c25befd26e9c9f00aa58b ;;
    "promtool darwin-arm64") echo 920df4d17e78b3b0175af144eb318b0c74d1cf7b1d1251b326966f0e81977260 ;;
    "cosign linux-amd64") echo 4629c757b7618056f8ddd7e2625ae9fdd94c0372a65049520bc7d9df9efc7f71 ;;
    "cosign linux-arm64") echo c5d324e091826b0d7a78eb16fef316450b4eb9aaec045611c08ba06f5e73220a ;;
    "cosign darwin-amd64") echo 2347488e5d5b25336644024dfeca5601b190e91197a71a917bda44744aff106c ;;
    "cosign darwin-arm64") echo 5cf948c2f4dfe59687bdd0b8523709067383e03982cc543475c8a7dc70e92a76 ;;
    "syft linux-amd64") echo caeedb81fb0491615f1ebd1761e4145d41ee86dd2cc7bf80669f9f5ad9d6133d ;;
    "syft linux-arm64") echo c46d5e4c28e12aa4c5becfaa343ef1c7f89045b6b895f2c21d471c62db09c706 ;;
    "syft darwin-amd64") echo 56975f5d7ffa9846a1eaf64330647841b878097bc7e3730cb9325f93add96917 ;;
    "syft darwin-arm64") echo 014d561b6d13059124155f74a6c5a9a99501f5e209313638dd884f39eb418ee6 ;;
    "tinygo linux-amd64") echo a8557e525b8b125b02ca52b6ece5ec3bd9bda8e6d9a04321a3b3a9c5c82bc8a8 ;;
    "tinygo linux-arm64") echo 20884c786bd891a6dc7f195d9fd71ddf2a9554039a039d9d5b986667cfb81576 ;;
    "tinygo darwin-amd64") echo 75b73c69374a6a71b2e21dedd5d244bb3a8c2fd680c3df2fa5c2576319501979 ;;
    "tinygo darwin-arm64") echo 3feb25a3f5c0a9f95351724bd587611ff80fba29a6e26100d777ff8fe5c513a7 ;;
    "node linux-amd64") echo 1866b4e5a0116e006cdffd40c32980429760613406df18fa5e8900efd0a662cd ;;
    "node linux-arm64") echo 445cbe20f8dd106dabd470c81bcb0f7758684dac81dc2b68dffcb8af6de927b5 ;;
    "node darwin-amd64") echo e03baed9ebdf74d98987bff133984d3546458ace517fe6669c6e995ff0c61a32 ;;
    "node darwin-arm64") echo 61736b6519adcc3142aba5a7cffe0763cd750f96b58a27ea4c95f109d9fe6515 ;;
    "pnpm linux-amd64") echo 679df2eedf158f639db6d1f00e713d766d0d7afc6a931bc51497a625d1e1bdf7 ;;
    "pnpm linux-arm64") echo 2e326930b9b670712df1c93849d725c85f6b897cdf9239ee724b587c50ddd5bc ;;
    "pnpm darwin-amd64") echo 0c27f789778383d617abec146293db8ad871de119d1747c6177c06363d9bc8fe ;;
    "pnpm darwin-arm64") echo 755615cb521051e182a8c1eb80478466b72d0652b2baa36515c99089daabc82e ;;
    "wasi-sdk linux-amd64") echo 92848e3c1e3ba924d88489232ab916af7e7ff143ae9dd5f0e437ee0ba4e88d72 ;;
    "wasi-sdk linux-arm64") echo 9f80f1cf1a9fcbcd205a9ac1f0a73b3e979b1f21a91838969429a4fd6401c76d ;;
    "wasi-sdk darwin-amd64") echo 6499bc021cfe4d9130505ea54e3fa2334c994db8839051fb400eefbbe55f3b52 ;;
    "wasi-sdk darwin-arm64") echo 257b6c4cf1fa06006418c59e7c53a5ccf7d7020a8f18698ddef5550c17db3109 ;;
    "dotnet linux-amd64") echo 51c8b999af9e8dd9998c9edc5944e19a90788862068acd38694e098889054ce8c23d4f0c5cccfa16bf187d044562359e5ee69a9f8ad0bbe913ba90311fbce25b ;;
    "dotnet linux-arm64") echo 58ace73ced6b4360754689a686bdfb8a317f4da6cb8bb416dbc7d0ba9f47e43e3c09f5eb1f1a1cfaacbd10df9558da4882bf2a5e195d6ab56a02c1f9f76102ed ;;
    "dotnet darwin-amd64") echo 33401b4a2da8554e3306db6072ea8569d9fcc608509c271e0aa4b39e7cc432da3631f14e7e1e2445d67d72550d18ce44a8bbd2382a756867ad2edab6b1c963c0 ;;
    "dotnet darwin-arm64") echo 69f64eb00dc045398755c440b152225d544301a345a146a16e86a56a0c52b7c94b2c331520e976dbb821f18d31930aafbd25bb85961e3517e0665414ce0cbcff ;;
    "dotnet-wasi-sdk linux-amd64") echo 87d1d1a2879d139cdc624b968efad3d4a97b8078cdff95e63ac88ecafd1a0171 ;;
    "dotnet-wasi-sdk linux-arm64") echo 052ad773397dc9e5aa99fb4cfef694175e6b1e81bb2ad1d3c8e7b3fc81441b7c ;;
    "helm linux-amd64") echo 6cdf79e68da335e67f615c89c9ff090ff4733dbfef5ee8fd5f93ffbdd7460656 ;;
    "helm linux-arm64") echo 4df87b2eb63600185b960efb3eb16524e4cc50a0165555943639fae4ca462637 ;;
    "helm darwin-amd64") echo 5507653dc84c6df03802241446486777b421737ea15cf16f5bc59db8b31244fe ;;
    "helm darwin-arm64") echo f9159afca8952e25e7fd4f9b74b07cb402b11a6c38c5366f930cfd2ef27f5462 ;;
    "scorecard linux-amd64") echo 3b08ec0a8681806c3e744ec9210742a502c7d66f06f25523b70f7128738235d3 ;;
    "scorecard linux-arm64") echo 4e1e472e629689aff5877ddf160e3df0d0bc9a94694342d91b17a5f3f83581e2 ;;
    "scorecard darwin-amd64") echo d996794804b497d8bb267b8e7c6d5d91416437218cfbae97ecf85c7030c103dc ;;
    "scorecard darwin-arm64") echo 5b9d68508787a16edadabc9559743d0ef8388b730dbccaaf3052788947050202 ;;
    "h2spec linux-amd64") echo 157ee0de702e01ad40e752dbf074b366027e550c8e7504f9450da2809e279318 ;;
    "h2spec darwin-amd64") echo 981cb9f90a6f5e36300063022bd4eb7438d3dcf66d63a146a8541359697d1601 ;;
    "h3spec linux-amd64") echo c3c5f497153f4ba81f82023791ba7f9a4bc46d4141211e614196f141c5996830 ;;
    "h3spec darwin-arm64") echo a8ca5692abd82ffe09c9f8595b91b87a1700acd6900617b81d8434558006ac32 ;;
    "kubernetes-1.30.0 linux-amd64") echo 2a9792cb5f1403f524543ce94c3115e3c4a4229f0e86af55fd26c078da448164 ;;
    "kubernetes-1.30.0 linux-arm64") echo 39cc7274a3075a650a20fcd24b9e2067375732bebaf5356088a8efb35155f068 ;;
    "kubernetes-1.30.0 darwin-amd64") echo 85890b864330baec88f53aabfc1d5d94a8ca8c17483f34f4823dec0fae7c6e3a ;;
    "kubernetes-1.30.0 darwin-arm64") echo 849362d26105b64193b4142982c710306d90248272731a81fb83efac27c5a750 ;;
    "kubernetes-1.38.0 linux-amd64") echo 57426dac293d676c3c9f27855f7363f3bb6dbde1ba609faba65219d7154756e8 ;;
    "kubernetes-1.38.0 linux-arm64") echo 649995fdd379b7b5c958b20bf65c7037ccc3fc12477ab453a6472beb4a5610c2 ;;
    "kubernetes-1.38.0 darwin-amd64") echo ab01f0847bcb391fb8ac190ecbafca14d30fdae2d6e6f157c99a1d2d2e9e9cc8 ;;
    "kubernetes-1.38.0 darwin-arm64") echo 2f75fd795bf92a9c1f952dc50e986fe8d5c5bd7c4d6b579f3d722e7fdfde0876 ;;
    *) echo "install-tools: no pinned $1 for $2" >&2; return 1 ;;
  esac
}

# nuget_packages lists the packages that the builds with the .NET SDK restore,
# one in a line: where it comes from, its id in lower case, its version and the
# SHA-256 of its file. The compiler is on the feed of the .NET team's experiments
# and not on nuget.org. A lock file holds its packages for every platform that
# has the compiler, so each is needed on all of them.
nuget_packages() {
  cat <<'PACKAGES'
experimental microsoft.dotnet.ilcompiler.llvm 10.0.0-rc.1.26357.1 6ca70d24df29e16588b8c7c320717825c9e78634ba523c3b7f416119ff335991
experimental runtime.linux-arm64.microsoft.dotnet.ilcompiler.llvm 10.0.0-rc.1.26357.1 317d25f453b41e13b1e24dce4302bf12b1310f0ddd9c8e305c5e4c9456680ccd
experimental runtime.linux-x64.microsoft.dotnet.ilcompiler.llvm 10.0.0-rc.1.26357.1 d5ecbf4efc3cd6756e9cbef17ab83764f9770c0a5f35de4fed787e5507f8ecc8
experimental runtime.wasi-wasm.microsoft.dotnet.ilcompiler.llvm 10.0.0-rc.1.26357.1 af38fad03fa6584df3afe69ed348a8615aaf98ec6881154d8061375f23e3b1d5
experimental runtime.win-x64.microsoft.dotnet.ilcompiler.llvm 10.0.0-rc.1.26357.1 9b0f21f9a711d071b13a55ea2d94a8ac126ab0bdc43d4d994e8f0462d6bffd79
nuget.org microsoft.net.illink.tasks 10.0.12 37aa984da51fdc01cc7d57a8647893392f3539cdd5a1d32ce4982be5309bc08b
PACKAGES
}

root=$(cd "$(dirname "$0")/.." && pwd)
bin=${TOOLS_BIN:-$root/bin}
mkdir -p "$bin"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

# digest <file> <want> prints the digest of file by the hash that the digest
# want is of, which its length tells: SHA-256, or SHA-512.
digest() {
  local bits=$((${#2} * 4))
  if command -v "sha${bits}sum" >/dev/null; then "sha${bits}sum" "$1" | cut -d' ' -f1; else shasum -a "$bits" "$1" | cut -d' ' -f1; fi
}

# The host platform as <os>-<arch>, without needing Go.
platform() {
  local os arch
  case "$(uname -s)" in
    Linux) os=linux ;;
    Darwin) os=darwin ;;
    *) echo "install-tools: unsupported OS $(uname -s)" >&2; return 1 ;;
  esac
  case "$(uname -m)" in
    x86_64 | amd64) arch=amd64 ;;
    aarch64 | arm64) arch=arm64 ;;
    *) echo "install-tools: unsupported architecture $(uname -m)" >&2; return 1 ;;
  esac
  echo "$os-$arch"
}

# download <url> <digest> <file> downloads url to file and succeeds when the
# file has that digest. Otherwise it fails and says what url gave: another file,
# or none. A server that takes longer than 30 s to connect, or that sends next to
# nothing for a minute, gives none.
download() {
  local got
  if ! curl -fsSL --retry 3 --connect-timeout 30 --speed-limit 100 --speed-time 60 -o "$3" "$1"; then
    echo "install-tools: no file from $1" >&2
    return 1
  fi
  got=$(digest "$3" "$2")
  if [[ "$got" != "$2" ]]; then
    echo "install-tools: checksum mismatch for $1: got $got, want $2" >&2
    return 1
  fi
}

# fetch <url> <digest> <file> downloads url, the one source of a file, or ends
# the script.
fetch() {
  download "$@" || exit 1
}

# current <tool> <version> succeeds when bin/<tool> already reports version.
current() {
  [[ -x "$bin/$1" ]] || return 1
  case "$1" in
    golangci-lint) "$bin/$1" version 2>/dev/null | grep -q "version $2 " ;;
    actionlint | syft) "$bin/$1" --version 2>&1 | grep -q "$2" ;;
    shellcheck) "$bin/$1" --version 2>&1 | grep -qx "version: $2" ;;
    buf) "$bin/$1" --version 2>&1 | grep -qx "$2" ;;
    cosign) "$bin/$1" version 2>&1 | grep -q "GitVersion: *v$2\$" ;;
    promtool) "$bin/$1" --version 2>&1 | grep -q "version $2 " ;;
    tinygo) "$bin/$1" version 2>&1 | grep -q "^tinygo version $2 " ;;
    node) "$bin/$1" --version 2>&1 | grep -qx "v$2" && [[ -f "$bin/npm" && -f "$bin/node-$2/go.mod" ]] ;;
    pnpm) "$bin/$1" --version 2>&1 | grep -qx "$2" ;;
    helm) "$bin/$1" version --template '{{.Version}}' 2>/dev/null | grep -qx "v$2" ;;
    scorecard) "$bin/$1" version 2>&1 | grep -q "^GitVersion: *v$2\$" ;;
    wasi-sdk | dotnet-wasi-sdk) [[ -x "$bin/$1/bin/clang" && -f "$bin/$1/go.mod" ]] && head -n 1 "$bin/$1/VERSION" | grep -Eqx "${2//./\\.}(\+.*)?" ;;
    dotnet) "$bin/$1" --list-sdks 2>/dev/null | grep -q "^$2 \[" && [[ -f "$bin/$1-$2/go.mod" ]] ;;
    h2spec) "$bin/$1" --version 2>&1 | grep -q "^Version: $2 " ;;
    h3spec) "$bin/$1" -v 2>&1 | grep -qx "h3spec $2" ;;
    kubernetes-*)
      [[ -x "$bin/$1/etcd" && -x "$bin/$1/kubectl" && -f "$bin/$1/go.mod" ]] &&
        "$bin/$1/kube-apiserver" --version 2>/dev/null | grep -qx "Kubernetes v$2"
      ;;
    *) return 1 ;;
  esac
}

# install_archive <tool> <version> <url> <member> installs member of a
# .tar.gz release archive as bin/<tool>.
install_archive() {
  local tool=$1 version=$2 url=$3 member=$4 plat want tmp
  current "$tool" "$version" && return
  plat=$(platform)
  want=$(pin "$tool" "$plat")
  tmp="$work/$tool"
  mkdir -p "$tmp"
  fetch "$url" "$want" "$tmp/archive.tar.gz"
  tar -xzf "$tmp/archive.tar.gz" -C "$tmp" "$member"
  install -m 0755 "$tmp/$member" "$bin/$tool"
  echo "installed $tool $version"
}

# install_binary <tool> <version> <url> installs a bare release binary.
install_binary() {
  local tool=$1 version=$2 url=$3 plat want tmp
  current "$tool" "$version" && return
  plat=$(platform)
  want=$(pin "$tool" "$plat")
  tmp="$work/$tool"
  mkdir -p "$tmp"
  fetch "$url" "$want" "$tmp/$tool"
  install -m 0755 "$tmp/$tool" "$bin/$tool"
  echo "installed $tool $version"
}

install_golangci_lint() {
  local plat
  plat=$(platform)
  install_archive golangci-lint "$GOLANGCI_LINT_VERSION" \
    "https://github.com/golangci/golangci-lint/releases/download/v$GOLANGCI_LINT_VERSION/golangci-lint-$GOLANGCI_LINT_VERSION-$plat.tar.gz" \
    "golangci-lint-$GOLANGCI_LINT_VERSION-$plat/golangci-lint"
}

install_actionlint() {
  local plat
  plat=$(platform)
  install_archive actionlint "$ACTIONLINT_VERSION" \
    "https://github.com/rhysd/actionlint/releases/download/v$ACTIONLINT_VERSION/actionlint_${ACTIONLINT_VERSION}_${plat/-/_}.tar.gz" \
    actionlint
}

install_shellcheck() {
  local plat arch
  plat=$(platform)
  # The shellcheck release assets name the architectures x86_64 and aarch64.
  arch=${plat#*-}
  case "$arch" in
    amd64) arch=x86_64 ;;
    arm64) arch=aarch64 ;;
  esac
  install_archive shellcheck "$SHELLCHECK_VERSION" \
    "https://github.com/koalaman/shellcheck/releases/download/v$SHELLCHECK_VERSION/shellcheck-v$SHELLCHECK_VERSION.${plat%-*}.$arch.tar.gz" \
    "shellcheck-v$SHELLCHECK_VERSION/shellcheck"
}

install_promtool() {
  local plat
  plat=$(platform)
  install_archive promtool "$PROMETHEUS_VERSION" \
    "https://github.com/prometheus/prometheus/releases/download/v$PROMETHEUS_VERSION/prometheus-$PROMETHEUS_VERSION.${plat}.tar.gz" \
    "prometheus-$PROMETHEUS_VERSION.${plat}/promtool"
}

install_cosign() {
  local plat
  plat=$(platform)
  install_binary cosign "$COSIGN_VERSION" \
    "https://github.com/sigstore/cosign/releases/download/v$COSIGN_VERSION/cosign-$plat"
}

install_syft() {
  local plat
  plat=$(platform)
  install_archive syft "$SYFT_VERSION" \
    "https://github.com/anchore/syft/releases/download/v$SYFT_VERSION/syft_${SYFT_VERSION}_${plat/-/_}.tar.gz" \
    syft
}

install_buf() {
  local plat os arch
  plat=$(platform)
  # The buf release assets name the systems Linux and Darwin and the
  # architectures x86_64, and aarch64 on Linux but arm64 on Darwin.
  case "${plat%-*}" in
    linux) os=Linux ;;
    darwin) os=Darwin ;;
  esac
  case "$plat" in
    *-amd64) arch=x86_64 ;;
    linux-arm64) arch=aarch64 ;;
    darwin-arm64) arch=arm64 ;;
  esac
  install_binary buf "$BUF_VERSION" \
    "https://github.com/bufbuild/buf/releases/download/v$BUF_VERSION/buf-$os-$arch"
}

# install_tinygo installs the TinyGo release tree as bin/tinygo-<version>/
# and bin/tinygo, a wrapper that runs its binary: TinyGo locates its
# standard library and targets from the path of the binary that runs, which
# a symlink would not give on every OS. The tree gets a go.mod of its own,
# so its standard library is no package of this module and ./... of the go
# command and golangci-lint never enters it.
install_tinygo() {
  local plat want tmp root
  root="$bin/tinygo-$TINYGO_VERSION"
  if current tinygo "$TINYGO_VERSION"; then
    [[ -f "$root/go.mod" ]] || printf 'module tinygo\n' >"$root/go.mod"
    return
  fi
  plat=$(platform)
  want=$(pin tinygo "$plat")
  tmp="$work/tinygo"
  mkdir -p "$tmp"
  fetch "https://github.com/tinygo-org/tinygo/releases/download/v$TINYGO_VERSION/tinygo$TINYGO_VERSION.$plat.tar.gz" "$want" "$tmp/archive.tar.gz"
  tar -xzf "$tmp/archive.tar.gz" -C "$tmp" tinygo
  printf 'module tinygo\n' >"$tmp/tinygo/go.mod"
  rm -rf "$bin"/tinygo-*/
  mv "$tmp/tinygo" "$root"
  printf '#!/bin/sh\nexec "$(dirname "$0")/tinygo-%s/bin/tinygo" "$@"\n' "$TINYGO_VERSION" >"$tmp/wrapper"
  install -m 0755 "$tmp/wrapper" "$bin/tinygo"
  echo "installed tinygo $TINYGO_VERSION"
}

# node_platform prints the host platform as Node.js and pnpm name it,
# <os>-x64 or <os>-arm64.
node_platform() {
  local plat
  plat=$(platform)
  echo "${plat/-amd64/-x64}"
}

# install_node installs the node binary, the npm of the same archive as
# bin/node-<version>/npm/, with a go.mod of its own as TinyGo's tree, and
# bin/npm, a wrapper that runs that npm with that node.
install_node() {
  local plat want tmp root release
  current node "$NODE_VERSION" && return
  plat=$(node_platform)
  want=$(pin node "$(platform)")
  tmp="$work/node"
  root="$bin/node-$NODE_VERSION"
  release="node-v$NODE_VERSION-$plat"
  mkdir -p "$tmp"
  fetch "https://nodejs.org/dist/v$NODE_VERSION/$release.tar.gz" "$want" "$tmp/archive.tar.gz"
  tar -xzf "$tmp/archive.tar.gz" -C "$tmp" "$release/bin/node" "$release/lib/node_modules/npm"
  rm -rf "$bin"/node-*/
  mkdir -p "$root"
  mv "$tmp/$release/lib/node_modules/npm" "$root/npm"
  printf 'module node\n' >"$root/go.mod"
  printf '#!/bin/sh\nbin=$(dirname "$0")\nexec "$bin/node" "$bin/node-%s/npm/bin/npm-cli.js" "$@"\n' "$NODE_VERSION" >"$tmp/wrapper"
  install -m 0755 "$tmp/wrapper" "$bin/npm"
  install -m 0755 "$tmp/$release/bin/node" "$bin/node"
  echo "installed node $NODE_VERSION"
}

install_pnpm() {
  local plat
  plat=$(node_platform)
  install_archive pnpm "$PNPM_VERSION" \
    "https://registry.npmjs.org/@pnpm/exe.$plat/-/exe.$plat-$PNPM_VERSION.tgz" \
    package/pnpm
}

# install_wasi_sdk installs the compiler of the WASI SDK as bin/wasi-sdk/:
# its binaries, their libraries and clang's own headers, but not the C
# library, most of the release, since the engine brings the one it links.
# The files take the time of the install, by which make sees them current.
# Like TinyGo's tree it gets a go.mod of its own.
install_wasi_sdk() {
  local version plat want tmp
  version=$(<"$root/sdk/typescript/engine/wasi-sdk-version")
  current wasi-sdk "$version" && return
  plat=$(platform)
  want=$(pin wasi-sdk "$plat")
  tmp="$work/wasi-sdk"
  mkdir -p "$tmp/tree"
  # Its release assets name the architectures x86_64 and arm64, and macos.
  plat=${plat/darwin/macos}
  plat=${plat/amd64/x86_64}
  fetch "https://github.com/WebAssembly/wasi-sdk/releases/download/wasi-sdk-${version%.0}/wasi-sdk-$version-${plat#*-}-${plat%-*}.tar.gz" "$want" "$tmp/archive.tar.gz"
  tar -xzmf "$tmp/archive.tar.gz" -C "$tmp/tree" --strip-components=1 --exclude='*/share/*'
  printf 'module wasi-sdk\n' >"$tmp/tree/go.mod"
  rm -rf "$bin/wasi-sdk"
  mv "$tmp/tree" "$bin/wasi-sdk"
  echo "installed wasi-sdk $version"
}

# install_dotnet installs the .NET SDK as bin/dotnet-<version>/, with a go.mod of
# its own like TinyGo's tree, and bin/dotnet, a wrapper that runs it with the
# runtime beside it. It sends no telemetry, asks no feed for the newest manifests
# of workloads, adds nothing to the PATH of the user and makes no certificate,
# each of which the SDK does by default, and it needs no ICU library, since
# nothing that it builds here depends on a culture.
install_dotnet() {
  local version plat want tmp tree
  version=$(sed -n 's/^ *"version": *"\([^"]*\)".*/\1/p' "$root/sdk/dotnet/global.json")
  current dotnet "$version" && return
  plat=$(platform)
  want=$(pin dotnet "$plat")
  tmp="$work/dotnet"
  tree="$tmp/dotnet-$version"
  mkdir -p "$tree"
  # Its release assets name the systems linux and osx and the architectures x64
  # and arm64.
  plat=${plat/darwin/osx}
  fetch "https://builds.dotnet.microsoft.com/dotnet/Sdk/$version/dotnet-sdk-$version-${plat/amd64/x64}.tar.gz" "$want" "$tmp/archive.tar.gz"
  tar -xzf "$tmp/archive.tar.gz" -C "$tree"
  printf 'module dotnet\n' >"$tree/go.mod"
  rm -rf "$bin"/dotnet-[0-9]*/
  mv "$tree" "$bin/"
  cat >"$tmp/wrapper" <<WRAPPER
#!/bin/sh
root=\$(cd "\$(dirname "\$0")" && pwd)/dotnet-$version
export DOTNET_ROOT="\$root" DOTNET_SYSTEM_GLOBALIZATION_INVARIANT=1 \\
  DOTNET_CLI_TELEMETRY_OPTOUT=1 DOTNET_NOLOGO=1 DOTNET_CLI_WORKLOAD_UPDATE_NOTIFY_DISABLE=true \\
  DOTNET_ADD_GLOBAL_TOOLS_TO_PATH=false DOTNET_GENERATE_ASPNET_CERTIFICATE=false
exec "\$root/dotnet" "\$@"
WRAPPER
  install -m 0755 "$tmp/wrapper" "$bin/dotnet"
  echo "installed dotnet $version"
}

# install_nuget_packages installs every package of nuget_packages, each checked
# against its pin, into bin/nuget-packages/, which NuGet takes as a source, and
# removes every other file there. It asks the feed of a package first and then the
# copy of the compiler, the release of this repository whose tag names the
# compiler's version. At the end it says which file came from the copy, since a
# feed that has lost a package calls for another compiler; GitHub shows that on
# the page of the run.
install_nuget_packages() {
  local source id version want file feed copy url from note="" late="" tmp="$work/nuget-packages" dir="$bin/nuget-packages" listed=" go.mod "
  mkdir -p "$tmp" "$dir"
  [[ "${GITHUB_ACTIONS:-}" != true ]] || note="::warning title=Package from the copy::"
  copy=$(nuget_packages | sed -n 's/^[^ ]* microsoft\.dotnet\.ilcompiler\.llvm \([^ ]*\) .*/\1/p')
  copy="https://github.com/ravindu-rev/ruralz/releases/download/dotnet-compiler-$copy"
  while read -r source id version want; do
    file="$id.$version.nupkg"
    listed+="$file "
    [[ -f "$dir/$file" && "$(digest "$dir/$file" "$want")" == "$want" ]] && continue
    case "$source" in
      nuget.org) feed=https://api.nuget.org/v3-flatcontainer ;;
      experimental) feed=https://pkgs.dev.azure.com/dnceng/public/_packaging/dotnet-experimental/nuget/v3/flat2 ;;
    esac
    from=
    for url in "$feed/$id/$version/$file" "$copy/$file"; do
      if download "$url" "$want" "$tmp/$file"; then
        from=$url
        break
      fi
    done
    if [[ -z "$from" ]]; then
      echo "install-tools: neither the feed nor the copy gives the pinned $file" >&2
      exit 1
    fi
    [[ "$from" == "$feed/"* ]] || late+="${note}install-tools: $file is not from its feed but from $from"$'\n'
    mv "$tmp/$file" "$dir/$file"
    echo "installed $id $version"
  done < <(nuget_packages)
  for file in "$dir"/*; do
    [[ "$listed" == *" ${file##*/} "* ]] || rm -rf "$file"
  done
  printf 'module nuget-packages\n' >"$dir/go.mod"
  printf '%s' "$late" >&2
}

# install_dotnet_wasi_sdk installs the WASI SDK that the compiler of C# Plugins
# links with, as bin/dotnet-wasi-sdk/: the whole release, whose C library a
# Plugin links. Its version is the one that the build files of the C# PDK ask
# for. Like TinyGo's tree it gets a go.mod of its own. The compiler runs on no
# Mac, so nothing is installed there.
install_dotnet_wasi_sdk() {
  local version plat want tmp
  plat=$(platform)
  if [[ "$plat" == darwin-* ]]; then
    echo "install-tools: no dotnet-wasi-sdk for $plat: the compiler of C# Plugins does not run on macOS"
    return
  fi
  version=$(sed -n 's:^ *<RuralzWasiSdkVersion>\(.*\)</RuralzWasiSdkVersion>$:\1:p' "$root/sdk/dotnet/build/Ruralz.Pdk.targets")
  current dotnet-wasi-sdk "$version" && return
  want=$(pin dotnet-wasi-sdk "$plat")
  tmp="$work/dotnet-wasi-sdk"
  mkdir -p "$tmp/tree"
  plat=${plat/amd64/x86_64}
  fetch "https://github.com/WebAssembly/wasi-sdk/releases/download/wasi-sdk-${version%.0}/wasi-sdk-$version-${plat#*-}-${plat%-*}.tar.gz" "$want" "$tmp/archive.tar.gz"
  tar -xzf "$tmp/archive.tar.gz" -C "$tmp/tree" --strip-components=1
  printf 'module dotnet-wasi-sdk\n' >"$tmp/tree/go.mod"
  rm -rf "$bin/dotnet-wasi-sdk"
  mv "$tmp/tree" "$bin/dotnet-wasi-sdk"
  echo "installed dotnet-wasi-sdk $version"
}

install_helm() {
  local plat
  plat=$(platform)
  install_archive helm "$HELM_VERSION" \
    "https://get.helm.sh/helm-v$HELM_VERSION-$plat.tar.gz" \
    "$plat/helm"
}

install_scorecard() {
  local plat
  plat=$(platform)
  install_archive scorecard "$SCORECARD_VERSION" \
    "https://github.com/ossf/scorecard/releases/download/v$SCORECARD_VERSION/scorecard_${SCORECARD_VERSION}_${plat/-/_}.tar.gz" \
    scorecard
}

# unreleased <tool> <platform> says that a tool's release has no asset for the
# host and removes one that another version left.
unreleased() {
  rm -f "$bin/$1"
  echo "install-tools: $1 has no release for $2: the protocol suite skips its cases"
}

install_h2spec() {
  local plat
  plat=$(platform)
  if [[ "$plat" != *-amd64 ]]; then
    unreleased h2spec "$plat"
    return
  fi
  install_archive h2spec "$H2SPEC_VERSION" \
    "https://github.com/summerwind/h2spec/releases/download/v$H2SPEC_VERSION/h2spec_${plat/-/_}.tar.gz" \
    h2spec
}

install_h3spec() {
  local plat asset
  plat=$(platform)
  # The h3spec release assets name the platforms linux-x86_64 and mac-arm64.
  case "$plat" in
    linux-amd64) asset=linux-x86_64 ;;
    darwin-arm64) asset=mac-arm64 ;;
    *)
      unreleased h3spec "$plat"
      return
      ;;
  esac
  install_binary h3spec "$H3SPEC_VERSION" \
    "https://github.com/kazu-yamamoto/h3spec/releases/download/v$H3SPEC_VERSION/h3spec-$asset"
}

# install_kubernetes installs the programs of every version of
# KUBERNETES_VERSIONS as bin/kubernetes-<version>/, each with a go.mod of its own
# like TinyGo's tree, and removes those of the versions that are pinned no more.
install_kubernetes() {
  local plat version dir want tmp
  plat=$(platform)
  for dir in "$bin"/kubernetes-*/; do
    [[ -d "$dir" ]] || continue
    version=$(basename "$dir")
    [[ " $KUBERNETES_VERSIONS " == *" ${version#kubernetes-} "* ]] || rm -rf "$dir"
  done
  for version in $KUBERNETES_VERSIONS; do
    current "kubernetes-$version" "$version" && continue
    want=$(pin "kubernetes-$version" "$plat")
    tmp="$work/kubernetes-$version"
    mkdir -p "$tmp"
    fetch "https://github.com/kubernetes-sigs/controller-tools/releases/download/envtest-v$version/envtest-v$version-$plat.tar.gz" "$want" "$tmp/archive.tar.gz"
    tar -xzf "$tmp/archive.tar.gz" -C "$tmp" controller-tools/envtest
    printf 'module kubernetes\n' >"$tmp/controller-tools/envtest/go.mod"
    rm -rf "$bin/kubernetes-$version"
    mv "$tmp/controller-tools/envtest" "$bin/kubernetes-$version"
    echo "installed kubernetes $version"
  done
}

# install_protoc_plugin <tool> <module> <package> builds a protoc plugin from
# the module at its go.mod version, which a dependency update moves, so the
# check compares the installed binary's version with go.mod each time.
# protoc-gen-go prints "protoc-gen-go v1.36.12", protoc-gen-connect-go
# "1.21.1".
install_protoc_plugin() {
  local tool=$1 module=$2 pkg=$3 want got
  want=$(cd "$root" && go list -m -f '{{.Version}}' "$module")
  if [[ -x "$bin/$tool" ]]; then
    got=$("$bin/$tool" --version 2>/dev/null || true)
    if [[ "$got" == "$tool $want" || "$got" == "${want#v}" ]]; then
      return
    fi
  fi
  (cd "$root" && GOBIN="$bin" go install "$pkg")
  echo "installed $tool $want"
}

# govulncheck type-checks the standard library, so it is built with the same
# Go release as the module (the go.mod toolchain line, or the local Go).
install_govulncheck() {
  local gover
  gover=$(cd "$root" && go env GOVERSION)
  if [[ -x "$bin/govulncheck" ]] && "$bin/govulncheck" -version 2>/dev/null | grep -q "govulncheck@$GOVULNCHECK_VERSION" &&
    [[ "$(go version "$bin/govulncheck" | awk '{print $2}')" == "$gover" ]]; then
    return
  fi
  (cd "$root" && GOBIN="$bin" GOTOOLCHAIN="$gover" go install "golang.org/x/vuln/cmd/govulncheck@$GOVULNCHECK_VERSION")
  echo "installed govulncheck $GOVULNCHECK_VERSION built with $gover"
}

# With no arguments install the tools of `make tools` (make lint, generate,
# supply-chain, integration, pdk-typescript and console), but not the .NET SDK,
# the packages and the WASI SDK of make pdk-dotnet, some 450 MB to download, nor
# the API servers of make kubernetes, which those targets install; otherwise only
# the named ones.
tools=("$@")
(( ${#tools[@]} )) || tools=(golangci-lint govulncheck actionlint shellcheck buf protoc-gen-go protoc-gen-connect-go promtool tinygo node pnpm wasi-sdk helm h2spec h3spec)
for tool in "${tools[@]}"; do
  case "$tool" in
    golangci-lint) install_golangci_lint ;;
    govulncheck) install_govulncheck ;;
    actionlint) install_actionlint ;;
    shellcheck) install_shellcheck ;;
    buf) install_buf ;;
    protoc-gen-go) install_protoc_plugin protoc-gen-go google.golang.org/protobuf google.golang.org/protobuf/cmd/protoc-gen-go ;;
    protoc-gen-connect-go) install_protoc_plugin protoc-gen-connect-go connectrpc.com/connect connectrpc.com/connect/cmd/protoc-gen-connect-go ;;
    promtool) install_promtool ;;
    cosign) install_cosign ;;
    syft) install_syft ;;
    tinygo) install_tinygo ;;
    node) install_node ;;
    pnpm) install_pnpm ;;
    wasi-sdk) install_wasi_sdk ;;
    dotnet) install_dotnet ;;
    nuget-packages) install_nuget_packages ;;
    dotnet-wasi-sdk) install_dotnet_wasi_sdk ;;
    helm) install_helm ;;
    scorecard) install_scorecard ;;
    h2spec) install_h2spec ;;
    h3spec) install_h3spec ;;
    kubernetes) install_kubernetes ;;
    *) echo "install-tools: unknown tool $tool" >&2; exit 2 ;;
  esac
done
