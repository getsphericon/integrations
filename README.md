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
| `smtp` | `allowPrivateHosts` | `false`. Customer relays must use public hosts and ports 25, 465, 587 or 2525. Set `true` only where callers may reach private hosts and arbitrary ports. Also applies to the SMTP-based Mailgun and Postmark adapters. Brevo, Resend and SendGrid have fixed relays. |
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
  Twilio's `STOP` answers only. Record the opt-out when it is true, and still read your own keywords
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
