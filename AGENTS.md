# AGENTS.md

This Go module owns provider adapters, manifests and the versioned Protobuf executor contract.
Keep adapters stateless. Callers retain control of consent, queues, credentials at rest,
retries and delivery records.

Each provider is one package under `providers/<name>/`, with its own tests, `testdata/` and `README.md`. What concerns
one provider is written there: the root README holds the rules of all of them and lists none.
A provider's tests run each call embedded and through `integrationstest.Remote`.

The full `mise run check` and `go test ./...` are CI's job, on every pull request and push to `main`. Before
landing, run locally only what the change touches: `go vet`, `golangci-lint run` and `go test` on the changed
packages and those that import them (`heavy -- go test ./providers/<name>/...`), and for a change in `proto/`
also `buf lint proto` and `mise run gen`. Run Go builds, vet, lint and tests through `heavy --`.
Run live tests only upon explicit request. Follow the
documented opt-in command in the provider's README.

Edit `proto/` and regenerate its Go stubs with `mise run gen`. Never edit `gen/` by hand. Version provider settings
independently of the RPC package. Preserve the distinction between definite refusal and
unknown acceptance. Keep secrets and message content out of errors and logs.
