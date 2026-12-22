# Receive-only adapter scaffold

Copy this directory to start an adapter. Update the Go package and generator
import path, then customize the manifest, signature scheme and JSON mapping in
`adapter.go`. Register the adapter in your own executor. The manifest supplies
the setup instructions and the settings schema used by the application.

- Use `webhookhmac` for HMAC-SHA256 over the original body. The scheme supports
  hex and standard Base64 digests, with an optional fixed prefix. It also
  supports a timestamp header signed as Unix seconds, a dot and the body.
  Set a positive tolerance for that scheme. Verification checks freshness,
  while the delivery ID lets the caller handle retries. Set the adapter's
  `Now` function to a fixed time when testing timestamped golden fixtures.
- In `callbackkit.Mapping`, field paths give one key per JSON object level.
  Map the whole delivery or select an array of records. Operations are
  emitted in record order and in the declared order within each record.
  Choose stable delivery and message IDs from the signed payload.
- Save request and expected response objects in `testdata/`. The golden
  harness uses [protobuf JSON](https://protobuf.dev/programming-guides/json/),
  so raw bytes such as the body and header values use Base64. Capture the
  original signed bytes and use fixture-only secrets. The harness compares
  the entire response through the registry and through gRPC.
- Run `heavy -- go generate ./examples/receiveonly` after you change the
  manifest, substituting your package path after copying. Commit the generated
  [setup page](SETUP.md) alongside the manifest change.
- Declare the settings versions you read and the one the caller writes, as the module's
  [Settings versions](../../README.md#settings-versions) section describes.
