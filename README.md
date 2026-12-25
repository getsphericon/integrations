# Sphericon Integrations

A stateless Go module for running provider adapters in-process or on a gRPC executor.
The caller owns credentials, consent, delivery records and retry decisions. The executor
receives only the configuration and message necessary for the operation.

## Embedded use

Use the bundled catalog for the same providers as the standalone executor. The executor
interface serves discovery and sends.

```go
import (
    "github.com/getsphericon/integrations"
    "github.com/getsphericon/integrations/catalog"
    integrationv1 "github.com/getsphericon/integrations/gen/integration/v1"
)

registry, err := catalog.New(catalog.Options{})
if err != nil {
    return err
}

var executor integrations.Executor = registry
result, err := executor.SendSMS(ctx, &integrationv1.SendSMSRequest{
    ProviderId: "vonage",
    SettingsVersion: 1,
    Credentials: map[string]string{"apiKey": apiKey, "apiSecret": apiSecret},
    Settings: map[string]string{"from": approvedSender},
    To:         recipient,
    Body:       message,
})
```

Use `catalog.Options` for transport policy and endpoint overrides. Its zero value keeps the
adapters' defaults. A custom executor can assemble a different set with
`integrations.NewRegistry` and the individual adapter constructors.

To add a bundled provider, create a package under `providers/` with its adapter, manifest,
fixtures, contract tests and a saved example of each [settings version](#settings-versions) it
reads. Add its constructor once in `catalog.New` so embedded callers
and the daemon serve it. Custom deployments can supply additional external providers to
`catalog.New`. The factory rejects duplicate provider IDs and advertised capabilities whose
operations the adapter lacks.

## Standalone use

A release tag versions both the Go module and the Linux `amd64` and `arm64` container image.
Developers can choose a version with `go get github.com/getsphericon/integrations@v0.3.0`.
Operators can run the matching `ghcr.io/getsphericon/integrations:v0.3.0` image or install
`go install github.com/getsphericon/integrations/cmd/integrationsd@v0.3.0`.

```sh
docker run --rm --stop-timeout 40 -p 127.0.0.1:8443:8443 \
  --mount type=bind,source="$PWD/tls",target=/tls,readonly \
  ghcr.io/getsphericon/integrations:v0.3.0 \
  -tls-cert /tls/server.pem -tls-key /tls/server-key.pem -client-ca /tls/client-ca.pem
```

The daemon defaults to `:8443` and requires a server certificate chain, private key and client CA bundle.
Give the container's UID `65532` read access to the mounted files. Use a server certificate with a DNS
name or IP address that matches the client's target and issue each authorized client a client-authentication
certificate from the configured CA. Keep the listener on a trusted operator network. Set `-listen` to use a
different address.

On `SIGTERM` the daemon reports `NOT_SERVING` to the standard gRPC health service, tells its clients
it is going away, finishes the calls it has and stops, after 35 seconds at the latest. Give the
process manager at least that long (`--stop-timeout` in Docker, `terminationGracePeriodSeconds` in
Kubernetes).

### Several copies

The daemon keeps no state, so run as many copies as you need. A client that balances over them, as
Sphericon does, takes one host and port whose name resolves to the address of every copy: a
Kubernetes [headless Service](https://kubernetes.io/docs/concepts/services-networking/service/#headless-services)
(`clusterIP: None`), or a DNS name with one A or AAAA record per copy. A Service with a cluster IP
hides the copies behind one address, and each client stays with one of them. Give every copy a
server certificate for that name.

A gRPC client resolves a name again only when a connection closes, so the daemon closes each one
after a minute (`-max-connection-age`), letting the calls on it finish. A client therefore finds a
new copy within about a minute, plus the time DNS takes to publish it. Restart copies one at a time.
When a restarted copy comes up at a new address, as a Kubernetes Pod does, leave two minutes before
the next one (`minReadySeconds: 120` on a Deployment).

A copy whose machine is lost closes no connection. A client finds that out by pinging, as Sphericon
does every 10 seconds, and the daemon allows a ping every 5.

Supply deployment options as a JSON object using `-provider-options`, for example
`-provider-options '{"telegram":{"apiURL":"http://bot-api:8081"}}'`. For embedded use, pass the same
JSON to `catalog.Options.ProviderOptions`. Each process uses defaults for omitted options. Keep
Provider account credentials in the calling application.

| Provider | Option | Default and override |
| --- | --- | --- |
| `telegram` | `apiURL` | Telegram's public Bot API. Set an HTTP(S) base URL for an operator-run Bot API server. |
| `twilio` | `endpoint` | Twilio's public REST and Messaging Services APIs. An HTTP(S) base URL override can serve both APIs. |
| `smtp` | `allowPrivateHosts` | `false`. Customer relays must use public hosts and ports 25, 465, 587 or 2525. Set `true` only where callers may reach private hosts and arbitrary ports. Also applies to the SMTP-based Mailgun and Postmark adapters. Brevo, Mailjet, Resend, SendGrid, SMTP2GO and SocketLabs have fixed relays. |
| `meta`, `plivo`, `vonage` | `endpoint` | The Provider's production endpoint. Set an HTTP(S) URL for a controlled fixture. |

Endpoint options omit credentials, query strings and fragments. Malformed and unrecognized options
stop startup and their values are excluded from the error.

To host the service in your own Go server, build the registry with `catalog.New`. Set up
`serverTLS` with a server certificate, a client CA and
`ClientAuth: tls.RequireAndVerifyClientCert`, then serve the executor.

```go
server := grpc.NewServer(grpc.Creds(credentials.NewTLS(serverTLS)))
integrations.RegisterServer(server, registry)
return server.Serve(listener)
```

In the calling process, give `grpc.NewClient` the client certificate, server trust roots and expected
server name through `grpc.WithTransportCredentials(credentials.NewTLS(clientTLS))`. Pass the
connection to `integrations.NewRemote` to get the same `integrations.Executor`.
To run [several copies](#several-copies) of your server, register the standard
[health service](https://pkg.go.dev/google.golang.org/grpc/health), call its `Shutdown` before
`GracefulStop`, and set `keepalive.ServerParameters.MaxConnectionAge`. Set
`keepalive.EnforcementPolicy` to a `MinTime` of 5 seconds with `PermitWithoutStream`: by default
gRPC closes the connection of a client that pings more than once in 5 minutes, as Sphericon does.
The listener is for trusted operator network access. Keep request payloads out of RPC debug logs, traces and metrics.

## Manifest and send contract

Discover registered manifests with `ListProviders` through either executor. Each manifest gives a
stable Provider ID, display name, supported capabilities, settings version and documentation URL.
A manifest can also declare its description, maturity and multiple categories for catalog filters.
A category is an `id` and an English `title`: a client translates the ids it knows and shows the title
of any other. An adapter that fits a bundled category takes it from the root package, such as
`integrations.CategoryCRM()`. Registration refuses a malformed or repeated id and an empty title.
Clients may ignore optional capabilities. A client must block setup when it
does not understand a required capability. Account and per-use JSON Schemas describe settings
for client-owned controls when present. A use schema is keyed by its Protobuf capability name.

Use `setup_instructions` for an introduction and `setup_sections` for ordered steps. Render each
title and body as plain text. Choose controls from the capabilities and schemas independently of
that text. An HTTP workflow can declare an empty `data_source` section with setup instructions. It needs no account,
authorization or executable operation. See `providers/workflows` for examples.

A store using OAuth declares its account identifier as one required string in the account schema.
The property name identifies that account in check credentials and callback settings. Return the optional delivery identifier
in `Orders.delivery_id` after verifying the callback. Callers still compare the order facts since
a delivery identifier can come from an unsigned header.

`OAuth` with `verify_callback` checks the callback of an authorization as the exchange does, without
exchanging its code: nothing is sent to the Provider and no token is returned. Only
`callback_verified` says it passed. Use it to decide something about the account, such as whether it
is connected already, before an exchange that can retire the tokens issued earlier. A Provider that
does not sign its callback answers `UNSUPPORTED`.

### Callback headers

`request_headers` of the manifest names every header the adapter reads of any callback of the
Provider, email events included; a plain SMTP relay declares those of all its inbound adapters. Pass
these and `Content-Type`, unmodified, and no other. The registry drops any other header before the
adapter sees it, so an adapter's tests fail on a header it forgot to declare. Registration, and the
remote client's `ListProviders`, refuse a malformed or repeated name, `Cookie`, `Set-Cookie`,
`Proxy-Authorization`, `Forwarded`, `X-Forwarded-*`, `X-Original-Forwarded-For`, `X-Real-IP`,
`True-Client-IP`, `CF-Connecting-IP`, `X-Client-IP` and `X-Amzn-Oidc-*`. `Authorization` is allowed:
some Providers authenticate their webhooks with it.

### What a callback and a read return

- An SMS webhook answers with `sms`, which holds delivery notices and replies together. `opted_out`
  on a reply is the Provider's own verdict that it took the reply as an opt-out, set for Telnyx's and
  Twilio's `STOP` answers, and for the opt-outs that Bird and Sinch report as events of their own, with no
  text and no message id. Record the opt-out when it is true, and still read your own keywords
  when it is false.
- A Notification reference holds no personal data in `kind`, `id` and `delivery_id`. What the callback
  said and a later read cannot tell goes in `facts`, at most 16 KiB, with whom it is about in
  `person` by email address and phone number; facts that hold no more than a service's id of someone
  name no `person`. Keep `facts` sealed, pass it back unchanged, and drop the reference on an erasure
  of that person.
- `verification_settings` in a subscription's answer are settings the service made, such as a signing
  secret. Seal them with the subscription, use them over the reception settings to verify callbacks of
  that address and pass them back. Keep them when the answer has an `issue` too. They are secrets:
  keep them out of logs and telemetry. `previous_parameters` lists every set of parameters asked for
  since the last success, each once, and the request is at most 256 KiB.
- `account_id` of a connection check is the account the Connection is bound to. An adapter whose
  credentials reach several answers for that one while they still reach it.
- An order is the paid order as it stands now, with `updated_at`, `cancelled_at` and `refunds`. An
  adapter keeps no state and does not say what is new: compare it with what you know. Line quantities
  are decimal strings. Both executors refuse an order without `updated_at`, with a refund without an id
  or a positive amount, or with a quantity that is not positive.
- An import page names a record the adapter could not return as `skipped`, with its reason.

`CAPABILITY_HOOK_SETUP` advertises hook inspection, registration, and release for an account or
sender. `InspectHook` reads the configured URL and reports whether a separate configuration holds
the route. Treat a foreign URL as sensitive and show only its ownership. `ConfigureHook` checks
ownership again before it sets or clears a URL. Registering an already-matching URL keeps it. To
rotate an address, supply the old address as `previous_url`. Release clears only the expected
address. Inspect again after an interrupted write before offering a retry.

The registry requires both operations from each adapter advertising the capability. An adapter
without it leaves setup to the operator. An adapter with it returns `UNSUPPORTED` for an account
or sender that has no callback to set. Refusals can include the provider's numeric `error_code`.
The settings version identifies the stored configuration format independently of the RPC package
version. The v1 wire contract lives in [executor.proto](proto/integration/v1/executor.proto).

## Settings versions

A caller stores every account and sender with the settings version it wrote them in, and passes both
back unchanged with each operation. A manifest therefore declares two things:

- `settings_versions_read`: every version the adapter reads. Each operation that carries settings,
  callbacks included, accepts each of them, and the adapter translates it straight to its present
  form, not version by version. The registry refuses any other version.
- `settings_version`: the one version the caller writes, which is one of those read. The account and
  use schemas describe it.

**Raise the version** when a field is required, renamed or read differently: a value saved before
would otherwise be missing or mean something else. **Do not raise it** for a new optional field,
which the adapter treats as absent in what was saved before.

An adapter that reads more than one version also implements `SettingsMigrator`. `MigrateSettings`
translates the settings of an account or of one use from a version read into the version written, so
that the caller can fill an edit form and rewrite a stored row. It has no side effect at the
Provider, never changes the identity of an account and keeps every value it does not rename.

Add a version to those read in one release and make it the written one in a later release. Replicas
of the two releases, and a rollback of one release, then read every stored account.

Save an example of each version read in `testdata/settings/<provider_id>/v<version>.json`, with the
`account` settings and the `sender` settings as a caller stored them, and run one operation with each
through `integrationstest.SettingsVersions`. It runs embedded and over gRPC and fails when a declared
version has no example. Never edit the example of an old version: it stands for what callers hold.
`integrationstest.NewVersionedMail` is an adapter with two versions, for a caller's tests.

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

## Import streams

A Data source declares each Import stream in `import_streams` and implements `ImportStreamReader`.
`ReadImportPage` returns one page without changing anything at the service; the caller keeps the
checkpoint, the schedule and the records.

A stream whose service can list what changed in a period sets `reads_changes`. The caller then
reconciles it: it asks for the records changed from `window.updated_from` (inclusive) to
`window.updated_until` (exclusive), both RFC 3339, pages them with your checkpoint and overlaps each
period with the one before, so a record may be returned more than once. The registry refuses such a
period for a stream that does not declare it. Without it, a Member imports the stream again to get
later changes.

`reconcile_interval` says how often the changes should be read again. Choose what suits the
service's limits and how late its data may be. It is a default: the caller may hold it above a floor
of its own, and picks an interval when you declare none. Only a stream with `reads_changes` may
declare it, and registration refuses one that does not. `integrationstest.ChangingFeed` is a test
adapter whose streams read changes.

`integrationstest.ManagedSupportDesk` is a test adapter for a caller's tests of subscriptions that
return a secret, references with facts, a bound account, skipped records and refunded orders.

## RPC compatibility

The Go module tag, RPC package version and provider settings versions evolve independently.
The contract is not yet stable: a release may change the wire contract and the generated client API, so
the app and the executor upgrade together. CI lints the schema with Buf.

## Tests

`go test ./...` runs both executors against local fixtures. Vonage's Messages API Sandbox covers
other channels. Its SMS path uses the real endpoint and the account may be charged. To send
one real test SMS to a number you control, set `VONAGE_API_KEY`, `VONAGE_API_SECRET`,
`VONAGE_SMS_FROM` and `VONAGE_SMS_TO`, then explicitly run
`go test -tags live ./providers/vonage -run '^TestLiveVonageSMS$' -count=1`. [Vonage Messages API Sandbox](https://developer.vonage.com/en/messages/concepts/messages-api-sandbox)

Licensed under the [Elastic License 2.0](LICENSE).

## Vonage delivery callbacks

Enable signed Messages API webhooks on the account and copy its signature secret into the caller's
credential store. A send can pass the caller's public route URL in `delivery_callback_url`. Vonage
uses it for that message's v1 status updates. [Vonage Messages API](https://developer.vonage.com/en/api/messages)

Receive the HTTP request in the caller and pass the original URL, method, headers and bytes to
`CallbackExecutor.VerifyCallback` with the account's `apiKey` and `signatureSecret`. The adapter
verifies the JWT and payload hash and returns normalized SMS delivery notices. The caller persists
verified facts, correlates each notice to the sender and provider message ID, and answers the
provider. A remote executor serves this operation over the existing authenticated gRPC connection.

## Plivo SMS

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

## Twilio SMS

Supply the Account SID and Auth Token for callback verification. An optional API key pair
can authorize API calls. List numbers or Messaging Services before choosing a sender.
For reply-capable senders, claim the resource before changing the webhook. The manifest
advertises `CAPABILITY_HOOK_SETUP`: `ConfigureHook` points a number's incoming
webhook, or a Messaging Service's incoming webhook and status callback, at the caller's URL, and
`InspectHook` reads the number's `SmsUrl` or the service's `InboundRequestUrl`, held when an
application, a Messaging Service, a fallback URL or a method other than POST answers a number, or
when a service's numbers take inbound. An alphanumeric sender has no callback and answers
`UNSUPPORTED` to both. Forward the
public URL, form bytes and Twilio signature unchanged. The caller applies consent changes
only after verification. See [Twilio setup](https://getsphericon.com/docs/integrations/twilio).

## Telegram

Use a dedicated bot. Verify the bot identity on token rotation and check webhook ownership
before releasing a binding. The caller stores the webhook secret and routes verified updates
to the correct conversation. See [Telegram setup](https://getsphericon.com/docs/integrations/telegram).

## WhatsApp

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

## 360dialog WhatsApp

Register `dialog360.New(nil)` and use `WhatsAppExecutor.SendWhatsApp`. The account is `phoneNumber`, the sending
number in international format with its plus, the number's `apiKey`, and `webhookSecret`, the 360dialog
account's platform secret. There are no sender settings. The key selects the number, so the connection
check reports a key of another number than `phoneNumber`, when 360dialog's answer names the number.

Marketing templates go to `/marketing_messages`, utility ones to `/messages`. The template body, webhook envelope and
error codes are those of Meta's Cloud API.

Webhooks are verified by `x-360dialog-signature`, the hex HMAC-SHA256 of the raw body keyed with the platform secret.
The signature carries no time. There is no verification challenge. The customer sets the webhook URL in the Hub: hook
setup is not offered, since 360dialog documents no call that releases a webhook. Some refusals carry no code, and an
unrecognized one stays unclassified. 360dialog documents marketing stop and resume events only for coexistence numbers.

## Mobile push

`MobilePushExecutor.SendMobilePush` sends one notification through a push service the customer's app
already uses. `to` is the customer's own id of the person, which their app gives the service's SDK, so
no device token passes through the module. The link is an https address or a deep link of the app's own
scheme, and the image is an https address. A transport error leaves acceptance unknown, so never replay
it.

A service that knows the person has no subscribed device refuses the send with
`FAILURE_KIND_DESTINATION`. One that learns it later accepts the send and reports a delivery notice with
`DELIVERY_STATUS_DROPPED` and the same failure kind. `DELIVERY_STATUS_CLICKED` is a tap the service
reports: a deep link cannot pass through the caller's own redirect.

## OneSignal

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

## Pusher Beams mobile push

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

## Shopify

The OAuth application requests `read_customers` and `read_orders` together. Keep authorization
state, the store identity, encrypted tokens and import checkpoints in the caller.

The `orders` stream and the webhooks report each order that was paid, with a financial status of
`paid`, `partially_refunded` or `refunded`, as it stands now. A `partially_paid` order, a deposit or one
an edit added to, is reported once money of it was returned or it was cancelled. The total is the money
received before refunds (`totalReceivedSet`): the order's total price would keep what an edit added and
removed again, and count what a deposit leaves to be paid. A line's quantity is the units that stand:
those an edit removed are gone, and a refund takes none away. A refund's amount is the sum of its
successful refund transactions in the shop currency. A refund with a pending transaction is not
reported yet, and one that returned no money is none. Amounts are written without trailing zeros.

The `orders` topic keeps `orders/paid` and `orders/updated` webhook subscriptions; setting it again adds
what an earlier subscription lacks. A webhook states no order, as its body says neither what was
received nor which units an edit removed. It returns a Notification reference holding the order's id,
and `ResolveNotification` reads the order as the import does. Shopify answers for the orders of the
last 60 days unless the app has `read_all_orders`, so a later change of an older one is ignored as not
found. The import names a paid order the contract cannot hold, and a customer without a readable id, as
`skipped`; a line the contract cannot hold is left out.

Historical reads and live callbacks describe the same purchase: compare them by store and order ID
before applying effects. See
[Shopify setup and order coverage](https://getsphericon.com/docs/integrations/shopify).

## HubSpot

The account is a HubSpot service key (`serviceKey`) with the scopes `crm.objects.contacts.read` and
`crm.schemas.contacts.read`. `CheckConnection` returns the Hub ID as `account_id`, which stays the
same when the key is rotated. The `contacts` stream reads every contact, or those changed in a
period, with the lifecycle stage, the owner's ID and the account's own properties. A text longer than
1,024 bytes is left out. A phone number in international format is preferred to one that is not, which
is returned as typed.

A contact who opted out of all email is `UNSUBSCRIBED`, with the time of the opt-out. To learn who
subscribed, name the subscription type that means marketing email in the stream's `subscriptionType`
parameter and add the scope `communication_preferences.read`. HubSpot answers for one contact at a
time, so such a page takes several seconds. A subscription that HubSpot records on a legitimate
interest or a contract is reported as no answer: the person did not give it.

## Meta Lead Ads

A Connection is one Facebook Page: its ID (`pageId`) and a system user token (`accessToken`) with
`leads_retrieval`, `pages_show_list`, `pages_read_engagement`, `pages_manage_metadata`,
`pages_manage_ads` and `ads_management`. The reception settings hold the ID and secret of the
customer's own Meta app. Subscribing to `leads` registers the app's webhook and installs the app on the
Page. Meta keeps one address per app for all of its Pages, so an app that already sends its Page events
elsewhere is answered as `SETUP_REQUIRED` and keeps its address.

A webhook names up to a thousand leads by ID, and each becomes a Notification reference of its own.
`ResolveNotification` reads the lead and its form, and returns an Identify by email and a `Lead Form
Submitted` Track with the ad and the other answers. A lead without an email address is ignored. Meta
answers for a lead it cannot load for a while as for a deleted one, so both are answered with an
`issue`, which leaves the lead to be read again.
Without access to the ads the lead comes without the names of its ad and campaign.

`ListConsentForms` lists the Page's active forms with the checkboxes of their custom disclaimer. The
Track carries the person's answer to each, with its wording. A checkbox ticked from the start is left
out of both, since it shows no choice of the person.

## Pipedrive

The account is the personal API token of a Pipedrive user (`apiToken`), which sees the people and
deals its user sees. `CheckConnection` returns the company's ID as `account_id`. The `persons` stream
reads every person, or those changed in a period, with their labels, the owner's ID and the company's
own fields. Pipedrive names a field by a hash, so its property is the field's label with the start of
the hash, such as `custom.lead_source_9dc80c`; renaming the field in Pipedrive renames the property. A
text longer than 512 bytes is left out. A
company with Campaigns also has a marketing status for each person, which comes without a time.

The `deals` topic creates one webhook, authenticated by the `webhookPassword` of the reception
settings. It reports Deal Created, Deal Stage Changed, Deal Won and Deal Lost, each about the deal's
contact person. One change of a deal is one event: a deal added as won is Deal Created, and one that
is won while it changes stage is Deal Won. The callback returns a Notification reference named by the deal, with what the webhook said of it
in `facts`, and `ResolveNotification` reads the person's email and the names of the stage and pipeline.
Pipedrive pauses a webhook that fails ten times and loses what happens in that half hour, and no
stream recovers it.

## Salesforce

The account is an external client app of the organization with the client credentials flow: its My
Domain (`domain`), `consumerKey` and `consumerSecret`. The app runs as a user the organization
chooses, and an import reads what that user may see. An adapter keeps no state, so each call opens a
session of its own. `CheckConnection` returns the organization's ID as `account_id`, and an import
stops when the app opens another organization.

The `contacts` and `leads` streams read every record, or those changed in a period, with a few of
Salesforce's own fields and the custom fields that hold one plain value, each under its API name, such
as `custom.Score__c`. A name longer than 40 characters, a long text area and a text longer than 512
bytes are left out. A converted lead goes on as the contact it became, in the `contacts` stream only, so
a caller that reads leads alone misses a later opt-out. Salesforce stamps a change before it is
committed, so a read of changes starts ten minutes before its period.

A record with Email Opt Out is `UNSUBSCRIBED`. An import stops with `SETUP_REQUIRED` when the user may
not read that field. To learn who agreed, name a checkbox of the organization's own in the stream's
`consentField` parameter: a checked one is `SUBSCRIBED`, an unchecked one is no answer, so clearing it
withdraws nothing. One of Salesforce's own, a formula and one checked by default are refused with
`SETUP_REQUIRED`. Salesforce keeps no time of either.

## Zendesk

The account is the `subdomain` of a Zendesk account and the identifier and secret of a confidential
OAuth client (`clientId`, `clientSecret`). Each operation takes a token of five minutes by the client
credentials grant, with the `users:read` scope to read and with `webhooks:read webhooks:write` to manage
the webhook. The token acts as the person who created the client, who must be an administrator. `CheckConnection` returns the subdomain as `account_id`, since
the API names no id of an account.

The `users` stream reads the end users with an email address or a phone number through the
incremental user export, without agents, deleted and suspended users. An end user with neither an email
address nor a phone number is returned as `skipped`. The export takes no end of a period, so a user
changed at or after it is left for the next read.

Subscribing to the `tickets` topic creates the webhook of the `Ticket created` and
`Ticket status changed` events at the address and returns the secret Zendesk signs it with as
`signingSecret` in `verification_settings`. Each repeat returns the secret again, activates a
deactivated webhook, creates a missing one and replaces one that does not send both events. A
subscription that ends removes the webhooks of its address alone. Once the secret is read it comes with
the answer even beside an issue, as when the replaced webhook cannot be deleted. A trial account has at
most ten webhooks, and one more answers `SETUP_REQUIRED`. `CheckConnection` marks the topic
unavailable when the client's allowed scopes leave the webhook ones out. The adapter reports Ticket Opened for a new ticket and Ticket Closed for one that becomes solved, or closed
without having been solved. `ResolveNotification` reads the requester, and ignores one who is not an
end user. Neither the subject nor any text of a ticket is kept.

A ticket merged into another is closed by Zendesk and tagged `closed_by_merge`; a closing that carries
the tag is not reported. Zendesk does not document whether the status event of a merge carries the tag
already.

## Intercom

The account is the access token of the workspace's own Intercom app (`accessToken`) and its `region`
(`us`, `eu` or `au`). The app needs to read users and companies, conversations and tickets.
`CheckConnection` returns the workspace's id as `account_id`.

The `contacts` stream reads the users and leads with an email address or a phone number through the
contact search, with the role as `custom.role`; one with neither is returned as `skipped`. One who unsubscribed from emails or marked one as spam
is unsubscribed; no one is subscribed. The search of a period is two days wider than the period on each
side, since Intercom documents its date filters both as exact and as cut to the day, and the answer is
cut to the period again, reaching ten minutes further back. Contacts are read newest first, and the read
ends at the first one older than that. Intercom gives no time of an unsubscription, so the caller dates
it as it imports it.

The Member subscribes the app to `conversation.user.created`, `conversation.admin.closed`,
`ticket.created` and `ticket.closed`, and saves the app's client secret as the `clientSecret` reception
setting. These report Conversation Opened, Conversation Closed, Ticket Opened and Ticket Closed, so a
conversation turned into a ticket is opened once as each. A conversation with several contacts and a ticket that is not a customer's are not reported.
Intercom sends no signed time beside the body, so a repeated delivery is told by the notification's id,
and no notification is refused for its age. A HEAD request, with
which Intercom checks an address, is answered without a signature.

## Telnyx SMS

Settings version 1 uses an API key (`apiKey`) and the account's public key (`publicKey`). A sender is
a number or short code, an alphanumeric sender ID with its messaging profile (`messagingProfileId`),
or a messaging profile with a number pool (`senderKind`, `from`). A send carries the delivery callback
URL; set the messaging profile's inbound webhook to it to receive replies. That webhook serves every
number of the profile, so a reply is returned whatever sender it was sent to.

`VerifyCallback` checks the Ed25519 signature in `Telnyx-Signature-Ed25519` over `Telnyx-Timestamp` and
the raw body, and rejects a timestamp more than five minutes off. `CheckConnection` returns the
organization of the account's messaging profiles as `account_id`, and its balance.
[Telnyx messaging webhooks](https://developers.telnyx.com/docs/messaging/messages/receiving-webhooks)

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

The Infobip provider also sends approved WhatsApp templates from the same account. The API key needs the scope
`whatsapp:message:send`; the WhatsApp use has one setting, `from`, the number of the WhatsApp sender.

Infobip routes marketing templates itself, so the template category changes nothing in the request.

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

## Bird SMS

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

## Sinch SMS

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

## AWS End User Messaging SMS

The account is an AWS region, an IAM user's access key (`accessKeyId`, `secretAccessKey`) and the ARN of one Amazon SNS
topic (`topic`). The sender is an `originationIdentity` (phone number, sender ID, pool ID or ARN), a `messageType`
(`PROMOTIONAL` by default, or `TRANSACTIONAL`) and a `configurationSet`: without one AWS publishes no delivery event.

The key needs these IAM actions:

- `sms-voice:SendTextMessage` to send;
- `sms-voice:DescribeAccountAttributes` to tell whether the account is in the SMS sandbox (optional: without it the
  connection check leaves this unsaid).

`sts:GetCallerIdentity`, which gives the account ID, needs no permission.

AWS takes no callback URL per message, so `delivery_callback_url` is not used. The customer points two sources at the
topic: the configuration set's SNS event destination (delivery events) and the number's two-way SMS setting (replies),
and subscribes the callback URL to the topic over HTTPS with raw message delivery off. The adapter returns the
`confirmation_url` of the subscription. Callbacks are verified by the SNS signature, the topic ARN and a signed
timestamp no older than 24 hours. The SNS `MessageId` is the event ID.

Only a final `TEXT_` event makes a delivery notice; `UNKNOWN` makes none. By default AWS
answers `STOP` and `HELP` itself, puts the person on its opt-out list and does not publish the reply, so the opt-out
is first seen when a later send is refused as opted out. With
[self-managed opt-outs](https://docs.aws.amazon.com/sms-voice/latest/userguide/opt-out-list-self-managed.html) on the
number or pool those replies are published (`opted_out` stays false), and answering and honoring them is the caller's
part. Carriers handle the opt-outs of US toll-free numbers.
There is no account balance and no send quota figure.

## Stripe

The account is a restricted API key (`apiKey`) that may read Customers, Products and Accounts.
`CheckConnection` returns the account's ID as `account_id`, with `:test` after it for a test key, so
that test data is never taken for live. The `customers` stream reads every customer. Stripe filters
them by creation and not by change, so the stream reads no changes, and it records no marketing
consent.

The customer's own webhook endpoint sends snapshot events, verified with its signing secret
(`signingSecret` of the reception settings). The events reported are Subscription Started,
Subscription Changed, Subscription Cancellation Scheduled, Subscription Canceled, Trial End
Approached, Invoice Paid and Payment Failed. A renewal is reported by its invoice alone, and an
invoice that asks for nothing is not reported. A subscription awaiting its first payment has not
started. A plan change made together with a scheduled cancellation is reported as the cancellation. A
trial that ends with the subscription paused reports nothing, and neither does resuming it, apart from
the invoices the resumption raises. A fact that happens once is identified by its object, and another
by its event. An import whose cursor Stripe refuses starts over from the first page. The callback returns a Notification reference named by the invoice or the subscription,
with what the event said in `facts`, which hold no personal data, and
`ResolveNotification` reads the customer's email and name and the product's name. An event of the other
mode than the key, or of a customer without an email address, is ignored. Objects are read with the
`Stripe-Version` the adapter is written against; an endpoint older than 2025-03-31 leaves
`currentPeriodEndsAt` and an invoice's `subscriptionId` out.

## Typeform

`providers/typeform` is a Data source that uses a personal token with `workspaces:read`, `forms:read`,
`responses:read` and `webhooks:write`, and the account's data center (`api.typeform.com`,
`api.eu.typeform.com` or `api.typeform.eu`). The account is the organization that owns its workspaces;
a token that sees several takes the `organizationId` account field, and without it stays with the
organization the check is given as `account_id`.

The `responses` topic takes the IDs of the forms to receive, at most 10. Each gets a webhook signed
with the caller's secret, tagged after the address. The webhook is removed from the forms
`previous_parameters` names and `parameters` no longer does; turning the topic off removes it from the
forms of both. Removals come first, so that a later failure leaves no dropped form sending. A form created later is received once its ID is added.

A completed response is a `Form Submitted` event about the person who answered the form's one email
question; a response to a form with none or with several is ignored, and hidden fields are not read.
The event carries the form's ID and title and the yes/no, number, date and choice answers under the
titles of their questions, not free text, files or payments. A response that answers a Legal, Yes/No
or Checkbox question is first a Notification reference, whose `id` is the response's, whose `facts`
hold the answers, names and times, and whose `person` names the email address and phone. Resolving it
reads the form for the question's description and whether it is required. Consent is reported only when the form was last updated before
the response landed, with the title, the description and the box label as the wording. Answers that
do not fit in the 16 KiB of `facts` are left out, and the event says `answersOmitted`; ticked consent
answers are never left out.

The `responses` Import stream reads past responses of the named forms as events with the same message
IDs as the live ones and without consent. A response without a submission time or an email address is
reported as `skipped` and invalid, and one of a form with several email questions as unrepresentable.

## Setup fields

Each account field of a bundled adapter has a `description` that says what the value is and where
to find it. Keep it to one or two sentences and put the steps in the guide at `documentation_url`.
Choose the kind of field by the values it takes:

- A closed list that rarely changes uses `oneOf` of `{"const": ..., "title": ...}`, one per value
  with the name shown for it, for example the region of a Mailgun account.
- A known list that can grow uses `examples`, and the caller also accepts any other value. SES
  regions work this way, since a compatible service may name its own. JSON Schema has no names for
  examples, so `x-labels` maps every value of `examples` to the name shown for it.
- Choices that depend on the account use `x-options` and `ListOptions`.
- Anything else is text, with a `pattern` where the format is fixed.

Every schema is JSON Schema 2020-12 and declares it in `$schema`. `default` fills in a new form and
is one of the offered values. `TestSetupFieldsExplainThemselves` checks these rules and compiles
each schema with a 2020-12 validator.

## SMTP

Register `smtp.New(smtp.Connection{}, false)` to send app-built MIME with
`EmailExecutor.SendEmail` in either execution mode. Supply the SMTP credentials
(`host`, `port`, and optionally `username` and `password`), the SMTP envelope,
and MIME bytes with CRLF line endings. The adapter preserves the MIME contents
and leaves DKIM, tracking, and Message-ID generation to the caller. A message can
contain up to 3 MiB of MIME, and the whole request must fit within 4 MiB. SMTP
relays may enforce a lower limit.

Mailgun and Postmark take no `host`. Mailgun takes a `region` (`us` or `eu`) and Postmark a
`messageType` (`broadcast` or `transactional`). `smtp.Host` returns the relay they select.

SMTP acceptance establishes no delivery, bounce, or complaint reporting.
SMTP on port 465 uses implicit TLS. Other public relays require STARTTLS.
The standalone server allows only public addresses and standard SMTP ports
(25, 465, 587, 2525). Only an embedded caller under operator control should allow
a private relay.

## Amazon SES

The Connection supplies a region, access key ID and secret access key. An optional HTTPS endpoint
supports compatible services. Private addresses and redirects are blocked. Sending settings
include the optional configuration set. SES receives raw MIME, including its existing headers
and signatures. An uncertain result must never be replayed.

Read-only inspection checks account quota and enforcement, configuration-set existence and
domain identity settings. A compatible service without the account call is checked without a
send quota, and no MAIL FROM records are recommended for any compatible endpoint. The executor
forwards no upstream error payload. Configure SNS signature verification for a specific topic,
or configure EventBridge event publishing with HTTP Basic authentication. Route the callback
through the application so it can persist verified delivery, bounce and complaint notices. A
verified SNS subscription confirmation asks the caller to confirm the subscription.

## SendGrid, Resend and Brevo

`smtp.NewSendGrid`, `smtp.NewResend` and `smtp.NewBrevo` send through each service's relay.
SendGrid takes a `region` (`global` or `eu`). SendGrid's and Resend's SMTP username is fixed, so
the account holds only an API key, with an `accountId` for SendGrid and a `domain` for Resend to
tell accounts apart.

Each reads its own delivery callbacks, and the plain SMTP adapter reads them too. SendGrid's are
verified with the webhook's ECDSA public key, Resend's with its Svix signing secret, and Brevo,
which signs nothing, with the HTTP Basic credential set on the webhook. A SendGrid callback, and
a batched one of Brevo, can carry more than one notice.

Resend replaces the Message-ID of a message. `SendEmail` therefore returns Resend's email id as
`message_id` when the relay's reply names it, and Resend's events are matched by that id. The
plain SMTP adapter does the same for `smtp.resend.com`. Opens and clicks are not reported: turn SendGrid's tracking off, and
ask Brevo to turn off its own.

## Mailjet, SMTP2GO and SocketLabs

`smtp.NewMailjet`, `smtp.NewSMTP2GO` and `smtp.NewSocketLabs` send through each service's relay. Mailjet's
login is the API key and its secret key; SMTP2GO's is an SMTP user; SocketLabs' is the SMTP credential of a
server or subaccount, with a `gateway` setting (`smtp` or `smtp-cx`) for the address shown beside it.
The plain SMTP adapter reads their callbacks too.

Mailjet and SMTP2GO sign nothing: their webhooks are held to a username and password (Basic authentication).
SocketLabs puts the webhook's Secret Key in every body, which is compared with `secretKey`. Opens, clicks
and unsubscribes are not reported, and Mailjet and SMTP2GO report no delays. A
permanent Mailjet bounce is hard only when its error is about the address or its domain. SMTP2GO's webhook must be set
to JSON and list `X-Sphericon-Origin` under its email headers. SocketLabs' complaint events may carry no
Message-ID.

## WooCommerce

The account is a store's address (`storeUrl`) and a REST API key (`consumerKey`, `consumerSecret`)
with Read/Write access; creating a webhook needs write. `CheckConnection` returns the normalized
host and path of the address as `account_id`, so a store in a subdirectory is its own account. It
cannot tell a read-only key: `SetTopicSubscription` answers that one with `PERMISSION_DENIED`. The
store needs WooCommerce 7.6 or newer and HTTPS on the standard port: an older one does not move an
order's time of change on a partial refund, so reconciliation would miss it. The key is sent in the
`Authorization` header only, never in the address.

A member types the address, so the adapter takes `catalog.Options.AccountHTTPClient`, by default a
client that refuses private addresses. It follows no redirect, reads at most 16 MiB of an answer and
reports an answer that is not JSON as temporarily unavailable.

The `customers` stream reads the registered customers; WooCommerce cannot list those changed in a
period, and guests appear in orders only.

The `orders` stream and the webhooks report each order that was paid, one with a payment date, as it
stands now, its refunds and cancellation included. An order in the trash is left out, as the store's
list does not show it, and so is a `failed` one, which can be paid again. The total is the order's own,
with tax and shipping after discounts, which a refund does not change and an edit of the order does. A
refund is one of the order's refunds that returns money. The import reads when each was made, one more
request for an order with refunds; a webhook does not carry it and gives the order's `updated_at`, as
both do for a cancellation, whose time WooCommerce does not keep. A line's unit price is its price
before discounts, with tax when the store's prices include it; a line sold by weight keeps its
fractional quantity, and one without a positive quantity or a readable price is left out. A paid order
with a currency, total, time or refund the contract cannot hold is `skipped` in the import and ignored
in a webhook. Lines carry the product and variation ids and no SKU: the API reads it from the product as
it is now, so changing it would restate a past order.

Cash on delivery is paid when the order is completed, and stays paid when it is refunded or cancelled
afterwards; bank transfer and cheque are paid when the store moves the order on from on hold. A third-party offline gateway cannot be recognized: if it moves
an unpaid order to processing, WooCommerce dates it paid and it is reported.

`CheckConnection` also reads the site's own addresses from the REST API index, without the key, and
answers `SETUP_REQUIRED` when the typed address is neither of them, such as one without the site's
`www`.

The `orders` topic creates the `order.created` and `order.updated` webhooks, signed with the
`webhookSecret` of the reception settings, as WooCommerce has no topic for a paid order. The second
also delivers refunds and cancellations. A delivery's id is a digest of the order it carries. No consent
is reported.

## BigCommerce

The account is a store's hash (`storeHash`) and the access token of a store-level API account
(`accessToken`) with the Customers and Orders scopes read-only; webhooks need no scope of their own.
`CheckConnection` returns the store hash as `account_id`. The adapter takes
`catalog.Options.HTTPClient`, sends the token to `api.bigcommerce.com` only, follows no redirect and
reads at most 4 MiB of an answer.

The `customers` stream reads the registered customers and then the newsletter's subscribers who signed
up on the storefront, which alone are reported `SUBSCRIBED`, under the id `subscriber-<id>`. The list
keeps no refusal, so nobody is reported unsubscribed, and a sign-up at checkout or one the store added
is no answer, as the store can tick the checkout's box for the shopper.

The `orders` stream and the webhooks report each order money was received for, as it stands now: a
payment status of captured, paid or (partly) refunded. A payment taken outside BigCommerce leaves no
payment status, and such an order counts once it is `Completed`, (partly) `Refunded` or money of it was
returned. One cancelled cannot be told from one never paid, so a paid one that is cancelled with nothing
returned is left out, and its cancellation is not reported. An order set to `Refunded` with no refund
recorded is reported without one. An archived, incomplete or declined order is left out. An order's time is that of its creation, as
BigCommerce keeps none of payment. The total is the one before store credit and gift certificates, in
the currency the shopper paid in. Refunds carry their own times and leave out declined payments; a cancellation gives the order's time
of change. Each order takes a request for its lines, so a page holds ten.

The `orders` topic creates the `store/order/created`, `store/order/updated` and
`store/order/refund/created` webhooks, which send the `webhookSecret` of the reception settings back in
the `X-Webhook-Secret` header. A callback names the order only, and `ResolveNotification` reads it. A
delivery's id is a digest of the body. BigCommerce turns a webhook off after two days of failed
deliveries or 90 days without events; setting the subscription again turns it on. A store lists only
the webhooks of the API account that asks, so turn the topic off before replacing the account, or delete
the old one.

## Magento and Adobe Commerce

The account is the store's base URL (`storeUrl`) and the four values of an integration: `consumerKey`,
`consumerSecret`, `accessToken` and `accessTokenSecret`, given the Orders (View), Credit Memos and
Customers resources. Magento has no read-only Customers resource; the adapter only reads. Requests are
signed with OAuth 1.0a (HMAC-SHA256), as an integration's token alone as a Bearer token is off by
default since 2.4.4. `CheckConnection` returns the normalized host and path of the address as
`account_id`. Adobe Commerce as a Cloud Service, which has no integrations, is not supported.

A member types the address, so the adapter takes `catalog.Options.AccountHTTPClient`, by default a
client that refuses private addresses. It follows no redirect and reads at most 16 MiB of an answer.

The store is only read: Magento Open Source has no webhooks. Both streams read the records changed in a
period by `updated_at`, paged by entity id. A customer the store marks as subscribed to the newsletter
is reported `SUBSCRIBED`; otherwise no answer is reported, as Magento says the same of one who
unsubscribed and one who never subscribed. A change of the subscription alone does not move the
customer's `updated_at`, so only a full import sees it.

The `orders` stream reports each order whose money the store holds or held: paid in full, paid for all
that a cancellation left, or paid in part and then refunded. Its time is that of its creation, as the
order keeps none of payment. Amounts are in the store's base currency. The total is the money received,
with tax and shipping after discounts, and, in Adobe Commerce, what store credit and gift cards paid;
the lines are the units not canceled. Refunds are the credit memos in the refunded state, with their own
times. A configurable product is one line with the chosen variant's product id.

## Chargebee

The account is the `site` name, the part of the address before `.chargebee.com`, and a read-only API key
(`apiKey`) that may read transactional data and the product catalog. The site needs Product Catalog 2.0.
`CheckConnection` returns the site name as `account_id`, so a test site is an account of its own, and renaming
the site changes the account. A site with Product Catalog 1.0 is `SETUP_REQUIRED`. The
`customers` stream reads every customer, or those changed in a period. Chargebee records no marketing
consent.

The customer's own webhook (API version v2) sends events, authenticated with basic authentication of the
customer's choice (`username` and `password` of the reception settings). Chargebee signs nothing and states
no time of sending, so a replayed event passes; it keeps its id. The events reported are Subscription
Started, Subscription Changed, Subscription Cancellation Scheduled, Subscription Canceled, Trial End
Approached (six days ahead), Invoice Paid and Payment Failed. An event names its site only by an internal ID,
so it is not checked against the account: a test site's webhook with the live source's address and password
would be recorded as live, and each source needs a password of its own. An invoice covered wholly by credits
is not reported. A renewal is reported by its payment alone.
A reactivated subscription is Subscription Started. A payment that leaves its invoice open is not Invoice
Paid. The statuses are `trialing`, `active`, `paused` and `canceled`, one that will not renew being
`active` with `cancelsAt`. The callback returns a Notification reference with what the event said in
`facts`, and the person's email beside them; `ResolveNotification` reads the plan of the item price.

## Paddle

Paddle Billing, not Paddle Classic. The account is an API key (`apiKey`) that may read Account, Customers,
Subscriptions and Subscription history, and read and write Notification settings; a key in the old format,
without `pdl_`, is not taken. `CheckConnection` returns the seller's ID as `account_id`, with `:sandbox`
after it for a sandbox key. The `customers` stream reads every active customer. Paddle does not filter them
by change, so the stream reads no changes. A customer who ticked the marketing box of Paddle Checkout is
`SUBSCRIBED`; any other has no answer. A key without `subscription_history.read` or without
`notification_setting.write`, which `CheckConnection` learns from the key's own permissions, imports but cannot
turn the topic on. A key Paddle does not take is `INVALID_CREDENTIALS`, though Paddle answers it with 403.

The `billing` topic keeps one notification destination at the address and returns its secret key, which
verifies the `Paddle-Signature` header. The events reported are Subscription Started, Subscription Changed,
Subscription Cancellation Scheduled, Subscription Canceled, Invoice Paid and Payment Failed. Paddle sends no
notice that a trial is about to end. A transaction of nothing and one without a customer are not reported.
A transaction paid wholly by credit is Invoice Paid. Pauses and resumptions are not reported. A destination
that also receives simulated events is replaced. An update says nothing of what was before and comes with
every renewal, so `ResolveNotification` reads the subscription's history around it, takes the newest entry of
an item or a cancellation no later than the update, and ignores an update that has none. While an update of the
last five minutes has no entry dated near it, it is read again (`TEMPORARILY_UNAVAILABLE`).

## Recurly

The account is a private API key (`apiKey`) and the `region` of the site, `us` or `eu`. `CheckConnection`
returns the site's ID as `account_id`, and a key that lists no site or several is `SETUP_REQUIRED`; a sandbox is a site of its own. The `customers` stream reads every
account, or those changed in a period. Recurly records no marketing consent.

The customer's own webhook endpoint sends JSON webhooks, verified with its secret key (`signingSecret` of
the reception settings) from the `recurly-signature` header. XML webhooks are not signed and are refused.
The events reported are Subscription Started, Subscription Changed, Subscription Cancellation Scheduled,
Subscription Canceled (when it expires), Trial End Approached, Invoice Paid and Payment Failed. Invoice Paid
comes from `charge_invoice.paid`, and from `invoice.closed` for an invoice issued before the site had credit
invoices. A webhook
names no more than an object (its `id` is the object's, so a delivery is identified by the event, the object
and the event's time), so `ResolveNotification` reads it, and the properties are as of that read
(`properties_as_of`). A subscription that is to start later is not reported when it does, and neither are
pauses. A reactivation is Subscription Changed. Recurly's subscription says no billing interval, so
`interval` is left out.

## Calendly

`providers/calendly` is a Data source that uses a personal access token (`accessToken`) with
`users:read`, `organizations:read`, `scheduled_events:read`, `webhooks:read` and `webhooks:write`. The
token of an organization owner or admin reads the whole organization, and `account_id` is the
organization's id. Any other member's token reads that member's meetings, and `account_id` is the
user's id. A connection keeps the scope of its `account_id` when the member's role changes: a member
made an admin still reads their own meetings, and an organization's connection whose member lost the
role is `PERMISSION_DENIED`. A token of another account is `INVALID_CREDENTIALS`. Turning a topic
off removes the webhook from whichever scope the token can list.

Turning on the `meetings` topic creates one webhook of `invitee.created`, `invitee.canceled` and
`invitee_no_show.created` at the address, with a random signing key returned as `signingKey`. Calendly
never shows the key again, so a webhook found without it, or one Calendly disabled, is replaced. A
plan that lacks a feature, or a webhook already at the address that cannot be replaced, is
`SETUP_REQUIRED`.

A delivery becomes an `Identify` of the invitee and `Meeting Booked`, `Meeting Rescheduled`,
`Meeting Canceled` or `Meeting No-Show`, with `eventTypeId`, `eventTypeName`, `startTime`, `endTime`
and, for a cancellation, `canceledBy` (`host` or `invitee`). A rescheduling is one event: the
cancellation Calendly sends for the old booking is ignored. Each invitee of a group meeting has events
of their own. Answers to booking questions and cancellation reasons are never read, and no consent is
recorded.

The `meetings` stream imports the past meetings as the same events with the same message ids, reading
each meeting's invitees with a request of its own.

## Cal.com

`providers/calcom` is a Data source that uses an API key (`apiKey`) of the hosted Cal.com at
`api.cal.com`; self-hosted installations serve an older API and are not supported. `account_id` is the
user's UUID.

Turning on the `bookings` topic creates one webhook of the user with `BOOKING_CREATED`,
`BOOKING_SEAT_ACCEPTED`, `BOOKING_RESCHEDULED`, `BOOKING_CANCELLED` and `BOOKING_NO_SHOW_UPDATED`,
signed with a secret returned as `webhookSecret` (`X-Cal-Signature-256`, without a time). It receives the bookings of the
user's own event types, not of team event types. A webhook already at the address that cannot be
updated is `SETUP_REQUIRED`.

A delivery becomes an `Identify` of the invitee and `Meeting Booked`, `Meeting Rescheduled` or
`Meeting Canceled`, with `eventTypeId`, `eventTypeName`, `startTime`, `endTime` and, for a
cancellation, `canceledBy` where Cal.com's address of who canceled tells it. The guests a booker names
get no event. In a seated booking each person has events of their own: what one of them does is about
them alone, and what the host does to the booking is about each. When a host moves a seated booking
into a time that already has one, Cal.com lists everyone in that time without saying who moved, so the
delivery is ignored. A host's request to reschedule is `Meeting Canceled`: the meeting is off and the
person may never book again. A booking by phone number alone is about that number. A booking made has
one message id, whether Cal.com reports it as created or rescheduled. Where a seat needs the host's
confirmation, it is booked once accepted: the first confirmation of a booking names no seat, so it too
is a reference that the booking is read for, and the import leaves out pending and rejected seats.

A no-show names only the booking and the person, so it is a reference that `ResolveNotification` reads
the booking for. It becomes `Meeting No-Show`, dated at the meeting's start, only for an invitee still
marked absent. A request to reschedule a booking with several people is read the same way.

The `bookings` stream imports the past bookings that the user hosts, as booked, rescheduled and no-show
events. Meetings the user only attends are left out. Cal.com keeps no time of a cancellation, so
cancellations are not imported, and an imported no-show is dated at the meeting's start.

## Tally

`providers/tally` is a Data source that uses an API key, which acts as the user who created it. The
account is that user's organization.

The `responses` topic takes the IDs of the forms to receive, at most 10. Each gets one webhook to the
address, signed with the caller's secret; a repeated call updates it. The webhook is removed from the
forms `previous_parameters` names and `parameters` no longer does; turning the topic off removes it
from the forms of both. Removals come first. A form created later is received once its ID is added.

A completed response is a `Form Submitted` event about the person who answered the form's one email
question; a response to a form with none or with several is ignored, and hidden fields are not read.
The event carries the form's ID and title and the choice, number, rating, date and time answers under
the titles of their questions, not free text, files, signatures, matrices or payments.

No consent is reported: Tally gives neither the form as the person saw it nor when they opened it.

The `responses` Import stream reads past completed responses of the named forms as events with the
same message IDs as the live ones. A response without a submission time or an email address is
reported as `skipped` and invalid, and one of a form with several email questions as unrepresentable.
A response deleted while its form is read can move another past the pages already read.

## Google Ads lead forms

`providers/googleleads` is a Data source with no account and no API calls. Its reception settings hold
`webhookKey`, a key of the customer's own that is entered with the address in the lead form's webhook
settings in Google Ads. Google repeats it in each lead; a lead with another key is unauthentic.

A lead is an Identify by email and a `Lead Form Submitted` Track with the IDs of the lead, form,
campaign, ad group, ad and asset group. A lead without an email address is ignored, as is a test lead.
`lead_id` makes the message ID. The event's time is `lead_submit_time`, and it has none when Google
sends none. Answers to questions are left out, since a lead does not say whether one was typed or
chosen. Google sends no consent answer, so none is reported.

## Help Scout

The account is the App ID and App Secret of the Member's own app (`appId`, `appSecret`), created under Your
Profile, My apps. Each operation takes a token by the client credentials grant. It acts as the user who owns the app,
who needs the permission to access the contacts and companies directory and to manage webhooks. `CheckConnection`
returns the company's id as `account_id`, and marks the topic unavailable when the webhooks cannot be listed.

The `customers` stream reads the customers with an email address or a phone number through List Customers (v3); one
with neither is returned as `skipped`. A period is read by `modifiedSince`. It takes no end of a period, so a customer
changed at or after it is left for the next read. No one is subscribed or unsubscribed: the API records neither.

Subscribing to the `conversations` topic creates a webhook of the `convo.created` and `convo.status` events for all
inboxes and returns its secret as `signingSecret` in `verification_settings`. The adapter makes the secret, keeps the
one it returned before and writes the webhook with it on every repeat, replacing a deactivated one. The secret comes
beside an issue too when the webhook may have been written. A subscription that ends removes the webhooks of its address
alone. The adapter reports Conversation Opened for a new conversation and Conversation Closed for one that is closed,
about its primary customer, by email address, or by phone number when there is none. A conversation that a customer did
not start, spam, a deleted or draft one and one whose customer has neither are ignored; merges are not subscribed to.
Neither the subject nor any text of a conversation is kept. Help Scout sends no signed time or delivery id, so a repeated delivery is told by the
conversation and, for a closing, its time, and no callback is refused for its age.

## Executor telemetry

Set `OTEL_CONFIG_FILE` to an OpenTelemetry declarative SDK configuration
file in the executor process to export traces and metrics. Configure a
distinct `service.name` resource attribute for each service. gRPC
propagates W3C Trace Context from instrumented callers. The same
`provider.<operation>` spans run for embedded and remote provider calls.
The `sphericon.provider.operation.duration` histogram records seconds
by operation and bounded result. Call payloads and provider error text
are excluded.

## Catalog logos

Adapters embed PNG files so the catalog can display them offline. Omit the logo for an unbranded adapter. Keep each file within 16 KiB and 256 pixels per side.

Sources for the bundled marks:

- [ses](https://raw.githubusercontent.com/awslabs/aws-icons-for-plantuml/main/dist/BusinessApplications/SimpleEmailService.png)
- [mailgun](https://www.mailgun.com/wp-content/themes/simpletexting-theme-blank/assets/favicon/android-chrome-192x192.png?format=png)
- [postmark](https://postmarkapp.com/images/apple-touch-icon.png)
- [sendgrid](https://www.twilio.com/content/dam/twilio-com/core-assets/social/apple-touch-icon.png), Twilio's mark, which SendGrid's site uses
- [resend](https://resend.com/static/favicons/favicon-marketing@152x152.png)
- [brevo](https://www.brevo.com/favicon.ico), its largest image saved as PNG
- [mailjet](https://avatars.githubusercontent.com/u/1148168?s=128&v=4)
- [smtp2go](https://avatars.githubusercontent.com/u/25889135?s=128&v=4)
- [socketlabs](https://avatars.githubusercontent.com/u/279523?s=128&v=4)
- [plivo](https://www.plivo.com/favicon/apple-touch-icon.png)
- [twilio](https://www.twilio.com/content/dam/twilio-com/core-assets/social/apple-touch-icon.png)
- [woocommerce](https://woocommerce.com/wp-content/uploads/2024/12/cropped-logo-w-favicon.png?w=192)
- [shopify](https://shopify-assets.shopifycdn.com/b/shopify-brochure2-assets/8734d76c98437c8ae8a628bbeed3750a.png?format=png)
- [hubspot](https://avatars.githubusercontent.com/u/326419?v=4&s=192)
- [pipedrive](https://avatars.githubusercontent.com/u/191836?v=4&s=192)
- [zendesk](https://avatars.githubusercontent.com/u/11525?v=4&s=192)
- [intercom](https://avatars.githubusercontent.com/u/6585?v=4&s=192)
- [salesforce](https://avatars.githubusercontent.com/u/453694?v=4&s=192)
- [telegram](https://telegram.org/img/apple-touch-icon.png)
- whatsapp: a generated green mark, not Meta's logo
- [meta-lead-ads](https://avatars.githubusercontent.com/u/69631?v=4&s=192)
- [vonage](https://avatars.githubusercontent.com/u/2683897?v=4&s=96)
- [segment](https://cdn.jsdelivr.net/gh/gilbarbara/logos@875d71c5a8e4aa90a33f8b3ea15b8945de9cc183/logos/segment-icon.svg), rendered to PNG
- [rudderstack](https://avatars.githubusercontent.com/u/52480567?v=4&s=192)
- [360dialog](https://avatars.githubusercontent.com/u/257574669?s=128&v=4)
- [aws-sms](https://avatars.githubusercontent.com/u/2232217?s=128&v=4), the AWS mark
- [bird](https://avatars.githubusercontent.com/u/8026118?s=128&v=4)
- [onesignal](https://onesignal.com/favicon-96x96.png)
- [pusher-beams](https://avatars.githubusercontent.com/u/739550?s=128&v=4)
- [sinch](https://avatars.githubusercontent.com/u/7583088?s=128&v=4)
- [bigcommerce](https://avatars.githubusercontent.com/u/186342?s=128&v=4)
- [magento](https://avatars.githubusercontent.com/u/168457?s=128&v=4)
- [chargebee](https://avatars.githubusercontent.com/u/539100?s=128&v=4)
- [paddle](https://avatars.githubusercontent.com/u/6573820?s=128&v=4)
- [recurly](https://avatars.githubusercontent.com/u/144605?s=128&v=4)
- [calendly](https://avatars.githubusercontent.com/u/7584333?v=4&s=192)
- [calcom](https://avatars.githubusercontent.com/u/79145102?v=4&s=192)
- [tally](https://avatars.githubusercontent.com/u/122534015?s=128&v=4)
- [google-lead-forms](https://avatars.githubusercontent.com/u/4551618?s=128&v=4)
- [help-scout](https://avatars.githubusercontent.com/u/2071395?s=128&v=4)

## Event source deliveries

Segment and RudderStack normalize a single message, or a nonempty array of up to 100 messages,
sent bare or as the `batch` array of an object. Each entry yields one result in input order.
Track and Identify messages need a stable `messageId`; reuse it on retries.
Invalid entries yield permanent refusals while other entries still normalize.
An invalid envelope yields one refusal with `invalid_body` set. The caller caps
request bytes before invoking the adapter and handles processing, replay and
HTTP acknowledgments.

### Register a third-party Event source

The [Example CDP adapter](examples/examplecdp/example.go) maps a sample platform's
own Track and Identify payloads to the v1 contract. Run
`go test ./examples/examplecdp` to execute both examples through registry discovery
and normalization.

1. Register `examplecdp.Provider{}` with `registry.Register` in a gRPC executor
   configured for mutual TLS as described under [Standalone use](#standalone-use).
   The example is intentionally absent from the default executor.
2. On Sphericon, set `SPHERICON_PROVIDER_CATALOG_CACHE` to a writable, persistent
   file path. Add the remote service and an explicit route to
   `SPHERICON_PROVIDER_EXECUTION`, retaining any existing entries. The keys
   `caFile`, `certFile`, and `keyFile` refer to PEM files on the Sphericon host.

   ```json
   {
     "services": {
       "custom-cdp": {
         "address": "executor.example.com:8443",
         "caFile": "/etc/sphericon/executor-ca.pem",
         "certFile": "/etc/sphericon/client.pem",
         "keyFile": "/etc/sphericon/client-key.pem"
       }
     },
     "routes": {"example-cdp": "custom-cdp"}
   }
   ```

3. Restart Sphericon with that configuration. In the Workspace, an Owner or
   Admin can find Example CDP in the catalog, connect it in Event sources, and
   copy the URL and one-time Key.
4. Send a sample delivery to that URL, using `Authorization: Bearer <key>` and
   `Content-Type: application/json`. Use a new delivery ID for each operation
   and retain the same ID for retries.

   ```json
   {"id":"msg-1","operation":"track","visitor":"visitor-1","name":"Demo viewed"}
   ```

   ```json
   {"id":"msg-2","operation":"identify","visitor":"visitor-1","person":"person-1","email":"person@example.com"}
   ```

Choose a permanent platform ID when implementing an adapter. Sphericon accepts
up to 63 lowercase ASCII letters, digits, underscores and hyphens, beginning
with a letter or digit. It reserves `tracker`, `browser`, `server`, and
`backfill`. Display names may change independently of the ID. Supply icons and
documentation through HTTPS URLs and setup instructions as plain text.

### Build a receive-only Data source

The [receive-only scaffold](examples/receiveonly/README.md) shows how to declare
signed callback verification and JSON field mappings in one adapter. Its manifest
generates the setup page, and its golden fixtures run through the embedded registry
and the gRPC executor.
