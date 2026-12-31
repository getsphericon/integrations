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

The user of an import can be the same. It needs no right to make temporary tables. Give `CREATE` on this schema to
nobody else: whoever has it can make a table under a name of the feed's, with the feed's mark, and the feed stops with
`PERMISSION_DENIED` until that table is gone. For whoever reads the data:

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
`CREATE ON SCHEMA` and `OWNER` is missing. Then it does with tables of its own what a feed does, in a transaction that
is rolled back. Other tables may stand in the schema, unless they have a name of the feed's.

`OWNER` is missing when the account got another user: the feed's tables belong to the first one. Hand them over with
`REASSIGN OWNED BY sync TO sync2`, and make the default privileges above again as `sync2`. Membership in `sync` is not
enough. A table that `sync2` makes belongs to `sync2`, and the views of `sync` in front of it could not read it, so a
swap is refused with `PERMISSION_DENIED` until then.

A database with a publication `FOR ALL TABLES` is refused, with the setting `database`. Such a publication takes in
every table that the feed makes. A
[subscriber](https://www.postgresql.org/docs/current/logical-replication-subscription.html) that lacks them stops at the
first row of one and tries again without end: the customer's own replication stands still, and the server keeps its
write-ahead log for it. A consumer that is no subscriber takes them, and the data of people goes on into the
customer's stream, where no removal reaches it. Give the feed another database, or have the publication name its tables or schemas, without the
feed's. The check sees this when it runs, and a load does not look for it.

### The tables

| Name                                                                                   | What it is                                   |
| -------------------------------------------------------------------------------------- | -------------------------------------------- |
| `events`, `contacts`, `orders`, `order_movements`, `broadcasts`, `automations`, `tags`, `ad_spend` | A view of the rows, each once in its newest version |
| `campaign_spend`, as the caller names it                                               | A view of `ad_spend` with the campaign of each row |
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

What each campaign spent, in each currency. A row that gives only a name is of the campaign whose id the other rows give
with that name, when there is one such id. `campaign_has_id` keeps an id apart from a name that reads the same:

```sql
SELECT campaign, campaign_has_id, currency, sum(spend) AS spend
FROM campaign_spend
GROUP BY campaign, campaign_has_id, currency
ORDER BY campaign, campaign_has_id, currency;
```

`events` has an index on `action` with `occurred_at` and one on `contact_id` with `occurred_at`, for one action over a
period and for one person. They make the first load slower: 3 million rows took 32 seconds with them and 9 without. They
are made with the table all the same, since nobody says when a first load is over, and building them later could take
longer than a call may last.

A transaction stays open while the rows of its load come in, for 15 minutes at the longest, and VACUUM keeps what was
deleted anywhere in the database since it began. A caller that reads its rows slowly does best with smaller loads.

### Values

`properties`, `custom_fields` and the lines of an Order are [`jsonb`](https://www.postgresql.org/docs/current/datatype-json.html),
amounts are `numeric` and exact, times are `timestamptz` with microseconds. What `jsonb` or `text` refuses is changed, as
one such value would fail every load after it:

- A zero byte and half of a surrogate pair become `U+FFFD`.
- In JSON, a number past a `double precision` becomes a text, one too small for it 0, and one of more than 1000
  characters the nearest `double precision`.
- Of a key that an object has twice, the last value is kept.
- A date of the year 0, which PostgreSQL does not have, is left empty.
- An `action` of more than 2000 bytes is cut to that. An entry of an index has
  [2704 bytes](https://www.postgresql.org/docs/current/btree.html) at most. An index of a part of the text, or of the
  rows with a short one, takes any text, but no query that only compares `action` would use it.

A view of one action gives each property its type. A value of another type, or one that its type cannot hold, such as
30 February, reads as `NULL`, or as an empty list or object, and never fails the query.

### What you may build on it

PostgreSQL ties a view to the table it was made over, not to the table's name. A table that is loaded anew is another
one, so a view of yours over it would go on showing the old rows or keep it from being dropped. That is why the names
you read are views of the feed: such a view [is given the new table](https://www.postgresql.org/docs/current/sql-createview.html)
in place, and with it stay its grants, its options such as `security_invoker`, and all that you built on it. After a swap
or a view made again, a right that somebody granted on is one that the feed's user granted, so revoking the first no
longer takes the second. Of the other ways, deleting and inserting the whole history in one transaction would double the
table, and making your views again would need their ownership.

- **A column that the contract no longer has**, as `contacts.source` since it became `created_via`, stays, also after a
  load anew, for a view cannot lose a column that another view reads. The feed writes it no more: the rows that are there
  keep its value until the table is loaded anew, and from then on it is `NULL`. To be rid of it, drop the view
  `contacts` and the table `contacts__internal`, with all that you built on them: the load that follows answers
  `missing_table`, the table is loaded anew, and it is made without the column.
- **A view** works on, also one that names its columns. One made with `SELECT *` does not gain a column that is added
  later, as with any table.
- **A materialized view** works on, and has the new rows after its next `REFRESH`.
- **A foreign key** to these names is refused by PostgreSQL, since they are views. Join by the `id` instead.
- **A view over a view of one action** also works on. While it stands, PostgreSQL refuses to take a column out of the
  view below it or to change a column's type, so that view keeps its old columns until yours is gone.
- **Nothing on a `<name>__internal`**: a view or a foreign key of yours there makes the swap fail with
  `SETUP_REQUIRED`. An index, a trigger, a rule and a security label, as extensions that mask columns use them, are gone
  after it, and a view that is made again loses its labels too. Mask a column in a view of your own.

A table is held by all that `DROP TABLE` without `CASCADE` refuses to take along: a view, a materialized view, a foreign
key, a function that names the table or its rows. While there is one, the check answers `SETUP_REQUIRED` without a name.
This names each, with the table it holds:

```sql
WITH RECURSIVE dropped AS (
  SELECT oid AS held, 'pg_class'::regclass::oid AS classid, oid AS objid
  FROM pg_class
  WHERE relnamespace = 'feed'::regnamespace AND relkind = 'r' AND relname ~ '__(internal|new)$'
  UNION
  SELECT held, d.classid, d.objid
  FROM dropped JOIN pg_depend d ON d.refclassid = dropped.classid AND d.refobjid = dropped.objid
  WHERE d.deptype <> 'n'
)
SELECT DISTINCT held::regclass AS held, pg_describe_object(coalesce(v.tableoid, d.classid), coalesce(v.oid, d.objid), 0) AS by
FROM dropped
JOIN pg_class t ON t.oid = held
JOIN pg_depend d ON d.refclassid = dropped.classid AND d.refobjid = dropped.objid AND d.deptype = 'n'
LEFT JOIN pg_rewrite r ON d.classid = 'pg_rewrite'::regclass AND r.oid = d.objid
LEFT JOIN pg_class v ON v.oid = r.ev_class
WHERE (held, d.classid, d.objid) NOT IN (TABLE dropped)
  AND (v.relnamespace, v.relname || '__internal') IS DISTINCT FROM (t.relnamespace, t.relname::text);
```

Drop what it names, or have it read the view `<name>` instead.

Put no [row security](https://www.postgresql.org/docs/current/ddl-rowsecurity.html) on the feed's tables. A policy
belongs to one table, and the new one would show everybody the rows that it kept from them. So while a
`<name>__internal` has row security, a swap changes nothing and answers `SETUP_REQUIRED`, and so does the check. Make a
view of your own in another schema that shows the rows which a reader may see, and grant that one alone.

Keep what you build in another schema. Do not change the comments of the feed's tables, by which it knows its own. A
`<name>__internal` that you drop is loaded anew as a whole; a view that you drop is made again.

### What waits for what

A load first takes out what is removed, in a transaction of its own, and then puts all of its rows in at once. Neither
blocks a reader. While a new column waits for the queries that run, an Event that outlives its erased person can be
missing until the load succeeds: the removal goes first on purpose.

To swap a table, or to change its columns or a view, the feed needs an
[`ACCESS EXCLUSIVE`](https://www.postgresql.org/docs/current/explicit-locking.html) lock for a moment. It waits for the
queries that run, and every later query waits behind it. So:

- A view of one action that somebody reads stays as it is, and a later load changes it.
- For a table the feed waits one second at first and eight at most, lets the queries pass and tries again, until the
  call ends with `TEMPORARILY_UNAVAILABLE`. A swap is one transaction, so a try that failed changed nothing.
- When the network is lost while readers are kept out, the server lets them in after five seconds.

A swap needs a moment when nobody reads the table. A report of hours, a dump, a session that was left in a transaction
or reports that always overlap hold it up for as long as they last, and the feed is reported as failing. Until the swap
is done the present table gets neither rows nor removals, so a person who was erased since is still in it. This shows
who reads it, the longest first:

```sql
SELECT pid, usename, application_name, state, now() - xact_start AS since, query
FROM pg_stat_activity
WHERE pid IN (SELECT pid FROM pg_locks WHERE relation = 'feed.events__internal'::regclass AND granted)
ORDER BY since DESC;
```

Wait for it, end it with `SELECT pg_terminate_backend(pid)`, or leave a gap between reports.

### Lost calls

A call that was lost may leave a statement running, and even its `COMMIT` may still arrive. Two things keep it from
undoing a removal:

- Each transaction first takes an
  [advisory lock](https://www.postgresql.org/docs/current/explicit-locking.html#ADVISORY-LOCKS) for its table, so the
  next one starts when the lost one has ended and sees what it wrote.
- The [limits](https://www.postgresql.org/docs/current/runtime-config-client.html) of a transaction end it with its
  call. `statement_timeout` ends a statement that runs or waits, `lock_timeout` only a wait for a lock,
  `idle_in_transaction_session_timeout` a session that waits for a client that is gone, and `transaction_timeout`, from
  version 17 on, all of the transaction.

A swap sent again after a lost answer sees by the comment of the table that it is done.

The limits are set for the transaction and not for the session, so all of this also holds behind a connection pooler in
[transaction mode](https://www.pgbouncer.org/features.html), which gives the session to others in between. PgBouncer's
statement mode allows no transactions and is not supported, neither for a feed nor for an import: the check answers
`SETUP_REQUIRED`. Use the port of a pool in another mode, or that of the server.

A removal goes before the rows of its load, so those that the caller sends for the same person stay: which of them to
send is the caller's to know. A removed row is gone for every query at once. Its bytes stay in the table until
[VACUUM](https://www.postgresql.org/docs/current/routine-vacuuming.html), which the server runs by itself, and in the
write-ahead log and your backups for as long as you keep them.

## Tests

`POSTGRES_TEST_URL=postgres://user:password@host/database go test ./providers/postgres` makes schemas, users and a
database there and drops them, so it needs a superuser. Without the variable the tests skip locally and fail in CI.
CI runs them on PostgreSQL 19.

## Deployment option

`postgres.allowPrivateHosts`: `false`. Databases must be at public addresses and use TLS. Set `true` only where callers may
reach private hosts; a connection to such a host may then go without TLS.

Logo: [source](https://avatars.githubusercontent.com/u/177543?s=128&v=4)
