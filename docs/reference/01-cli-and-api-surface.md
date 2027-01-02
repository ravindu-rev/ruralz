# CLI and API Surface

## Summary

Reference for every operator-facing interface: `ruralz` commands and flags, admin APIs on 9901 (Ruralz Gateway) and 9902 (Ruralz Control), the REST API on 8090, the gRPC service `ruralz.control.v1.ControlStream` on 8091, authentication, output formats and exit codes. It adds verbs and flags and defines the `ruralz test run` case format. Readers: operators, CI authors, contributors, Plugin authors.

## Scope and non-goals

In scope: the Summary's list, plus platforms. The [CLI command registry](../_meta/foundation-pack.md#9-cli-command-registry) of the binding [foundation pack](../_meta/foundation-pack.md) ("pack 9") fixes the nouns `bundle`, `rollout`, `plugin`, `ai`, `dev`, `node`, `control` and `test`; this document adds verbs and flags. [Tech stack and libraries](../engineering/01-tech-stack-and-libraries.md) picks a CLI framework with nested nouns, generated completions and no global state.

Non-goals, with owners:

- Kinds, fields, diagnostics and the diff model: [Configuration model](../architecture/02-configuration-model.md), which wins on conflict ([ADR-0003](../adr/0003-configuration-format.md)).
- Admin path semantics: [Data plane](../architecture/03-data-plane.md#admin-endpoints).
- REST resources, roles, Control Stream messages and `RZ-CP` codes: [Control plane and GitOps](../architecture/04-control-plane-and-gitops.md#api-summary) ([ADR-0007](../adr/0007-control-stream-protocol.md)).
- Plugin packaging: [WASM plugin system](../architecture/05-wasm-plugin-system.md#plugin-commands); credential settings: [Security and identity](../architecture/08-security-and-identity.md#admin-ports).
- Client traffic on 8080 and 8443, declared as Routes.

## CLI command tree

`ruralz` is one static `CGO_ENABLED=0` binary for Linux, macOS and Windows; commands that start or signal a server run only where that server is built ([Platform support](#platform-support)). Commands take the form `ruralz <noun> <verb>`, formats such as `openapi` being arguments, except `ruralz version` and `ruralz completion`. Flags and verbs stay deprecated for 2 minor releases (target) before removal ([Release, versioning and compatibility](../engineering/04-release-versioning-and-compatibility.md)).

*Figure 1: CLI command tree, part 1: configuration, testing and delivery.*

```mermaid
mindmap
  root((ruralz))
    bundle
      validate
      render
      diff
      build
      push
      import openapi
      export openapi postman or dot
      audit
    test
      run
    rollout
      start
      status
      pause
      resume
      rollback
      approve
      reject
    version
    completion
```

*Figure 2: CLI command tree, part 2: Plugin, AI and development.*

```mermaid
mindmap
  root((ruralz))
    plugin
      init
      build
      test
      push
      inspect
    ai
      cost
      models
      calibrate
    dev
      run
      tap
```

*Figure 3: CLI command tree, part 3: Node and control.*

```mermaid
mindmap
  root((ruralz))
    node
      list
      drain
      dump
      token
      revoke
    control
      serve
      join
      backup
      restore
      finalize
      confirm
      allow
```

### Command table

Every command from pack 9 and other documents, plus `ruralz rollout reject`; Figure 4 shows what each calls. `[DIR]` defaults to `.`, and for `ruralz bundle validate`, `render`, `build` and `push` it may be `-`, a one-file Bundle read from standard input ([Bundle verbs in detail](#bundle-verbs-in-detail)); "Bundle flags" are `--env` and `--environments`, and `--control`, `--token-file` and `--ca-file` to read the Environment from Ruralz Control instead of a file; `--output` formats are [below](#output-formats-and-exit-codes).

| Command | Purpose | Arguments and command flags | Planned |
|---|---|---|---|
| `ruralz bundle validate` | Offline validation, source-mapped diagnostics | `[DIR]`, Bundle flags, `--online` (Plugin and policy artifact checks and those of pinned images), `--trust-policy-file PATH` (default `RURALZ_TRUST_POLICY_FILE`), `--registry-auth-file PATH` | |
| `ruralz bundle render` | Render one Environment's one-file Bundle | `[DIR]`, Bundle flags, `--effective` (resolved Filter Chains of every Route, or with `--route NAME` of one), `--api-version VERSION --output-dir DIR` (conversion), `--output-file` | |
| `ruralz bundle diff` | Compare FROM with TO | `FROM TO` (forms below), Bundle flags, `--from-env`, `--to-env`, per-side admin credentials `--from-admin-token-file PATH`, `--to-admin-token-file PATH`, `--from-client-cert PATH`, `--from-client-key PATH`, `--to-client-cert PATH`, `--to-client-key PATH`, `--timeout DURATION` (default 5m (target)); for an OCI Revision, `--trust-policy-file PATH` (default `RURALZ_TRUST_POLICY_FILE`), `--registry-auth-file PATH`; a Revision side also `--control`, `--token-file`, `--ca-file` | |
| `ruralz bundle build` | Build a Revision, print its digest | `[DIR]`, Bundle flags, `--offline` (no online stage), `--output-file` (`ruralz.canonical.v1`), `--trust-policy-file PATH` (default `RURALZ_TRUST_POLICY_FILE`), `--registry-auth-file PATH` | |
| `ruralz bundle push` | Send source to Ruralz Control, or a signed Revision to OCI | `[DIR]`, Bundle flags, `--env` required, `--oci REFERENCE`; for `--oci`, `--offline` (no online stage), `--key PATH` (else Sigstore keyless), `--signing-config PATH`, `--trust-policy-file PATH` (default `RURALZ_TRUST_POLICY_FILE`), `--registry-auth-file PATH` | |
| `ruralz bundle import openapi` | Routes and Upstreams from OpenAPI 3.x | `FILE`, `--output-dir DIR`, `--server URL` | |
| `ruralz bundle export openapi` | OpenAPI 3.x for HTTP Routes | `[DIR]`, Bundle flags, `--output-file` | |
| `ruralz bundle export postman` | Postman collection of those Routes | `[DIR]`, Bundle flags, `--output-file` | |
| `ruralz bundle export dot` | DOT graph of Routes, Policies, Upstreams | `[DIR]`, Bundle flags, `--route NAME`, `--output-file` | |
| `ruralz bundle audit` | Security and best-practice findings | `[DIR]`, Bundle flags | |
| `ruralz test run` | Run request and expected-response cases | `CASES`, `--bundle DIR` or `--target URL`, Bundle flags, `--secret-overrides FILE`, `--memory-state-store`, `--ready-timeout DURATION`, `--ruralzd PATH` | `mqtt` and `message` cases Planned (M4: Event ingress) |
| `ruralz rollout start` | Start a revert Rollout, print its ID | `--cluster NAME`, `--revision sha256:DIGEST` | |
| `ruralz rollout status` | State, batches, ACKs, NACKs, lagging Nodes | `CLUSTER` or `ROLLOUT_ID`, `--wait`, `--timeout DURATION` (default 60m (target)) | |
| `ruralz rollout pause` | Enter `paused` | `ROLLOUT_ID` | |
| `ruralz rollout resume` | Continue its persisted plan | `ROLLOUT_ID` | |
| `ruralz rollout rollback` | Re-deliver the previous Revision | `ROLLOUT_ID` | |
| `ruralz rollout approve` | Approve a queued promotion or held revert | `--env NAME` or `--rollout ROLLOUT_ID`, `--digest sha256:DIGEST` | |
| `ruralz rollout reject` | Discard a queued promotion or held revert | `--env NAME` or `--rollout ROLLOUT_ID`, `--digest sha256:DIGEST`, `--reason TEXT` | |
| `ruralz plugin init` | Scaffold a Plugin with tests (plugin generator) | `NAME`, `--language rust`, `go`, `typescript` or `csharp` | |
| `ruralz plugin build` | Compile to WASM, derive Capabilities, generate shims | `[DIR]` | |
| `ruralz plugin test` | Test on `ruralzd`'s wazero host | `[DIR]` | |
| `ruralz plugin push` | Publish to OCI and sign | `REFERENCE`, `[DIR]`, `--key PATH` (else keyless), `--signing-config PATH`, `--trust-policy-file PATH` | |
| `ruralz plugin inspect` | ABI, Phases, Capabilities, digest, signatures | `REFERENCE`, `--trust-policy-file PATH` | |
| `ruralz ai cost` | Cost attribution from provider-reported usage | `FILE...`, plain or gzip, or standard input (`-`), `--group-by` | |
| `ruralz ai models` | List `AIModel` candidates | `[DIR]` with Bundle flags, or `--revision sha256:DIGEST` | |
| `ruralz ai calibrate` | Measure `tokenEstimate` ratios with each provider's own token counts | `[DIR]`, Bundle flags, `--secret-overrides FILE`, `--prompts FILE` | |
| `ruralz dev run` | Local `ruralzd` with Hot Reload | `[DIR]`, Bundle flags, `--secret-overrides FILE`, `--ephemeral-ports`, `--memory-state-store`, `--ready-timeout DURATION` (default 30s (target)), `--ruralzd PATH` | |
| `ruralz dev tap` | Stream redacted `/tap` metadata | `--route NAME` (client-side filter), `--sample RATE` (in (0, 1], default 1) | |
| `ruralz node list` | Nodes with active and Last-Known-Good digests | `--cluster NAME` | |
| `ruralz node drain` | Drain the local `ruralzd` | `--data-dir PATH` (default `RURALZ_DATA_DIR`, else `/var/lib/ruralz`), `--timeout DURATION` (default 5m (target)) | |
| `ruralz node dump` | Save `/config/dump`, secrets omitted | `--output-file`, `--timeout DURATION` (default 5m (target)) | |
| `ruralz node token` | One-time Enrollment token | `--cluster NAME`, `--output-file` (owner-only permissions) | |
| `ruralz node revoke` | Revoke an enrollment identity | `NODE_ID` | |
| `ruralz control serve` | Launch a `ruralz-control` replica | `--data-dir PATH`; arguments after `--` pass through | |
| `ruralz control join` | Get the peer certificate of a new replica or relay | `--data-dir PATH`, `--peer HOST:8092`, `--advertise HOST:PORT` (required), `--join-token-file PATH` (required) | Regional relay Planned (M4: Multi-region) |
| `ruralz control backup` | Snapshot the Control Store and Node revocation list | `--output-file` (required), `--revocation-list-file PATH` | |
| `ruralz control restore` | Restore into an empty deployment | `FILE`, `--data-dir PATH`, `--backup-key-file PATH` (required), and either `--prepare` or `--advertise HOST:8092` and `--anchor-set PATH` (both required), `--revocation-list PATH`, `--retirement-record PATH` | PostgreSQL Control Store Planned (M4: Multi-region) |
| `ruralz control finalize` | Finalize a Ruralz Control upgrade | None | |
| `ruralz control confirm` | Confirm the restore hold | None | |
| `ruralz control allow` | Change which Clusters a regional relay may serve | `SERVER_ID`, `CLUSTER...` | Planned (M4: Multi-region) |
| `ruralz trust sign` | Sign an anchor set, root link or retirement record offline | `FILE`, `--root-key-file PATH` (required), `--output-file PATH` (required) | |
| `ruralz version` | Version, commit, flavor, levels | None | |
| `ruralz completion` | Shell completion script | `bash`, `zsh`, `fish` or `powershell` | |

### Platform support

Launched or signaled binaries follow [Static builds](../engineering/01-tech-stack-and-libraries.md#static-builds); on a Not planned platform the command exits 2, naming it.

| Commands | Linux | macOS | Windows |
|---|---|---|---|
| All others | As tagged | As tagged | As tagged |
| `ruralz dev run`, `ruralz test run --bundle` | As tagged | Development only, like `ruralzd` | Not planned: no `ruralzd` build; use `--target URL` or WSL |
| `ruralz node drain` | As tagged | Not planned: needs `/proc/locks` | Not planned: no `ruralzd`, no SIGTERM |
| `ruralz control serve`, `ruralz control join`, `ruralz control restore` | As tagged | Development only, like `ruralz-control` | Not planned: no `ruralz-control` build |

### Global flags

Flags mean the same everywhere; tokens come only from files, staying out of shell history.

| Flag | Meaning | Accepted by |
|---|---|---|
| `--output FORMAT` | `text`, `json`, and per command `yaml` or `csv`; per-command defaults [below](#output-formats-and-exit-codes) | Commands that print data |
| `--output-file PATH` | Write data to a file | Document emitters |
| `--env NAME` | Render with that Environment's `spec.overlay` and `spec.variables`, read from `--environments` or else from Ruralz Control; without it and without `--environments`, the process environment supplies `${VAR}` and no overlay applies | Bundle readers |
| `--environments FILE` | Local `Environment` resources; without it, `--env` reads its Environment from the Ruralz Control that `--control` names | Same |
| `--control URL` | REST API base, such as `https://control.shop.example:8090` | REST callers, Bundle readers |
| `--token-file PATH` | REST API token only | Same |
| `--admin URL` | A Node's admin base, such as `https://node-a.shop.example:9901` ([forms](#admin-api-conventions)); default `RURALZ_ADMIN_URL`, else `http://127.0.0.1:9901` | `ruralz dev tap`, `ruralz node dump` |
| `--admin-token-file PATH` | Operator admin token; default `RURALZ_ADMIN_TOKEN_FILE` | `ruralz dev tap`, `ruralz node dump`, the admin sides of `ruralz bundle diff` |
| `--ca-file PATH` | Extra trust anchors for 8090 or 9901, added to the system roots; for a certificate of 8090 that Ruralz Control issued, [a replica's `api/chain.pem`](../operations/01-deployment-topologies.md#control-mode-bootstrap) | Commands that call 8090 or 9901 |
| `--client-cert PATH`, `--client-key PATH` | Client certificate for admin mTLS | Same as `--admin-token-file` |
| `--registry-auth-file PATH` | Registry credentials in the container credential file format of `RURALZ_REGISTRY_AUTH_FILE`, in place of the standard file | Commands that call an OCI registry ([Bundle verbs in detail](#bundle-verbs-in-detail)) |

With `--environments` and no `--env`, `ruralz bundle validate` and `ruralz bundle audit` run once per Environment in the file, in file order, as forge CI expects, exiting with the worst code. Findings of stages A to C, which every Environment shares, print once and name no Environment; findings of stages D to M print once per Environment and name it: in the `environment` member of a JSON entry, and as a last word `[environment=<name>]` on a text line. Other Bundle readers exit 2 there, except `ruralz bundle diff`, whose sides take `--from-env` and `--to-env`, and `ruralz bundle render --api-version`, which checks every Environment ([Bundle verbs in detail](#bundle-verbs-in-detail)). Every command that reads an `--environments` file exits 2 with `no Environment in FILE` when the file declares no `Environment`.

Without `--environments`, a Bundle reader with `--env` reads the Environment once from `GET /api/v1/environments/{name}` and renders with what it holds, also in every later render of `ruralz dev run`; the token needs `viewer`. `--env` with neither `--environments` nor `--control` is a usage error, and so are `--control`, `--token-file` and `--ca-file` on a command line that asks Ruralz Control for nothing, since they would seem to have an effect.

`RURALZ_ADMIN_URL` and `RURALZ_ADMIN_TOKEN_FILE` ([pack section 2](../_meta/foundation-pack.md#2-canonical-names)) stand in for an absent `--admin` and `--admin-token-file`; a flag always wins. `--control` and `--token-file` come only from flags.

### Bundle verbs in detail

`--online` runs the online stage: it fetches each Plugin artifact by digest, verifies its signature under the `plugins` policy of `--trust-policy-file` and checks it as a Node activates it, compiling it and configuring it, by `rz_configure` under Plugin ABI v1, for each `plugin` Policy a chain runs, a `config` that holds an `x-ruralz-secret` value configuring only on the Node (RZ-CFG-028, RZ-CFG-033, RZ-CFG-047 to RZ-CFG-051), and fetches the policy artifact of each `authz.opa` and `authz.cedar` Policy by digest, verifies it under the `plugins` policy of `--trust-policy-file`, a file in the `RURALZ_TRUST_POLICY_FILE` form that defaults to that setting and without which nothing is trusted, and compiles it (RZ-CFG-046, RZ-CFG-053, RZ-CFG-054) ([OPA and Cedar schemas](../architecture/08-security-and-identity.md#opa-and-cedar-schemas)); it fetches and verifies each `image` the Bundle pins the same way and checks its content (RZ-CFG-063, RZ-CFG-001 past the source limit, or the code of the rule it breaks) ([Content pinned by digest](../architecture/02-configuration-model.md#content-pinned-by-digest)); `ruralz bundle build` and `ruralz bundle push --oci` run it unless `--offline` is set. CI SHOULD gate merges on `ruralz bundle build` or `ruralz bundle validate --online` ([Validation and diff semantics](../architecture/02-configuration-model.md#validation-and-diff-semantics)). Bundle readers enforce the default 64 MiB of source and 20,000 resources (target), and the loader's other limits ([Restricted YAML profile](../architecture/02-configuration-model.md#restricted-yaml-profile)), as RZ-CFG-001, and no flag raises them; the encoded Snapshot limit that `ruralz bundle build` checks derives from the same source size limit ([Heartbeat and backpressure](../architecture/04-control-plane-and-gitops.md#heartbeat-and-backpressure)). A directory without `ruralz.yaml` is RZ-CFG-016, while a source that is missing, unreadable or neither a directory nor a regular file exits 2.

For each use of a feature that its release does not serve, `ruralz` gives an RZ-CFG-040 warning among the diagnostics of a source Bundle, in the words with which a Node of that release refuses the Revision ([Diagnostics and source map](../architecture/02-configuration-model.md#diagnostics-and-source-map)). The exit code stays what it is without the warning, since the Nodes may run another release. A dump, a live Node and a Revision get none. `ruralz bundle push` to Ruralz Control prints the findings of Ruralz Control, which gives no such warning. `ruralz dev run` and `ruralz test run --bundle` leave it to the Node that they start, which refuses the Revision.

`-` as the source of `ruralz bundle validate`, `render`, `build` or `push`, or as one side of `ruralz bundle diff`, reads standard input to its end as a one-file Bundle, or for `diff` also as a saved dump, within the same limits; its diagnostics name the file `-`. No file lies beside standard input, so a `file` that such a Bundle pins is RZ-CFG-063. At most one `diff` side reads standard input, `--api-version` refuses it, and `ruralz dev run`, which watches its source, takes only a directory or a file.

`ruralz bundle diff FROM TO` resolves each source to canonical form, then runs it through the pipeline, so both sides compare as validated states. The JSON member names the source in the side's `from` or `to` object:

| Source form | Meaning | JSON member |
|---|---|---|
| Directory, such as `./shop-bundle` | A source Bundle rendered with `--env`, or per side with `--from-env` and `--to-env` | `bundle` |
| File | A rendered Bundle, or saved `ruralz node dump` output | `bundle`, or `dump` |
| Admin URL, such as `https://node-a.shop.example:9901` | A live Node's `/config/dump`, compared by hand | `admin` |
| `rev-<12 hex>` or `sha256:<64 hex>` | A Revision of the Ruralz Control that `--control` names | None |
| `oci://REPOSITORY@sha256:<64 hex>` | A Revision from `ruralz bundle push --oci`, named by the digest push prints and verified by digest and signature | None |

[content pinned by digest](../architecture/02-configuration-model.md#content-pinned-by-digest) compares by its digest. `diff` holds the pinned files of a Bundle and the layers of an OCI Revision against their pins, and reads no pinned content for a dump, a live Node or a Revision of Ruralz Control.

Read commands resolve `rev-<12 hex>` via `GET /api/v1/revisions?digestPrefix=<12 hex>&environment=NAME&limit=2`, which returns at most 2 matches, passing the Environment of `--env`, or of the side's `--from-env` or `--to-env`, when given; zero or two matches exit 2. `ruralz rollout start`, `ruralz rollout approve` and `ruralz rollout reject` require full digests, so a prefix collision never acts on the wrong Revision.

A FROM or TO that starts with `http://` or `https://` is an admin URL and one that starts with `oci://` an OCI Revision; a bare `rev-<12 hex>` or `sha256:<64 hex>` is a Revision; anything else is a path, so `./rev-162af81f5de4` names a directory. A file that holds a `/config/dump` document is a dump, any other file a rendered Bundle. `--from-env` and `--to-env` stand in for `--env` on their side, and `--env` with either is a usage error. Environment flags apply to directory and rendered-file sides, where a rendered file substitutes nothing new but names its Environment, and are a usage error on a dump or admin side; with `--environments`, every directory or rendered-file side needs an Environment, else exit 2. An admin side authenticates with `--from-admin-token-file` or `--to-admin-token-file`, and with `--from-client-cert` and `--from-client-key` or their `--to-` forms, falling back to the shared `--admin-token-file`, `--client-cert` and `--client-key`, so two Nodes with different credentials compare in one run; `--ca-file` and `--timeout` serve both sides.

The content of a Revision side comes from `GET /api/v1/revisions/{digest}/content` and must hash to its digest, else RZ-CFG-027. An Environment flag on it needs no `--environments` and names the Environment that must have recorded the Revision; without one, the side names the Environment that recorded it when that is one.

Without `--oci`, `ruralz bundle push` renders the Bundle for `--env` offline, exiting 1 when it does not validate, and sends Ruralz Control the files that make up the Bundle, every overlay and its pinned files included, with the digest of that render. Ruralz Control renders them with its own `Environment`, runs the online stage, rejects another digest (RZ-CFG-027) and refuses an Environment with `requireApproval` unless process configuration allows it (`RZ-CP-005`); push prints the diagnostics of that render on standard error, exits 1 when the Bundle does not validate there and 2 for any other refusal. It prints `rev-<12 hex>` and the full digest. The files are read once, so what is sent is what was rendered. A one-file Bundle, `-` included, is sent as the `ruralz.yaml` of a directory, a `.json` file as the same documents in YAML; that directory holds no overlay, so an Environment with `spec.overlay` refuses it (RZ-CFG-009).

A push looks for pins in the base and in every overlay, since other Environments build from the same files. These rules decide which [pinned files](../architecture/02-configuration-model.md#content-pinned-by-digest) it sends:

| Case | Rule |
|---|---|
| A file whose bytes hash to a pin that names it | Sent, once however many pins name it |
| A missing or changed file at a pin that the render for `--env` reads | An error, RZ-CFG-063 or RZ-CFG-027, as in `ruralz bundle validate`: the push exits 1 and sends nothing |
| The same at any other pin, such as one in the overlay of another Environment | A warning with that code, on standard error and in `diagnostics`, and the push goes on. The file is not sent, unless it matches another pin that names it, and the warning never says what it hashes to. `ruralz bundle validate` with an Environment that uses the pin reports it in full, and no such Environment builds from what was sent |
| Files of all overlays that pass the source limit together | An error, RZ-CFG-001 at the pin that passes it, even where a render for one Environment does not |
| A pin whose path or digest holds a `${VAR}` | Known only once rendered, so its file is sent for the Environment of that push alone. The source trees of two Environments then differ, and a promotion does not take them for one change |
| A one-file Bundle | Sent beside its pinned files with a generated `.ruralzignore`, so that Ruralz Control reads none of them as configuration. It cannot pin a file at `ruralz.yaml` or `.ruralzignore`, exit 2 |

With `--oci REFERENCE`, a repository and a tag without a digest, `ruralz bundle push` renders the Bundle for `--env` and publishes the Revision, signed with Sigstore, for file-mode Nodes ([ADR-0017](../adr/0017-artifact-signing.md)). In order, it renders the Bundle and, unless `--offline` is set, runs the online stage as `ruralz bundle build` does, exiting 1 when the Bundle does not validate or an artifact does not pass; reads the next sequence from the repository; signs the manifest digest, the Environment and the sequence; verifies the signature under the `revisions` policy of `--trust-policy-file PATH`, a file in the `RURALZ_TRUST_POLICY_FILE` form that defaults to that setting, whatever the policy's `mode` ([Signed Revisions and Plugin artifacts](../architecture/08-security-and-identity.md#signed-revisions-and-plugin-artifacts)); uploads the content, with a layer per pinned file, the manifest by digest and the signature as its referrer; and writes the tag last, so a Node polling the tag never finds a Revision without its signature. It prints `REFERENCE@sha256:<64 hex>`, the manifest digest. No trust policy, a key or signing configuration it cannot use, and a Sigstore service or registry that fails exit 2, and a signature the policy does not verify exits 1; only a registry that fails during the upload leaves anything there, and then under no tag unless the tag itself was written. `--offline`, `--key`, `--signing-config`, `--trust-policy-file` and `--registry-auth-file` without `--oci`, and `--signing-config` beside `--key`, are usage errors.

`--key PATH` names cosign's encrypted key file, its password in `COSIGN_PASSWORD`, or an unencrypted PKCS #8 ECDSA P-256 key. Without `--key`, push signs keyless, with the OIDC token in `SIGSTORE_ID_TOKEN`, which GitLab CI sets from a job's `id_tokens` with the audience `sigstore`, else the token GitHub Actions issues the job for that audience, and with the Fulcio, Rekor v1 and timestamp authority endpoints of `--signing-config PATH`, a Sigstore signing configuration, else the public-good instance's, embedded in the CLI (a configuration with no Rekor v1 log valid now exits 2, since Ruralz logs keyless signatures to Rekor v1) ([Tech stack and libraries](../engineering/01-tech-stack-and-libraries.md#library-catalog)).

The `ruralz.io/sequence` annotation that push signs beside `ruralz.io/environment` comes from the repository: push lists every tag of the repository, at most 10,000 (target), resolves each, verifies each manifest's Sigstore referrers under the same `revisions` policy, and signs one more than the highest sequence a valid signature names for `--env`, 1 when none does. A tag whose manifest carries no valid signature counts for nothing, and a registry that cannot answer exits 2, since a sequence too low would be refused by every Node. A Node refuses an equal sequence on another manifest, so two pushes that raced cannot replay each other.

An OCI side of `ruralz bundle diff` is named by digest alone, since a tag may name another Revision by the time it is read. It is pulled as a Node pulls it and verified under the `revisions` policy of `--trust-policy-file`: a manifest that is no OCI Revision or content that does not hash is RZ-CFG-027 and a Revision without a valid signature RZ-CFG-033, each a diagnostic of its side, exit 2. A policy that trusts nothing exits 2 before any request, and one of `mode` `off` compares the content after a warning that its signature is not checked. `--env`, `--from-env` or `--to-env` on an OCI side needs no `--environments` and names the Environment a valid signature must bind, else RZ-CFG-033; without one, the side names the Environment its valid signatures bind when that is one.

Every command that calls an OCI registry reads its credentials from the standard container credential file by default: `config.json` under `DOCKER_CONFIG`, else under `~/.docker/`, through the credential helpers it names ([source](https://pkg.go.dev/oras.land/oras-go/v2/registry/remote/credentials)). These commands are `ruralz bundle push --oci`, `ruralz plugin push` and `ruralz plugin inspect`, the online stage of `ruralz bundle build` and `ruralz bundle validate --online`, and an OCI side of `ruralz bundle diff`. The global `--registry-auth-file PATH` names a file in the same format, that of `RURALZ_REGISTRY_AUTH_FILE`, in its place. A missing standard file means no credentials, a missing `--registry-auth-file` exits 2, and each credential goes only to the registry host it is keyed by. Calls to registries, to Sigstore and to the CI's token service go through the proxy variables (`HTTPS_PROXY`, `HTTP_PROXY`, `NO_PROXY`) ([Signed Revisions and Plugin artifacts](../architecture/08-security-and-identity.md#signed-revisions-and-plugin-artifacts)).

`ruralz bundle render` writes the [Rendered Bundle](../architecture/02-configuration-model.md#rendered-bundle) of one Environment as YAML; `--output json` writes the same resources as one JSON array, a form for tooling rather than a Bundle file. A secret field that holds anything but a reference fails the render with RZ-CFG-012 and exit 1, and nothing is written. Render checks the files that the Bundle pins and writes none: the rendered Bundle finds each at the same path beside itself ([Content pinned by digest](../architecture/02-configuration-model.md#content-pinned-by-digest)).

`--effective --route NAME` prints that Route's effective Filter Chain instead, from the chain the data plane builds its Phases from: a table with the columns `PHASE`, `LEG`, `POLICY`, `FROM` and `REASON`, each two spaces wider than its widest cell, with one row per Policy and Phase in execution order, the client leg before each upstream leg, then the Gateway Policies that do not run on the Route, with Phase and Leg `none`: those it removed, those of a type that reads a protocol it does not serve, and the one by which the devices of a Route with `match.topic` [sign in when they connect](../architecture/07-multi-protocol.md#mqtt-listeners), which has such a row where the Route itself attaches it too. `LEG` is `client` or the Upstream name, and `FROM` is `Gateway`, `Route` or `Upstream <name>`. `REASON` is `own slot`, `slot <slot>`, `slot <slot>, replaces <Policy>`, `slot <slot>, inherited` or `leg <Upstream> only`, a Gateway Policy's ending in `, not overridable` when it is, and `replaced in slot <slot> by <Policy>` or `excluded by Route` for a removed one, `reads <protocol> requests, which Route does not serve` for one of another protocol, and `signs in the devices of Route when they connect`. `--output json` prints the rows as one array of objects with `phase`, `leg`, `policy`, `type`, `filterClass`, `slot`, `from` and `reason`, `[]` for a Route that runs no Policy. A `NAME` that is no Route of the Bundle exits 2 with the nearest Route name as a hint. Without `--route`, `--effective` prints the chains of every Route, in canonical order by name: the table gains a first column `ROUTE` and each JSON row a first member `route`, a Route that runs no Policy adds no row, and a Bundle without a Route prints the header alone, or `[]`.

Flag combinations: `--route` needs `--effective`; `--api-version` needs `--output-dir` and `--environments`, and excludes `--effective` and `--route`; `--output-dir` needs `--api-version`; `--output-file` receives the YAML or JSON Bundle, the `--effective` output or the `--api-version` report. Any other combination is a usage error, exit 2.

`ruralz bundle render --api-version VERSION --output-dir DIR` converts sources instead, to a newer or an older apiVersion. VERSION is the full name of one the release serves, such as `ruralz/v1beta1`, and the source MAY mix several. Each base and overlay file is rewritten under VERSION into DIR at its own path and in its own format, keeping `overlays/<env>/`, `$patch` entries and `${VAR}` expressions, unmerged and unsubstituted. Comments are lost; conversion is rare. An unserved VERSION is RZ-CFG-007 and exits 2; a source document whose `apiVersion` is not served is RZ-CFG-007 and exits 1, as any invalid Bundle does; neither writes anything. DIR MUST NOT exist or MUST be empty, and MUST lie outside the source Bundle; the files are written into a hidden directory beside DIR and renamed into place, so DIR holds all of them or none. It copies no file that the Bundle pins, and builds both trees with those of the source: the operator copies them into DIR, with the `.ruralzignore` entries they need.

The command then builds both trees for every Environment of the required `--environments`, or only for `--env` when it is given, offline, and compares their Revisions, exiting 1 unless all are equal, which is exactly when every diff is empty; a file without an Environment exits 2. It prints one line per Environment, in file order, the source Revision before the converted one, such as `prod: rev-162af81f5de4 -> rev-162af81f5de4 equal`, ending in `differs` when the Revisions differ or `invalid` when a tree fails to build, with `-` for the Revision it lacks; then the [human diff](../architecture/02-configuration-model.md#diff-semantics) of each Environment whose Revisions differ. Standard error holds the diagnostics, warnings included: those of the environments file once, then those of each tree per Environment, behind `source: ` or `converted: `. `--output json` prints one array of `{"environment", "source": {"revision", "digest"}, "converted": {"revision", "digest"}, "equal", "diff"}`, with full `sha256:<64 hex>` digests, the `ruralz.diff.v1` document as `diff` only when the Revisions differ, and `diagnostics` in place of `revision` and `digest` on a side that failed to build.

### OpenAPI import

`ruralz bundle import openapi FILE` reads an OpenAPI 3.0 or 3.1 document, YAML or JSON by its extension, a name without one reading as YAML, through Ruralz's own OpenAPI model ([Tech stack and libraries](../engineering/01-tech-stack-and-libraries.md#library-catalog)): YAML goes through the [Restricted YAML profile](../architecture/02-configuration-model.md#restricted-yaml-profile), so anchors, aliases, merge keys and custom tags are refused, and a file holds one document. A load, FILE and every file its references name, is bounded as one Bundle load is: 64 MiB of source text, 20,000 files, 64 nesting levels, 1,000,000 nodes per document and 4,000,000 across the files. The `openapi` member must be `3.0.x` or `3.1.x`, so a Swagger 2.0 or OpenAPI 3.2 document is refused; members the model reads must have their types, and members it does not read, extensions among them, are ignored.

Reference Objects resolve wherever the model reads an object, path items, parameters and request bodies, through any chain of `$ref`: a JSON Pointer fragment (RFC 6901) within the file, or a file path relative to the referring file's directory with an optional fragment, percent decoded, each file read once. A reference with a scheme, such as an `http` URL, an absolute or network path, a query, a backslash or a plain-name fragment, as written or decoded, a file that cannot be read, a pointer that names nothing and a chain that returns to a reference it passed are problems, so an import never reaches the network. Schemas keep their own references. A FILE that is missing, unreadable or not a regular file exits 2 naming it; a document with problems prints each as `<file>:<line>:<column>: <message>` on standard error, in file and position order, and exits 2.

The document maps to a Bundle (OQ-cli-and-api-surface-18):

| OpenAPI | Bundle |
|---|---|
| The document | `ruralz.yaml`: Gateway `edge` with one `http` listener, `http`, on port 8080 |
| The server of an operation: the first of its own `servers`, else of its path item's, else of the document's, whose URL, its variables at their defaults, is an absolute `http` or `https` URL; for an operation without one, the URL of `--server` | One Upstream per scheme, host and port: `protocol: http`, the one Endpoint `host:port`, the scheme's port unless the URL names one, and `tls: {}` for `https`; named after the host, then `-<port>` unless it is the scheme's default |
| An operation | One Route: `match.methods` its method; `match.path` the server URL's path, without a trailing `/`, joined with the operation's path, as `exact` without parameters, `template` when each parameter fills a whole segment, its name made `[A-Za-z_][A-Za-z0-9_]*` (another character becomes `_`, a leading digit gets `_` before it, a repeated name `_2`, `_3`), else `regex`, each parameter matching `[^/]+`; `upstreams` its server's Upstream; named after `operationId`, else the method and path |
| Webhooks, security schemes, request and response schemas, other parameters, callbacks | Not imported (OQ-cli-and-api-surface-19) |

Names are RFC 1123 labels: lower-case letters and digits, a hyphen where other characters stand and where a lower-case letter or digit meets an upper-case one or an acronym ends, so `getPetById` becomes `get-pet-by-id`, cut at 63 characters, and a name its kind already holds takes `-2`, `-3`. `--server URL` names the server of every operation whose servers list holds no absolute `http` or `https` URL, as when the document names none or only relative ones such as the default `/`; its path is the base of their Routes. It must be what a document's absolute server is, an `http` or `https` URL with a host and without user information, query or fragment, else it is a usage error, exit 2. Without the flag such an operation is left out, its warning naming the flag, as is one whose path the Router cannot match or whose method and path an earlier Route already matches, and so are webhooks; each prints `warning: <file>:<line>:<column>: <message>` on standard error, as does a servers list that holds other servers than the one imported. Warnings never change the exit code.

The Bundle, in the newest apiVersion the release serves, then runs through every offline stage, as `ruralz bundle validate` runs it; one that does not validate prints its diagnostics and exits 2, writing nothing. With `--output-dir DIR`, which MUST NOT exist or MUST be empty, it is written as `ruralz.yaml`, `upstreams/<name>.yaml` and `routes/<name>.yaml` into a hidden directory beside DIR that is renamed into place, so DIR holds every file or none; without it, standard output receives it as a one-file Bundle in canonical order.

The [SM-8](../vision/01-vision-and-positioning.md#success-metrics) corpus is `test/fixtures/openapi-corpus/`: one directory per public document, holding `data/` with its files, its upstream `LICENSE` (Apache-2.0, MIT, BSD-2-Clause, BSD-3-Clause, ISC or CC0-1.0), the upstream `NOTICE` of a work that has one, and a `SOURCE` that pins its repository commit and the SHA-256 of every file, which `scripts/update-test-suites.sh openapi` fetches again and checks, and `TestCorpusProvenance` checks offline. `TestImportCorpus` in `internal/cli/bundle` imports each document into a new directory and runs `ruralz bundle validate` and `ruralz bundle render` on it; a document counts as imported without manual edits when the import exits 0 with every operation a Route and both commands exit 0, and the test pins each document's outcome and the share.

### Bundle exports

`ruralz bundle export FORMAT [DIR]` renders one Environment offline, so `--environments` without `--env` exits 2, and writes a document to standard output or `--output-file` (OQ-cli-and-api-surface-21). An invalid Bundle prints its diagnostics on standard error and exits 1, and a Bundle's warnings print there too.

`openapi` and `postman` describe the HTTP operations of the Routes, in Route name order: one for each of the Route's `match.methods`, or for each of the eight methods that OpenAPI describes on a Route without them, in the order GET, PUT, POST, DELETE, OPTIONS, HEAD, PATCH, TRACE. A Route has them when its path is `exact` or `template` and its clients speak HTTP, whatever its Upstreams do: with `upstreams` of protocol `http`, with message brokers, to which it [publishes each request](../architecture/07-multi-protocol.md#publishing-from-http), a `redirect`, a `composition`, whose steps may call [`ai` Upstreams](../architecture/06-ai-llm-gateway.md#several-models-in-one-route) too, or a [fixed GraphQL operation](../architecture/07-multi-protocol.md#fixed-operations). One that [makes gRPC calls](#exports-of-grpc-methods) of HTTP requests has them whatever its path is. OpenAPI holds one path per hierarchy, so a template of the hierarchy of a path already exported takes that path and its capture names.

What stays out prints `warning: Route/<name>: <reason>` on standard error and changes no exit code:

| What stays out | Reason, for example |
|---|---|
| A Route with `match.grpc`, whose clients make gRPC calls | `match.grpc has no OpenAPI operation` |
| A Route with `match.graphql`, whose clients send GraphQL operations | `match.graphql has no OpenAPI operation` |
| A Route with `match.topic`, whose messages come from a broker or a device | `match.topic has no OpenAPI operation` |
| A Route with a `websocket` Upstream, whose clients open sessions | `Upstream "feed" speaks websocket, not http` |
| An [MCP Server](../architecture/06-ai-llm-gateway.md#mcp-server), which answers JSON-RPC messages | `ai.mcp Policy "tools" answers MCP messages, which have no OpenAPI operation` |
| A Route whose own `upstreams` are an `ai` Upstream, whose paths and bodies are those of a provider's API, or `graphql` ones without a fixed operation | `Upstream "llm" speaks ai, not http` |
| A Route with a `prefix` or `regex` path, no path, or an `exact` path that holds a brace, but for one that makes gRPC calls | `a prefix path has no OpenAPI path` |
| A method outside the eight; the Route keeps its others | `method PURGE has no OpenAPI operation` |
| A path and method that an earlier Route exported; the Route keeps its others | `GET /v1/orders is already exported by Route "orders"` |

Nothing in a Bundle says that a Route with `http` Upstreams carries JSON-RPC, as the Routes in front of [MCP servers](../architecture/06-ai-llm-gateway.md#mcp-and-a2a-stance) do, so both documents describe such a Route as any other.

`openapi` writes an OpenAPI 3.1.0 document, YAML or with `--output json` JSON: `info.title` the Gateway's name, `info.version` the Revision `rev-<12 hex>`, paths sorted bytewise and operations in method order. Each operation has its `operationId`, the Route name or, for a Route that exports several methods, `<route>-<method>` in lower case, an earlier one taking `-2`; one `in: path`, required string parameter per template capture; and, when the Route's effective chain runs a `validation.json-schema` Policy, a required `application/json` request body with the first such Policy's schema, in the canonical form's member order: the operation schema `tools[].inputSchemaFrom: openapi` names ([AI/LLM gateway](../architecture/06-ai-llm-gateway.md)). A schema that refers to parts of itself, such as its `$defs`, stands once in `components.schemas` under the name of its Policy, and its references lead there. One that names itself or a part of it by `$id`, `$anchor` or `$dynamicAnchor` stands there with its references as they are and with an `$id`, the name of the Policy where it has none. The document names no servers, responses or security, query parameters only for a fixed GraphQL operation and a gRPC method, and header fields only for the former.

What the variables of a fixed GraphQL operation read gives its operation parameters: the type of each capture, an `in: query` parameter for each parameter of the query, an `in: header` one for each header field, both in name order, and without a `validation.json-schema` Policy the request body. `required: true` stands where the operation does not run without the parameter or the body, and a body that is not required is told for PUT, POST and PATCH alone. `Accept`, `Authorization` and `Content-Type` are left out, since OpenAPI ignores a parameter of those names ([source](https://spec.openapis.org/oas/v3.1.0.html#parameter-object)). The document lacks [what the expressions do not say](../architecture/07-multi-protocol.md#fixed-operations), such as a name that one computes, a type that only the schema of the service defines, or what a Plugin changes.

`postman` writes a Postman Collection v2.1.0 of the same operations in the same order, named after the Gateway: each item is named by its operation's `operationId` and requests `{{baseUrl}}<path>`, each capture written `:name` and listed in `url.variable` with an empty value, with `content-type: application/json` and an empty raw JSON body for an operation with a schema, and with each query parameter and header field under an empty value, `disabled` when it is not required; the collection variable `baseUrl` is `<protocol>://localhost:<port>` of the Gateway's first `http` or `https` listener by name, and empty without one.

`dot` writes a Graphviz DOT digraph named after the Gateway, laid out left to right: a box per Route, an ellipse labeled with its type per Policy and a cylinder per Upstream, each kind in name order, then for each Route an edge to each Policy of its effective client chain in execution order and to each Upstream it reaches, each target once, and for each Upstream an edge to each of its `spec.policies`. Without `--route` the graph holds every Route, Policy and Upstream, unattached ones as lone nodes; with `--route NAME` it holds that Route, the Policies of its chain, client leg and upstream legs, its Upstreams and their leg Policies, and a NAME that is no Route of the Bundle exits 2 with the nearest Route name as a hint.

`--route` applies to `dot` only and needs a name, and `--output` applies to `openapi`, `yaml` or `json`, and to `postman` only as `json`; any other combination is a usage error, exit 2.

#### Exports of gRPC methods

REST clients call a Route with HTTP criteria and `grpc` Upstreams by the [HTTP rules](../architecture/07-multi-protocol.md#http-rules) of its descriptors. So `openapi` and `postman` have an operation of the Route for each HTTP method and path that a rule takes and the Route lets through: with the `prefix` `/v1/carts`, for example, `GET /v1/carts/{cartId}` and `POST /v1/carts/{cartId}/items`. Which rule a request has is decided as on a Node, so a method that streams, or that not every Upstream has, gives none. A Route without `match.methods` has a `HEAD` beside each `GET`, and the eight methods of OpenAPI for a rule of every HTTP method.

| Part of an operation | What it is |
|---|---|
| Path | That of the rule in its normalized form, as far as the Route lets it through, with a custom verb behind it: `/v1/orders/{id}:cancel`. A wildcard has the name of the Route's capture in its place, else that of the field it sets. Where it sets a part of a field, it has that of the literal before it: `/v1/shelves/{shelves}` for `{parent=shelves/*}` |
| `operationId` | The Route name for the only operation of a Route, else `<route>-<gRPC method>`, with `-<method>` in lower case behind it when the Route takes several HTTP methods for that one |
| Parameters | The fields of the request message that the path and the query set, with the types of the [tools of gRPC methods](../architecture/06-ai-llm-gateway.md#mcp-server). A message in the query gives a parameter for each of its fields, such as `filter.author`. `description` says which ones exclude one another, since they are of one `oneof` |
| Body | The field that the rule makes the body, or the message without what the path sets, `required: true` where the message has a `required` field in it. A `google.api.HttpBody` has the media type `*/*` and no schema |
| `components.schemas` | The message types and enums of parameters and bodies, under their full names. A descriptor set has `-2` behind all of its names when another set, or the body schema of a Policy, has something else under one of them |

A tool with `inputSchemaFrom: openapi` has the same parameters and body as its arguments ([MCP Server](../architecture/06-ai-llm-gateway.md#mcp-server)), a message in the query as one object.

In the Postman collection a capture with a custom verb behind it is `{{id}}:cancel`, a variable of the collection, since a path variable is a whole segment. A body of any content is a file, which the user of the collection picks.

These stay out, each with the reason in its warning:

| What stays out | Why |
|---|---|
| A Route with an Upstream whose descriptors are an `image` | The run asks no registry |
| A Route whose path a `transform.request` Policy writes | The path that it writes says what method a request calls |
| A rule that takes any number of segments, unless the `exact` path or the `template` of the Route says how many, and one with a wildcard on a Route with a `regex` path | OpenAPI has no such path |
| A rule whose parameters and body have more than 256 KiB (target), and what all Routes to `grpc` Upstreams have together past 16 MiB (target) | A small descriptor set can say very large documents |
| What an earlier Route has exported | One warning for each such Route says how many operations these are |

Neither document tells:

- which of two templated paths goes first for a request that fits both;
- which parameter is needed only beside another one, and the fields of a message type inside itself in a query, which have no end;
- that a field answers to its name in the `.proto` file as well as to its JSON name, and an extension to its name in brackets;
- what a Policy or a Plugin writes into the query or the body, and what a `validation.json-schema` Policy asks of the body, which it judges all the same;
- which header fields a method reads as its [metadata](../architecture/07-multi-protocol.md#metadata-and-status).

### Bundle audit

`ruralz bundle audit [DIR]` validates the Bundle as `ruralz bundle validate` does, once per Environment of `--environments` without `--env` ([Global flags](#global-flags)), and runs its rules on the rendered Bundle of each run without error; an error of stages A to C runs no rule for any Environment. A finding is a diagnostic of the run, whose rule is its RZ code, or a rule finding. Each prints as one line in the diagnostic text form with the rule in the code position, `<file>:<line>:<column> <severity> <rule> <Kind>/<name> <path>: <message>`, a rule finding sitting at its field, or at the nearest authored ancestor of a missing or defaulted one, or at its resource. `--output json` prints one array of objects with `severity`, `rule`, `resource` and `message`, then, when set, `file`, `line`, `column`, `path`, `hint`, `related` and `environment`; `[]` when there is none. The command exits 1 when a finding is an error and 0 otherwise (OQ-cli-and-api-surface-22).

| Rule | Severity | Finding |
|---|---|---|
| `route-without-auth` | warning | A Route whose effective chain runs no Policy of Filter class auth in its client leg, an inherited Gateway Policy counting and an excluded one not. A Route with `match.topic` is never one: a message of an event source has no client, and the device that publishes any other signed in when it connected ([MQTT listeners](../architecture/07-multi-protocol.md#mqtt-listeners)) |
| `cleartext-hop` | warning | A cleartext hop ([Transport security](../architecture/08-security-and-identity.md#transport-security)): an `http` listener or, Planned (M4: Event ingress), an `mqtt` one, an Upstream other than `ai` without `spec.tls` or an `http` `telemetry.otlp.endpoint`; an `AIProvider` `baseUrl` that is not `https` is an error of validation, RZ-CFG-058 |
| `plugin-credential-exposure` | warning | A Plugin granting `credentials.read`, always flagged, or `request.body.read` ([Deny-by-default](../architecture/05-wasm-plugin-system.md#deny-by-default)) |
| `plugin-payload-exposure` | warning | A Plugin granting `response.body.read` or `stream.read` |
| `plugin-can-deny-traffic` | warning | A Plugin granting `response.send` |
| `plugin-state-round-trip` | warning | A Plugin granting `state.read` or `state.write`, unless it is a [proxy-wasm filter](#filters-of-the-proxy-wasm-abi), whose state stays on the Node |
| `plugin-exfiltration-path` | warning | A Plugin granting `log.write` or `metrics.write` beside `credentials.read`, `request.body.read` or `state.write` |
| `plugin-enforcing-open` | error | A `plugin` Policy with `failureMode: open` whose Plugin enforces, granting `response.send` or a body or stream write, which a fault breaker trip bypasses |
| `plugin-pool-small` | error | A Plugin whose `state.*` pool holds N below 4 instances |
| `plugin-parked-bound-low` | warning | A Plugin whose `state.*` pool's guaranteed parked bound, N − ceil(N/4), is below 16 (target) |
| `plugin-warm-reservation` | warning | Warm Plugin reservations, one instance of `limits.memoryBytes` per pool, above half of the Gateway's `limits.maxPluginMemoryBytes` (target) |
| `ai-content-capture` | warning | An `AIModel` with `captureContent: true`, whose prompts and completions reach the telemetry backend ([Content capture](../architecture/10-observability.md#content-capture)); the message says whether `telemetry.otlp.endpoint` is set and uses TLS |
| `ai-residency-mixed-term` | warning | A candidate of an `AIModel` that splits on residency, as below, with a residency term in its `when` that reads more than Consumer tags, Tier and `route`, other than what narrows it with `&&` ([Data residency routing](../architecture/06-ai-llm-gateway.md#data-residency-routing)) |
| `ai-residency-semantic-cache` | warning | A Route that runs an `ai.semantic-cache` Policy and serves an `AIModel` that splits on residency, while an `AIModel` it serves sets no `allowedRegions` |
| `ai-prompt-raw-text` | warning | A `transform.request` in front of an `ai` Upstream that takes text as it is, so that text of a client can add messages to the prompt ([Prompt templates](../architecture/03-data-plane.md#transform-policies)): a `body` whose result is text of a client, as below, or a `replace[]` entry without `path` |

The pool rules follow [Default limits](../architecture/05-wasm-plugin-system.md#default-limits): the `plugin` Policies some Route's effective chain runs share a pool when their Plugin's image digest, canonical `config` and limits are equal; a pool is a `state.*` pool when its Plugin grants `state.read` or `state.write`, and holds N = floor(share / `limits.memoryBytes`), the share being half of the Node cap for a `state.*` pool and a quarter otherwise. Each Policy of a [proxy-wasm filter](#filters-of-the-proxy-wasm-abi) has a pool of its own, and none of them is a `state.*` pool. Key-like values in plaintext Plugin `config` are the run's own RZ-CFG-013 warnings. Unused grants and the compiled-code accounting need the Plugin artifact (OQ-cli-and-api-surface-23). `TestAuditGoldenCorpus` runs the audit on every entry of the [golden corpus](../engineering/03-testing-and-quality-strategy.md#golden-tests), without `--env` and per Environment, and fails on any finding its expected output lacks.

The residency rules look at an `AIModel` that splits on residency: the `when` of a candidate holds a residency term, one that reads `consumer.tags`, `consumer.tier` or `route`, and the candidates may be in more than one Region. They may be when two of its `AIProvider`s set a different `region`, or when one of several sets none. Where every candidate is in one Region, no term chooses a Region, and neither rule reports anything.

The audit tells the terms of a `when` apart on its checked CEL tree, never on its text, so parentheses and spelling change nothing:

- Each operand of an `&&` is a term. So is each operand of the forms that equal an `&&`: a negated `||`, and a ternary with the constant `false` as a branch.
- Each operand of an `||` is a side, taken apart as the whole is. So is each of a negated `&&`, and of a ternary with the constant `true` as a branch.
- Anything else is one term with all that it reads: a comparison, a function call, a macro with its range and its predicate, and any other ternary.

`ai-residency-mixed-term` names what a residency term reads besides those three inputs. A term that reads none of the three only narrows the others, so what it reads is no finding. A side of an `||` without a residency term, beside one that has one, lets in whom that one keeps out, so the rule names what it reads too. A comparison of `consumer` with `null` counts for neither, and the examples leave this guard out:

| `when` of a candidate | Read as | `ai-residency-mixed-term` names |
|---|---|---|
| `"eu" in consumer.tags && ai.estimatedInputTokens < 100000` | A residency term, and a term that narrows it | Nothing |
| `("eu" in consumer.tags) && (ai.stream \|\| region == "eu")` | The same, since parentheses are not in the tree: the `\|\|` has no residency term on any side | Nothing |
| `!("eu" in consumer.tags)` | A residency term | Nothing |
| `!("eu" in consumer.tags \|\| ai.stream)` | Two terms, as in `!("eu" in consumer.tags) && !ai.stream` | Nothing |
| `!("eu" in consumer.tags && ai.stream)` | Two sides, as in `!("eu" in consumer.tags) \|\| !ai.stream` | `ai.stream` |
| `"eu" in consumer.tags \|\| request.headers["x-region"] == "eu"` | Two sides, one without a residency term | `request.headers` |
| `consumer.tier == "gold" \|\| ("eu" in consumer.tags && ai.stream)` | Two sides, each with a residency term | Nothing |
| `ai.stream ? "eu" in consumer.tags : false` | Two terms, as in `ai.stream && "eu" in consumer.tags` | Nothing |
| `ai.stream ? "eu" in consumer.tags : consumer.tier == "gold"` | One term, the ternary | `ai.stream` |
| `consumer.tags.exists(t, t.startsWith("eu-"))` | A residency term, the macro | Nothing |
| `consumer.tags.exists(t, t == request.headers["x-region"])` | One term, the macro with its predicate | `request.headers` |
| `auth.claims.region == "eu" && ai.stream` | No residency term | Nothing |

A `when` that reads claims, headers or `region` alone has no residency term, and a candidate without a `when` takes every request. The audit cannot tell an `AIModel` that picks its Regions this way from one that routes by cost or by distance, so it reports neither. `allowedRegions` holds every provider and Node to its list, whatever a `when` says.

`ai-prompt-raw-text` looks at a `transform.request` Policy that an `ai` Upstream attaches, or that a Route runs, inherited ones included, whose body an `ai` Upstream gets: one in `upstreams`, or the Upstream of a step that may have the method of the client, since any other step sends no body. It reports a `body` whose result is a string or bytes, also in one branch of a ternary, when a value of `request`, `consumer` or `auth` is in that text. Every other result is written as JSON, where text stays text, so a `body` that builds a map and a `set[]` entry are no finding. Neither is text without a value of the client, such as a constant, nor a value that is all the client's, such as `request.body.prompt`. A Policy has one finding for its `body` and one for each `replace[]` entry, and it names the first Route in name order that sends such a request.

### Rollout, promotion and Node verbs

`ruralz rollout start` serves reverts, needing an `operator` with step-up TOTP ([Rollout states](../architecture/04-control-plane-and-gitops.md#rollout-states)), and prints the Rollout ID. `--cluster` and `--revision` are required, the Revision by its full digest. A revert to an older target, or with `security` impact or a Capability grant, gets `RZ-CP-006` until another `approver` approves, and exits 3. The held revert waits as a `pending` Rollout whose ID is printed, the reason on standard error; `--output json` prints the problem document, whose `rollout` names it. It is the Cluster's active Rollout for `RZ-CP-009` until `ruralz rollout approve --rollout ROLLOUT_ID --digest sha256:DIGEST` (`POST /api/v1/rollouts/{id}/approve`) releases it or `ruralz rollout reject` with the same flags (`/reject`) discards it.

`ruralz rollout status` reads a ULID as a Rollout ID, anything else as a Cluster, whose active, else latest, Rollout it means; a Cluster without one exits 2. `--wait` follows that Rollout, also when a newer one starts. It polls after 5 s, doubling to 30 s while nothing changes and going back to 5 s after a change (target), and prints one line on standard error per change and the Rollout on standard output at the end. It asks again after `RZ-CP-004` and `RZ-CP-010`, honoring `Retry-After`, and after a request that got no answer once an earlier one had, so a wrong `--control` fails at once. It stops at `complete` (exit 0), `rolled-back` or `failed` (1), `paused` (3, with the reason; it awaits a person), unless the Rollout is returning to the previous Revision, or `--timeout` (2, with the last state it saw). A held revert that is rejected meanwhile exits 2. `--timeout` needs `--wait`.

`ruralz rollout pause`, `resume` and `rollback` take a Rollout ID and no Cluster, so that none acts on a Rollout that started since the user looked, and print what the Rollout then is.

`ruralz rollout approve --env prod` shows the queued record's source with its authors, its digest and the diff impact in each Cluster on standard error, in every output mode, then approves it for every Cluster of the Environment, sending the displayed digest on a terminal, else `--digest`, so a record a newer commit replaced is never approved. A `--digest` that is not the record's exits 2 without a decision. With `--rollout` it shows and approves a held revert the same way. It prompts for the TOTP code, and an approval that leaves others outstanding exits 0 and prints how many of how many it is. `ruralz rollout reject` follows the same rules, except that on a terminal without `--digest` it asks before it discards what it showed, that it also discards a `queued` promotion, and that `--reason` stays with the record. Both need `viewer` beside the role that decides, to show the record; the server enforces separation of duties (`RZ-CP-007`). A promotion of definition changes carries no Revision, so both exit 2 for it and point to Ruralz Console.

`ruralz node list` reads every page of `GET /api/v1/nodes`, of one Cluster with `--cluster`. `ruralz node token` requires `--cluster` and prints the token alone on standard output, its Cluster and expiry on standard error; with `--output-file` it writes the token there, atomically and readable by its owner only, and prints it nowhere. `ruralz node revoke` takes a `node.id`; revoking a revoked Node changes nothing and exits 0.

`ruralz node drain` sends a local SIGTERM that starts a Drain, like a process manager ([ADR-0015](../adr/0015-zero-downtime-upgrades-so-reuseport.md)). The process holding the `flock` on `${RURALZ_DATA_DIR}/lock` writes `holder.json` beside it atomically on taking it; readers ignore unknown members:

| Member | Contents |
|---|---|
| `format` | `ruralz.holder.v1` |
| `pid` | Process ID in the holder's PID namespace |
| `startTime` | Field 22 of `/proc/<pid>/stat`, clock ticks since boot, so a reused PID never matches |
| `nodeId` | The Node's `node.id` |
| `version` | The holder's build version |
| `pidNamespace` | `readlink /proc/self/ns/pid`, such as `pid:[4026531836]`; omitted without `/proc` |

The CLI checks the record's `format`, opens a pidfd for the recorded PID (Linux 5.4 or newer; on an older kernel it keeps the PID), then checks, in order, its own `pidNamespace`, a live process with that `startTime` and the holder's `FLOCK` `WRITE` line on the `lock` inode in `/proc/locks`. It signals SIGTERM through the pidfd, so a process that took the PID after the checks is never signaled, and polls every 100 ms (target) until the process has exited, a zombie its parent has not reaped included, up to `--timeout`. No holder, a stale record, another PID namespace or a denied signal exits 2. When `--timeout` passes first, the CLI exits 2 naming the PID that still runs and sends no second signal, leaving the Node to its own Drain deadline.

On success `ruralz node drain` prints `drained Node <nodeId> (pid <pid>) in <seconds> s`, seconds with one decimal, to standard error and nothing to standard output. With `--output json`, once it has signaled, it prints one object to standard output, `{"nodeId", "pid", "seconds", "result"}`, where `seconds` counts from the signal with millisecond precision and `result` is `drained`, or `timeout` beside exit 2; a refusal before the signal prints no object.

`ruralz node dump` checks the `/config/dump` document before it writes anything: its content must hash to its digest (RZ-CFG-027) and decode at schema levels the CLI serves (RZ-CFG-024). A failed check, or 503 `RZ-RT-024` from a Node with no active Revision, exits 2 and writes nothing. A dump that passes is written exactly as received, so the file is a `ruralz bundle diff` source; standard output then holds only the document, and with `--output-file` one line on standard error names its `rev-<12 hex>`, its full digest and its Last-Known-Good digest.

During a Zero-Downtime Upgrade the lock moves at Drain start; the CLI still awaits the signaled process. Under Kubernetes, delete the Pod; under systemd, `systemctl stop`. A remote drain is OQ-cli-and-api-surface-4. `ruralz node token` output is a secret, never in a Bundle.

### Trust root verbs

`ruralz trust sign FILE` signs an anchor set, a root link or a retirement record for Ruralz Control's offline trust root, on the host that holds the root's key and never through Ruralz Control ([Revision signing and verification](../architecture/04-control-plane-and-gitops.md#revision-signing-and-verification)). FILE holds the unsigned object in JSON with the members of its signed content; unknown members and duplicates are refused, as is a `pluginTrustPolicy` no Node can use ([Signed Revisions and Plugin artifacts](../architecture/08-security-and-identity.md#signed-revisions-and-plugin-artifacts)).

| Object | Members of FILE | FILE comes from | The Signed form goes to |
|---|---|---|---|
| Anchor set | `onlineKeys`, `serverCaFingerprint` and `storeEpoch`, and optionally `pluginTrustPolicy` and `compromisedSince` | `nextAnchorSet` of `GET /api/v1/trust`, or for a restore `anchorSet` of `ruralz control restore --prepare` | `POST /api/v1/trust/anchor-sets`, or for a restore `--anchor-set` |
| Root link | `rootKey`, the next root's DER SubjectPublicKeyInfo in base64, and optionally `previousKeyId`, which must name the signing key | The holder of the next root's key | `POST /api/v1/trust/root-links` |
| Retirement record | `retiredStoreEpoch` and `serverCaFingerprint`, which name the deployment a restore retires | `retirementRecord` of `ruralz control restore --prepare` | `ruralz control restore --retirement-record` |

A missing `version` takes the signing time, and an anchor set without `storeEpoch` opens a new storeEpoch at its version, as a deployment's first set, restores, Control Store moves, emergency removals and server CA replacements need. `--root-key-file` reads the root's key as `ruralz plugin push --key` reads a key, cosign's encrypted key with its password in `COSIGN_PASSWORD` or an unencrypted PKCS #8 ECDSA P-256 key. The command validates the object as Ruralz Control does, signs its RFC 8785 canonical JSON, and writes the Signed form, `payload`, `keyId` and `signature`, to `--output-file`. Standard output names the object, its version, whether it opens a storeEpoch and the root's key ID. A key it cannot read, or an object it refuses, exits 2.

### Ruralz Control replica verbs

`ruralz control serve` runs `ruralz-control`, the one beside `ruralz`, its symbolic links resolved, else the first on `PATH`, on the Control Store in `--data-dir`, default `RURALZ_DATA_DIR`, else `/var/lib/ruralz`, the directory that holds the Control Store, or what a replica keeps of one in PostgreSQL, which it sets as the replica's `RURALZ_DATA_DIR` ([Process configuration](../architecture/04-control-plane-and-gitops.md#process-configuration)); the replica's other settings are the `RURALZ_*` environment and its `RURALZ_CONFIG` file, and arguments after `--` pass to it, which takes none. The replica runs in a process group of its own: SIGTERM and SIGINT reach it as SIGTERM, a second one skipping its leadership transfer wait, and SIGHUP reloads its process configuration. The exit code is the replica's, so 0 once a signal stopped it as it should and 1 when one killed it, or 2 when no `ruralz-control` is found, naming where it looked.

`ruralz control join` runs on the host of a new replica or [regional relay](../architecture/04-control-plane-and-gitops.md#the-regional-relay), Planned (M4: Multi-region), before `ruralz control serve`, on a `--data-dir` that holds no server ID, peer certificate, Control Store or unfinished restore. It generates a key pair there and dials `--peer`, by default the peer the token names, pinned to the peer CA's SHA-256 fingerprint from the join token, as with Enrollment tokens, never unpinned; a follower names the leader, which it dials once more under the same pin. It redeems the one-time `admin` token from `--join-token-file`, issued by `/api/v1/replicas`, in `Join` with a certificate request for `--advertise`, a replica's own peer address, which the certificate names, then stores the certificate chain, the peer CA and the peer that answered beside the key, which stays local, and last the server ID the leader assigned and the address, printing both. `--advertise` and `--join-token-file` are required; a refused join or an unusable directory exits 2. Where the process configuration that `RURALZ_CONFIG` names keeps the Control Store in PostgreSQL, Planned (M4: Multi-region), no replica joins: the command refuses with `RZ-CP-007`, and the new replica starts with `ruralz control serve` alone ([Control Store in PostgreSQL](../architecture/04-control-plane-and-gitops.md#control-store-in-postgresql)).

The token says what joins. The join of a relay differs in these points:

- **Address.** `--advertise` is the address of 8091 that the relay's Nodes dial, `HOST:8091`. Several relays may have the same one.
- **Peer.** Any replica takes the token, since a follower passes the join on to the leader, which another Region may not reach. So `--peer` may name a load balancer before 8092 of all replicas.
- **Result.** The command writes the role into the data directory, from which `ruralz control serve` then runs a relay, and prints the Clusters that the relay may serve. The relay is on record at once, and never a member.
- **PostgreSQL.** A relay joins under either driver of the Control Store.

`ruralz control allow SERVER_ID CLUSTER...`, Planned (M4: Multi-region), changes which [Clusters a relay](../architecture/04-control-plane-and-gitops.md#the-clusters-of-a-relay) may serve, without another join or a restart. It calls `POST /api/v1/replicas/{serverId}/allow` with `--control` and `--token-file`, the API token of an `admin`, and needs no step-up. The Clusters named take the place of all those that the relay had, so the ones that it keeps are named too: at least 1 and at most 100 (target), none twice, and each that it gains defined. It prints both lists, as in `relay SERVER_ID may serve Clusters lab, prod-eu; before: Cluster prod-eu`, or that the relay has them as before. A refusal exits 2 and changes nothing, as for a server ID that is no relay's.

`ruralz control finalize` calls `POST /api/v1/control-store/finalize` with `--control` and `--token-file`, prompting for a TOTP code on a terminal for the step-up, else exiting 2, and prints the new Control Store version; refused with `RZ-CP-021`, it exits 2 naming the conditions that fail.

The `Join` of a replica only issues the certificate and records a pending member; no voter set changes. When `ruralz control serve` on that directory first connects over 8092, the leader adds it as a non-voter, promoting it to voter once it reaches the leader's commit index, so quorum never counts a stopped replica ([Control plane and GitOps](../architecture/04-control-plane-and-gitops.md#certificates-and-replica-join)). `serve` bootstraps a cluster and creates or loads CAs only on an empty Control Store, never on a directory `join` or `restore` wrote.

`ruralz control backup` takes a backup through `POST /api/v1/backup` with `--control` and `--token-file`, an `admin`'s API token, which needs no step-up and SHOULD be scoped to `backup.create` and `backup.revocation-list`. The leader encrypts it to every PEM public key that `backup.recipientFiles[]` names in Ruralz Control's [process configuration](../architecture/04-control-plane-and-gitops.md#process-configuration), so no `admin` token chooses a key and the command takes no recipient flag, and signs it with its online key ([Backup, restore and `postgres`](../architecture/04-control-plane-and-gitops.md#backup-restore-and-postgres)). The command verifies the answer's header, framing and signature, which takes no private key, before it puts the file at `--output-file`, readable only by its user. Standard output names the backup's ID, index and size, the number of keys it is encrypted to, the key that signed it and the file.

With `--revocation-list-file PATH` the command then also writes the Node revocation list, revoked `node.id`s and certificate serials, after checking that an online key of the backup's anchor set signed it, at the backup's index or later. A refusal by the REST API, an answer that breaks off or stays silent for 5 minutes (target), and one that does not verify all exit 2 and leave `--output-file` as it was. When only the revocation list fails, the command exits 2 too and the backup stays.

`ruralz control finalize` finalizes a Ruralz Control upgrade through `POST /api/v1/control-store/finalize`, prompting for step-up TOTP ([Finalizing an upgrade](../architecture/04-control-plane-and-gitops.md#finalizing-an-upgrade)). A timed soak finalizes without it: process configuration `controlStore.finalizeAfter`, a duration applied on reload, sets the soak, and unset means none.

`ruralz control restore` runs only on the host of a replica without a Control Store, never through REST ([ADR-0006](../adr/0006-control-store-raft-boltdb.md)), in two runs around the offline root's signatures. Both take in `--backup-key-file` the operator private key that matches one of the public keys the backup is encrypted to, unencrypted PKCS #8 in PEM as `openssl genpkey` writes it, and read `controlStore`, `keyEncryptionKeyFile` and `previousKeyEncryptionKeyFile` from the process configuration `RURALZ_CONFIG` names; `--data-dir` defaults as in `serve`. Where `controlStore.driver` is `postgres`, Planned (M4: Multi-region), the Control Store goes into the database of `controlStore.postgres.urlFile`, in one transaction, and `--data-dir` becomes the directory of the replica that serves it. A backup taken under either driver restores under both, which is how a deployment [changes its driver](../operations/04-high-availability-and-disaster-recovery.md#changing-the-control-store-driver):

1. `FILE --prepare --data-dir PATH --backup-key-file PATH` verifies and decrypts the backup, with `postgres` checks that the database answers and holds no Control Store, generates the new online key in the data directory, encrypted under the key-encryption key, and prints one JSON object for the offline root. Its `onlineKey` is the key's ID and public half; `anchorSet` is the unsigned anchor set that lists the key; and `retirementRecord` is the unsigned record that names the old deployment by the `storeEpoch` and 8091 server CA fingerprint the backup holds. [`ruralz trust sign`](#trust-root-verbs) signs the last two, each from a file of its own.
2. `FILE --data-dir PATH --advertise HOST:8092 --anchor-set PATH --backup-key-file PATH` verifies and decrypts the backup again, requires a root-signed anchor set holding the prepared key, and opens a higher `storeEpoch` before any delivery. It resets the membership to one voter, this replica at `--advertise` under a new server ID, and drops old peer certificates, so it leads by itself; others then run `ruralz control join`, or with `postgres` start with `ruralz control serve`. With a verified `--revocation-list PATH`, earlier Node certificates stay valid unless listed; without it, every Node re-enrolls. `--retirement-record PATH` stores the signed retirement record, which the restored deployment sends to every Node with the anchor set: Nodes refuse the deployment it names and present the record in `Hello`, and a replica or relay given a record naming its own deployment stops serving.

The signatures over the backup and its revocation list, by the online key, verify through the backup's anchor set, against the trust root that signed `--anchor-set`. Both runs refuse a backup in a Control Store version above the release of `ruralz`, so the root never signs for a restore that cannot run. A refused restore exits 2 with `RZ-CP-015` and leaves the prepared key alone in the data directory and the database as it was, so the corrected command runs again. When the connection breaks as the database commits, the command looks for up to 30 s (target) at what became of the restore; where it cannot, it says so and names the statement that empties the database for another run. `--prepare` runs once per data directory, as the root may already have signed the key it holds, and until the restore completes `serve` and `join` refuse that directory.

`ruralz control restore` always enters the [restore hold](../operations/04-high-availability-and-disaster-recovery.md#holding-deliveries-during-recovery), and a first `ruralz control serve` on an empty Control Store enters it when process configuration sets `bootstrap.restoreHold: true`. `ruralz control confirm` confirms the hold through `POST /api/v1/control-store/confirm`, prompting for step-up TOTP as `ruralz control finalize` does: an `admin` action, audited, which Confirm in Ruralz Console Settings also takes. It prints the hold it ended and, for each Cluster, how many connected Nodes run which active digest and which one the Cluster adopted; without a hold it says so and exits 0. `GET /api/v1/control-store` shows the hold with each Cluster's adopted digest.

### Local ruralzd launched by the CLI

`ruralz dev run` and `ruralz test run --bundle` launch a local `ruralzd`. File-mode `ruralzd` selects no overlay, so the CLI renders for it:

| Concern | Rule |
|---|---|
| Binary | `--ruralzd PATH` names it and skips the search; otherwise the `ruralzd` beside `ruralz`, else the first on `PATH`, and none exits 2 naming both places. Once it runs, a `holder.json` `version` other than the CLI's own exits 2. For a Bundle with event sources, Planned (M4: Event ingress), that would be too late, since one of another release could have read their topics by then. So `ruralz test run --bundle` runs it with `--help` first, for which a `ruralzd` of every release writes its usage text and starts no Node ([pack section 2](../_meta/foundation-pack.md#2-canonical-names)). When that text does not name `RURALZ_TEST_MESSAGES`, or is not there after 10 s (target), the command exits 2 and launches nothing |
| Rendering | DIR is rendered for `--env`, or from the process environment, into a private temporary directory of mode 0700. `ruralz dev run` polls every 500 ms (target) DIR, its overlays, `.ruralzignore` files and pinned files included, the `--environments` file, the `--secret-overrides` file and every file it names, and re-renders once a change has settled for 250 ms (target), swapping the file by atomic rename; `ruralzd` Hot Reloads it. Pinned files are copied beside the rendered file before the swap; that file is `bundle.yaml`, so a Bundle that pins a file of that name fails the render with RZ-CFG-063. A render that fails prints its diagnostics to standard error: `ruralzd` keeps its active Revision, and before the first valid render `ruralz dev run` keeps watching and launches `ruralzd` only at the first valid one, while `ruralz test run --bundle` exits 1 |
| Ports | `ruralz test run --bundle`, and `ruralz dev run --ephemeral-ports`, rewrite every listener `port` and `admin.port` to loopback ports that are free for TCP and UDP, so parallel CI jobs never collide; a port keeps its replacement across re-renders, and an added listener gets a new one. The child binds the rewritten `admin.port` from boot, since a booting Node takes the admin port of the Bundle it loads ([Admin endpoints](../architecture/03-data-plane.md#admin-endpoints)). The mapping prints at readiness and whenever it changes, one line per rewritten port: `<listener>: <port> -> <port>`, then `admin: <port> -> <port>`. Without the rewrite, the CLI test-binds every port before the launch, that of an `http3: true` listener for UDP too, and exits 2 naming a busy one |
| Secrets | `--secret-overrides FILE` is a YAML or JSON object, read under the [Restricted YAML profile](../architecture/02-configuration-model.md#restricted-yaml-profile), whose keys are `secretRef` `provider:name` pairs and whose values are local file paths, relative to FILE. Each file is copied, mode 0600, into a private `RURALZ_SECRET_ROOT` inside the private directory, and every reference it overrides becomes `provider: file` there ([Secrets](../architecture/08-security-and-identity.md#secrets) rule 5); a reference with `key` keeps it, so its file is a JSON object holding that key, and one without reads the whole file. With overrides, every `file` reference must be overridden: one without an entry fails the render with RZ-CFG-026 at the reference, as a render with an error diagnostic does; an entry that no reference uses warns, and an overrides file that cannot be read or does not have this form exits 2 at start and fails a later render. Without overrides, the CLI's own `RURALZ_SECRET_ROOT` applies. Any other unresolvable reference keeps `/readyz` at 503: exit 2, RZ-CFG-026 |
| State Store | `--memory-state-store`, a flag of both commands, replaces the Gateway's `stateStore` with `driver: memory`, so a Bundle that names a `redis` State Store runs without its URL or server, on a workstation or in a CI job |
| Event sources | Planned (M4: Event ingress): under `ruralz dev run` the child joins the `group` of each [event source](../architecture/07-multi-protocol.md#topic-ingress) as any Node does, and confirms the messages that its Routes are done with. So render the Bundle for an Environment whose broker holds no messages that others wait for. Under `ruralz test run --bundle` no event source connects to its broker, whatever the releases of `ruralz` and `ruralzd` are: the child gets `RURALZ_TEST_MESSAGES=true`, with which they take the messages of [message cases](#message-cases) alone. The command names them on standard error once the child is ready. A `ruralzd` whose release serves no event source refuses the Bundle with RZ-CFG-040. Brokers that Routes publish to are connected under both commands |
| Digest | A rewritten file is a test render, reported as `testDigest` beside the unmodified Revision digest; `testDigest` is reported even when nothing was rewritten, equal to it |
| Environment | The child inherits the CLI's environment, with `RURALZ_CONFIG`, `RURALZ_DATA_DIR`, `RURALZ_ADMIN_TOKEN_FILE` and `RURALZ_BIND_LOOPBACK` set, `RURALZ_SECRET_ROOT` set when overrides exist, `RURALZ_TRUST_POLICY_FILE` set by `ruralz dev run` to its `warn` copy ([Plugin, AI and development verbs](#plugin-ai-and-development-verbs)), `RURALZ_FETCH_ALLOW` set to `127.0.0.0/8,::1` for local mocks when the CLI's environment leaves it unset, and `RURALZ_ADMIN_TLS_DIR` and `RURALZ_ADMIN_METRICS_TOKEN_FILE` removed. `RURALZ_TEST_MESSAGES`, Planned (M4: Event ingress), is removed too, unless `ruralz test run --bundle` sets it for a Bundle with event sources. `RURALZ_LOG_LEVEL`, `RURALZ_SECRET_*`, `RURALZ_STATE_STORE_URL` and `RURALZ_STATE_STORE_MAC_KEY_FILE` pass through, as does `RURALZ_REGION`. To serve an `AIModel` with `allowedRegions`, run the command with one of those Regions in it, as in `RURALZ_REGION=eu-central-1 ruralz dev run`; without it the child answers each request for the model with 403 `RZ-AI-015`, like any Node without a Region ([Data residency routing](../architecture/06-ai-llm-gateway.md#data-residency-routing)) |
| Bind address | `RURALZ_BIND_LOOPBACK=true` ([pack section 2](../_meta/foundation-pack.md#2-canonical-names)): every listener and the admin port bind 127.0.0.1 and ::1 only |
| Node state | A temporary `RURALZ_DATA_DIR`, removed once the child has exited, and a generated operator token in the file that `RURALZ_ADMIN_TOKEN_FILE` names, its path printed for `ruralz dev tap`; admin is plain HTTP on loopback, where the token works |
| Admin address | The child's admin API listens on the `admin.port` of the test render that the child serves: a change of that port moves it once the child activates the change, and a change that the child refuses leaves it where it is. Another process may have such a port before the child takes it or after the child leaves it. The CLI therefore goes by `admin.json`, in which the child says where it listens, in a data directory that no other user can write to ([Durable and shared state](../architecture/03-data-plane.md#durable-and-shared-state)). For each call it reads that file, connects to the first address there, and reads the file again; when the file is missing or no longer the same, it sends nothing, and the next poll asks again. So no other process is taken for the child, and none gets the generated token, which only the calls for `lastRejected` and those with the messages of cases carry. The readiness wait, the polls after a swap and the printed URLs use this address. The stop asks `/readyz` where the child listened last, since the child removes `admin.json` when its Drain starts |
| Readiness | The CLI polls the admin port's `/readyz` every 0.5 s (target) until it answers 200. A poll that finds the child not ready also reads `lastRejected` of `/debug/snapshots` ([Admin endpoints](../architecture/03-data-plane.md#admin-endpoints)): when the child refused the Bundle and does not try it again, the command stops the child at once, prints `ruralzd refused the Bundle: <code> <message>`, the load's first error, on standard error and exits 2. A Bundle that the child tries again, such as one whose secret is missing or whose registry does not answer, keeps its wait. So does one with a Plugin whose instances take long to start, which the child's log names after 1 s (target) ([Start](../architecture/05-wasm-plugin-system.md#start)). When `--ready-timeout`, default 30 s (target), counted from the launch, passes first, the CLI prints the last answer's reasons, with the code and the message of such a load unless a reason has that code, or why there was no answer, and exits 2; a child that exits before it is ready exits 2 at once, and so does one that answers 200 without having written `holder.json` |
| Activation | After each swap the CLI polls `/readyz` every 0.5 s (target) until its `revision` names the new test render. When it names another test render than before, the CLI prints `active rev-<12 hex>`, that render's Revision, then the lines of the readiness block that the change concerns: the `admin` line and each `listener` line whose port in the Bundle or URL is new, the port mapping when it changed, and the `ruralz dev tap` command line when the admin API moved. A poll that does not find the new one also reads `lastRejected` of `/debug/snapshots` ([Admin endpoints](../architecture/03-data-plane.md#admin-endpoints)): a load that the child refused and does not try again prints `rejected, still serving rev-<12 hex>: <code> <message>` at once, the Revision the child still serves and the load's first error. A load that the child tries again, such as one whose secret is missing or whose port is busy, keeps its wait: only when `--ready-timeout` passes first, that line prints, once, with its last error, or without an error when the child has named none. The CLI polls on after that line, so a load that the child activates later prints `active` then. It keeps polling its sources meanwhile, and a swap that a newer one replaces before the child activates it prints neither, as the Node keeps only its newest pending Revision; a load that failed before it had a digest names no swap, so it prints even then. While the child does not serve the newest swap, every change of the sources is swapped in, even one that renders the same file: a change back to the active Bundle prints `active`, and with a corrected secret file the child tries again at once. While the child serves the newest swap, a change that renders the same file is not swapped in, since the child has nothing to load: the CLI copies the secret files again and, when the Bundle has another Revision, as after an edit of a `port` that `--ephemeral-ports` rewrites, prints `active` with these lines at once |
| Logs | The child's standard output and standard error reach the CLI's standard error, a whole line at a time. When that is a terminal and `--output json` is not set, each JSON log line becomes one short line: its time, level and message, then its other members as `key=value` in record order, without the Node, Revision, trace and span IDs, a string value bare unless it is empty or holds a space, a quote, an equals sign or an unprintable character, which print it quoted; a line that is not JSON passes unchanged. Otherwise both streams pass unchanged |
| Stopping | The child runs in its own process group. Ctrl-C sends it SIGTERM, which starts a Drain, and a second Ctrl-C a second SIGTERM, which jumps the Drain to its deadline; SIGKILL follows if the child outlives the 30 s exit bound (target), counted from the first SIGTERM. The CLI forwards a SIGTERM it receives the same way. It removes the private directory once the child has exited, then exits 130, or 143 after SIGTERM, by the first signal; a child that exits on its own ends the command with exit 2, printing its exit status, and an exit 2 after the launch, such as a readiness timeout, stops the child the same way first. `ruralz test run --bundle` without a Ctrl-C ends the child at once, after its last case or on an exit 2, since only its cases use it: the second SIGTERM follows the first as soon as `/readyz`, polled every 50 ms (target), shows the Drain, or after 5 s (target) without that answer, as two SIGTERMs sent together can arrive as one |

### Plugin, AI and development verbs

`ruralz dev run` loads Plugins only by digest from a registry, possibly local, since `Plugin.spec.image` requires a digest (RZ-CFG-021) and one fetch path keeps development like production. Only `ruralz dev run` verifies Plugin and policy artifact signatures under `warn`: it gives the `ruralzd` it launches the trust policy file `trust-policy.json` in its private directory, a copy of the CLI's `RURALZ_TRUST_POLICY_FILE` decoded as a Node decodes it, its `plugins` policy in mode `warn` and its `trustedRoot` and `keys[]` paths made absolute, or, when the setting is unset or empty, a file holding only `plugins: {mode: warn}`; a file that cannot be read or decoded exits 2. `ruralz test run --bundle` passes the setting unchanged.

`ruralz ai cost` adds up the usage records in the access log's `ai` field, as metrics carry no Consumer label. A Node logs every request that used a provider, whatever `accessLog.when` selects ([Usage in the access log](../architecture/10-observability.md#usage-in-the-access-log)). `--group-by` takes `consumer`, `tier`, `route`, `aimodel` or `provider`; without it a row stands for all usage in one currency. Totals are per currency, exact and unconverted, and `approximate` where a price is missing, listing usage without any price apart ([AI verbs in detail](#ai-verbs-in-detail)).

Each line of `FILE...` or of standard input, which `-` as a `FILE` names, is a JSON access log record as a Node writes it to standard output, or a batch of OTLP JSON as the Collector's file exporter writes it, one batch per line ([source](https://github.com/open-telemetry/opentelemetry-collector-contrib/blob/main/exporter/fileexporter/README.md)). Either log may be compressed with gzip, as log rotation leaves it, which its content tells and not its name. Lines and records of other kinds, such as process logs, are skipped, and their number prints on standard error. The command reads a log as a stream, so its memory grows with the rows it prints, never with the log or the length of a line. A Node's requests are in both its output and its OTLP export, so feeding the command both counts them twice. A record that a full queue dropped is missing: `ruralz_telemetry_logs_dropped_total` counts those, and `ruralz_ai_cost_total` includes their cost.

The log file that a kubelet keeps of a Node, by default under `/var/log/pods` ([source](https://kubernetes.io/docs/concepts/cluster-administration/logging/)), is read as well. Each of its lines starts with a time, a stream and a tag, as in `2026-12-26T12:00:00.123456789Z stdout F {"msg":"access"}`, and a long line is split into parts, each but the last with the tag `P` ([source](https://github.com/kubernetes/design-proposals-archive/blob/main/node/kubelet-cri-logging.md)). The command leaves these three out and joins the parts, those of `stdout` and those of `stderr` apart, without holding them. A log may hold such lines among plain ones.

`ruralz ai models` lists the candidates of every `AIModel` of a Bundle, or with `--revision` of a Revision of the Ruralz Control that `--control` and `--token-file` name. It prints one row per candidate: the `AIModel` resources in name order, and the candidates of each in list order, the order in which `strategy: fallback` tries them. A row holds the `dialect` and `region` of the candidate's `AIProvider`, and the prices that provider's `pricing` has for the candidate's model. `--revision` takes the full digest or `rev-<12 hex>`; with it, `--env` names the Environment that must have recorded the Revision, as on a Revision side of `ruralz bundle diff`, and `[DIR]` and `--environments` are usage errors, since a Revision is rendered already. A Bundle without an `AIModel` prints the table's header alone, or `[]`.

`ruralz ai calibrate` renders the Bundle and measures every `AIProvider` and model pair that an `AIModel` names as a candidate. It sends the sample text the CLI carries to the provider's count endpoint, divides the count it gets by its own `o200k_base` count, and prints the `tokenEstimate` to author; it changes no file ([Authoritative usage and estimates](../architecture/06-ai-llm-gateway.md#authoritative-usage-and-estimates)). It calls each provider at its `baseUrl` with the provider's `credentials`, whose references resolve by the Node's rules or from `--secret-overrides FILE` ([AI verbs in detail](#ai-verbs-in-detail)). A pair whose count fails prints its cause on standard error, the others are still measured, and the command exits 2.

A ratio depends on the text it is measured on: prose, code and other languages give different ones. `--prompts FILE` measures the operator's own text in place of the sample, UTF-8 of at most 1 MiB (target); a longer, empty or undecodable file is a usage error. That text goes to every provider the command measures.

`/tap` admits at most 4 subscribers with 1 MiB buffers, costing about 2 µs per sampled event (target) whatever `--route` filters. `ruralz dev tap` subscribes with `?sample=` set to `--sample RATE`, in (0, 1] and 1 by default, another value being a usage error; it exits 2 when refused (503 `RZ-RT-019`, or 401) and warns on standard error on each `{"dropped":N}` line. `--route NAME` keeps the events whose `route` equals NAME.

The text form prints one line per event, `<time> <status> <method> <host><path> route=<route> upstream=<upstream> code=<code> <durationMs>ms`, leaving out members that are empty. The line of a request that called an `AIProvider` goes on with `requestBytes=<n> responseBytes=<n> inputTokens=<n> outputTokens=<n>`, all that is shown of its bodies. When the event carries headers, there follows one line per value indented by two spaces, in name order: `> <name>: <value>` for a request header and `< <name>: <value>` for a response header, redacted as `/tap` gives them. The Node's text prints by the rule of [Output formats and exit codes](#output-formats-and-exit-codes), control and bidirectional formatting characters as U+FFFD, so a line cannot break the form or drive a terminal, and a line that is no event warns on standard error. `--output json` re-emits every line as received, `{"dropped":N}` lines included.

When the Node ends the stream, as at a Drain or shutdown, an admin port move or a missed write deadline, `ruralz dev tap` says so on standard error and subscribes again with backoff from 1 s, doubling to 30 s (target) and starting over once a subscription is accepted, reading the token file again each time, until Ctrl-C. The first subscription must succeed, else exit 2. A Node that cannot be reached, a refused or reset connection or a missed connection or header deadline, only lengthens the backoff, while a later subscription the Node refuses, with 401, 503 `RZ-RT-019` or any other problem document, redirect or unexpected status, exits 2.

### AI verbs in detail

Take an access log `access.log` with these two records, shown without the members that `ruralz ai cost` ignores:

```json
{"msg":"access","route":"chat","consumer":"web-shop","tier":"gold","ai":[{"aimodel":"support-chat","attempts":[{"candidate":"primary","provider":"anthropic-prod","model":"claude-sonnet-4-5","settlement":"reported","input":2000,"output":512,"currency":"USD","pricing_version":"2026-09-01","cost":"0.01368"}]}]}
{"msg":"access","route":"chat","consumer":"mobile","tier":"silver","ai":[{"aimodel":"support-chat","attempts":[{"candidate":"primary","provider":"anthropic-prod","model":"claude-sonnet-4-5","settlement":"interrupted","input":1200,"currency":"USD","pricing_version":"2026-09-01","cost":"0.0036"},{"candidate":"local","provider":"ollama","model":"llama3.2","settlement":"reported","input":1180,"output":140}]}]}
```

`ruralz ai cost --group-by consumer access.log` prints one table per currency and, last, one for the model without a price:

```text
CURRENCY  CONSUMER  REQUESTS  INPUT  CACHE READ  CACHE WRITE  OUTPUT  USAGE MISSING  COST     APPROXIMATE
USD       mobile    1         1200   0           0            0       1              0.0036   no
USD       web-shop  1         2000   0           0            512     0              0.01368  no
USD       TOTAL     2         3200   0           0            512     1              0.01728  no

CURRENCY  CONSUMER  REQUESTS  INPUT  CACHE READ  CACHE WRITE  OUTPUT  USAGE MISSING  COST  APPROXIMATE
-         mobile    1         1180   0           0            140     0              -     -
-         TOTAL     1         1180   0           0            140     0              -     -
```

| Column | JSON and CSV | Content |
|---|---|---|
| `CURRENCY`, `COST` | `currency`, `cost` | The currency and the exact decimal cost; for usage without a price `-`, no member in JSON and an empty cell in CSV |
| `CONSUMER`, `TIER`, `ROUTE`, `AIMODEL` or `PROVIDER` | `consumer`, `tier`, `route`, `aiModel` or `provider` | The name the row stands for, only with `--group-by`. Rows are in name order; usage without such a name, as of a request without a Consumer, comes last and is marked as a missing price is |
| `REQUESTS` | `requests` | The requests with such usage, each counted once in a row and once in `TOTAL`, however many calls it made |
| `INPUT`, `CACHE READ`, `OUTPUT` | `inputTokens`, `cacheReadInputTokens`, `outputTokens` | The tokens as [Cost tracking and attribution](../architecture/06-ai-llm-gateway.md#cost-tracking-and-attribution) counts them, input without cached tokens and output with reasoning |
| `CACHE WRITE` | `cacheWriteInputTokens`, `extendedCacheWriteInputTokens` | The input written to the Prompt Cache; the table adds up both lifetimes |
| `USAGE MISSING` | `usageMissing` | The attempts that lost their final usage, for which the provider may bill more than the row shows |
| `APPROXIMATE` | `approximate` | `yes`, or `true` in JSON and CSV, when the `pricing` lacks a price of its own for some of the usage |
| None | `reasoningTokens`, `webSearches`, `webFetches` | The reasoning in the output, and the calls of server tools |

JSON and CSV hold the rows without `TOTAL`, and an attempt that used nothing, such as a failed one, is in no row. A log without usage gives the header alone, or `[]`. `--output csv` puts a single quote before a name whose first character after white space is `=`, `+`, `-` or `@`, or the full-width form of one, so that a spreadsheet takes no name of the log for a formula; the table and `--output json` show the name without it. It encloses a name in double quotes unless that holds only letters, digits, `-`, `_` and `.`, since some spreadsheets split a line at semicolons too.

What the command leaves out it says on standard error, and still exits 0:

- A damaged line, and a record whose usage records cannot be read, are left out. One warning gives their number, and the place and the reason of the first, never its text.
- Usage whose name a Node cut to keep a record within its limit is in the row without a name, since the start of a name may be that of another thing. A warning counts those access records.
- A log may end in the middle of an access record, as the file of a running Node does now and then. The record counts as a damaged line. The command reads each `FILE` for itself, so a record that a kubelet's log rotation cut over two files is in neither: `zcat -f 0.log.* 0.log | ruralz ai cost` reads them as one log, the oldest first.

A `FILE` that cannot be read, a directory, a tar archive, and one that is binary, UTF-16 text or compressed with zstd exit 2 without a total, since a sum of the other files would look whole. So does a gzip log that breaks off in the middle or is damaged, and one that unpacks to more than 64 MiB and more than 250 times its own size (target), which no access log does; plain text has no such bound. Without a `FILE` standard input is read; `-` names it beside files, and twice is a usage error.

`ruralz ai calibrate --env prod --environments control/environments.yaml ./bundle` prints one `AIProvider` document for each provider it measured:

```yaml
apiVersion: ruralz/v1beta1
kind: AIProvider
metadata:
  name: anthropic-prod
spec:
  tokenEstimate:
    models:
      - model: claude-sonnet-4-5
        ratio: "1.15"
---
apiVersion: ruralz/v1beta1
kind: AIProvider
metadata:
  name: openai-prod
spec:
  tokenEstimate:
    models:
      - model: gpt-4.1-mini
        ratio: "1.01"
```

The lines below `spec` go into the resource of that name, or the whole output into a file of `overlays/prod/`: each document has the `apiVersion` that the Bundle writes the resource in, as an overlay must (RZ-CFG-030). The Bundle names the `baseUrl` that its credentials go to, so the command SHOULD run only on a Bundle whose authors may hold them.

| Concern | Rule |
|---|---|
| Text | Goes to the provider as one user message, whose frame counts too, so a text of some thousand tokens gives a better ratio than a short one. The sample is about 1,450 tokens of prose, code and several languages |
| Ratio | The provider's count divided by the CLI's own, rounded up to two decimals, since an estimate that is too low overshoots a Token Budget |
| Calls | One per pair, never retried, at most 8 providers at a time and the models of each one after another (target). A count ends after 30 s, an `ollama` completion, for which the server may load the model, after 5 min, and an answer holds at most 1 MiB (targets) |
| Addresses | Only the origin of `baseUrl` and, for `credentials.oauth2`, the endpoints its grant type gets the token from, under the egress rule of a Node ([Secrets](../architecture/08-security-and-identity.md#secrets) rule 6), and no redirect is followed. `RURALZ_FETCH_ALLOW` is `127.0.0.0/8,::1` when the CLI's environment leaves it unset |
| Credentials | Only those of the providers it measures are read, under the rules and the process settings of a Node: `RURALZ_SECRET_*` variables, `RURALZ_SECRET_ROOT` and `RURALZ_VAULT_*`. `--secret-overrides FILE` puts local files in their place by the rules of [Local ruralzd launched by the CLI](#local-ruralzd-launched-by-the-cli). A `kubernetes` reference needs an entry there, as the CLI has no Kubernetes client, and so does a `file` reference on Windows, where its path names no file |
| `credentials.sigv4` | Cannot be measured, as the CLI links no AWS signer. An Environment for the measurement whose overlay sets `credentials.sigv4` to null, `credentials.apiKey` to an Amazon Bedrock API key and `baseUrl` to the runtime endpoint can |
| Failure | One line per pair on standard error, such as `ruralz ai calibrate: AIProvider openai-prod, model gpt-4.1-mini: a limit of the account is reached (HTTP status 429)`. The cause never repeats a credential, the text or what the provider wrote |
| Nothing to measure | A Bundle without an `AIModel` says so on standard error, prints no document, or `[]`, and exits 0 |

### Plugin verbs in detail

A Plugin project is a directory holding `plugin.yaml`, format `ruralz.plugin-project.v1`: `name`, the Plugin's name, an RFC 1123 label that also names the module and crate; `language`, `go`, `rust`, `typescript` or `csharp`, the PDK the project builds with; and the Plugin's spec without its image, `abi` (`ruralz.plugin.v1`, or `proxy-wasm` for a [filter of that ABI](#filters-of-the-proxy-wasm-abi)), the `rootId` of such a filter, `phases`, `capabilities`, `configSchema` and `limits`, checked as the configuration pipeline checks a Plugin's, the configSchema vocabulary and compile included. Unknown fields are refused, and every problem prints as `<file>:<line>:<column>: <message>` and exits 2.

`ruralz plugin init NAME --language rust|go` writes `NAME/` from the language's scaffold, refusing a directory that exists and is not empty: `plugin.yaml`, the PDK project pinning exactly the PDK version this CLI ships with (Go: `go.mod` requiring `github.com/ravindu-rev/ruralz/sdk/go` at its tag, `go.sum` with that module's checksums, and `main.go`; Rust: `Cargo.toml` requiring `ruralz-pdk` at `=X.Y.Z`, `rust-toolchain.toml` and `src/lib.rs`, whose first build writes `Cargo.lock`; TypeScript: `package.json` with exact versions of `@ruralz/pdk`, `esbuild` and `typescript`, `tsconfig.json` and `src/plugin.ts`, whose first build writes the lockfile), `.gitignore`, and `tests/plugin.yaml`, a case the scaffold passes unchanged. The scaffold continues every request.

`ruralz plugin build [DIR]` compiles DIR, `.` by default, with the `tinygo` on `PATH` for Go (`-target=wasip1 -buildmode=c-shared`) or the `cargo` on `PATH` for Rust (`--release --target wasm32-unknown-unknown`, the crate named as the Plugin), whose output goes to standard error, into `DIR/build/<name>.wasm`; a toolchain missing from `PATH` exits 2. The CLI writes its output inside DIR alone: it replaces a link that has the place of a file, and exits 2 for one at `DIR/build` that leads out of DIR. It then checks the module as a Node's activation does, its structure, required exports, Phase exports equal to `phases`, imports the host implements and Capabilities within `capabilities`, and prints its digest, the Phases it exports and the Capabilities its imports request. A compile that fails, or a module the check refuses, exits 1 with the check's RZ code.

For TypeScript, the build runs the `node` on `PATH` in DIR, on the packages the project itself installs, in these steps:

1. When `@ruralz/pdk`, `esbuild` or `typescript` is missing, it installs the project's packages and runs no install script: with npm exactly those of `package-lock.json` or `npm-shrinkwrap.json`, with pnpm exactly those of `pnpm-lock.yaml`. Without a lockfile it installs what `package.json` asks for, with the npm on `PATH`, else the pnpm, which writes one. The packages of a project with the lockfile of another package manager are installed with that one beforehand.
2. It checks the types with the project's `tsc` under its `tsconfig.json`, then bundles `src/plugin.ts` with the project's esbuild.
3. It links the bundle into the engine of the project's PDK, with the [import shim](../architecture/05-wasm-plugin-system.md#import-shim), and warns on standard error of each Host Function that the script calls and `plugin.yaml` declares no Capability for.
4. It writes the bundle beside the module as `DIR/build/plugin.js`, the file whose positions the guest log names for an exception of the script.

An install that fails, a type error and an import that does not resolve exit 1. A missing `node`, package manager or `package.json`, a `package.json` that leaves out one of the three packages and a missing package under another manager's lockfile exit 2.

C# is experimental ([C# PDK](../architecture/05-wasm-plugin-system.md#c-pdk)), and `ruralz plugin init` and `ruralz plugin build` say so on standard error. Its project pins everything that a build takes: `<name>.csproj` the exact version of `Ruralz.Pdk`, `packages.lock.json` the content hash of that package and of each that it needs, its compiler among them, `nuget.config` the source of each, and `global.json` the version of the .NET SDK. The scaffold's Plugin is `Plugin.cs`.

For C#, the build runs the `dotnet` on `PATH` in DIR, in these steps:

1. It refuses a platform other than Windows x64, Linux x64 and Linux arm64, a .NET SDK other than 10.0.401 or a later 10.0, and a project without `packages.lock.json`.
2. It restores exactly the packages of `packages.lock.json`, each held to its content hash.
3. It takes the WASI SDK from the directory that `WASI_SDK_PATH` names, and refuses one of another version than the project's PDK builds with.
4. It publishes the project in the configuration `Release`.
5. It puts functions of the module's own in the place of the WASI functions that the .NET runtime imports ([Import shim](../architecture/05-wasm-plugin-system.md#import-shim)).

A platform, tool or lock file that step 1 or 3 refuses exits 2, with what to install from where. A restore or a compile that fails, and a module that imports what a Node does not have, exit 1. The message of a failed restore names [the copy of the compiler](../architecture/05-wasm-plugin-system.md#a-copy-of-the-compiler), which a project takes when the feed has lost it. The `dotnet` of a build sends no telemetry and leaves the machine as it was: it adds no directory to the user's `PATH` and makes no developer certificate.

`ruralz plugin test [DIR]` reads DIR's `tests/` case files, builds, then runs each case on the in-process harness of `internal/pluginhost/harness`, the Plugin host and limits a Node runs, a fresh Plugin per case ([Plugin test case format](#plugin-test-case-format)). It prints as `ruralz test run` does and exits 0 when every case passed, 1 when any failed or the build failed, and 2 when it could not run them. When the Plugin does not activate, or a Phase ends with an RZ code, the case's failures end with the lines the guest logged, among them, for TypeScript, the exception the script did not catch and its position, and, for C#, the type and message of the exception that the Plugin did not catch.

`ruralz plugin push REFERENCE [DIR]` builds DIR and publishes its module to REFERENCE, a repository and a tag without a digest, as a Plugin artifact ([OCI artifact](../architecture/05-wasm-plugin-system.md#oci-artifact)): the module as the one layer, titled `<name>.wasm`, and an `ArtifactConfig` of the ABI, the Phases and Capabilities the module states, the project's `configSchema` and the PDK version its `go.mod` requires, its `Cargo.lock` resolved, for TypeScript its `node_modules` holds or, for C#, its `packages.lock.json` resolved, and the `rootId` of a [filter](#filters-of-the-proxy-wasm-abi), with the manifest annotation `org.opencontainers.image.created`. It signs the manifest digest with `--key PATH`, cosign's encrypted key file with its password in `COSIGN_PASSWORD` or an unencrypted PKCS #8 ECDSA P-256 key, else keyless as `ruralz bundle push --oci` does, and verifies the signature under the `plugins` policy of `--trust-policy-file`, else `RURALZ_TRUST_POLICY_FILE`, before it uploads anything: no trust policy, a key or signing configuration it cannot use, or a failing Sigstore service exits 2, and a signature the policy does not verify exits 1 with nothing uploaded. It then pushes the blobs, the manifest by digest and the signature referrer, writes the tag last, as `ruralz bundle push --oci` does, and prints `REFERENCE@sha256:<64 hex>`.

`ruralz plugin inspect REFERENCE`, by tag or digest, reads the artifact by digest within the Plugin artifact's limits and prints its digest, the ABI, the Phases and Capabilities its module states, the PDK version and `configSchema` of its `ArtifactConfig`, and each signature referrer, keyless with its issuer and subject or by key with the key's ID, and whether it verifies under the `plugins` policy of `--trust-policy-file`, else `RURALZ_TRUST_POLICY_FILE`. A module whose Phases or Capabilities differ from its `ArtifactConfig`'s is named on standard error.

### Filters of the proxy-wasm ABI

A project whose `plugin.yaml` has `abi: proxy-wasm` is a filter of that ABI ([proxy-wasm adapter](../architecture/05-wasm-plugin-system.md#proxy-wasm-adapter)). `ruralz plugin build`, `test`, `push` and `inspect` take it as any Plugin, with the differences below. `ruralz plugin init` writes no such project.

```yaml
format: ruralz.plugin-project.v1
name: team-header
language: rust                 # or go; for a filter that is built already, module: dist/filter.wasm
abi: proxy-wasm
rootId: team_header            # for a module with several filters, the one of this project
phases: [onRequestHeaders, onResponse]
capabilities: [request.headers.write, response.headers.write]
configSchema:
  type: object
  required: [text]
  additionalProperties: false
  properties:
    text: {type: string, x-ruralz-raw: true}
```

- **The module.** With `language`, `rust` or `go`, the project depends on an SDK of the ABI in the place of a PDK, and builds with the toolchain on `PATH` and for the target that the SDK names: in Rust with `cargo build --release --target wasm32-wasip1` ([source](https://github.com/proxy-wasm/proxy-wasm-rust-sdk/blob/main/examples/http_headers/README.md)), the crate named as the Plugin, and in Go with the Go toolchain, as `GOOS=wasip1 GOARCH=wasm go build -buildmode=c-shared` ([source](https://github.com/proxy-wasm/proxy-wasm-go-sdk)). The flags `-trimpath` and `-buildvcs=false` keep the directory and the commit out of a module in Go, so the same sources have the same digest.
- **A module that is built already.** `module` stands in the place of `language` when another toolchain has built the filter: the path of the file inside the project, which no symbolic link leads out of. A file that cannot be read exits 2.
- **The root ID.** `rootId` is that of `Plugin.spec.rootId` and has its rules. It picks the root context of a module that has several ([Start](../architecture/05-wasm-plugin-system.md#start)): `ruralz plugin test` runs every case with it, and `ruralz plugin push` records it in the `ArtifactConfig`. A Node does not read it there, so the `Plugin` that names the artifact in a Bundle sets the same `rootId`. `ruralz plugin push` tells it: in text by the line `ruralz plugin push: a Plugin with this image needs rootId "team_header"` on standard error, since standard output is the image alone, and in JSON by the member `rootId`. Without a `rootId` it says nothing of one.
- **The check** is that of a Node's [activation](../architecture/05-wasm-plugin-system.md#activation): the filter has a callback for each of the `phases`, and the host has every function that it imports. An SDK exports every callback and imports functions that the filter never calls. So the Phases that `ruralz plugin build` and `ruralz plugin inspect` print are those with a callback, and the Capabilities those that the imports could use, and neither has to equal what the project lists.
- **More output.** `ruralz plugin build` prints the line `abi: proxy-wasm <version>` before the Phases, and `ruralz plugin inspect` the facts `abiVersion`, `rootId` and `unserved`. The JSON of both has `abi`, `abiVersion` and `unserved`, the functions that the filter imports and that a Node does not serve, and that of `ruralz plugin inspect` has `rootId`, empty for a filter without one. The PDK version of a filter is empty.
- **A warning** on standard error names these functions when a filter is built, by `ruralz plugin test` and `ruralz plugin push` too: `ruralz plugin: warning: the filter imports functions that a Node does not serve, should it call them: <names>`. It changes no exit code.
- **Test cases** have the [same format](#plugin-test-case-format). `state` and `chunk` have no effect, as the shared data of a filter is its own, empty at the start of each case, and no filter runs in `onChunk`. The Phases of an attempt have a context of their own beside that of the client's request, as on a Node. A timer runs in real time. A request that the filter holds ends after 15 s (target), the default `timeout` of a Route, with `cannotDecide` and `RZ-PLG-011`.
- **The start.** Each test case starts the filter anew, which has the 10 s (target) for it that a Node gives it ([Start](../architecture/05-wasm-plugin-system.md#start)). A case whose filter takes longer fails with that limit.

### Plugin test case format

`ruralz plugin test` reads the YAML files of the project's `tests/` directory, recursively in lexical path order, marked `format: ruralz.plugintest.v1`; a directory with none exits 2. Unknown fields are refused at every level, and every problem prints as `<file>:<line>:<column>: <message>` and exits 2 before any case runs.

```yaml
format: ruralz.plugintest.v1
name: hmac-auth
cases:
  - name: answers 401 to a stale signature
    config:
      key: {secretRef: {provider: file, name: /etc/ruralz/secrets/hmac-key}}
    secrets:
      file:/etc/ruralz/secrets/hmac-key: test-key
    time: 2026-06-01T12:00:00Z
    request:
      method: POST
      path: /orders
      headers: {x-signature-timestamp: "1780305000", x-signature: 00ff}
      body: '{"order":1}'
    phases: [onRequestBody]
    expect:
      result: respond
      response: {status: 401, body: "invalid request signature\n"}
```

| Field | Meaning |
|---|---|
| `format`, `name`, `cases[].name` | Required; `name` is reported in results |
| `cases[].config` | The plugin Policy's `config`, checked against the `configSchema` as at activation; `{}` when absent |
| `cases[].secrets` | The values of the secretRefs the config names, keyed `provider:name` or `provider:name#key` |
| `cases[].time` | The RFC 3339 time `clock_now` and WASI read when the case starts, moving on in real time; the CLI's clock when absent |
| `cases[].request` | `method` (GET), `path` with an optional query (`/`), `host`, `headers`, `body`, `source` (an address and port), `route`, and `consumer`: `name`, `tier`, `tags`, `method`, `claims` |
| `cases[].response`, `cases[].chunk` | The upstream response, `status`, `headers` and `body`; the `onChunk` chunk, `data` and `toClient` |
| `cases[].state` | The State Store: `keys`, guest keys and their integers; `fail`, a failure for each next blocking call, `timeout`, `failed` or `breakerOpen`; `latency`, a duration each blocking call takes, one past the Gateway's default State Store timeout (50 ms) failing with a timeout, as on a Node |
| `cases[].phases` | Required: the Phases to run, in order |
| `cases[].expect` | At least one of `result` (`continue`, `respond`, `endStream`, `cannotDecide`), `code` (the outcome's RZ code), `response` (`status`, `body`), `requestHeaders` and `responseHeaders` (a field's values joined by `, `, or `null` for its absence, names compared without regard to case), `requestBody`, `responseBody`, `chunk`, and `logs` (texts each some guest log line contains) |

Each case activates a fresh Plugin with its config and secrets, under the project's `limits` in real time, a case whose Plugin does not activate failing with the activation's RZ code. Its Phases run in order on one request until one does not continue, as a Filter Chain stops at it, then the request ends; the expectations compare with that last call and the guest log lines of the case.

### Test case format

`ruralz test run` reads YAML files marked `format: ruralz.test.v1`. They are not Bundle resources (no `apiVersion` or `kind`) and live outside the Bundle, such as in `tests/`. Registration is OQ-cli-and-api-surface-1.

```yaml
format: ruralz.test.v1
name: orders-summary
cases:
  - name: rejects a request without credentials
    request:
      method: GET
      path: /v1/orders/42/summary
      headers:
        host: api.shop.example
    expect:
      status: 401
      headers:
        content-type: application/problem+json
  - name: serves a token with orders:read
    request:
      method: GET
      path: /v1/orders/42/summary
      headers:
        host: api.shop.example
        # "Bearer <JWT>" for jwt-default, scope orders:read; read at run time, never inlined
        authorization: {file: ./secrets/partner-jwt}
    expect:
      status: 200
      json:                                          # subset match on the decoded body
        order: {id: "42"}                            # aggregate steps merge under `group`
```

| Field | Meaning |
|---|---|
| `format` | Required, `ruralz.test.v1`; unknown top-level fields rejected |
| `name`, `cases[].name` | Required; reported in results |
| `cases[].request` | Required: `method`, `path`, `headers` (a string or `{file: PATH}`), optional `body` (string) or `json` |
| `cases[].expect` | At least one of `status`, `headers` (exact), `json` (subset match), `bodyContains` |
| `cases[].protocol` | `http` (default), `sse`, `grpc` or `websocket`; `mqtt` and `message`, Planned (M4: Event ingress) ([Protocol cases](#protocol-cases)) |
| `cases[].repeat` | How many times the case runs, one after another, 1 (default) to 1,000 (target) |
| `cases[].tls` | Sends the case over TLS, with the fields `sni`, `caCertificate`, `clientCertificate` and `clientKey` of an Upstream's `tls`, each certificate or key as `{file: PATH}` |
| `cases[].steps` | The messages of a `websocket` case, in order |

`CASES` are one or more files and directories. A directory is read recursively for `*.yaml` and `*.yml` files in lexical path order, taking those whose top-level `format` is `ruralz.test.v1`; a file named on the command line must be one. Unknown fields are rejected at every level, `method` must be an HTTP token, `path` must start with `/` and may carry a query, a request holds at most one of `body` and `json`, `expect.status` is an integer from 100 to 599, and every problem of any case file prints as `<file>:<line>:<column>: <message>` and exits 2 before any case runs.

A `{file: PATH}` value is a regular file of at most 64 MiB (target) inside the case file's directory, `..` and symbolic links never leaving it, so a case file from an untrusted change cannot send other files of the runner to the target. It is read when the case runs, one final newline removed from a header's, and a case whose file cannot be read or used fails. A header value read from a file never prints: a failure that would repeat it, or the credential of an `authorization` or `proxy-authorization` value without its scheme, shows `{file: PATH}` in its place, also where the target sent it escaped in JSON, within a number or in bytes.

Cases run one at a time, in file and case order, each request and its response within 30 s (target). The request URL is the case path joined with the target's own path; a `host` header sets the `Host` field, and a `json` body sets `Content-Type: application/json` unless a header sets it. Redirects are never followed, and `https` is verified against the system roots. A case passes when the status equals `expect.status`, each expected header equals the field's values joined by `, `, names compared without regard to case, `expect.json` is a subset of the decoded body (an object holds each expected member, an array has the expected length and matches element by element, numbers compare by value), and the body contains `bodyContains`.

Only `json` and `bodyContains` read the body, and one larger than 64 MiB (target) fails the case. Each expectation that is not met is a failure of its own, which says where the response differs, what came and what the case expects: `status 503, want 200`, `header content-type missing, want "application/json"` or `json.items[0].sku is "a-1", want "a-2"`.

`--target URL`, an `http` or `https` URL without query or fragment, sends the cases there through the proxy variables and needs no admin access; an `mqtt` or `mqtts` URL takes [device cases](#device-cases) alone, Planned (M4: Event ingress). The launch flags need `--bundle`. `--bundle DIR` launches a local `ruralzd` with every port rewritten ([Local ruralzd launched by the CLI](#local-ruralzd-launched-by-the-cli)) and sends the cases to its first `http` listener in `spec.listeners` order and those with `tls` to its first `https` one; a Bundle without a listener that its cases need exits 2. The port mapping prints on standard error at readiness, and the child is stopped at once when the cases ran, so a run waits for no Drain. The command exits 0 when every case passed, 1 when any failed or the render failed, and 2 when it could not run them.

A request of a client reaches no Route with `match.topic`, which takes [messages](../architecture/07-multi-protocol.md#a-message-as-a-request) alone: those of [device cases](#device-cases) and [message cases](#message-cases), Planned (M4: Event ingress).

### Protocol cases

The members `protocol`, `repeat`, `tls` and `steps` let a case speak another protocol, run several times or use TLS:

```yaml
format: ruralz.test.v1
name: protocols
cases:
  - name: reads a cart over gRPC and TLS
    protocol: grpc
    tls: {caCertificate: {file: ./tls/ca.pem}}
    request:
      path: /shop.cart.v1.CartService/GetCart
      headers: {host: api.shop.example}
      messages: [{cartId: "42"}]
    expect:
      grpcStatus: 0
      messages: [{cartId: "42"}]
  - name: streams the first two order events
    protocol: sse
    request: {method: GET, path: /v1/orders/events, headers: {host: api.shop.example}}
    expect:
      events: [{event: created, json: {id: "42"}}, {event: shipped}]
  - name: answers a chat message
    protocol: websocket
    request: {path: /v1/chat, headers: {host: api.shop.example}, subprotocols: [chat.v1]}
    steps:
      - send: {json: {type: hello}}
      - expect: {json: {type: welcome}}
  - name: uses up the Rate Limit
    repeat: 100
    request: {method: GET, path: /v1/orders/42, headers: {host: api.shop.example}}
    expect: {status: 200}
  - name: is refused after that
    request: {method: GET, path: /v1/orders/42, headers: {host: api.shop.example}}
    expect: {status: 429}
```

| `protocol` | Request | Beside `status` and `headers`, `expect` takes |
|---|---|---|
| `http` | As in [Test case format](#test-case-format) | `json`, `bodyContains` |
| `grpc` | `path` is `/<package>.<Service>/<Method>` and `headers` hold the metadata. `messages` lists the messages to send, in the JSON form of Protocol Buffers. `descriptors`, a `{file: PATH}`, names the descriptor set that encodes them; with `--bundle` it defaults to those that the Bundle's Upstreams pin | `grpcStatus`, a number from 0 to 16; `messages`, every message that comes back, each a subset match; `trailers`, exact |
| `sse` | As `http` | `events`, the first events of the stream, each with any of `event`, `id` and `data`, exact, and `json`, a subset match of the data. The case closes the stream once it has read that many |
| `websocket` | `path`, `headers` and `subprotocols`, offered in that order. `cases[].steps` then run in order: `send` sends one message, and `expect` awaits one, given as `text`, `json` (a subset match) or, for a binary message, `base64` | `closeCode`, the code the target closes with after the last step, 1000 to 4999. Without it the case closes the session with 1000 |

Two more protocols send a message in the place of a request, Planned (M4: Event ingress): a case of `mqtt` [is a device](#device-cases) that publishes one, and a case of `message` [hands one to an event source](#message-cases). Each has members of its own.

- `method` is for `http` and `sse` only, `body` and `json` for these two, `mqtt` and `message`. Without an `expect`, which only an `http` case needs, or without its member, `status` is 200 for `grpc` and `sse` and 101 for `websocket`, and `grpcStatus` is 0 when the expected status is 200.
- An answer with another status than the expected one ends a `grpc`, `sse` or `websocket` case, which then compares only its status and `headers`.
- The 30 s bound (target) covers each run of a case: a whole call, all events that it awaits, a whole session, or a message with all its attempts.
- A case holds at most 64 MiB (target) of what the target sends at a time: one event, one message, or the messages that `expect.messages` compares, together. A larger one fails the case. The messages of a session that no step has awaited yet share the same bound, and the target waits with those after them.
- Each run of a case with `repeat` must meet `expect`. The first that does not ends the case, and its failure names the run: `run 3 of 5: status 429, want 200`.
- `sni` defaults to the `host` header's name, else to the target's, and for an `mqtt` case to the target's. The server certificate is verified against `caCertificate`, or against the system roots without it, and nothing turns the check off. `clientCertificate` and `clientKey` come together. With `--target`, `tls` needs an `https` URL, or an `mqtts` one for `mqtt` cases, else exit 2. A `message` case has no `tls`.
- Unencrypted `grpc` cases use HTTP/2 with prior knowledge, as an `http` listener serves it.
- Through an HTTP proxy, `grpc` and `websocket` cases and every case with `tls` take a `CONNECT` tunnel: the protocol they speak and the server they verify are the target's, never the proxy's. No proxy is ever between an `mqtt` case and its target.

A `grpc` case makes one call: it sends every message, ends its side of the call and reads the answer, `application/grpc` over HTTP/2, to its end. Metadata whose name ends in `-bin` is base64 in `headers` and `trailers`, as gRPC sends it ([source](https://github.com/grpc/grpc/blob/master/doc/PROTOCOL-HTTP2.md)). `messages: []` expects a call that returns none, and without `messages` neither their number nor their content is checked. Of compressed messages, which a case asks for with a `grpc-accept-encoding` header, it reads `gzip` alone.

The descriptor set gives the messages their types:

- `descriptors` is a binary `FileDescriptorSet` that holds its imports, as `protoc --include_imports` writes it ([source](https://github.com/protocolbuffers/protobuf/blob/main/src/google/protobuf/compiler/command_line_interface.cc)). The CLI reads it by the rules and within the limits of a Node ([Descriptor sets](../architecture/07-multi-protocol.md#descriptor-sets)): a set that a Node refuses fails the case with the same sentence.
- With `--bundle` and without `descriptors`, the first set that has the method is taken, in the order of the names of the Upstreams that pin one ([Content pinned by digest](../architecture/02-configuration-model.md#content-pinned-by-digest)): a `file` from its path under DIR, an `image` from the artifact cache of the launched `ruralzd`, which has fetched and verified it, both checked against their digest.
- A case that sends or expects a message needs a set. Without `descriptors`, one sent to a `--target`, or to a Bundle that pins no set, is a problem of its case file, exit 2.
- Messages compare by value, whatever spelling of the JSON form the case file uses ([source](https://protobuf.dev/programming-guides/json/)): a 64-bit integer as a number or a string, an enum value by name or number, a field by its JSON name or its name in the `.proto` file. A field that a message leaves out has its default value, and `null` expects one that is not set. The JSON form is that of a Node ([JSON form of messages](../architecture/07-multi-protocol.md#json-form-of-messages)), and only the fields that a case names have to have one.
- A message that does not fit its type fails the case before the call, naming the field: `request messages[0] is no shop.cart.v1.GetCartRequest: unknown field "cartNo"`.

An `sse` case reads the stream by the rules of the HTML Standard ([source](https://html.spec.whatwg.org/multipage/server-sent-events.html#event-stream-interpretation)), and any other content type than `text/event-stream` fails it. `event` is `message` for an event that names no type, `id` is the event's own `id` field, empty without one, `data` holds the event's lines joined by a line feed, and `{}` matches any event. The first event that differs ends the case, since the ones after it are not those that the case expects next. A case with another `expect.status` than 200 and without `events` reads no stream.

A `websocket` case opens its session over HTTP/1.1. The handshake sets `connection`, `upgrade` and every `sec-websocket-*` header itself, so the case file cannot. An `expect.status` other than 101 expects the target to refuse the handshake with it, and allows neither `steps` nor `closeCode`.

- Each step holds one `send` or one `expect`, with one message. `text` and `json` are text messages and `base64`, standard base64 with padding, is a binary one, and a message of the other kind fails the step.
- The first step that fails ends the case: `steps[1].json.type is "error", want "welcome"`, or `steps[1]: the target closed the session with 1008 "policy" before a message came`.
- After the last step, messages mean nothing to the case. `closeCode` 1005 expects a close frame without a code, and 1006 a connection that ends without a close frame ([source](https://www.rfc-editor.org/rfc/rfc6455#section-7.4.1)).
- A target may close the session over the message of the last step without reading all of it. With a `closeCode`, its close code then decides.

#### Device cases

An `mqtt` case, Planned (M4: Event ingress), is a device. It connects to an [MQTT listener](../architecture/07-multi-protocol.md#mqtt-listeners), publishes one message, waits for the answer to it and ends the connection with a DISCONNECT:

```yaml
format: ruralz.test.v1
name: sensors
cases:
  - name: takes the reading of a sensor
    protocol: mqtt
    request:
      topic: sensors/kitchen/temperature
      clientId: sensor-7
      username: sensor-7
      password: {file: ./secrets/sensor-7.key}       # read at run time, never inlined
      headers: {unit: celsius}
      json: {celsius: 21.5}
    expect:
      reasonCode: 0
  - name: refuses a sensor with a wrong key
    protocol: mqtt
    request: {topic: sensors/kitchen/temperature, username: sensor-7, password: wrong, body: "21.5"}
    expect: {connectCode: 134, reasonString: RZ-AUTH-002}
```

| Member of `request` | Meaning |
|---|---|
| `topic` | Required: a topic, so neither `+` nor `#` |
| `qos` | 1 (default) or 0 |
| `headers` | The User Properties, each a string or `{file: PATH}`. `content-type` is the property Content Type |
| `body` or `json` | The payload, which is empty without both. `json` sets the Content Type `application/json` unless a header does |
| `clientId` | The Client Identifier; each run makes up a new one without it |
| `username`, `password` | The credential of the device; `password` is a string or `{file: PATH}` |
| `version` | `"5.0"` (default) or `"3.1.1"`, in quotes. A device of MQTT 3.1.1 has no `headers`, and no `password` without a `username` |

`expect` names what the listener does. Without it the case passes when the device is let in and its message succeeds:

| Member of `expect` | The listener | MQTT 5.0 | MQTT 3.1.1 |
|---|---|---|---|
| `connectCode` | Answers the CONNECT with this code | 0 (default), 128, 134, 135, 136, 149 or 151 | 0 (default), 3, 4 or 5 |
| `reasonCode` | Answers a message of QoS 1 with this code | 0 (default), 128, 131, 135, 144 or 151 | Its PUBACK has no code |
| `disconnectCode` | Ends the connection with this code in place of an answer to the message | 128, 135, 139, 142, 149, 152 or 160 | It sends no DISCONNECT |
| `closed: true` | Closes the connection without a word | Only beside `connectCode: none`, in place of the CONNACK | In place of an answer to the message, or beside `connectCode: none` |
| `reasonString` | Gives this reason, which for a refusal of the Node is the `RZ` code; `""` expects none | Beside a code other than 0 | It has none |

- These are all the answers that a listener has for such a device, by the tables of [Embedded MQTT broker mode](../architecture/07-multi-protocol.md#embedded-mqtt-broker-mode) and [MQTT listeners](../architecture/07-multi-protocol.md#mqtt-listeners). Another code is a problem of the case file. The tables have the codes in hexadecimal, and a case may too: `0x86` is 134.
- A message has one answer, so `reasonCode`, `disconnectCode` and `closed` exclude each other. A device that is not let in publishes nothing, so none of them stands beside another `connectCode` than 0.
- A message of QoS 0 has no answer. The device sends a PINGREQ after it, and the case passes once the listener has answered that: the message was read and the connection stays. What became of its request, the case does not say.
- With `--bundle` the device connects to the first `mqtt` listener in `spec.listeners` order, and with `tls` to the first `mqtts` one. That one is at 127.0.0.1, so `sni` names the host of its certificate.
- `--target mqtt://HOST[:PORT]`, by default port 1883, and `--target mqtts://HOST[:PORT]`, port 8883, take `mqtt` cases alone, and an `http` or `https` target takes none of them: exit 2 before any case runs. Every case for an `mqtts` target goes over TLS, without `tls` verified against the system roots.
- `password` never prints. A failure that would repeat it shows `{file: PATH}`, or `{password}` for one that stands in the case file.
- A failure says what the listener did: `connectCode 134 with reasonString "RZ-AUTH-002", want 0`, or `no PUBACK within 30s`.

#### Message cases

A `message` case, Planned (M4: Event ingress), hands a message to an [event source](../architecture/07-multi-protocol.md#topic-ingress) of the Bundle, and expects what becomes of it. It needs `--bundle`: the launched `ruralzd` takes the message in the place of one from the broker, to which it does not connect ([Local ruralzd launched by the CLI](#local-ruralzd-launched-by-the-cli)):

```yaml
format: ruralz.test.v1
name: orders
cases:
  - name: hands an order to the warehouse
    protocol: message
    request:
      source: orders
      topic: shop.orders
      key: "42"
      id: 0f8e7c
      json: {id: "42", total: 10}
    expect:
      result: done
      status: 200
  - name: puts an order without an ID aside
    protocol: message
    request: {source: orders, topic: shop.orders, json: {total: 10}}
    expect:
      result: dead-letter
      code: RZ-RT-009
      attempts: 1
      deadLetter:
        topic: shop.orders.dead
        headers: {ruralz-dead-letter-source: orders}
        json: {total: 10}
```

| Member of `request` | Meaning |
|---|---|
| `source` | The name of the event source, which may be left out when the Bundle has one |
| `topic` | Required: a topic or subject that the source reads |
| `key` | The key of a Kafka record |
| `id` | The ID that the publisher gave the message: the header `Nats-Msg-Id` for NATS, else `ruralz-message-id` |
| `time` | The time that Kafka or JetStream has for the message, in RFC 3339; without it the time of the run |
| `headers` | Headers of the message, or for MQTT its User Properties, each a string or `{file: PATH}`. With MQTT, `content-type` is the property Content Type |
| `body` or `json` | The value, which is empty without both. `json` sets `content-type: application/json` unless a header does |
| `"null": true` | A Kafka record without a value, in place of `body` and `json`. YAML needs the quotes |

Without `expect` the case passes when the message is done:

| Member of `expect` | Compares |
|---|---|
| `result` | `done` (default): the request succeeded, and the Node would confirm the message. `dead-letter`, `skip` or `pause`: the message is poison, and the source did what its `onPoison.action` says ([How a message ends](../architecture/07-multi-protocol.md#how-a-message-ends)) |
| `status`, `code` | How the last attempt ended: its status and its `RZ` code, `""` for none |
| `attempts` | How many attempts the message had; 0 for one that was poison without an attempt |
| `deadLetter` | Beside `result: dead-letter`, the letter as `onPoison.upstream` would have published it: at least one of `topic`, `key`, `headers`, `json` and `bodyContains`, the last three compared as those of a response |

- The Node treats the message as one that it read from the broker, but for what [Messages of a test run](../architecture/03-data-plane.md#messages-of-a-test-run) lists: 10 ms lie between two attempts (target), a dead letter goes to no broker, and a pause holds up no later case.
- An unknown source, a topic that the source does not read, and a member or a header for which the protocol of the source has no place are problems of the case file: exit 2 before `ruralzd` starts. So is a `message` case with `--target`.
- The 30 s bound (target) covers all attempts. When it passes, the failure says what the message was waiting for: `no result within 30s: the message is held back after 0 attempts with status 429 and code RZ-RL-002`.
- Another result says how the last attempt ended: `result dead-letter with status 400 and code RZ-RT-009 after 1 attempt, want done`. When the dead letter is what failed, a failure of its own says why.
- The case shows what the Node does with a message, and not whether it gets any: no case connects to the broker, signs in there or finds the topic. An Upstream that a Route publishes to gets the message for real.

### Worked example: pull request and promotion

```bash
# Pull request CI, per Environment.
CONTROL="--control https://control.shop.example:8090 --token-file /run/secrets/ruralz-ci-token"
ruralz bundle validate --environments control/environments.yaml --output json ./bundle   # every Environment
ruralz bundle build --env prod --environments control/environments.yaml ./bundle
# diff exits 1 when there are changes, as in every useful pull request; only 2 fails the job.
ruralz bundle diff $CONTROL rev-162af81f5de4 ./bundle --env prod \
  --environments control/environments.yaml --output json > diff.json || test $? -eq 1
# The job has no State Store, so the cases run on the memory driver.
ruralz test run --bundle ./bundle --env staging --environments control/environments.yaml \
  --memory-state-store ./tests

# After merge: run by a human approver at a terminal, not by the pipeline,
# because approval needs step-up TOTP (OQ-cli-and-api-surface-5).
ruralz rollout approve --control https://control.shop.example:8090 --token-file ~/.ruralz/token \
  --env prod --digest sha256:68f782530463d5c1f0e2b9a7c4d8e6f1a3b5c7d9e0f2a4b6c8d0e2f4a6b8c0d2
ruralz rollout status --control https://control.shop.example:8090 --token-file ~/.ruralz/token \
  prod-eu-west --wait --timeout 30m   # 0 complete, 1 rolled-back or failed, 3 paused
```

## Ruralz Gateway admin API

`ruralzd` serves admin on `Gateway.spec.admin.port`, default 9901. This table matches Data plane's [Admin endpoints](../architecture/03-data-plane.md#admin-endpoints), which owns the semantics.

| Path on 9901 | Method | Returns | Authentication | Used by | Planned |
|---|---|---|---|---|---|
| `/healthz` | GET | 200 while the process responds | MAY be open | Liveness probes | |
| `/readyz` | GET | 200 when ready, else 503 with reasons; never fails for a lost Control Stream | MAY be open | Probes, local `ruralzd` launcher | |
| `/metrics` | GET | `ruralz_<component>_<name>_<unit>` metrics (exporter: [ADR-0018](../adr/0018-telemetry-opentelemetry-prometheus-exporter.md)) | Metrics token, operator token or client certificate | Scrapers | |
| `/debug/*`: `/debug/pprof/` | GET | Go runtime profiles; mutex and block only during a `?seconds=` request | Operator token or client certificate | Profiling | |
| `/debug/snapshots` | GET | Snapshots with digests and pin counts, and the last rejected load | Same | Hot Reload debugging, `ruralz dev run`, `ruralz test run --bundle` | |
| `/debug/upstreams` | GET | Endpoint sets, health, ejections, breaker states and connections to message brokers | Same | Incident response | |
| `/debug/event-sources` | GET | Event sources: whether each takes messages, and why not, those at work, held and paused, and the partitions, with the message at which one stands still | Same | Incident response | Planned (M4: Event ingress) |
| `/config/dump` | GET | Active Revision in `ruralz.canonical.v1` form with its full digest and Last-Known-Good digest; secrets omitted; 503 `RZ-RT-024` before the first activation | Same | `ruralz node dump`, `ruralz bundle diff` | |
| `/tap` | GET, streaming | Sampled request and response metadata, credentials redacted | Same | `ruralz dev tap` | |
| `/test/messages` | POST, streaming | What becomes of a message that an event source takes in the place of one from its broker; only on a Node [for tests](../architecture/03-data-plane.md#messages-of-a-test-run), else an unknown path | Same | `ruralz test run --bundle` | Planned (M4: Event ingress) |

Admin paths never change configuration or Node state: a leaked admin token cannot alter routing or drain a Node, but can load a Node via profiles and `/tap`, and heap profiles can hold resolved secrets: guard it like a TLS key. On a Node for tests it can also run messages, which reach the Upstreams of their Routes ([Admin ports](../architecture/08-security-and-identity.md#admin-ports)).

### Ruralz Control admin API on 9902

`ruralz-control` serves `/healthz`, `/readyz`, `/metrics` and `/debug/*` (`/debug/pprof/`) on 9902 under 9901 rules, to `GET` and `HEAD` alone. Its `/readyz` needs a loaded Control Store, or on a regional relay, Planned (M4: Multi-region), the state of its Clusters, every port that the process serves bound and with its certificate, and no draining, never failing on quorum loss, a database that is away or staleness ([Control plane and GitOps](../architecture/04-control-plane-and-gitops.md#readiness-on-port-9902)).

### Admin API conventions

Responses are JSON except `/metrics` and `/debug/pprof/`, with bodies fixed by [Admin endpoints](../architecture/03-data-plane.md#admin-endpoints); the CLI ignores unknown members. Errors are RFC 9457 problem documents with `code` and `requestId`; an admin 404 carries `RZ-RT-020`, a 405 `RZ-RT-021`, an invalid `/tap` `?sample=` 400 `RZ-RT-022`, and `/config/dump` on a Node with no active Revision 503 `RZ-RT-024`. Those of `/test/messages` are in [Messages of a test run](../architecture/03-data-plane.md#messages-of-a-test-run).

The CLI's admin client follows these rules, whichever command calls it:

| Concern | Rule |
|---|---|
| Base URL | `--admin` and an admin FROM or TO are `http` or `https` URLs with a host; the port defaults by scheme; userinfo, a query or a fragment exits 2. A path prefix is kept, for a reverse proxy, and admin paths are appended to it |
| Deadlines | 10 s to connect and finish TLS, and 30 s to the response headers (target). A call that does not stream must complete within 5 min (target), a deadline that `--timeout DURATION` replaces, 0 meaning none; a stream such as `/tap` has no body deadline, and one of `/test/messages` ends with the 30 s of its case (target). An expired deadline exits 2, and Ctrl-C ends any wait |
| Transport | Direct connections only: proxy variables are ignored, so the loopback test of [Admin API](#admin-api) sees the real peer and no proxy sees a token. No redirect is followed, a 3xx exiting 2 with its `Location`, and no call is retried |
| Bounds | At most 256 MiB of `/config/dump`, 1 MiB of `/debug/snapshots` and 64 KiB of a problem document or `/readyz` body (target), and 1 MiB per `/tap` line, the size of the Node's per-subscriber buffer; a larger body or line exits 2. At most 128 MiB of an answer of `/test/messages` (target), past which the case fails |
| Identity | Each request carries `User-Agent: ruralz/<version>` and a fresh `traceparent` that is not sampled, so the `requestId` of a problem document names the CLI's request |
| Problems | A problem document prints as one line, `<status> <code> <title>[: <detail>] (requestId <id>)`, and exits 2; with `--output json` the document also goes to standard output as received |
| Skew | A Node's authenticated responses carry `ruralz-version`, its build version; when the CLI is two or more minor releases newer, outside [version skew](../engineering/04-release-versioning-and-compatibility.md#control-plane-and-data-plane-version-skew) policy, it warns once on standard error |

## Ruralz Control REST and gRPC APIs

Besides [9902](#ruralz-control-admin-api-on-9902), Ruralz Control serves the REST API and Ruralz Console on 8090, the Control Stream on 8091 (never used by the CLI), the peer layer on 8092, and the conversion webhook on 8093, which only a Kubernetes API server calls. A regional relay, Planned (M4: Multi-region), serves 8091 and 9902 alone.

*Figure 4: surfaces commands call; dashed edges need Ruralz Control; version and completion are local.*

```mermaid
flowchart LR
    cli["ruralz CLI"]
    files["Bundle, control and test files"]
    oci["OCI registry"]
    local["Local ruralzd for dev run and test run with a bundle"]
    target["Target URL for test run"]
    proc["Local process: ruralzd signal, ruralz-control launch"]
    adm["Ruralz Gateway admin 9901"]
    rest["Ruralz Control REST API 8090"]
    peer["Ruralz Control peer layer 8092"]
    store["Local Control Store data directory"]
    db["PostgreSQL database of the Control Store"]
    nodes["Nodes: Ruralz Gateway (ruralzd)"]
    prov["AIProviders"]
    cs["Control Stream 8091"]
    cli -->|"bundle validate, render, diff, build, audit, import, export; ai cost, models and calibrate; plugin init, build, test"| files
    cli -->|"plugin push and inspect; bundle push with oci; validate online; build; diff of an OCI Revision"| oci
    cli -->|"dev run, test run"| local
    cli -->|"test run with a target"| target
    cli -->|"ai calibrate"| prov
    cli -->|"node drain, control serve"| proc
    cli -->|"dev tap, node dump, diff of a Node"| adm
    cli -.->|"rollout verbs, node list, token, revoke, bundle push, control backup, finalize, confirm and allow, diff and ai models of a Revision"| rest
    cli -.->|"control join"| peer
    cli -->|"control join, control restore"| store
    cli -->|"control restore with postgres"| db
    nodes -.->|"Enroll, Stream"| cs
```

### REST API on 8090

The REST API lives under `/api/v1/`, published as OpenAPI and additive within `v1`, for Ruralz Console (`/console`), the CLI, CI and provisioning. [Control plane and GitOps](../architecture/04-control-plane-and-gitops.md#api-summary) owns the resource set, each operation's role and step-up, and [what the fleet resources answer](../architecture/04-control-plane-and-gitops.md#fleet-resources). Reads need `viewer` unless noted.

| Path | Methods | Contents and actions | Write role |
|---|---|---|---|
| `/api/v1/environments`, `/api/v1/environments/{name}` | GET | `Environment` resources, promotion chain, each Cluster's promoted digest, open promotions, conditions; one Environment adds its builds | Read only |
| `/api/v1/clusters`, `/api/v1/clusters/{name}` | GET | `Cluster` resources, promoted and assigned digests, Node count, what the Nodes run, the active Rollout; one Cluster adds its rollback targets; `?environment=NAME` | Read only |
| `/api/v1/promotions`, `/api/v1/promotions/{id}` with `/approve`, `/reject`, `/retry` | GET, POST | Promotions of Revisions and of definition changes with source, state and approvals; `?environment=NAME&state=STATE`; one that awaits approval adds its impact per Cluster; approve and reject take the shown `digest` | `approver`, approve with step-up; retry: `operator` |
| `/api/v1/revisions`, `/api/v1/revisions/{digest}` with `/content`, `/diff` | GET, POST | Metadata, of one Revision also the content it pins by digest; `ruralz.canonical.v1` content, `ruralz.diff.v1` diff (`?from=DIGEST&fromEnvironment=NAME`); `?environment=NAME`; `?digestPrefix=<12 hex>&environment=NAME&limit=2` lookup, at most 2 matches; POST pushes a source Bundle | `editor` |
| `/api/v1/revisions/{digest}/resources`, `/api/v1/revisions/{digest}/resources/{kind}/{name}` | GET | Bundle kinds inside a Revision, with conditions; `?kind=KIND` | Read only |
| `/api/v1/rollouts`, `/api/v1/rollouts/{id}` with `/pause`, `/resume`, `/rollback`, `/approve`, `/reject` | GET, POST | State, plan, batches, ACK and NACK codes, lagging Nodes; `?cluster=NAME&environment=NAME&state=STATE`; POST starts a revert to `digest` in `cluster`; `/approve` releases and `/reject` discards a held revert | `operator`, start with step-up; approve: `approver` with step-up |
| `/api/v1/nodes`, `/api/v1/nodes/{nodeId}` with `/revoke` | GET, POST | Digests, version, schema levels, readiness | `security-admin` |
| `/api/v1/enrollment-tokens` | POST | One-time Enrollment token for one Cluster | `security-admin`, or a Cluster-scoped API token |
| `/api/v1/trust` with `/rotate`, `/anchor-sets`, `/root-links` | GET, POST | The trust root's chain, the accepted anchor set, the online keys and the next anchor set to sign; create the next online key; upload a root-signed anchor set or root link | Rotate: `admin`; uploads: `security-admin` with step-up; GET also the bootstrap credential and the chart's replacement Job token |
| `/api/v1/drift` | GET, POST | Drift, critical first; `redeliver` or `quarantine` as `action` on a `nodeId` | `operator` |
| `/api/v1/audit` with `/verify`, `/export` | GET | Entries newest first, `limit` (1 to 1,000, default 100) at a time from the `cursor` the previous page's `next` gives, filtered by `action`, `actor`, `since` and `until`; chain verification; NDJSON export oldest first | `auditor`, also for reads |
| `/api/v1/sources` | GET | The Git branches Ruralz Control follows, each with the Environments built from it, its newest commit and the failure of its last fetch; how the Environment and Cluster definitions stand: the change that applies, the promotion that holds what waits for approval, and the diagnostics of a refused change; how each of the ten CRDs stands: its versions, the stored one, the conversion webhook it names, its status and what there is to do | Read only |
| `/api/v1/changes` with `/files`, `/file`, `/validate` | GET, POST | Ruralz Console write-back to a Git branch of its own; the files of the Bundle an Environment is built from, at the tracked branch's newest commit or an earlier one, and one file's content; validation of an edit, which answers the diagnostics, digest and diff of its build and records nothing | `editor`; `/validate`: `viewer`, but `editor` with `online` |
| `/api/v1/replicas`, `/api/v1/replicas/{serverId}` with `/allow`, `/transfer` | GET, POST, DELETE | Replicas with their peer addresses, versions, log indexes and configuration digests, and after them the regional relays with their Clusters, Planned (M4: Multi-region); one-time join token, for a replica, which the `postgres` Control Store refuses, or with `{"role": "relay", "clusters": ["NAME"]}` for a relay; removal of a voter or a relay; the Clusters that a relay may serve, Planned (M4: Multi-region); leadership transfer | `admin`, also for reads; DELETE: step-up; all but `/allow` and `/transfer` also the chart's replacement Job token, without step-up; POST of a join token also the bootstrap credential |
| `/api/v1/replicas/health` | GET | Replica health: membership, leadership, version, whether each reports, the majority that a write needs, the restore hold; the same of each regional relay, with its Clusters, Planned (M4: Multi-region) | Read only |
| `/api/v1/control-store` with `/finalize`, `/confirm` | GET, POST | Control Store version, reported binary versions and snapshots, soak start, timed finalize, the restore and the deployments it retired, the restore hold with each Cluster's adopted digest; finalize; confirm the restore hold | `admin`, also for reads; finalize and confirm: step-up |
| `/api/v1/revocations`, `/api/v1/revocations/{entryId}` | GET, POST, DELETE | Revocation entries of the signed revocation feeds, by Cluster and newest first, `limit` (1 to 1,000, default 100) at a time from the `cursor` the previous page's `next` gives, filtered by `cluster` and `type`, with each Cluster's sequence, mark age and cap use; POST adds one [item](../architecture/08-security-and-identity.md#revocation-items) with a `reason` to a `cluster`, refused at the Cluster's entry cap with `RZ-CP-022`; DELETE removes a `key` entry only | `security-admin`, also for reads; writes: step-up |
| `/api/v1/access`, `/api/v1/access/users`, `/api/v1/access/users/{name}`, `/api/v1/access/users/{name}/signing-keys`, `/api/v1/access/users/{name}/signing-keys/{id}`, `/api/v1/access/bindings`, `/api/v1/access/bindings/{id}`, `/api/v1/access/tokens`, `/api/v1/access/tokens/{id}` | GET, POST, DELETE | Users, the public keys their commits are signed with (SSH in `authorized_keys` form or ASCII-armored OpenPGP), role bindings, API tokens; a new user's enrollment token and a new API token appear once, in the creating answer | `admin`, also for reads; writes: step-up |
| `/api/v1/access/enroll` | POST | Redeem an enrollment token with your own password; the answer carries your TOTP enrollment URI once | None: the enrollment token |
| `/api/v1/session` | GET, POST, DELETE | Who the request acts as and its grants; sign in with user, password and TOTP code, or out | None to sign in |
| `/api/v1/openapi.yaml` | GET | This API's OpenAPI document | Read only |
| `/api/v1/backup` with `/revocation-list` | GET, POST | The recorded backups; stream a new encrypted, signed backup; the signed Node revocation list; downloads audited | `admin`, also for reads |
| `/api/v1/hooks/git` | POST | Forge webhook, signed in one of the [forms forges send](../architecture/04-control-plane-and-gitops.md#change-detection-and-pull-request-validation); triggers an authenticated fetch only | Per-source HMAC |

`/api/v1/nodes` lists every enrolled Node, or with `?cluster=NAME&state=STATE` those of one Cluster or in one [state](../architecture/04-control-plane-and-gitops.md#node-status), each with its quarantine, owed assignment and last NACK. `/api/v1/enrollment-tokens` answers a token once, and `RZ-CP-010` with `Retry-After` for a Cluster at its minting quota or Node cap ([Enrollment and mTLS](../architecture/04-control-plane-and-gitops.md#enrollment-and-mtls)).

The ten [Configuration model](../architecture/02-configuration-model.md#kind-catalog) kinds map onto these resources; Git stays the source of truth (P5): no path edits Bundle resources.

| Resource | REST representation | Write path |
|---|---|---|
| `Gateway`, `Route`, `Upstream`, `Policy`, `Plugin`, `Consumer`, `AIProvider`, `AIModel` | `/api/v1/revisions/{digest}/resources/{kind}/{name}`, canonical, with conditions `Accepted`, `ResolvedRefs`, `Programmed` | Git, `changes`, or a `revisions` push |
| `Environment` | `/api/v1/environments/{name}` | Git `control/`, or an opted-in CRD |
| `Cluster` | `/api/v1/clusters/{name}` | Same |
| Revision | `/api/v1/revisions/{digest}` | Built from Git, a push or CRDs; never uploaded pre-rendered |
| Rollout | `/api/v1/rollouts/{id}` | A promotion or `ruralz rollout start` |

Conventions:

- Errors are RFC 9457 problem documents with `requestId`, the ID of the request's [trace](../architecture/10-observability.md#propagation), which the `X-Request-Id` header of every answer carries, and an `RZ-CP` or `RZ-CFG` `code`; one that needs step-up adds `stepUp: true`, and `RZ-CP-006` for a held revert adds its Rollout as `rollout`.
- Digests in paths and bodies are full `sha256:<64 hex>` values; only `digestPrefix` takes 12 hex characters. Unknown request fields are rejected: RZ-CFG-006 for Bundle fields, else 400 with `RZ-CP-025`, which also covers malformed JSON and bad parameters.
- Collections list `limit` items (1 to 1,000, default 100) with a `next` cursor, newest first, except Environments and Clusters by name and Drift by severity; Rollout, promotion and Node IDs are ULIDs.
- A request's body holds at most 1 MiB (target), or what its operation's OpenAPI description says, and arrives within 10 s, or 2 minutes for an upload (target); a longer one is 413 and a later one 400 ([API summary](../architecture/04-control-plane-and-gitops.md#api-summary)). A file's content is `text` when it is UTF-8, else `base64`.

### gRPC on 8091: `ruralz.control.v1.ControlStream`

Nodes dial 8091 and speak `ruralz.control.v1.ControlStream`, a snapshot plus delta protocol with xDS-style ACK/NACK, not xDS ([ADR-0007](../adr/0007-control-stream-protocol.md)), built with connect in gRPC mode on both ends ([source](https://github.com/connectrpc/connect-go/blob/main/README.md)); `buf breaking` gates its protos. It has two RPCs:

| RPC | Shape | Messages | Credential |
|---|---|---|---|
| `Enroll` | Unary | `EnrollRequest` (token, `nodeId`, CSR, version, schema levels) to `EnrollResponse` (certificate chain, server CA, trust root, anchor set, Cluster, Environment) | One-time token over TLS with a pinned server CA |
| `Stream` | Bidirectional | Down: `Snapshot`, `Delta`, `HeartbeatReply`, `TrustUpdate`, `RevocationUpdate`, `Reconnect`, `RenewResponse`. Up: `Hello`, `Ack`, `Nack`, `Heartbeat`, `RenewRequest` (forwarded to the leader) | Node certificate (mTLS) |

Semantics are in [Control Stream](../architecture/04-control-plane-and-gitops.md#control-stream); a regional relay serves the same service, Planned (M4: Multi-region).

### Peer layer on 8092

8092 is not public: it admits only replicas, relays (Planned (M4: Multi-region)) and the token `Join` of `ruralz control join` ([API authentication](#api-authentication)), authorizing by certificate role and rejecting Node certificates ([The classes of 8092](../architecture/04-control-plane-and-gitops.md#the-classes-of-8092)). With the `postgres` Control Store, Planned (M4: Multi-region), it admits relays and their `Join` alone.

### Conversion webhook on 8093

`POST /convert` answers a `ConversionReview` of `apiextensions.k8s.io/v1`, the request by which a Kubernetes API server converts an object of the CRDs from one version to another. 8093 serves nothing else, and no command calls it ([Conversion webhook](../architecture/04-control-plane-and-gitops.md#conversion-webhook)).

## API authentication

Every surface denies by default; only `/healthz`, `/readyz` and the conversion webhook MAY be open (pack section 8.4; [Trust boundaries](../architecture/01-system-overview.md#trust-boundaries) TB-5, TB-6, TB-7, TB-9, TB-11).

| Surface | Port | Credential | Authorization | On failure | Planned |
|---|---|---|---|---|---|
| Admin `/healthz`, `/readyz` | 9901, 9902 | None | None | Not applicable | |
| Admin `/metrics` | 9901, 9902 | Metrics or operator token, or client certificate, on every interface including loopback | Read-only | 401 RZ-AUTH-001 or RZ-AUTH-002 | |
| Admin `/debug/*`, `/config/dump`, `/tap` | 9901 (`/debug/*` also 9902) | Operator token or client certificate; off without an operator token | Read-only | Same | |
| Admin `/test/messages` | 9901 of a Node [for tests](../architecture/03-data-plane.md#messages-of-a-test-run), on loopback alone | Same | Runs messages on the Routes of its Bundle | Same | Planned (M4: Event ingress) |
| REST API | 8090 | Session cookie (Ruralz Console) or API token, TLS 1.3 by default | Roles bound globally, per Environment or per Cluster; step-up TOTP for approvals, reverts, trust uploads and Access changes | 401 with `RZ-CP-026` for failed authentication; `RZ-CP-007` for RBAC or separation-of-duties denials; audited | |
| Forge webhook | 8090 `/api/v1/hooks/git` | Per-source HMAC | Triggers an authenticated fetch only | `RZ-CP-018` | |
| Control Stream `Enroll` | 8091 | One-time token, or in Kubernetes a projected service account token whose issuer, audience and subject an `enrollment.serviceAccounts[]` entry of Ruralz Control's process configuration admits, over TLS with a pinned server CA (TB-5) | One Cluster: the token's, or the entry's `cluster`; a one-time token is consumed | `RZ-CP-001` (token rejected), `RZ-CP-002` (`node.id` already enrolled), `RZ-CP-004` (no leader, or no anchor set or Cluster yet; retry), `RZ-CP-010` (a Cluster at its Node cap, or a service account token whose issuer's keys cannot be read now; retry); lockout per source address, an IPv6 address by its /64, and the token's Cluster ([Enrollment and mTLS](../architecture/04-control-plane-and-gitops.md#enrollment-and-mtls)) | |
| Control Stream `Stream` (including renewal) | 8091 | Per-Node certificate (mTLS), the only source of `node.id` | That Node and its Cluster | `RZ-CP-002`, `RZ-CP-003` | |
| Peer layer | 8092 | Peer or relay certificate (mTLS); one-time `admin` token for `Join` over the peer CA the token pins (TB-11) | Class by certificate role, and a relay's requests by the Clusters of its record | Connection refused | Relay Planned (M4: Multi-region) |
| Conversion webhook | 8093 | None, since the Kubernetes API server presents none by default; TLS 1.3 with a certificate of the server CA, which the CRDs name (TB-7) | Converts the objects of a request, and reads, keeps and writes none | A `ConversionReview` that says `Failed`, or an HTTP error for a request that is none | |

### Admin API

Admin credentials are Node process settings, never Bundle fields ([Admin ports](../architecture/08-security-and-identity.md#admin-ports)). Ports 9901 and 9902 bind all interfaces for kubelet probes, 9901 binding loopback only under `RURALZ_BIND_LOOPBACK`, and every path but `/healthz` and `/readyz` needs a credential. The CLI sends the token of `--admin-token-file` as a bearer token, or presents `--client-cert` and `--client-key`.

The CLI never sends a token in cleartext beyond loopback. Holding a token over `http`, it tests the connected peer address by the Node's rule, 127.0.0.0/8, ::1 or an IPv4-mapped loopback address, so `localhost` works, and exits 2 before sending a byte to any other peer. A token file follows the Node's rule: a regular file holding 22 to 4,096 RFC 6750 `b64token` characters once trailing whitespace is trimmed, else exit 2 before any request. `--client-cert` and `--client-key` come together and only with `https`, as unencrypted PEM; anything else is a usage error, exit 2.

### REST API

Ruralz Console uses local accounts, TOTP and same-site, CSRF-protected session cookies; OIDC and SAML SSO is Planned (M5), in the one build (P1). The CLI and CI send scoped, expiring API tokens an `admin` issues under Access ([API summary](../architecture/04-control-plane-and-gitops.md#api-summary) defines sessions, tokens, step-up and the operation registry). A REST caller takes `--control` and `--token-file`, a token file under the Node's rule read before any request, and `--ca-file` for extra trust anchors; it never sends the token in cleartext beyond loopback, testing the connected peer as with the admin API. Its requests carry `User-Agent: ruralz/<version>`, which their spans in Ruralz Control hold. Approvers never approve a change they authored, committed, wrote back, pushed, started or requested, and nobody edits their own bindings. On step-up the CLI prompts for TOTP on a terminal, else exits 2 (OQ-cli-and-api-surface-5).

### Control Stream

`ruralz node token` mints the one-time token, stored hashed, embedding fingerprints that pin the first dial; `ruralz node revoke` closes the stream and refuses renewal ([Enrollment and mTLS](../architecture/04-control-plane-and-gitops.md#enrollment-and-mtls)). A Kubernetes pod needs no minted token: `RURALZ_ENROLLMENT_TOKEN_FILE` names its projected service account token, and the same projected volume carries a ConfigMap, written by the bootstrap Job, with both fingerprints, the 8091 server CA's and the trust root's ([Enrollment per topology](../operations/01-deployment-topologies.md#enrollment-per-topology)).

## Output formats and exit codes

Data goes to standard output; progress, warnings and prompts to standard error. Timestamps are RFC 3339 UTC. Human output shows Revisions as `rev-<12 hex>`; JSON always carries the full `sha256:<64 hex>` digest. Text a registry, server, artifact, certificate or Node chose prints in text output, warnings and error lines with control characters, bidirectional formatting characters and invalid UTF-8 as U+FFFD, so it cannot break a line, reorder what is shown around it or drive a terminal; `--output json` carries it as received.

| Command | Default output | `--output json` |
|---|---|---|
| `ruralz bundle validate` | One diagnostic per line: `file:line:column severity code Kind/name path: message` | Array of Configuration model diagnostics; `[]` when clean |
| `ruralz bundle diff` | The Configuration model's human diff form | `ruralz.diff.v1` |
| `ruralz bundle render` | YAML (`--output yaml`); a table with `--effective` (`--output text`), led by a `ROUTE` column without `--route`; with `--api-version`, files and one line per Environment | Same resources as one JSON array; with `--effective`, the rows as one array; with `--api-version`, one result per Environment |
| `ruralz bundle build` | One line: `rev-<12 hex>`, a space and the full digest | `digest`, `revision`, `environment` (only with `--env`), `diagnostics`; a failed build omits `digest` and `revision` |
| `ruralz bundle push` | One line: `rev-<12 hex>`, a space and the full digest | `digest`, `revision`, `environment`, `source`, `at` and `diagnostics`, those of Ruralz Control's render after the warnings about pinned files that were not sent; an invalid Bundle leaves `environment` and `diagnostics` alone |
| `ruralz bundle push --oci` | One line: `REFERENCE@sha256:<64 hex>`, the manifest digest | `digest` and `revision` (the Revision's), `environment`, `reference`, `manifest`, `sequence`, `signature` (the referrer's digest), `signer`, `diagnostics`; an invalid Bundle leaves `environment` and `diagnostics` alone |
| `ruralz bundle import` | The imported one-file Bundle as YAML, unless `--output-dir` writes it | Not applicable |
| `ruralz bundle audit` | One finding per line: the diagnostic form with the rule in the code position | Findings with `severity`, `rule`, `resource`, `message`, then `file`, `line`, `column`, `path`, `hint`, `related` and `environment` when set |
| `ruralz bundle export` | OpenAPI 3.x YAML, Postman JSON or DOT text | OpenAPI as JSON |
| `ruralz test run`, `ruralz plugin test` | One line per case, `PASS <file>: <case>` or `FAIL <file>: <case>: <failure>; ...`, then `<passed>/<total> cases passed` | One NDJSON object per case with `file`, `name` (the case file's), `case`, `passed` and `failures`; `ruralz test run --bundle` adds `revision` and `testDigest` |
| `ruralz plugin build` | `<module>: <size> bytes, sha256:<64 hex>`, then `phases: ...` and `capabilities: ...` lines | `module`, `digest`, `size`, `phases`, `capabilities`; more of a [proxy-wasm filter](#filters-of-the-proxy-wasm-abi) |
| `ruralz plugin push` | One line: `REFERENCE@sha256:<64 hex>` | `reference`, `digest`, `signature` (the referrer's digest), `signer`, and the `rootId` of a [proxy-wasm filter](#filters-of-the-proxy-wasm-abi) that has one |
| `ruralz plugin inspect` | One `name  value` line per fact, then one line per signature | The inspected artifact |
| `ruralz rollout start` | The Rollout ID, also of a held revert | The Rollout; the problem document of a held revert |
| `ruralz rollout status` | One `name  value` line per fact, a table of the batches (`BATCH`, `NODES`, `ACK`, `WAITING`, `LAGGING`, `REQUESTS`, `5XX`, `GATE`) and one of the Nodes that keep it from going on (`NODE`, `BATCH`, `STATE`, `SINCE`, `REASON`), both counting batches from 1 | The Rollout, whose `batch` members count from 0 |
| `ruralz rollout pause`, `resume`, `rollback` | One line: `rollout <id> <state>`, then why, its progress and what it waits for | The Rollout |
| `ruralz rollout approve`, `reject` | One line: `promotion <id> <state>`, or `rollout <id> <state>` for a revert, then the approvals or the reason | The promotion or the Rollout; of a rejected revert, which Ruralz Control keeps no record of, `id`, `cluster`, `digest` and `state` (`rejected`) |
| `ruralz node list` | A table: `NODE`, `CLUSTER`, `STATE`, `ACTIVE`, `LAST-KNOWN-GOOD`, `VERSION`, `LAST SEEN` | One object whose `nodes` holds the Nodes |
| `ruralz node token` | The token, alone; nothing with `--output-file` | `id`, `cluster`, `token` (absent with `--output-file`), `expires`, `serverCaFingerprint`, `trustRootFingerprint` |
| `ruralz node revoke` | One line: `node <id> of Cluster <name> is revoked since <time>` | The Node |
| `ruralz ai cost` | A table per currency, then one for usage without a price ([columns](#ai-verbs-in-detail)); also `--output csv` | Rows with the `--group-by` name, `currency` and `cost` when priced, `approximate` and the counts |
| `ruralz ai models` | A table: `AIMODEL`, `STRATEGY`, `CANDIDATE`, `PROVIDER`, `DIALECT`, `REGION`, `MODEL`, `WEIGHT`, `INPUT` and `OUTPUT` (the prices of a million tokens), `CURRENCY`, `WHEN`; `-` for what is not set | Rows with `aiModel`, `strategy`, `candidate`, `provider`, `dialect`, `model` and, when set, `region`, `weight`, `price` and `when`; `price` holds `currency`, `version` and the prices of the model's `pricing` entry |
| `ruralz ai calibrate` | The `tokenEstimate` of each `AIProvider`, as YAML to paste into its resource (`--output yaml`) | Rows with `provider`, `model` and `ratio` |
| `ruralz dev run` | At readiness, one block: `revision` (`rev-<12 hex>` and the full digest), `testDigest`, `admin` (the URL), `adminTokenFile`, one `listener <name>: <URL>` line per listener, whose scheme is its `protocol`, the port mapping, and a `ruralz dev tap` command line to paste; after each change of the Bundle, `active rev-<12 hex>` with the lines of that block about the ports that it changed, or `rejected, still serving rev-<12 hex>: <code> <message>` ([Activation](#local-ruralzd-launched-by-the-cli)) | One NDJSON object per event: `event` (`ready`, `active` or `rejected`), `revision`, `digest`, `testDigest`, `admin`, `adminTokenFile`, `listeners` (`name`, `url`), `ports` (`name`, `port`, `testPort`; `[]` without a rewrite), describing the test render the Node serves after the event: the new one for `ready` and `active`, the one it still serves for `rejected`, which also holds the `code` and `message` of the rejected load's first error when the Node named it. A first Bundle that the Node refuses and does not try again gives one `rejected` event with these two, its other strings empty and its lists `[]`, as the Node serves nothing, and ends the command ([Readiness](#local-ruralzd-launched-by-the-cli)) |
| `ruralz dev tap` | One line per event, its headers on indented lines | Every `/tap` line as received, `{"dropped":N}` included |
| `ruralz node drain` | One line on standard error; nothing on standard output | `nodeId`, `pid`, `seconds`, `result` (`drained` or `timeout`) |
| `ruralz node dump` | The `/config/dump` document exactly as received | Not applicable |
| `ruralz version` | Text | `version`, `commit`, `flavor`, `apiVersions`, `schemaLevels`, `pluginAbi`, `controlStream` |

`pluginAbi` and `controlStream` name the Plugin ABI and the Control Stream protocol that the binaries of its release serve, `ruralz.plugin.v1` and `ruralz.control.v1`; `apiVersions` lists the configuration apiVersions the binary serves, and `schemaLevels` maps each to the highest schema level the binary serves, such as `{"ruralz/v1alpha1": 4, "ruralz/v1beta1": 1}`, which the text form prints as `ruralz/v1alpha1=4, ruralz/v1beta1=1`.

`ruralz bundle validate` prints its diagnostics as its data. `ruralz bundle render`, `build`, `push` and `diff`, and `ruralz ai models` and `ruralz ai calibrate`, print theirs, errors and warnings alike, as text lines on standard error in every mode, `diff` prefixing each line with `from:` or `to:` for its side. With `--output json`, a `render` or `diff` that fails on diagnostics also prints them as one array on standard output, each `diff` entry carrying `side` (`from` or `to`), and exits as an invalid Bundle does: 1 for `render`, 2 for `diff`; the objects of `build` and `push` carry them in `diagnostics`.

Human output is colored only when its stream is a terminal that takes ANSI color (`TERM` is not `dumb`; on Windows, a console with virtual terminal processing) and `NO_COLOR` is unset or empty: in the human diff, `+` lines green, `-` lines red, `~` and `>` lines yellow; diagnostic severities, `error` red and `warning` yellow; and `ruralz dev tap` statuses, 2xx and 3xx green, 4xx yellow and 5xx red. JSON, files and pipes are never colored.

### Diff JSON compatibility

This document owns compatibility of `ruralz.diff.v1`, shaped by the [Configuration model](../architecture/02-configuration-model.md#diff-semantics): changes are additive only, and consumers MUST ignore unknown members. Field operations stay `add`, `remove`, `replace` and `move`, with zero-based positions; a changed meaning needs `ruralz.diff.v2`. `from` and `to` carry `digest`, the full `sha256:<64 hex>`, beside `revision`, so automation never trusts a 12-character prefix.

| Member | Contents |
|---|---|
| `format` | `ruralz.diff.v1` |
| `from`, `to` | `revision`, the source's JSON member (`bundle`, `dump` or `admin`; none for a Revision), `digest`, and `environment` when the sides name two Environments |
| `environment` | The one Environment either side names; absent when they name none or two |
| `resources` | Changed resources: `kind`, `name`, `change` (`modified`, `added`, `removed`), `source` when known, `impact`, `flags` when set (`capabilityGrant`), and `ops` for a modified one; `[]` without changes |
| `resources[].ops` | `op`, `path` (strings, integers and single-member objects such as `{"name": "x"}` or `{"item": "GET"}`), `from` and `to`: the values of `remove`, `replace` and `add`, or the positions of `move` |
| `effective` | `route`, `phase`, `leg` for an upstream leg, `op` (`add`, `remove`, `move`), `policy`, `filterClass`, and `after` unless the Policy is first; `[]` without changes |
| `summary` | `changed`, `added`, `removed`, `modified`, `routeChainsChanged`, `impact` |

### Exit codes

Exit codes never change once released. `ruralz bundle validate` and `ruralz bundle diff` both support `--output json`; `ruralz bundle diff` keeps the Configuration model rule (0 no changes, 1 changes, 2 errors).

| Code | Meaning | Examples |
|---|---|---|
| 0 | Success with nothing to report | Valid Bundle, warnings included; no diff; every case passed; `--wait` reached `complete`; `rollout start` created a Rollout |
| 1 | A negative result | Diff with changes; error diagnostic or audit finding; failed case; `--wait` ended `rolled-back` or `failed`; `plugin build` compile error; `--api-version` conversion that changed a Revision |
| 2 | No result | Usage error, unreadable input or diff source, `no Environment in FILE`, unresolved `rev-<12 hex>`, authentication or RBAC denial, `RZ-CP` error or admin problem document, an expired admin deadline, missing step-up, a `--digest` that is not the shown record's, a prompt answered with no, `--wait` timeout, a held revert rejected during `--wait`, `node drain` `--timeout`, unsupported platform, local `ruralzd` that refused the Bundle, was not ready in time or exited, no verified lock holder, a provider count `ai calibrate` could not get, an internal error, which is a panic of the command and goes to standard error with its stack |
| 3 | Waiting on a person | `--wait` reached `paused`; `rollout start` held for approval (`RZ-CP-006`) |
| 130 | Interrupted by SIGINT, 128 plus its number | Ctrl-C during `ruralz dev run`, `ruralz dev tap` or `--wait` |
| 143 | Ended by SIGTERM, 128 plus its number | A process manager or `kill` stopping `ruralz dev run`, `ruralz dev tap` or `--wait` |

An invalid Bundle is 1 for `validate`, `render`, `build`, `push`, `export` and `audit`, whose result is validity, and 2 for `diff`, whose result is a difference, for `import`, whose result is the Bundle it writes, for `ai models`, whose result is the list, and for `ai calibrate`, whose result is the ratios; `ruralz dev run` keeps watching an invalid first render instead. A valid one that the local `ruralzd` refuses is 2, for `ruralz dev run` and `ruralz test run --bundle`. Warnings never change the code; with `--output json`, server errors print their problem document. `ruralz control serve` passes the signals it gets on to its replica and ends with that replica's code, never 130 or 143.

## Open questions

| ID | Question | Options | Owner | Blocking? |
|---|---|---|---|---|
| OQ-cli-and-api-surface-1 | Should pack section 12 register `ruralz.test.v1`? | (a) Register it (proposed); (b) Keep the format defined by this document alone | cli-and-api-surface | No |
| OQ-cli-and-api-surface-4 | How does `ruralz node drain` reach a remote Control-mode Node? | (a) A Control Stream drain message behind a `nodes/{nodeId}/drain` action; (b) Local SIGTERM only (current); (c) Pod deletion only | control-plane-and-gitops | No |
| OQ-cli-and-api-surface-5 | May an API token satisfy step-up, so pipelines can approve? | (a) No (current); (b) A short-lived approval token per record | security-and-identity | No |
| OQ-cli-and-api-surface-18 | How does `ruralz bundle import openapi` map a document to a Bundle, and which limits bound its input? | (a) As built: a Gateway `edge` with one `http` listener on 8080; one Upstream per scheme, host and port of the first absolute server; one Route per operation, its path the server path joined with the operation's, exact, template or regex, named after `operationId`; files `ruralz.yaml`, `upstreams/` and `routes/`, or a one-file Bundle on standard output; one Bundle load's limits (current); (b) one Route per path item with all its methods; (c) import into an existing Bundle directory, adding Routes and Upstreams beside its `ruralz.yaml` | cli-and-api-surface | No |
| OQ-cli-and-api-surface-19 | Should the import also generate Policies from the document? | (a) Routes and Upstreams only (current); (b) also a `validation.json-schema` Policy per operation with a JSON request body, its schema bundled into one draft 2020-12 document, a 3.0 schema converted (proposed); (c) (b), plus auth Policies from security schemes where the document names their issuer or key location | cli-and-api-surface | No |
| OQ-cli-and-api-surface-21 | What else does `ruralz bundle export` describe? | (a) As built: no servers, responses or security, query parameters for a fixed GraphQL operation and a gRPC method alone, header fields for the former alone, and no Route `match.hosts` (current); (b) servers from the listeners and exact Route hosts, security schemes from the chain's auth Policies, and a default response per operation (proposed); (c) (b) with query parameters from a new Route field | cli-and-api-surface | No |
| OQ-cli-and-api-surface-22 | Are the audit rule names, their severities and the finding forms right? | (a) As built: the rules and severities of [Bundle audit](#bundle-audit), every rule finding but `plugin-enforcing-open` and `plugin-pool-small` a warning, findings in the diagnostic forms (current); (b) a configurable severity per rule | cli-and-api-surface | No |
| OQ-cli-and-api-surface-23 | How does the audit report unused Plugin grants and compiled-code accounting, which need the artifact? | (a) An `--online` flag on `ruralz bundle audit` that fetches each Plugin artifact as `ruralz bundle validate --online` does (proposed); (b) only the online stage reports them | wasm-plugin-system | No |
