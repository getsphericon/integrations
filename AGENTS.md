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

A test handles JSON as values, with `internal/jsontest`, and joins none as text. A document that holds a value of the
test is built with `jsontest.Of`: `%q` quotes as Go does, not as JSON. A recorded sample is changed with `jsontest.Edit`,
which fails when there is nothing to change: a `strings.Replace` that finds nothing leaves the test with the wrong body.
A document is compared with `jsontest.Same`, or decoded, and never searched as text. A query is built with `url.Values`,
or an address is written whole. Text stays text where the bytes are the point: a body that is malformed or oversized on
purpose, and a signed one that is tampered with. The ast-grep rule `no-json-as-text-in-tests` finds the joined, replaced
and searched text (`mise run check:ast`); where the bytes are the point and it still objects, the line above says so:
`// ast-grep-ignore: no-json-as-text-in-tests`, with the reason.

A test asserts with testify: `require` where the rest of the test would panic or mean nothing without it, `assert`
otherwise, one fact to an assertion, and never `require` in the handler of a server. An expected error is named
(`ErrorIs`, `ErrorContains`). Two kinds of value are not testify's: a Protobuf message is compared with `cmp.Diff` and
`protocmp.Transform()`, since `assert.Equal` tells equal messages apart, and JSON with `jsontest.Same`, since `JSONEq`
rounds large numbers. `providers/tally` shows both rules in use.

A loop whose whole body builds a list or a map from another is a call of `samber/lo` (`Map`, `Filter`, `FilterMap`,
`KeyBy`, `Uniq`, `OmitByValues` for the fields that are set), and of `slices` or `maps` where the standard library has it.
A loop that returns early, handles an error or does several things stays a loop, and so does one whose caller or test
tells nil from an empty list, since `lo` gives the empty one.

Run Go builds, vet, lint and tests through `heavy --`, on the packages the change touches
(`heavy -- go test ./providers/<name>/...`); CI runs them on the whole module.
Run live tests only upon explicit request. Follow the
documented opt-in command in the provider's README.

Edit `proto/` and regenerate its Go stubs with `mise run generate`. Never edit `gen/` by hand. Any change of a `.proto`
file, a comment too, makes an executor and a caller built before it refuse each other, so leave `proto/` alone in a fix
of an adapter. A removed field leaves no `reserved` line. Version provider settings independently of the contract.
Preserve the distinction between definite refusal and unknown acceptance. Keep secrets and message content out of
errors and logs.
