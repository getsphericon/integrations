# Pusher Beams mobile push

Settings version 1 uses an instance ID (`instanceId`), its secret key (`secretKey`) and a webhook secret of
your own (`webhookSecret`). There are no sender settings. `SendMobilePush` publishes to one authenticated
user, over APNs and FCM only; `to` is the user ID the app signs in to Beams with, at most 164 bytes. Beams
takes no idempotency key.

The app must handle two keys of a notification's custom data: `link`, the address to open on a tap, and
`image_url`, the picture to show. With an image the adapter also sets `aps.mutable-content` for an iOS
notification service extension and `notification.image` for FCM.

The webhook is a required setup step: Beams accepts a send to a person with no device and says so only in
`v1.PublishToUsersAttempt`. `VerifyCallback` checks the HMAC-SHA1 of the raw body in `Webhook-Signature` and
rejects a `metadata.created_at` more than an hour off. `users_no_devices` becomes a `DROPPED` notice with a
destination failure, `users_gateway_failed` `UNDELIVERED`, an acknowledgement `DELIVERED` and an open
`CLICKED`. Handing a notification to the gateway is not reported; acknowledgements and opens need iOS SDK
1.3.0 or Android SDK 1.4.0. Beams documents no read-only call with the secret key, so there is no
connection check.
[Pusher Beams webhooks](https://pusher.com/docs/beams/reference/webhooks/)

Logo: [source](https://avatars.githubusercontent.com/u/739550?s=128&v=4)
