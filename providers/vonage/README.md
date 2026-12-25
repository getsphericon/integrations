# Vonage

The `vonage` manifest advertises outbound SMS. Settings version 1 takes an API key and API secret
for account authorization and a separate approved sender ID or number. Supply the recipient and
message body with each send. Vonage accepts E.164 numbers with digits only. The adapter strips a
leading plus sign before sending them. [Vonage Messages API](https://developer.vonage.com/en/api/messages)

- **Accepted** carries the provider message ID and means Vonage queued the SMS for delivery.
- **Refused** carries a diagnostic and a failure kind for a definite rejection.
- **Unconfirmed** means the executor cannot establish acceptance. A send with an RPC error or
  expired deadline also has unknown acceptance. Never replay or fall back after these outcomes.

The executor caps sends at 15 seconds and honors shorter caller deadlines. The HTTP adapter
does one POST and stops at redirects.

## Delivery callbacks

Enable signed Messages API webhooks on the account and copy its signature secret into the caller's
credential store. A send can pass the caller's public route URL in `delivery_callback_url`. Vonage
uses it for that message's v1 status updates. [Vonage Messages API](https://developer.vonage.com/en/api/messages)

Receive the HTTP request in the caller and pass the original URL, method, headers and bytes to
`CallbackExecutor.VerifyCallback` with the account's `apiKey` and `signatureSecret`. The adapter
verifies the JWT and payload hash and returns normalized SMS delivery notices. The caller persists
verified facts, correlates each notice to the sender and provider message ID, and answers the
provider. A remote executor serves this operation over the existing authenticated gRPC connection.

## Live test

Vonage's Messages API Sandbox covers
other channels. Its SMS path uses the real endpoint and the account may be charged. To send
one real test SMS to a number you control, set `VONAGE_API_KEY`, `VONAGE_API_SECRET`,
`VONAGE_SMS_FROM` and `VONAGE_SMS_TO`, then explicitly run
`go test -tags live ./providers/vonage -run '^TestLiveVonageSMS$' -count=1`. [Vonage Messages API Sandbox](https://developer.vonage.com/en/messages/concepts/messages-api-sandbox)

## Deployment option

`vonage.endpoint`: an HTTP(S) URL in place of the production endpoint, for a controlled fixture.

Logo: [source](https://avatars.githubusercontent.com/u/2683897?v=4&s=96)
