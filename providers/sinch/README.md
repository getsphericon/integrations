# Sinch SMS

The `sinch` adapter sends SMS through Sinch's Conversation API and reads the SMS channel of one app:
delivery reports, replies and opt-outs. Settings version 1 takes the account's `region` (`us`, `eu` or
`br`), `projectId`, `appId`, an access key (`keyId`, `keySecret`) and `webhookSecret`; the region,
project and app identify the account. The sender's `from` is a number, a short code or an alphanumeric
sender ID. Each operation takes its own OAuth token, so a send without a token is a definite refusal.

Add one webhook to the app with the sender's callback URL, a secret (`webhookSecret`) and the triggers
`MESSAGE_DELIVERY`, `MESSAGE_INBOUND` and `OPT_OUT`. A send does not pass `delivery_callback_url`:
Sinch signs a message's own callback with another secret, which only its API sets. A callback without
a valid signature of its body, nonce and timestamp is refused, and so is one signed more than a day
ago: Sinch states neither a tolerance nor how long it retries.

Sinch gives no error code with a refused send, so it never reads as an opted-out or invalid
recipient. Opt-outs are reported only with consent management enabled on the app. The connection check
reports no balance.

Logo: [source](https://avatars.githubusercontent.com/u/7583088?s=128&v=4)
