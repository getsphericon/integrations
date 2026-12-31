# ClickHouse

`providers/clickhouse` keeps a Warehouse feed in a ClickHouse database of the customer's own. The account is `host`,
`port` (8443 by default), `database`, `username` and `password`; `account_id` is the host, port and database. Everything
goes over the HTTPS interface, through the official client. TLS cannot be turned off: a server that signs its
certificate itself needs its authority in `caCertificate`. No proxy of the environment is used.

The oldest server is 26.3, the oldest one that
[ClickHouse supports](https://github.com/ClickHouse/ClickHouse/blob/master/SECURITY.md) and tests its client against.

## Setup

The feed needs a database that nothing else uses, with the engine `Atomic` or `Shared`, which a new one has: only there
can two tables [change places in one step](https://clickhouse.com/docs/reference/statements/exchange). As an
administrator, with a password of your own:

```sql
CREATE DATABASE feed;

CREATE USER feed IDENTIFIED BY 'example-password';

GRANT SELECT, INSERT, ALTER ADD COLUMN, ALTER MODIFY COMMENT, ALTER DELETE, ALTER UPDATE,
      CREATE TABLE, CREATE VIEW, DROP TABLE, DROP VIEW
ON feed.* TO feed;
```

`ALTER UPDATE` is for the older servers, which ask for it when rows are deleted. A server with
[`table_engines_require_grant`](https://clickhouse.com/docs/reference/statements/grant#table-engine) also wants
`GRANT TABLE ENGINE ON ReplacingMergeTree TO feed`. ClickHouse Cloud has no such grant and needs none.

The adapter sends the settings on which its statements depend, whatever the user's profile has for them. A user bound
by `readonly`, or by constraints on these settings, cannot feed: `max_execution_time` and `lock_acquire_timeout`
have to be allowed up to 900 seconds.

Whoever reads the data needs `SELECT` on the whole database:

```sql
CREATE USER analyst IDENTIFIED BY 'example-password';

GRANT SELECT ON feed.* TO analyst;
```

A view reads its table
[with the rights of the reader](https://clickhouse.com/docs/reference/statements/create/view#sql-security), so a grant on
the view alone is not enough. A grant is kept by name, so it still holds after a table was loaded anew.

A reader needs the query analyzer, which is on by default. With `enable_analyzer = 0` an older server, 26.3 among them,
refuses the views that show properties of Events, and a property read through any view.

The connection check asks the server for each of these rights, then does with two tables and a view of its own what a
feed does: it makes them, adds a column, inserts a row, removes it by its Contact, puts one table in the place of the
other and drops all. It names what is missing in `missing_rights`.

## The tables

| Name                                                                         | What a query reads                          |
| ---------------------------------------------------------------------------- | ------------------------------------------- |
| `events`                                                                     | A table                                     |
| `contacts`, `orders`, `order_movements`, `broadcasts`, `automations`, `tags`, `ad_spend` | A view that shows the newest version of each row |
| `<name>__internal`                                                           | Not for reading: the rows behind such a view |
| `<name>__new`                                                                | Not for reading: a table that is loaded anew |
| `<name>__old`                                                                | Not for reading: the one it replaced, about to be dropped |
| `campaign_spend`, as the caller names it                                     | A view of `ad_spend` with the campaign of each row |
| Any other                                                                    | A view of the Events of one action          |

All tables are
[`ReplacingMergeTree`](https://clickhouse.com/docs/reference/engines/table-engines/mergetree-family/replacingmergetree):
a new version of a row is another row until the server merges the two. The views leave the older one out with `FINAL`.
`events` and the views over it are read without it, since an Event seldom changes and `FINAL` slows a large table. So a
count or a sum over them can have an Event twice for a while. Where every Event has to count once, add
`SETTINGS final = 1` to the query.

Revenue by day, in each currency. An Order's movements add up to what it is worth, less what was refunded:

```sql
SELECT toDate(occurred_at) AS day, currency, sum(amount) AS revenue
FROM order_movements
GROUP BY day, currency
ORDER BY day, currency;
```

The people who clicked each Broadcast, by its name:

```sql
SELECT broadcasts.name AS broadcast, uniqExact(events.contact_id) AS people
FROM events
JOIN broadcasts ON broadcasts.id = events.broadcast_id
WHERE events.action = 'message.clicked' AND NOT events.machine
GROUP BY broadcasts.id, broadcasts.name
ORDER BY people DESC, broadcast;
```

One person's history. `contact_id` has an index, which spares a query without `final = 1` most of the table. With it
ClickHouse also reads where a newer version of these Events could be, which can be a large part of the table:

```sql
SELECT occurred_at, action, channel, properties
FROM events
WHERE contact_id = (SELECT id FROM contacts WHERE email = 'ann@example.com')
ORDER BY occurred_at
SETTINGS final = 1;
```

People in each country:

```sql
SELECT country, count() AS people
FROM contacts
GROUP BY country
ORDER BY people DESC, country;
```

The goods ordered most, from the lines of the Orders:

```sql
SELECT line.name.:String AS product, count() AS orders
FROM orders ARRAY JOIN lines AS line
GROUP BY product
ORDER BY orders DESC, product;
```

Orders credited to each Automation:

```sql
SELECT automations.name AS automation, count() AS orders
FROM orders
JOIN automations ON automations.id = orders.automation_id
GROUP BY automations.id, automations.name
ORDER BY orders DESC, automation;
```

People with each tag:

```sql
SELECT tags.name AS tag, count() AS people
FROM contacts ARRAY JOIN tag_ids AS tag_id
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

## Properties and Custom fields

`properties`, `custom_fields` and the lines of an Order have the type
[`JSON`](https://clickhouse.com/docs/reference/data-types/newjson). A value keeps the type it was written with, so a
property that is `3` in one row and `2.5` in another is an `Int64` in the first and a `Float64` in the second, and
`.:Float64` finds only the second. Cast a number instead, which reads both:

```sql
SELECT sum(properties.amount::Nullable(Float64)) AS total
FROM events
WHERE action = 'order.completed'
SETTINGS final = 1;
```

The type changes some values:

- A key with a dot in it is a path: `{"a.b": 1}` reads as `{"a": {"b": 1}}`. When both are there, the first is kept.
- A key whose value is `null` or `{}` is left out.
- A whole number past 64 bits becomes the nearest `Float64`, and a number past a `Float64` a text. An object nested
  deeper than 200 levels becomes a text from there on. Otherwise one such value would fail the whole insert.

Whole numbers of 64 bits and the amounts of `order_movements`, a `Decimal(38, 9)`, are exact. A time or date outside of
the years 1900 to 2261, or 2299 for a date, is left empty, and where a column cannot be empty it is the nearest one
that fits.

## What you may do in the database

Keep your own tables, views and dictionaries in another database, from where they can read the feed's. Leave the
feed's tables as they are: do not change their comments, by which the feed knows its own, nor their columns, and add no
projection, which makes ClickHouse
[refuse to delete rows](https://clickhouse.com/docs/reference/statements/delete).

A table that you drop, `events` or a `<name>__internal`, is not made again with the new rows alone: a load that
`continues` it is refused with `missing_table`, and the whole table is loaded anew. A view that you drop is made again.

A column that the feed's tables no longer have in the contract, as `contacts.source` since it became `created_via`, stays
until its table is loaded anew, and the new table is without it. Until then the rows that stood keep its value, a new or
changed row has it empty, and the new column is empty in the rows that were not sent since. Empty is an empty text in a
column that takes no `NULL`, as these two are.

A view of yours over any table reads the new one after a table was loaded anew. A materialized view of yours over
`events` gets what is inserted there:

- It keeps its own rows when `events` is loaded anew, gets none of those loaded for that, and goes on after it.
- When it fails, the insert of the feed fails with it, and the feed stands still until it is put right.
- A removal does not reach it. Delete the rows of a person who was erased there too.
- After an error the same rows are sent again, and a new version of an Event is inserted as a row, so such a view can get
  an Event twice. Have it write to a `ReplacingMergeTree(version)` sorted by the same columns as `events`, as here, or
  use a [refreshable one](https://clickhouse.com/docs/reference/statements/create/view#refreshable-materialized-view).

```sql
CREATE DATABASE reports;

CREATE TABLE reports.clicks (id Int64, version Int64, contact_id Nullable(Int64), occurred_at DateTime64(6, 'UTC'))
ENGINE = ReplacingMergeTree(version) ORDER BY (occurred_at, id);

CREATE MATERIALIZED VIEW reports.clicks_feed TO reports.clicks AS
SELECT id, version, contact_id, occurred_at FROM feed.events WHERE action = 'message.clicked';
```

## Removals

A removal is a [lightweight delete](https://clickhouse.com/docs/reference/statements/delete): it marks the rows. From its
answer on no query finds them, except one with `apply_deleted_mask = 0`, and their bytes stay on the disk until the
server merges that part of the table. Where they have to go within a known time, run this as an administrator for `events`
and each `<name>__internal`, as often as that time asks:

```sql
ALTER TABLE feed.events APPLY DELETED MASK;
```

The setting [`min_age_to_force_merge_seconds`](https://clickhouse.com/docs/reference/settings/merge-tree-settings/min-age)
is not enough: it merges old parts with each other, and a table that is down to one part keeps its marked rows. The
files of the part before stay for eight more minutes, the server's `old_parts_lifetime`. Mind your backups too.

A load takes the rows out before it adds a column or makes a view, so a right that is missing for these does not keep a
person who was erased in the table.

Queries, inserts and deletes have a `max_execution_time` that ends before the call does. A delete that runs past it
[goes on](https://clickhouse.com/docs/reference/statements/alter#mutations), and changes only the rows that were there when
it began, so it takes out none that a later load brings back. ClickHouse does not end a statement that makes, renames,
exchanges or drops a table by that time, so one whose answer was lost can still come late. A swap looks at what stands
before it drops the old table, and undoes such a one.

## Tests

`CLICKHOUSE_TEST_URL=http://default:password@127.0.0.1:8123 go test ./providers/clickhouse` makes databases and users
there and drops them. It needs a user who may do so, such as `default` of the official image with
`CLICKHOUSE_DEFAULT_ACCESS_MANAGEMENT=1`; the tests put TLS in front of the server themselves. Without the variable
the tests skip locally and fail in CI.
CI runs them on ClickHouse 26.12.

## Deployment option

`clickhouse.allowPrivateHosts`: `false`. Servers must be at public addresses. Set `true` only where callers may reach private
hosts. TLS stays on.

Logo: [source](https://avatars.githubusercontent.com/u/54801242?s=128&v=4)
