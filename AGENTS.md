# AGENTS.md

This Go module owns provider adapters, manifests and the versioned Protobuf executor contract.
Keep adapters stateless. Callers retain control of consent, queues, credentials at rest,
retries and delivery records.

Each provider is one package under `providers/<name>/`, with its own tests, `testdata/` and `README.md`. What concerns
one provider is written there: the root README holds the rules of all of them and lists none.
A provider's tests run each call embedded and through `integrationstest.Remote`.

Run Go builds, vet, lint and tests through `heavy --`, on the packages the change touches
(`heavy -- go test ./providers/<name>/...`); CI runs them on the whole module.
Run live tests only upon explicit request. Follow the
documented opt-in command in the provider's README.

Edit `proto/` and regenerate its Go stubs with `mise run generate`. Never edit `gen/` by hand. Version provider settings
independently of the RPC package. Preserve the distinction between definite refusal and
unknown acceptance. Keep secrets and message content out of errors and logs.
