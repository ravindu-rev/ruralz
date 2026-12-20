# hmac-auth

An example Plugin, in Go (TinyGo) and Rust: in `onRequestBody` it verifies the request's HMAC-SHA256 signature with a key the Node holds, so the key never enters guest memory. A client sends `x-signature-timestamp`, the Unix time in seconds, and `x-signature`, the hexadecimal HMAC-SHA256 of `<timestamp>.<body>`; a timestamp more than `toleranceSeconds` away from the Node's clock, a missing header or a wrong signature gets 401.

Build it with the Go PDK:

```bash
cd go && tinygo build -target=wasip1 -buildmode=c-shared -o hmac-auth.wasm .
```

or with the Rust PDK, from `examples/plugins`:

```bash
cargo build --release --target wasm32-unknown-unknown
```

Push the module to an OCI registry as a signed Plugin artifact, then name its digest in `spec.image`. The Plugin and a Policy using it, whose `key` holds the raw HMAC secret through a `secretRef`; `random.read` and `log.write` serve only the Go build's TinyGo runtime:

```yaml
apiVersion: ruralz/v1alpha1
kind: Plugin
metadata:
  name: hmac-auth
spec:
  image: ghcr.io/acme/ruralz-plugins/hmac-auth:1.0.0@sha256:0000000000000000000000000000000000000000000000000000000000000000
  abi: ruralz.plugin.v1
  phases: [onRequestBody]
  capabilities: [request.headers.read, request.body.read, crypto.use, clock.read, response.send, random.read, log.write]
  configSchema:
    type: object
    required: [key]
    additionalProperties: false
    properties:
      key:
        x-ruralz-key: {algorithm: HS256, operations: [hmac]}
      toleranceSeconds:
        type: integer
        minimum: 1
        maximum: 3600
---
apiVersion: ruralz/v1alpha1
kind: Policy
metadata:
  name: signed-requests
spec:
  type: plugin
  plugin: hmac-auth
  filterClass: auth
  failureMode: closed
  config:
    key: {secretRef: {provider: file, name: /etc/ruralz/secrets/hmac-key}}
    toleranceSeconds: 300
```
