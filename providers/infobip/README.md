# Infobip

## Infobip SMS

Settings version 1 uses the account's base URL (`baseUrl`), an API key (`apiKey`) with the
`sms:message:send` scope and, for callbacks, the secret of HMAC authentication settings
(`webhookSecret`). The adapter accepts only a bare lowercase host under `api.infobip.com` or a regional
one, so the key goes nowhere else. Infobip signs a delivery report of a send only when a notification profile for its
URL uses HMAC authentication with `HMAC_SHA_256`; replies come through an SMS subscription with the same
profile and a resource filter with the sender's number. A reply is returned whatever sender it was sent
to.

`VerifyCallback` checks `X-Hub-Signature` over the raw body. Infobip signs no time, so deduplicate by
`event_id`. A batch with reports and replies returns both. `CheckConnection` returns no `account_id`, since Infobip names no account, and the balance
when the key also has `account-management:manage`.
[Infobip webhooks](https://www.infobip.com/docs/developer-resources/api-fundamentals/webhooks)

## Infobip WhatsApp

The Infobip provider also sends approved WhatsApp marketing templates from the same account. The API key needs the scope
`whatsapp:message:send`; the WhatsApp use has one setting, `from`, the number of the WhatsApp sender.

Infobip has one endpoint for templates and routes marketing ones itself.

Named body and header parameters are sent as Infobip's named ones. Its URL button takes a value only, so a
`parameter_name` on a button is refused before the call.

Infobip's buttons have no index: it takes them in the order the template registered them. The adapter sends the URL
buttons sorted by index. A template that also has quick-reply buttons needs an entry with a payload for each of
them, which the contract does not carry; Infobip's docs do not say what it answers when they are missing, so do
not use such templates. A document header is named after the last segment of its link (`document.pdf` without one),
because Infobip requires a file name.

A send takes no delivery callback URL: every report comes from a WhatsApp subscription with the delivery, seen,
inbound message and marketing subscription update events, signed by the same notification profile as for SMS.
Delivery reports do not say which Channel they belong to, so a caller sets `use` of the callback request to
`CAPABILITY_WHATSAPP_SEND` for the WhatsApp sender's address; without it the callback is read as SMS. The adapter
reads delivery and seen reports, text replies, template quick replies and marketing stop or resume. Other message
types are ignored. A person known only by a business-scoped id has `user_id` and no phone. A marketing notice has
no id, so its event id is made of the sender, the person, the status and the time.

A refused send carries only a message status, so the template and marketing-stop reasons arrive in delivery
reports, as failure kinds, and not as send diagnostics. EC_ACCOUNT_ISSUE and EC_PROVIDER_BILLING_ERROR stay
unclassified.
