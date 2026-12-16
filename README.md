# Sphericon Integrations

A stateless Go module for running provider adapters in-process or on a gRPC executor.
The caller owns credentials, consent, delivery records and retry decisions. The executor
receives only the configuration and message necessary for the operation.

## Embedded use

Register the providers your process should expose. Use the same executor interface for discovery
and sends.

```go
import (
    "github.com/getsphericon/integrations"
    integrationv1 "github.com/getsphericon/integrations/gen/integration/v1"
    "github.com/getsphericon/integrations/vonage"
)

registry := integrations.NewRegistry()
if err := registry.Register(vonage.New(nil, "")); err != nil {
    return err
}

var executor integrations.Executor = registry
result, err := executor.SendSMS(ctx, &integrationv1.SendSMSRequest{
    ProviderId: vonage.ID,
    ApiKey:     apiKey,
    ApiSecret:  apiSecret,
    From:       approvedSender,
    To:         recipient,
    Body:       message,
})
```

## Standalone use

Register the same providers in a server process. Given a listener and a `*tls.Config` with a server
certificate, a client CA and `ClientAuth: tls.RequireAndVerifyClientCert`, register the reusable
service and serve it.

```go
server := grpc.NewServer(grpc.Creds(credentials.NewTLS(serverTLS)))
integrations.RegisterServer(server, registry)
return server.Serve(listener)
```

In the calling process, give `grpc.NewClient` the client certificate, server trust roots and expected
server name through `grpc.WithTransportCredentials(credentials.NewTLS(clientTLS))`. Pass the
connection to `integrations.NewRemote` to get the same `integrations.Executor`. The listener is for
trusted operator network access. Keep request payloads out of RPC debug logs, traces and metrics.

## Manifest and send contract

Discover registered manifests with `ListProviders` through either executor. Each manifest gives a
stable Provider ID, display name, supported capabilities, settings version and documentation URL.
The settings version identifies the stored configuration format independently of the RPC package
version. The v1 wire contract lives in [executor.proto](proto/integration/v1/executor.proto).

The `vonage` manifest advertises outbound SMS. Settings version 1 takes an API key and API secret
for account authorization and a separate approved sender ID or number. Supply the recipient and
message body with each send. Vonage accepts E.164 numbers with digits only. The adapter strips a
leading plus sign before sending them. [Vonage Messages API](https://developer.vonage.com/en/api/messages)

- **Accepted** carries the provider message ID and means Vonage queued the SMS for delivery.
- **Refused** carries a safe diagnostic code and a failure kind for a definite rejection.
- **Unconfirmed** means the executor cannot establish acceptance. A send with an RPC error or
  expired deadline also has unknown acceptance. Never replay or fall back after these outcomes.

The executor caps sends at 15 seconds and honors shorter caller deadlines. The HTTP adapter
does one POST and stops at redirects.

## Tests

`go test ./...` runs both executors against local fixtures. Vonage's Messages API Sandbox covers
other channels. Its SMS path uses the real endpoint and the account may be charged. To send
one real test SMS to a number you control, set `VONAGE_API_KEY`, `VONAGE_API_SECRET`,
`VONAGE_SMS_FROM` and `VONAGE_SMS_TO`, then explicitly run
`go test -tags live . -run '^TestLiveVonageSMS$' -count=1`. [Vonage Messages API Sandbox](https://developer.vonage.com/en/messages/concepts/messages-api-sandbox)

Licensed under the [Elastic License 2.0](LICENSE).
