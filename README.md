# Sphericon Integrations

A stateless Go module for running provider adapters in-process or on a gRPC executor.
The caller owns credentials, consent, delivery records and retry decisions. The executor
receives only the configuration and message necessary for the operation.

The root package is the contract: `Provider`, `Executor`, the interfaces of the operations and their bounds. Package
[`executor`](executor) runs the adapters, embedded or behind gRPC, and [`warehouse`](warehouse) describes the tables
of a Warehouse feed. An adapter needs the contract and never the package that runs it.

The bundled adapters are the packages of [`providers/`](providers). The README of each says what its service
needs, what it does and what it leaves out. `ListProviders` returns the same catalog to a program.

## Embedded use

Use the bundled catalog for the same providers as the standalone executor. `integrations.Executor` has a method
for every operation, embedded and remote alike. A provider that does not offer one answers it as unsupported.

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
    Account: &integrationv1.Account{
        ProviderId:      "vonage",
        SettingsVersion: 1,
        Access:          integrations.ByCredentials(map[string]string{"apiKey": apiKey, "apiSecret": apiSecret}),
    },
    Settings: map[string]string{"from": approvedSender},
    To:         recipient,
    Body:       message,
})
```

Use `catalog.Options` for transport policy and endpoint overrides. Its zero value keeps the
adapters' defaults. A custom executor can assemble a different set with
`executor.NewRegistry` and the individual adapter constructors.

A send has one of three outcomes:

- **Accepted** means the service took the message for delivery. `message_id` beside the result is the service's id of
  it. Only an email may have none, since a relay need not give one: it is then known by the `Message-ID` the caller
  wrote.
- **Refused** is a definite rejection, with a diagnostic, a failure kind or both.
  `DIAGNOSTIC_TRANSPORT_FAILURE` says that the message never reached the service, as when no connection
  was found, and it may be sent later. `error_code` is the service's own code and `retry_after` the wait it asked
  for, when it gave them.
- **Unconfirmed** means the executor cannot establish acceptance. A send with an RPC error or
  expired deadline also has unknown acceptance. Never replay or fall back after these outcomes. The one exception is
  `ErrIncompatibleProtocol`, after which [nothing was sent](#why-an-operation-was-not-carried-out).

Every send answers with them in one message, `SendResult`, and so does `AcknowledgeTelegram`, which answers a button
query and makes no message. Both executors check it: an answer without an outcome, an acceptance without the id it must
have and a refusal without a reason are errors, which leave acceptance unknown.

To add a bundled provider, create a package under `providers/` with its adapter, manifest,
fixtures, contract tests, a saved example of each [settings version](#settings-versions) it
reads and a `README.md`, the one place where it is documented. Add its constructor once in `catalog.New` so embedded callers
and the daemon serve it. Custom deployments can supply additional external providers to
`catalog.New`.

A constructor returns an `integrations.Provider`: the manifest and, in a field for each group of operations, the
adapter that carries them out. The compiler checks that the adapter has the methods of the field. Registration, by
the factory as well as by `Registry.Register`, refuses a duplicate provider ID, an operation declared in the manifest
without its adapter and an adapter for an operation the manifest does not declare. `CheckConnection`, `ListOptions`
and `MigrateSettings` need no declaration: the adapter in the field offers them. To change one operation of a
provider, put another adapter in its field.

## Time limits

Every operation but `ListProviders` has a time limit, a constant of package `integrations`: those of
[limits.go](limits.go), and `MaxCallDuration` for a load or a swap of a Warehouse feed and the replacement of an ad
audience. The executor gives the call that long, embedded and over gRPC: a longer deadline of the caller does not extend
it. A shorter one holds.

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
it is going away, finishes the calls it has and stops, after 35 seconds at the latest. A replacement of an ad
audience and a load of a Warehouse feed can take longer than that and are then cut off, for the caller to make
again. Give the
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
`-provider-options '{"smtp":{"allowPrivateHosts":true}}'`. For embedded use, pass the same
JSON to `catalog.Options.ProviderOptions`. Each process uses defaults for omitted options. Keep
Provider account credentials in the calling application.

The README of an adapter that takes an option names it and its default. Endpoint options omit credentials, query strings and fragments. Malformed and unrecognized options
stop startup and their values are excluded from the error.

To host the service in your own Go server, build the registry with `catalog.New`. Set up
`serverTLS` with a server certificate, a client CA and
`ClientAuth: tls.RequireAndVerifyClientCert`, then serve the executor.

```go
server := grpc.NewServer(grpc.Creds(credentials.NewTLS(serverTLS)))
executor.RegisterServer(server, registry)
return server.Serve(listener)
```

In the calling process, give `grpc.NewClient` the client certificate, server trust roots and expected
server name through `grpc.WithTransportCredentials(credentials.NewTLS(clientTLS))`. Pass the
connection to `executor.NewRemote` to get the same `integrations.Executor`.
To run [several copies](#several-copies) of your server, register the standard
[health service](https://pkg.go.dev/google.golang.org/grpc/health), call its `Shutdown` before
`GracefulStop`, and set `keepalive.ServerParameters.MaxConnectionAge`. Set
`keepalive.EnforcementPolicy` to a `MinTime` of 5 seconds with `PermitWithoutStream`: by default
gRPC closes the connection of a client that pings more than once in 5 minutes, as Sphericon does.
The listener is for trusted operator network access. Keep request payloads out of RPC debug logs, traces and metrics.
An interceptor of your own never answers `Unimplemented`, which a caller reads as
[another contract](#rpc-compatibility). The name of a method that a stream interceptor, a client interceptor or a stats
handler sees has the digest of the contract in it.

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

Every bundled adapter has a category and a guide, a page under `getsphericon.com/docs/integrations/`. An adapter
without a guide is listed with its reason in [`catalog/guides_test.go`](catalog/guides_test.go). Registration requires
neither of a third-party adapter.

Use `setup_instructions` for an introduction and `setup_sections` for ordered steps. Render each
title and body as plain text. Choose controls from the capabilities and schemas independently of
that text. An HTTP workflow can declare an empty `data_source` section with setup instructions. It needs no account,
authorization or executable operation. See `providers/workflows` for examples.

A store using OAuth declares its account identifier as one required string in the account schema.
Its value is the `id` of the [account](#the-account-of-a-request) in every request, and is not repeated in any
settings. Return the optional delivery identifier in `Orders.delivery_id` after verifying the callback. Callers still
compare the order facts since a delivery identifier can come from an unsigned header.

`OAuth` with `verify_callback` checks the callback of an authorization as the exchange does, without
exchanging its code: nothing is sent to the Provider and no token is returned. Only
`callback_verified` says it passed. Use it to decide something about the account, such as whether it
is connected already, before an exchange that can retire the tokens issued earlier. A Provider that
does not sign its callback answers `UNSUPPORTED`.

A Provider whose accounts have keys of their own sets `grant` to `O_AUTH_GRANT_CLIENT_CREDENTIALS`.
Nobody is sent to the Provider: a member enters `clientId` and `clientSecret`, which the account schema
requires, and `OAuth` with `client_credentials` issues the token. Pass the token in the account's `oauth` as for any
OAuth account, not the keys in its `credentials`. Keep one token and refresh it. Ask for another
with the keys only when the Provider refuses the refresh, or gave no refresh token: many Providers
limit the tokens an account has at once, and answer `SETUP_REQUIRED` at the limit.

### Callback headers

`request_headers` of the manifest names every header the adapter reads of any callback of the
Provider, email events included; a plain SMTP relay declares those of all its inbound adapters. Pass
these and `Content-Type`, unmodified, and no other. The registry drops any other header before the
adapter sees it, so an adapter's tests fail on a header it forgot to declare. Registration, and the
remote client's `ListProviders`, refuse a malformed or repeated name, `Cookie`, `Set-Cookie`,
`Proxy-Authorization`, `Forwarded`, `X-Forwarded-*`, `X-Original-Forwarded-For`, `X-Real-IP`,
`True-Client-IP`, `CF-Connecting-IP`, `X-Client-IP` and `X-Amzn-Oidc-*`. `Authorization` is allowed:
some Providers authenticate their webhooks with it.

An adapter reads a header with `webhookhmac.Header`, and the user and password of `Authorization` with
`webhookhmac.BasicAuth`. Both take a header that is sent twice as absent.

### Why an operation was not carried out

An operation that sends no message answers with an `issue` when it was not carried out, and without
one when it was. `kind` is the reason, `retry_after` the wait the service asked for and `error_code`
the service's own numeric code, when it gave them. Beside a `SETUP_REQUIRED`, `setting` is the account's field that
is not right, when the adapter can tell.

| `kind`                    | What it means for the caller                                               |
| ------------------------- | -------------------------------------------------------------------------- |
| `INVALID_CREDENTIALS`     | The account needs other credentials                                        |
| `PERMISSION_DENIED`       | The credentials lack a permission                                          |
| `SETUP_REQUIRED`          | A person has something to set right, here or at the service, a bill too    |
| `THROTTLED`               | Repeat after `retry_after`, or after a wait of the caller's own            |
| `TEMPORARILY_UNAVAILABLE` | The service failed or gave no usable answer: repeat later                  |
| `REQUEST_REFUSED`         | The service refuses this very request, and repeating it brings the same    |
| `UNSUPPORTED`             | The adapter or the account has no such operation                           |

The registry answers `UNSUPPORTED` for what the manifest does not declare. The remote client returns
`ErrIncompatibleProtocol` for every request that reaches an executor of [another contract](#rpc-compatibility). Nothing
ran then: it is the one error that says a message was certainly not sent. What the client refuses by itself, as below,
is refused before that.

A request that no adapter takes, such as one without a provider or a settings version, is the caller's own
mistake: the operation returns `ErrInvalidRequest`, and no adapter sees it. A send answers it with a refusal
instead, `DIAGNOSTIC_INVALID_REQUEST`, `DIAGNOSTIC_INVALID_UTF8` or `DIAGNOSTIC_MESSAGE_TOO_LARGE`, since any error of
a send but `ErrIncompatibleProtocol` leaves its acceptance unknown, and `VerifyCallback` answers `MALFORMED`. A
request is at most 256 KiB, embedded as well as remote; an email and an event delivery are at most 4 MiB, and a
callback's body 1 MiB.

An adapter that returns neither an answer nor an error has failed: the caller gets an error. The remote client
repeats no operation, whatever retry policy its connection has: whether to repeat one is the caller's decision.

An adapter without a client library of its vendor calls the service through `internal/exchange`, which holds the common rules: it follows no
redirect, repeats no request, reads at most 16 MiB of an answer and names the `issue` or the outcome of a
send by the status. An adapter adds only what its service says differently, and its README tells that.

An adapter that registers webhooks of a subscription's address does it through `internal/webhooks`, which finds those
of the address, keeps one of each event, replaces and removes the others and reads refusals alike for every
service. The new webhook is made before the old one is removed, unless the service cannot have both. An address
is one subscription's own: never pass one that something else uses too. A provider that fills fixed fields of an
account, or writes by a name of its own, does not use it.

### What a callback and a read return

- An SMS webhook answers with `sms`, which holds delivery notices and replies together. `opted_out`
  on a reply is the Provider's own verdict that it took the reply as an opt-out, set for its answer to
  `STOP`, and for an opt-out that it reports as an event of its own, with no text and no message id. Record the opt-out when it is true, and still read your own keywords
  when it is false.
- A Notification reference holds no personal data in `kind`, `id` and `delivery_id`. What the callback
  said and a later read cannot tell goes in `facts`, at most 16 KiB, with whom it is about in
  `person` by email address and phone number; facts that hold no more than a service's id of someone
  name no `person`. Keep `facts` sealed, pass it back unchanged, and drop the reference on an erasure
  of that person.
- A provider that names an `address_secret_setting` takes a secret of the caller's own for each address of a
  subscription. Make it, 20 to 40 random letters and digits, and seal it before the first request for the address,
  pass it in `verification_settings` with every request and verify callbacks of the address with it. An active
  subscription without it is `ErrInvalidRequest`. The Member never enters it, and the settings schema does not
  name it.
- `verification_settings` in a subscription's answer are settings the service made, such as a signing
  secret. Seal them with the subscription, use them over the reception settings to verify callbacks of
  that address and pass them back. Keep them when the answer has an `issue` too. They are secrets:
  keep them out of logs and telemetry. `previous_parameters` lists every set of parameters asked for
  since the last success, each once.
- A connection check returns the `account_id` to store as the account's `id`. An adapter whose credentials reach
  several accounts answers for the one that the request names while they still reach it.
- An order is the paid order as it stands now, with `updated_at`, `cancelled_at` and `refunds`. An
  adapter keeps no state and does not say what is new: compare it with what you know. Line quantities
  are decimal strings. Both executors refuse an order without `updated_at`, with a refund without an id
  or a positive amount, or with a quantity that is not positive.
- A CRM that declares `won_deals` in its Data source says of a deal, in the `deal` of a Track, that it was won
  (`deal_won`) or is won no more (`deal_left_won`), whatever the action is: a deal added as won is won too. The deal's id
  and `won_at` name the winning, and each report of it has both alike, with one `message_id`; a deal that is won
  again has another. An amount or a currency that the CRM does not give is empty, never guessed. Zero counts as
  none, since a CRM keeps it for a deal without a price. A later winning of the same deal ends the one before.
  `deal_left_won` names the deal and ends its latest winning by then. It comes also when the deal's person cannot be told,
  without an Identify. Both executors refuse a deal without an id or a time, or with an amount that is not positive. The
  registry that serves the Provider also refuses one of a Provider that did not declare `won_deals`, which a remote client
  cannot tell.
  It tells of deals by a direct reception or by an Import stream of Events, and registration refuses one with neither.
  A read sees what a deal is and not how it changed, so an adapter that reads takes each winning and leaving, with its
  time, from the service's own history of the deal. Its Event occurred then, and every read gives it the same `message_id`.
  Such an adapter's tests run `integrationstest.WonDeals`.
- `email_proven` of a customer says that the service records a click on a link in an email sent to that
  address. It is apart from the consent, and false says nothing, so it takes no earlier proof back. The README of an
  adapter that sets it names the values it reads.
- An import page names a record the adapter could not return as `skipped`, with its reason.

`CAPABILITY_HOOK_SETUP` advertises hook inspection, registration, and release for an account or
sender. `InspectHook` reads the configured URL and reports whether a separate configuration holds
the route. Treat a foreign URL as sensitive and show only its ownership. `ConfigureHook` checks
ownership again before it sets or clears a URL. Registering an already-matching URL keeps it. To
rotate an address, supply the old address as `previous_url`. Release clears only the expected
address. Inspect again after an interrupted write before offering a retry.
A provider that keeps an address for the whole account beside each sender's reads a request without
`settings` as about the account's; its README says so.

An adapter without the capability leaves setup to the operator. An adapter with it returns `UNSUPPORTED` for an account
or sender that has no callback to set. A registration answered with `REQUEST_REFUSED`, or with no `issue` and
`registered: false`, leaves setup to the operator too.
The settings version identifies the stored configuration format independently of the wire contract, which lives in
[executor.proto](proto/integration/v1/executor.proto).

## The account of a request

Every operation on an account names it by one message, `Account`: the provider, the settings version, the `id` and
what reaches the account. What belongs to a sender or to a use of the account, such as `settings`, stands beside it.
`MigrateSettings` and `NormalizeEventSource` work on no account and name the provider and the version themselves.

An account has one kind of access, and the message has room for no second one:

| `access`       | What it is                                                                        | Who takes it                            |
| -------------- | --------------------------------------------------------------------------------- | --------------------------------------- |
| `credentials`  | What a Member entered, by the account schema (`integrations.ByCredentials` in Go) | Every operation but `OAuth`             |
| `oauth`        | The token of an account that authorized by OAuth                                  | All but `OAuth` and `VerifyCallback`    |
| `oauth_client` | The app, or the account's own keys, that a grant is asked for with                | `OAuth` and `VerifyCallback`            |

`VerifyCallback` also takes an account with no access, for a Data source that has none. It takes the app's secret and
not a token, since that is what a service signs the callbacks of an app with.

An account reached by credentials always sets `credentials`, even when none are filled in: the adapter then answers
`INVALID_CREDENTIALS`, while an account with no access is a bad request.

The `id` is that of the account at the service. An account that authorizes by OAuth has it from the start, and it is
required beside `oauth` and `oauth_client`. When a saved account is authorized again, compare the new `id` with the
saved one before the check: a request names one account, and not every service tells whose token it was given. Any
other account gets it from its first connection check. It is required to import, to read consent forms, to subscribe
to a topic, to resolve a Notification reference and for ad audiences and ad spend, and may be empty elsewhere.

Both executors check this in one place, `executor/account.go`, and answer a request that breaks it as
[any other bad one](#why-an-operation-was-not-carried-out). An adapter relies on it: it finds an `id` wherever
one is required.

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

A provider that reads more than one version has a `SettingsMigrator` in `Settings`. `MigrateSettings`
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

## Import streams

A Data source declares each Import stream in `import_streams` and has an
`ImportStreamReader` in `ImportStreams`.
`ReadImportPage` returns one page without changing anything at the service; the caller keeps the
checkpoint, the schedule and the records.

An answer without the list of records is no end of an import. Tag the list `exchange:"required"`, unless the
service leaves an empty one out. Save how the first page is asked in `testdata/import/<provider_id>.json`:
the `accountId` that the check reports for the saved settings, the `parameters` of each stream that needs
them, and in `before` the answers to what the adapter asks first, such as a token. `catalog/answers_test.go`
asks every adapter's check and streams with it against a service that throttles, fails, answers with a page
or with nothing, and lists the services that mean one of these otherwise.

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

## Ad audiences

An advertising platform declares `ad_audiences` and has an `AdAudienceExecutor` in `AdAudiences`. There is one way to
change an audience: `ReplaceAdAudience` makes it hold the people of the list and nobody else, so the caller
keeps no record of who was sent, and a person who left the list leaves the audience.

- The caller streams the list. Read it to the end before the first change at the platform: a list that breaks
  off must change nothing. The registry refuses a success that did not read the whole list.
- The members carry plain addresses and numbers, because each platform writes them its own way before it hashes
  them. Send the platform the hashes only, and leave out an identifier it cannot take.
- When the platform refuses a list as too short, delete the audience that stood and answer `TOO_SMALL` with
  no `external_id`. The people who left the list must not stay in it.
- An empty `external_id` makes an audience, unless one of that name exists: the answer to its making was lost.
  A caller gives each audience of an account a name of its own.
- Every request names the audience by its `name` too: a platform that builds an audience of lists has them
  under it. While the state is `PROCESSING` a caller reads the audience again, since a reading may finish a
  replacement.
- A platform that replaces a list in steps answers `progress`, what it has begun. A caller stores the progress
  of every answer that has a `state`, of a replacement or a reading, an empty one too, and passes it to the next
  reading. An error, and an issue with no state beside it, leave the stored one: a replacement that failed
  would otherwise lose the one under way.
- A caller does not replace a list while a progress is stored, except after a bound of its own, since a
  replacement drops what the one before had begun.
- To the caller progress is opaque. It is empty when nothing is under way, holds no secret and no personal
  data, and is at most 64 KiB.
- `MISSING` means that someone deleted the audience at the platform. The adapter does not make another in its
  place.

A platform that signs no OAuth callback declares `unsigned_callback`. Its `Exchange` finds out whose tokens
the code brought and refuses those of any account but the one named. Declare it only for a service where a new
grant leaves the earlier ones working.

`integrationstest.AdPlatform` is a test adapter with both, and with [ad spend](#ad-spend), for a caller's tests.

## Ad spend

An advertising platform that tells what an account spent declares `ad_spend` and has an `AdSpendReader` in `AdSpend`,
beside its audiences or alone. The manifest says how many days back the platform goes and names the right that a read
needs, as the platform's own console does.

`ReadAdSpend` returns one page of the rows of a range of days, one row for each campaign and day: the campaign's id and
name, the currency, the spend, the impressions and the clicks.

- A day is the ad account's own, by its time zone. The caller need not know the zone: a day that has not begun there
  has no rows.
- The figures are those of now, since a platform corrects them for days after. The caller reads the same days again and
  replaces what it has. A campaign and day that no page has any more is one the platform no longer reports. Only a
  read to its last page (`complete`) says so.
- So no read skips a row that the platform has all the while, whatever changes between two pages. A checkpoint
  that counts the rows read does skip one when an earlier one goes. Name the last row read, or read a day at a time.
- The spend is an exact decimal string, never a float on the way. An adapter does not put zero for a spend that the
  platform left out, nor guess a currency: such a page is `TEMPORARILY_UNAVAILABLE`. Impressions and clicks that it does
  not tell are empty.
- `THROTTLED` is a limit, `PERMISSION_DENIED` the lack of the right that the manifest names, and
  `TEMPORARILY_UNAVAILABLE` a failure that passes.
- An account without the right keeps its audiences. A `CheckConnection` says what it lacks in `permissions`, by
  `PERMISSION_AD_SPEND_READ`, and leaves `access` as it is.
- An adapter's tests run `integrationstest.AdSpend`.

## Warehouse feeds

A database that takes a copy of the caller's data declares `CAPABILITY_WAREHOUSE_FEED` and has a
`WarehouseFeedExecutor` in `WarehouseFeed`, beside whatever else its Provider offers. There is one way to write:
`LoadWarehouseTable` takes a table, the views over it, what to remove from it and the rows to put in, and the adapter
chooses the steps.

The tables, their columns and their names are the same in every database. They are written once, as the messages of
[warehouse.proto](proto/integration/v1/warehouse.proto): a message is a row, a field is a column.
`warehouse.Tables` describes them with the types of the contract, and `warehouse.Values`
gives an adapter the values of a row in the order of the columns. To add a column, add a field, mark it `optional`
and run `mise run generate`; the contract suite then asks for a value of it.

A table that already stands follows the contract by the names of its columns alone. A load adds the columns it lacks and
never renames, retypes or removes one. So a renamed column is a new one: it is empty in the rows that are there until
they are sent again, and the old one stays beside it, no longer written. Whether a table that is loaded anew still has
the old column depends on the database, and the adapter's README says it. So `contacts.source`, now `created_via`, is
filled for every Contact by loading `contacts` anew.

A view is over a table of Events or over another, and the caller describes it in the `views` of a load. One with an
`action` shows the Events of it with their properties as ordinary columns: its description has a name, the action, whether it leaves out what software did, the columns of the table it shows
and the properties, each a path and a type. The adapter makes it, and changes it when the description changed. A
property that is absent or of another type reads as empty and fails no query, and so does a placeholder that an ad
platform left in an address, where the property asks for it. The table keeps what was sent. A view that a load does not name stays
as it is. So does one that a view of the customer's reads, where the database binds the two and refuses the change:
neither is dropped, the load goes on, and a later one changes the view once the customer's is gone.

One with a `subject` shows every row of its table and says what the row is about, where some rows give an id and others
a name alone: about its id, else about the only id that the rows of the whole table give with exactly that name, else
about its name. So the campaigns of `ad_spend` are told apart by the names of all the spend there is, whatever part of
it a query reads, and only by its newest rows. A column beside it says whether it is an id.

What the caller does:

- It names the feed in every load, always the same. The adapter marks the tables it makes with that name.
- It sends removals and rows a bounded part at a time, and moves its own position after a success. After an error or
  an `issue` it sends the same load again: what was written may stay, and a load sent twice changes nothing in the end.
- After it took a release of this module that added or renamed a column, it loads that table anew, or sends every row
  again in the version it has. Either fills the column in every row.
- It gives every row a `version` that grows with each change of the row. Of two versions the newer one wins in
  whatever order they arrive. Rows with one id and one version are the same row.
- It removes a row by its id, or by a Contact's id every row that carries it. A removal comes before the rows of the
  same load, so a row that outlives the person can arrive again in it, without them. A removal by Contact takes
  nothing out of a table about nobody.
- Once a load or a swap of a table was a success, it sets `continues` in the loads of that table from then on, those of
  a load anew aside. When the customer has dropped the table, such a load is `REQUEST_REFUSED` with `missing_table`
  and writes nothing. The caller then loads the table anew: made again, it would hold the new rows alone.
- When an answer is lost, it waits for the deadline it gave the call, 15 minutes when it gave none, before it loads
  that table again. Until then a statement of the lost call may still run and bring back a row removed since.
- It names the feed in a `CheckConnection` when the account has one or is about to get one. A Provider that offers more
  than a feed reports the rights and the settings that a feed needs as missing otherwise, which nobody asked for. Such a
  check has `FeedCheckTimeout`, 27 seconds, where any other has 5.
- An error of its own that its lists yield ends the load and comes back as it is. A row that no table takes, or one past
  3 MiB, is `ErrInvalidRequest`.

To load a table anew, the caller sends the whole of it beside the present one and has the two swapped:

- Each part is a `LoadWarehouseTable` with a `reload`: the name of this load, and whether the part is the `first` or the
  `last`. A part whose answer was an error is sent again, as any load is. The present table stays readable, and the
  caller sends it no load meanwhile: one without a `reload` drops what was loaded beside it.
- `SwapWarehouseTable` then names the same load, with the views to make over the new table. Every view over the table
  reads the new one from then on. A swap asked for again changes nothing, so one whose answer was lost is asked for
  again after its deadline.
- A swap before the last part is in, or a part of a load that no longer stands, is `REQUEST_REFUSED` with
  `incomplete_reload`, and the present table stays as it was. The caller sends what is missing or begins another load,
  under a new name. The first part of it drops what an earlier load left.

What an adapter does:

- It makes the table when there is none, or answers `missing_table` when the load `continues` one, and adds the columns
  it lacks, taking none away. A view that is missing it makes in either case. Many databases hide a table from a user who
  has lost a right on it, so an adapter that cannot see every table answers `PERMISSION_DENIED`, and neither `missing_table` nor
  `incomplete_reload`: the caller would send the whole history again. It never writes to a table that has no mark of
  this very feed, and answers `SETUP_REQUIRED` with `foreign_table`. It touches no other table.
- It fills a table beside the present one for a load anew, and marks it with the feed, the name of the load and, once
  the last part is in, as full. A swap reads these marks, those of the present table first: when it came from this
  load already, only what the swap left undone is left to do. A view that the customer made over the table reads the
  new one too.
- It marks a view with the feed too, and answers `SETUP_REQUIRED` with `foreign_views` when a name is taken. It looks at
  the marks before it writes anything.
- A table it keeps for itself has `__` in its name, which no name of the contract has. When that name is taken, the
  answer is `foreign_table` too.
- It has a type of its database for every type of the contract, and reads a property of a view as each of them.
- It gives each statement a limit at the server that ends by the deadline of the call.
- It answers a `CheckConnection` that names a `warehouse_feed` with a `FeatureCheck` of the capability. The check tries
  what the feed does on a table of its own, of which it leaves nothing, lists in `foreign_tables` the names taken by tables
  that are not the feed's, and in `missing_rights` what the user may not do, as the database names it.
- Its tests run `integrationstest.WarehouseSuite` against its database, which holds it to all of this, embedded and over
  gRPC.

`integrationstest.Warehouse` is a server of databases in memory that passes the same suite, for a caller's tests. A
`WarehouseDatabase` of it lists its tables and views and their rows, holds a table or a view of somebody else's, fails
one table, loses an answer, drops a table and makes writes and swaps wait.

## RPC compatibility

The Go module tag and the provider settings versions evolve independently of the contract. The contract keeps no
compatibility: a release may change it and the generated client API, so the app and the executor upgrade together.
CI lints the schema with Buf.

The two sides work together exactly when they were built from the same files of [proto/](proto). The service is served
and called as `integration.v1.ExecutorService.<digest>`, where the digest is that of those files
([proto.Digest](proto/proto.go)). gRPC itself then refuses each call between different contracts, also one on a
connection that was made again to another copy, and the caller gets `ErrIncompatibleProtocol`. No number is raised by
hand. A release that leaves `proto/` as it was, such as one with a fix of an adapter, works with an app released before
it. A release that changes a comment there does not, since a comment says what a field means.

Remove a field by deleting it, without a `reserved` line. Its number is free for another field, so a message kept as
bytes is read only by a program of the contract it was written under.

## Tests

`go test ./...` runs both executors against local fixtures.

Tests against a live service are behind the `live` build tag. The README of an adapter that has one says
how to run it and what it may cost.

`CHECK_GUIDES=1 go test -count=1 -run '^TestEveryGuideAnswers$' ./catalog` asks the site for the guide of every bundled
adapter. CI runs it each night and on a release tag, where a guide that does not answer stops the image.

Licensed under the [Elastic License 2.0](LICENSE).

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

## WhatsApp templates

`WhatsAppExecutor.SendWhatsApp` sends one approved marketing template to one E.164 number. A transport error
leaves acceptance unknown, so never replay it.

A template of the NAMED parameter format takes each value under its variable's `name`; a positional one takes the
values in the order of their numbers, with no names. The executor refuses a body with both.

`WhatsAppTemplateLister.ListWhatsAppTemplates` returns every template of the Messaging account behind a sender,
of every status and category, with the variables each needs and whether a send can fill them all (`fillable`).
It is advertised as `CAPABILITY_WHATSAPP_TEMPLATES`. A list that cannot be read to its end comes back empty with
an `issue`.

A webhook of Meta's envelope of which a part cannot be read is `VERIFIED` with what could be, and
`incomplete`: accept it, since the Provider would send the same body again, and record the loss. Telemetry
reports such a call with the result `partial`.

A refusal's diagnostic says what it is about. `UNAUTHORIZED` and `FORBIDDEN` concern the account's token and
permissions, so every sender of the account meets them. `SENDER_REFUSED` concerns this sender alone. A
`CheckConnection` with a sender's `use_settings` reports that sender's per-second limit on its
`FeatureCheck.send_quota` and the account's 24-hour limit in `send_quota`, where the provider tells them.

`VerifyCallback` returns delivery notices (delivered, read, failed) and `WhatsAppUpdate`s for inbound text,
quick-reply button taps, marketing stop or resume changes and, where the provider reports them, changes of a
person's identifiers. The adapter stores nothing: the caller maps a
STOP, a stop request in a button or a marketing preference change to consent. A person may be identified only by
`user_id` when WhatsApp withholds the phone number. Deduplicate by `event_id`.

## Operations

An operation is declared once, in the file of `executor/` named after it: its request check, the part of a manifest that
declares it, its refusal, and the field and the method of its adapter. `operation.go` carries every operation out by its declaration,
in the registry, in the remote client and in the server. A new one adds its RPC to the contract, its declaration
to the list there and a call to the table in `operation_test.go`. The compiler asks for the rest: the server has to
serve every RPC, and `Executor` names every operation of the server. A test that needs an executor of its own embeds
an empty `Registry`, which answers every operation as unsupported, and writes the operations it needs.

## Setup fields

Each account field of a bundled adapter has a `description` that says what the value is and where
to find it. Keep it to one or two sentences and put the steps in the guide at `documentation_url`.
Choose the kind of field by the values it takes:

- A closed list that rarely changes uses `oneOf` of `{"const": ..., "title": ...}`, one per value
  with the name shown for it, for example the region of an account.
- A known list that can grow uses `examples`, and the caller also accepts any other value,
  for example a region that a compatible service names itself. JSON Schema has no names for
  examples, so `x-labels` maps every value of `examples` to the name shown for it.
- Choices that depend on the account use `x-options` and `ListOptions`.
- Anything else is text, with a `pattern` where the format is fixed.

Every schema is JSON Schema 2020-12 and declares it in `$schema`. `default` fills in a new form and
is one of the offered values. `TestSetupFieldsExplainThemselves` checks these rules and compiles
each schema with a 2020-12 validator.

## Executor telemetry

Set `OTEL_CONFIG_FILE` to an OpenTelemetry declarative SDK configuration
file in the executor process to export traces and metrics. Configure a
distinct `service.name` resource attribute for each service. gRPC
propagates W3C Trace Context from instrumented callers. The same
`provider.<operation>` spans run for embedded and remote provider calls.
A span of an answer that has a diagnostic names it in
`provider.diagnostic`. The `sphericon.provider.operation.duration` histogram records seconds
by operation and bounded result. Call payloads and provider error text
are excluded. The module exports no metrics of a provider's SDK: an SDK labels them with values as
the provider's endpoint returned them.

## Catalog logos

Adapters embed PNG files so the catalog can display them offline. Omit the logo for an unbranded adapter. Keep each file within 16 KiB and 256 pixels per side.

The adapter's README names where its logo comes from.

## Event source deliveries

An Event source adapter normalizes a single message, or a nonempty array of up to 100 messages,
sent bare or as the `batch` array of an object. Each entry yields one result in input order.
Track and Identify messages need a stable `messageId`; reuse it on retries.
Invalid entries yield permanent refusals while other entries still normalize.
An invalid envelope yields one refusal with `invalid_body` set.
A refusal and an ignored call say why twice: with a `code` of the contract, which a caller words in its
own language, and with an English `reason` for logs and for a caller that does not know the code. The
`field` and `limit` of a refusal are the arguments of its code. None of them holds a value from the request.
The caller caps
request bytes before invoking the adapter and handles processing, replay and
HTTP acknowledgments.

### Register a third-party Event source

The [Example CDP adapter](examples/examplecdp/example.go) maps a sample platform's
own Track and Identify payloads to the v1 contract. Run
`go test ./examples/examplecdp` to execute both examples through registry discovery
and normalization.

1. Register `examplecdp.New()` with `registry.Register` in a gRPC executor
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
