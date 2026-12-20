# header-rewrite

An example Plugin, in Go (TinyGo) and Rust: in `onRequestHeaders` it sets the request header its Policy names to the Policy's value, replacing any value the client sent. A name the Node refuses to write, such as `Host` or a framing header, cannot decide, so the Policy's `failureMode` applies.

Build it with the Go PDK:

```bash
cd go && tinygo build -target=wasip1 -buildmode=c-shared -o header-rewrite.wasm .
```

or with the Rust PDK, from `examples/plugins`:

```bash
cargo build --release --target wasm32-unknown-unknown
```

Push the module to an OCI registry as a signed Plugin artifact, then name its digest in `spec.image`. The Plugin and a Policy using it; the Rust build needs only `request.headers.write` and `log.write`, and the Go build's TinyGo runtime also reads the clock and the random source:

```yaml
apiVersion: ruralz/v1alpha1
kind: Plugin
metadata:
  name: header-rewrite
spec:
  image: ghcr.io/acme/ruralz-plugins/header-rewrite:1.0.0@sha256:0000000000000000000000000000000000000000000000000000000000000000
  abi: ruralz.plugin.v1
  phases: [onRequestHeaders]
  capabilities: [request.headers.write, log.write, clock.read, random.read]
  configSchema:
    type: object
    required: [name, value]
    additionalProperties: false
    properties:
      name:
        type: string
        pattern: "^[!#$%&'*+.^_`|~0-9A-Za-z-]+$"
      value:
        type: string
---
apiVersion: ruralz/v1alpha1
kind: Policy
metadata:
  name: tenant-header
spec:
  type: plugin
  plugin: header-rewrite
  failureMode: closed
  config:
    name: x-tenant
    value: acme
```
