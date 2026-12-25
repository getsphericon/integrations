# PostgreSQL

`providers/postgres` imports people from a table or a view of the customer's own database. The account is
`host`, `port`, `database`, `username`, `password` and `tls`; `account_id` is the host, port and database.
Each read opens one connection and one read-only transaction, runs for at most 20 seconds and changes
nothing in the session, so a connection pooler works too.

The `customers` stream takes the `table`, with its schema when it is not in the search path. Its columns are
known by name: `id` and `updated_at` are required, with `email` or `phone`; `first_name`, `last_name`,
`locale`, `email_subscription` and `email_subscription_at` are read when there. The names `firstName`,
`lastName`, `updatedAt`, `emailSubscription` and `emailSubscriptionAt` are read too. A view gives other
tables these names. Every other column is read only when `columns` lists it, up to 50 of them, and becomes
`custom.<column>`: text, numbers, booleans, dates, times, enums and UUIDs. A text of more than 1000
characters is left out. A whole number beyond 2^53 is left out too: cast it to text in the view. A table
that lacks a column, has one of another type or repeats an `id` is `SETUP_REQUIRED`. An `id` is a built-in
text, whole or decimal number, or UUID, so not `citext`; a row without one is not read.

`email_subscription` holds `subscribed`, `unsubscribed` or nothing. A person with any other value is
reported as `skipped` and invalid, since it may be a refusal.

People are paged by `id`. A period reads those whose `updated_at` lies in it, so a change that leaves
`updated_at` as it was is not seen, nor is one of a transaction that ended later than the caller's overlap
of periods. A time without a zone is taken as UTC, so the changes of a table that keeps local time are
missed. So are those of a replica that lags beyond the overlap. A materialized view is refused, since its
rows appear at a refresh with an older `updated_at`. A deleted row is not reported. An index on `updated_at`
keeps the reads of changes small.

`tls` is `verify` by default, by the system's authorities or the `caCertificate` given. `unverified`
encrypts without checking who answers, and then a server that asks for the password in clear is refused. A
private address is refused unless the deployment sets `postgres.allowPrivateHosts`, which also offers
`disable`; a public address is never reached without TLS. A server that sends more than 8 MiB in one
connection is cut off. The process's own `PG*` variables have no effect, but `PGSERVICE` must not be set.

Its tests need a server: `POSTGRES_TEST_URL=postgres://user:password@host/database go test ./providers/postgres`
makes a schema there and drops it. Without the variable they are skipped, except in CI.

## Deployment option

`postgres.allowPrivateHosts`: `false`. Databases must be at public addresses and use TLS. Set `true` only where callers may
reach private hosts; a connection to such a host may then go without TLS.

Logo: [source](https://avatars.githubusercontent.com/u/177543?s=128&v=4)
