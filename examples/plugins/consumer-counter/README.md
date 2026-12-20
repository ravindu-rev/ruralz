# consumer-counter

An example Plugin, in Go (TinyGo) and Rust: it counts each Consumer's requests on a State Store key, in a window that starts at the Consumer's first request and lasts `windowSeconds`, and answers the count in `x-consumer-count`. In `onRequestHeaders` it increments the key the Consumer's name gives and keeps the count in the request's context; in `onResponse` it sets the header. A request without a Consumer, or one the State Store cannot count, passes without the header. The Gateway needs a State Store, and an authentication Policy, such as `auth.api-key`, runs before it.

Build it with the Go PDK:

```bash
cd go && tinygo build -target=wasip1 -buildmode=c-shared -o consumer-counter.wasm .
```

or with the Rust PDK, from `examples/plugins`:

```bash
cargo build --release --target wasm32-unknown-unknown
```

Push the module to an OCI registry as a signed Plugin artifact, then name its digest in `spec.image`. The Plugin and a Policy using it; `clock.read` and `random.read` serve only the Go build's TinyGo runtime:

```yaml
apiVersion: ruralz/v1alpha1
kind: Plugin
metadata:
  name: consumer-counter
spec:
  image: ghcr.io/acme/ruralz-plugins/consumer-counter:1.0.0@sha256:0000000000000000000000000000000000000000000000000000000000000000
  abi: ruralz.plugin.v1
  phases: [onRequestHeaders, onResponse]
  capabilities: [consumer.read, state.write, context.use, response.headers.write, log.write, clock.read, random.read]
  configSchema:
    type: object
    additionalProperties: false
    properties:
      windowSeconds:
        type: integer
        minimum: 1
        maximum: 86400
---
apiVersion: ruralz/v1alpha1
kind: Policy
metadata:
  name: count-requests
spec:
  type: plugin
  plugin: consumer-counter
  failureMode: open
  config:
    windowSeconds: 60
```
