# WhatsApp through Meta

The `meta` provider sends approved WhatsApp templates through Meta's Cloud API and takes the
account's webhooks. In Meta's app dashboard, create a system user token with the
`whatsapp_business_messaging` permission, copy the app secret and the sending number's ID, and
choose a verify token. Then set the callback URL under WhatsApp, Configuration to the caller's
public route and subscribe to `messages` and `user_preferences`. Answer the subscription request by
passing the original GET URL to `VerifyCallback`: the adapter returns the challenge bytes.

`WhatsAppExecutor.SendWhatsApp` sends one template to one E.164 number. A marketing template goes to
the Marketing Messages API and a utility template to the Messages API. Pass the category the
template was approved under. A transport error leaves acceptance unknown, so never replay it.

Pass the signed POST bytes and `X-Hub-Signature-256` header unchanged to `VerifyCallback`. It returns
delivery notices (delivered, read, failed) and `WhatsAppUpdate`s for inbound text, quick-reply
button taps and marketing stop or resume changes. The adapter stores nothing. The caller maps a
STOP, a stop request in a button or a marketing preference change to consent. A person may be
identified only by `user_id` when WhatsApp withholds the phone number. Deduplicate by `event_id`.
[WhatsApp Cloud API](https://developers.facebook.com/docs/whatsapp/cloud-api)

## Deployment option

`meta.endpoint`: an HTTP(S) URL in place of the production endpoint, for a controlled fixture.

Logo: a generated green mark, not Meta's logo
