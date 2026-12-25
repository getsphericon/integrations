# OneSignal

Register `onesignal.New(nil)` and use `MobilePushExecutor.SendMobilePush`. The account is the `appId` of
the app, its app API key `apiKey`, and `webhookToken`, a random string the customer chooses. There are no
sender settings. `to` is the External ID the customer's app gives OneSignal. An https link opens as the
launch URL, another scheme as the app URL, and the image is set for iOS and Android. Liquid in the title,
text and addresses reaches the person as written. A send has no idempotency key and is never repeated.
Only an answer with a message id is acceptance: a person with no subscribed device is refused with
`FAILURE_KIND_DESTINATION`. Only the apps of the person are addressed (iOS, Android, Huawei and Amazon), not
their browsers. The connection check reads the app and does not prove push is configured.

Events come from an [Event Stream](https://documentation.onesignal.com/docs/en/event-streams) that the
customer adds in the dashboard with the body from the setup steps. Event Streams are not signed, so the
stream sends `Authorization: Bearer <webhookToken>`. Received (delivered; needs a paid OneSignal plan and
their SDK), clicked, failed and unsubscribed (dropped) are read; each speaks of one device of the person,
and sent is ignored. OneSignal reports no opt-out of a push and gives no failure code. It keeps a
message for 30 days, and a later event without the message id is ignored. Each plan limits the events of a
month. OneSignal documents no escaping in the event body, so an External ID with a quote or a backslash may
make that person's events unreadable.

Logo: [source](https://onesignal.com/favicon-96x96.png)
