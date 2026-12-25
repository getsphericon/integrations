# Telnyx SMS

Settings version 1 uses an API key (`apiKey`) and the account's public key (`publicKey`). A sender is
a number or short code, an alphanumeric sender ID with its messaging profile (`messagingProfileId`),
or a messaging profile with a number pool (`senderKind`, `from`). A send carries the delivery callback
URL; set the messaging profile's inbound webhook to it to receive replies. That webhook serves every
number of the profile, so a reply is returned whatever sender it was sent to.

`VerifyCallback` checks the Ed25519 signature in `Telnyx-Signature-Ed25519` over `Telnyx-Timestamp` and
the raw body, and rejects a timestamp more than five minutes off. `CheckConnection` returns the
organization of the account's messaging profiles as `account_id`, and its balance.
[Telnyx messaging webhooks](https://developers.telnyx.com/docs/messaging/messages/receiving-webhooks)
