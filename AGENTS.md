# AGENTS.md

This Go module owns provider adapters, manifests and the versioned Protobuf executor contract.
Keep adapters stateless. Callers retain control of consent, queues, credentials at rest,
retries and delivery records.

Run `go test ./...` for the local HTTP and gRPC contract tests. When available, use `heavy --`
to run shared Go builds and tests. Run live tests only upon explicit request. Follow the
documented opt-in command in the README.

Edit `proto/` and regenerate its Go stubs. Never edit `gen/` by hand. Version provider settings
independently of the RPC package. Preserve the distinction between definite refusal and
unknown acceptance. Keep secrets and message content out of errors and logs.
