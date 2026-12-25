# Plivo SMS

Settings version 1 uses the Plivo dashboard's Auth ID and Auth Token
(`authId` and `authToken`) for the account and an approved number, short code, or alphanumeric
sender ID (`from`) for the SMS use. Supply one destination in international format per message.
[Plivo Send Message API](https://docs.plivo.com/docs/messaging/api/message/send-a-message)

Supply the public HTTPS delivery callback URL with each send. Pass the original callback URL,
HTTP method, form body, `X-Plivo-Signature-V2` and `X-Plivo-Signature-V2-Nonce` headers, and
the account's Auth Token to `VerifyCallback`. It returns terminal delivery notices keyed by the
provider message UUID. The caller correlates notices to its outbound messages and deduplicates
them before acknowledging the callback. Plivo's signature covers the callback URI and nonce,
so serve callbacks over HTTPS and keep their signature headers out of logs.
[Plivo SMS callback signatures](https://www.plivo.com/docs/messaging/concepts/signature-validation)

## Deployment option

`plivo.endpoint`: an HTTP(S) URL in place of the production endpoint, for a controlled fixture.

Logo: [source](https://www.plivo.com/favicon/apple-touch-icon.png)
