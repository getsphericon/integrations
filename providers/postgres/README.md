# PostgreSQL

`providers/postgres` imports people from a table or a view of the customer's own database, and keeps a
[Warehouse feed](#the-feed) in a schema of it. The account is `host`, `port`, `database`, `username`, `password` and
`tls`, with a `schema` for a feed; `account_id` is the host, port and database. An import uses neither the `schema`
nor any right of a feed.

## The import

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

## The connection

`tls` is `verify` by default, by the system's authorities or the `caCertificate` given. `unverified`
encrypts without checking who answers, and then a server that asks for the password in clear is refused. A
private address is refused unless the deployment sets `postgres.allowPrivateHosts`, which also offers
`disable`; a public address is never reached without TLS. A server that sends more than 8 MiB in one
connection is cut off. The process's own `PG*` variables have no effect, but `PGSERVICE` must not be set.

## The feed

A feed takes PostgreSQL 15 or later: 14 has been
[without support](https://www.postgresql.org/support/versioning/) since November 2026. The import takes older ones too.
The database has to be in UTF-8, as any other encoding lacks some characters.

As an administrator, with a password of your own:

```sql
CREATE ROLE sync LOGIN PASSWORD 'example-password';

CREATE SCHEMA feed;

GRANT USAGE, CREATE ON SCHEMA feed TO sync;
```

The user of an import can be the same. It needs no right to make temporary tables. For whoever reads the data:

```sql
CREATE ROLE analyst LOGIN PASSWORD 'example-password';

GRANT USAGE ON SCHEMA feed TO analyst;
```

Signed in as `sync`, whose tables they are:

```sql
ALTER DEFAULT PRIVILEGES IN SCHEMA feed GRANT SELECT ON TABLES TO analyst;

GRANT SELECT ON ALL TABLES IN SCHEMA feed TO analyst;
```

The connection check looks at the feed only when the request names one. It says which of `USAGE ON SCHEMA`,
`CREATE ON SCHEMA` and `OWNER`, the ownership of the feed's own tables, is missing. Then it does with tables of its own
what a feed does, in a transaction that is rolled back. Other tables may stand in the schema, unless they have a name
of the feed's.

### The tables

| Name                                                                                   | What it is                                   |
| -------------------------------------------------------------------------------------- | -------------------------------------------- |
| `events`, `contacts`, `orders`, `order_movements`, `broadcasts`, `automations`, `tags` | A view of the rows, each once in its newest version |
| Any other                                                                              | A view of the Events of one action           |
| `<name>__internal`                                                                     | Not for reading: the table behind the view   |
| `<name>__new`                                                                          | Not for reading: a table that is loaded anew |

The queries below find them after `SET search_path TO feed`. Revenue by day, in each currency. An Order's movements add
up to what it is worth, less what was refunded:

```sql
SELECT (occurred_at AT TIME ZONE 'UTC')::date AS day, currency, sum(amount) AS revenue
FROM order_movements
GROUP BY day, currency
ORDER BY day, currency;
```

The people who clicked each Broadcast, by its name:

```sql
SELECT broadcasts.name AS broadcast, count(DISTINCT events.contact_id) AS people
FROM events
JOIN broadcasts ON broadcasts.id = events.broadcast_id
WHERE events.action = 'message.clicked' AND NOT events.machine
GROUP BY broadcasts.id, broadcasts.name
ORDER BY people DESC, broadcast;
```

One person's history:

```sql
SELECT occurred_at, action, channel, properties
FROM events
WHERE contact_id = (SELECT id FROM contacts WHERE email = 'ann@example.com')
ORDER BY occurred_at;
```

The goods ordered most, from the lines of the Orders:

```sql
SELECT line ->> 'name' AS product, count(*) AS orders
FROM orders CROSS JOIN jsonb_array_elements(lines) AS line
GROUP BY product
ORDER BY orders DESC, product;
```

People with each tag:

```sql
SELECT tags.name AS tag, count(*) AS people
FROM contacts CROSS JOIN unnest(tag_ids) AS tag_id
JOIN tags ON tags.id = tag_id
GROUP BY tags.id, tags.name
ORDER BY people DESC, tag;
```

`events` has an index on `action` with `occurred_at` and one on `contact_id` with `occurred_at`, for one action over a
period and for one person. They make the first load slower: 3 million rows took 32 seconds with them and 9 without. They
are made with the table all the same, since nobody says when a first load is over, and building them later could take
longer than a call may last.

### Values

`properties`, `custom_fields` and the lines of an Order are [`jsonb`](https://www.postgresql.org/docs/current/datatype-json.html),
amounts are `numeric` and exact, times are `timestamptz` with microseconds. What `jsonb` or `text` refuses is changed, as
one such value would fail every load after it:

- A zero byte and half of a surrogate pair become `U+FFFD`.
- In JSON, a number past a `double precision` becomes a text, one too small for it 0, and one of more than 1000
  characters the nearest `double precision`.
- Of a key that an object has twice, the last value is kept.

A view of one action gives each property its type. A value of another type, or one that its type cannot hold, such as
30 February, reads as `NULL`, or as an empty list or object, and never fails the query.

### What you may build on it

PostgreSQL ties a view to the table it was made over, not to the table's name. A table that is loaded anew is another
one, so a view of yours over it would go on showing the old rows or keep it from being dropped. That is why the names
you read are views of the feed: such a view [is given the new table](https://www.postgresql.org/docs/current/sql-createview.html)
in place, and with it stay its grants and all that you built on it. Of the other ways, deleting and inserting the whole
history in one transaction would double the table, and making your views again would need their ownership.

- **A view** works on, also one that names its columns. One made with `SELECT *` does not gain a column that is added
  later, as with any table.
- **A materialized view** works on, and has the new rows after its next `REFRESH`.
- **A foreign key** to these names is refused by PostgreSQL, since they are views. Join by the `id` instead.
- **A view over a view of one action** also works on. While it stands, PostgreSQL refuses to take a column out of the
  view below it or to change a column's type, so that view keeps its old columns until yours is gone.
- **Nothing on a `<name>__internal`**: a view or a foreign key of yours there makes the swap fail with
  `SETUP_REQUIRED`, and an index is gone after it.

Keep what you build in another schema. Do not change the comments of the feed's tables, by which it knows its own. A
`<name>__internal` that you drop is loaded anew as a whole; a view that you drop is made again.

### Locks and lost calls

A load blocks no reader, and a query sees all of it or nothing. To swap a table, or to change its columns, the feed
needs an [`ACCESS EXCLUSIVE`](https://www.postgresql.org/docs/current/explicit-locking.html) lock for a moment. It waits
for the queries that run, and every later query waits behind it. So it waits for one second at first and for eight at
most, lets the queries pass, and tries again until the call ends with `TEMPORARILY_UNAVAILABLE`. The swap is one
transaction, so a try that failed changed nothing, and a swap sent again after a lost answer sees by the table's
comment that it is done.

A call that was lost may leave a statement running, and even its `COMMIT` may still arrive. Two things keep it from
undoing a removal:

- Each transaction first takes an
  [advisory lock](https://www.postgresql.org/docs/current/explicit-locking.html#ADVISORY-LOCKS) for its table, so the
  next one starts when the lost one has ended and sees what it wrote.
- The [limits](https://www.postgresql.org/docs/current/runtime-config-client.html) of a transaction end it with its
  call. `statement_timeout` ends a statement that runs or waits, `lock_timeout` only a wait for a lock,
  `idle_in_transaction_session_timeout` a session that waits for a client that is gone, and `transaction_timeout`, from
  version 17 on, all of the transaction.

They are set for the transaction and not for the session, so all of this also holds behind a connection pooler in
[transaction mode](https://www.pgbouncer.org/features.html), which gives the session to others in between.

A removal in the same load as the person's rows goes first, so rows that the caller sends after it stay: which of them
to send is the caller's to know. A removed row is gone for every query at once. Its bytes stay in the table until
[VACUUM](https://www.postgresql.org/docs/current/routine-vacuuming.html), which the server runs by itself, and in the
write-ahead log and your backups for as long as you keep them.

## Tests

`POSTGRES_TEST_URL=postgres://user:password@host/database go test ./providers/postgres` makes schemas, users and a
database there and drops them, so it needs a superuser. Without the variable they are skipped, except in CI, which runs
them on the oldest and the newest server that takes a feed.

## Deployment option

`postgres.allowPrivateHosts`: `false`. Databases must be at public addresses and use TLS. Set `true` only where callers may
reach private hosts; a connection to such a host may then go without TLS.

Logo: [source](https://avatars.githubusercontent.com/u/177543?s=128&v=4)
