# AGENTS.md

This Go module owns provider adapters, manifests and the Protobuf executor contract.
Keep adapters stateless. Callers retain control of consent, queues, credentials at rest,
retries and delivery records.

The root package is the contract alone: `Provider`, `Executor`, the interfaces of the operations and their bounds.
`executor/` runs the adapters (the registry, the remote client, the server, the checks of a manifest), and `warehouse/`
describes the tables of a Warehouse feed. An adapter imports the contract and never `executor`,
nor another adapter: what two of them need goes to a package of `internal/`. `easement.yml` holds the boundaries
(`mise run check:arch`).

Each provider is one package under `providers/<name>/`, with its own tests, `testdata/` and `README.md`. What concerns
one provider is written there: the root README holds the rules of all of them and lists none.
A provider's tests run each call embedded and through `integrationstest.Remote`.

Run Go builds, vet, lint and tests through `heavy --`, on the packages the change touches
(`heavy -- go test ./providers/<name>/...`); CI runs them on the whole module.
Run live tests only upon explicit request. Follow the
documented opt-in command in the provider's README.

Edit `proto/` and regenerate its Go stubs with `mise run generate`. Never edit `gen/` by hand. Any change of a `.proto`
file, a comment too, makes an executor and a caller built before it refuse each other, so leave `proto/` alone in a fix
of an adapter. A removed field leaves no `reserved` line. Version provider settings independently of the contract.
Preserve the distinction between definite refusal and unknown acceptance. Keep secrets and message content out of
errors and logs.
