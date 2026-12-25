# GetCourse

`providers/getcourse` is a Data source that uses the name of the account (`account`, the part of its
address before `.getcourse.ru`) and its secret key (`apiKey`). The account is that name. `CheckConnection` reads the list of the account's additional fields, which builds no export.

The adapter takes `catalog.Options.HTTPClient`, sends the key to `<account>.getcourse.ru` only, follows no
redirect and reads at most 12 MiB of an answer. The export calls carry the key in the address, as
GetCourse's help writes them, so no error of the adapter quotes it; a proxy or a traced HTTP client on the
way can record it. An account that sends this address on to a domain of its own is `SETUP_REQUIRED`: a
typed domain could lead anywhere, so none is taken.

## Imports

The `users` stream reads the users with their email, phone and name.

An export is built by GetCourse over some time and returned whole. One call asks for it, the next ones
return its rows, up to 500 a page. While it is not ready, and at the limit, a page is `THROTTLED`, and the
caller reads again later with the same checkpoint. After five minutes of building, one call in four asks.
An export of more than 5,000 rows or 12 MiB, one not downloaded within 10 seconds and one not built
within two hours are asked for again in halves of their dates. A period of two dates is not halved: too
large it is `SETUP_REQUIRED`, too slow to download `TEMPORARILY_UNAVAILABLE`, and not built it is asked
for again.

GetCourse takes 100 export requests in two hours from an account, status checks and every page included,
and builds one export at a time. An import can use the whole limit, which holds up every other tool of
the account until the two hours pass.

## Left out

- **Orders and payments.** Neither is imported.
- **Consent.** The export of users has no subscription or opt-out, so none is reported.
- **Live events.** The "call a URL" operation of a process is not signed and carries only what its owner
  types into it, and reading a record back costs an export. The adapter receives no webhooks.
- Groups and additional fields.

Logo: [source](https://avatars.githubusercontent.com/u/20970498?s=128&v=4)
