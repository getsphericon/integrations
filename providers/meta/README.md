# WhatsApp through Meta

The `meta` provider sends approved WhatsApp marketing templates through Meta's Cloud API, on the
[`libs/whatsapp`](https://github.com/getsphericon/sphericon/tree/main/libs/whatsapp) client, and takes the
account's webhooks. In Meta's app dashboard, create a system user token with the
`whatsapp_business_messaging` and `whatsapp_business_management` permissions, copy the app ID and app secret,
and choose a verify token. Then set the callback URL under WhatsApp, Configuration to the caller's public
route and subscribe to `messages` and `user_preferences`. Answer the subscription request by passing the
original GET URL to `VerifyCallback`: the adapter returns the challenge bytes.

One account is one Meta app (`accessToken`, `appId`, `appSecret`, `verifyToken`). Each sender of it is a
business phone number with its `phoneNumberId` and the `messagingAccountId` of its WhatsApp Business account.
These are settings version 2; version 1 kept the number in the account and is not read.

`WhatsAppExecutor.SendWhatsApp` sends one template to one E.164 number, always on the Marketing Messages API:
Meta refuses a template of another category, and there is no fallback to `/messages`. A transport error or a
5xx leaves acceptance unknown, so never replay it.

| Meta's error code | Diagnostic |
| --- | --- |
| 0, 190 | `UNAUTHORIZED` |
| 3, 10, 200 to 299 | `FORBIDDEN` |
| 368, 131005, 131031, 131037, 131042, 131045, 133006, 133010 | `SENDER_REFUSED` |
| 132001, 132015, 132016, 134100, 134101, 134102 | `TEMPLATE_UNAVAILABLE` |
| 4, 80007, 130429, 131048, 131056, 131057 | `THROTTLED` |
| 131050 | `MARKETING_STOPPED` |
| 130472, 131049, 131066 | `RECIPIENT_LIMITED` |
| 130403, 130497, 131021, 131026 | `RECIPIENT_UNREACHABLE` |
| any other | `INVALID_MESSAGE` |

## Connection check

Without sender settings, `CheckConnection` reads only who the access token belongs to (`/me`).

With a sender's `use_settings` it reads the number. `WHATSAPP_SEND` is available when the number is connected.
A refusal of the token or its permissions takes access away; a refusal of the number, its WhatsApp Business
account or its payment leaves access available and the feature unavailable.

- `FeatureCheck.send_quota.per_second` is the number's [throughput](https://developers.facebook.com/docs/whatsapp/cloud-api/overview#throughput):
  1000 for the level `HIGH`, else 80. Meta's reference lists no level names, so `HIGH` is not from it, and a
  number shared with the WhatsApp Business app, limited to 20, is not told apart.
- `send_quota.per_day` is the messaging limit, the people the business portfolio may write to first within 24
  hours, which its numbers share. An unlimited or unknown tier reports none.

## Webhooks

Pass the signed POST bytes and `X-Hub-Signature-256` header unchanged to `VerifyCallback`. It returns
delivery notices (delivered, read, failed) and `WhatsAppUpdate`s for inbound text, quick-reply button taps,
marketing stop or resume changes and changes of a person's identifiers. The adapter stores nothing. The caller
maps a STOP, a stop request in a button or a marketing preference change to consent. Deduplicate by `event_id`.

One webhook can hold changes for several numbers of the account, so every item names its own by Meta's phone
number id: `business_phone_number_id` of an update and `whatsapp.business_phone_number_id` of a notice.

A person is named by their number, their business-scoped user id and parent user id, each only when Meta sends
it. A notice carries the number as `destination` and the ids in `whatsapp`. A failed status of a message sent to
a number has no user id. A failed status with a code of the table above also has that diagnostic in
`whatsapp.diagnostic`.

A change of identifiers is `number_changed` (Meta's `user_changed_number`) or `user_id_changed`
(`user_changed_user_id`). The update's `phone` is the number the person had, when Meta names it, its `user_id`
and `parent_user_id` are the new ids, and the change holds the previous ids and `new_phone`, empty when Meta
withholds it.

An entry that cannot be used, such as a status without a message id or a preference that names nobody, is
skipped. A known member of an unexpected shape makes the whole webhook `MALFORMED`.
[WhatsApp Cloud API](https://developers.facebook.com/docs/whatsapp/cloud-api)

## Deployment option

`meta.endpoint`: an HTTP(S) URL in place of `https://graph.facebook.com`, without an API version, for a controlled
fixture.

Logo: a generated green mark, not Meta's logo
