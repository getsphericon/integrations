# Bird SMS

Settings version 1 uses the workspace's region (`region`, `us1` or `eu1`), an API key with the scopes
`sms:write` and `workspace:read` (`apiKey`), and the signing secret of a webhook endpoint
(`webhookSecret`). A key that names the other region is refused without a request. A sender is a number
or short code, an alphanumeric sender ID or a messaging profile (`senderKind`, `from`), with the message
`category`, `marketing` unless set.

The delivery callback URL of a send is not passed to Bird: it signs a per-message URL with a secret
that cannot be read before it is rotated, and sends opt-outs to endpoints only. Register the callback
URL as a workspace webhook endpoint for `sms.delivered`, `sms.undelivered`, `sms.failed`,
`sms.rejected`, `sms.expired`, `sms.received` and `sms_suppression.created`. The endpoint sees the whole
workspace, so reports of messages the caller did not send are returned too. `VerifyCallback` checks the
Standard Webhooks signature, any one of several during a rotation, within five minutes. A keyword or
carrier suppression is returned as an opt-out, a manual one is ignored. `sms.undelivered` is returned as
undelivered and may be followed by a delivered report. Bird records keyword opt-outs for some countries
only. A send to a manually suppressed number is refused as opted out too: Bird's code does not tell the two
apart.

The account is identified by its region, since Bird's dashboard docs show the workspace id nowhere, so a
key of another workspace in the same region is not noticed as another account. `CheckConnection` returns
the workspace id as `account_id`. Bird gives no balance to a workspace key. [Bird webhooks](https://bird.com/docs/guides/webhooks)

Logo: [source](https://avatars.githubusercontent.com/u/8026118?s=128&v=4)
