# BigQuery

`providers/bigquery` keeps a Warehouse feed in a BigQuery dataset of the customer's own. The account is `project`,
`dataset`, `location` and `serviceAccountKey`; `account_id` is `<project>.<dataset>`.

**What is proved and what is not.** CI runs the contract's suite against an [emulator](#tests), which holds little of
what makes BigQuery what it is. Until the [live test](#the-live-test) has run against a real dataset, everything under
[Only a real dataset shows](#only-a-real-dataset-shows) rests on Google's documentation alone.

## Setting it up

In a project with [billing](https://docs.cloud.google.com/bigquery/docs/sandbox), as the sandbox allows no DML and
lets every table expire:

```sh
gcloud services enable bigquery.googleapis.com --project example-project

bq --location=EU mk --dataset --max_time_travel_hours=48 example-project:feed

gcloud iam service-accounts create feed --project example-project

gcloud projects add-iam-policy-binding example-project \
  --member serviceAccount:feed@example-project.iam.gserviceaccount.com --role roles/bigquery.jobUser

bq query --use_legacy_sql=false \
  'GRANT `roles/bigquery.dataEditor` ON SCHEMA `example-project`.feed
   TO "serviceAccount:feed@example-project.iam.gserviceaccount.com"'

gcloud iam service-accounts keys create feed.json --iam-account feed@example-project.iam.gserviceaccount.com
```

| Role | Where | What for |
| --- | --- | --- |
| BigQuery Job User, `roles/bigquery.jobUser` | The project | To run the load jobs and the queries |
| BigQuery Data Editor, `roles/bigquery.dataEditor` | The dataset alone | To make, fill, change and drop the tables and the views |

A role of your own takes `bigquery.jobs.create` on the project, and on the dataset `bigquery.datasets.get` and
`bigquery.tables.create`, `.delete`, `.get`, `.getData`, `.list`, `.update` and `.updateData` ([IAM
roles](https://docs.cloud.google.com/bigquery/docs/access-control)). No role of the project's is needed that reads
other datasets, and no Cloud Storage bucket.

Whoever reads the data gets `roles/bigquery.dataViewer` on the dataset or on single tables, and
`roles/bigquery.jobUser` on the project that pays for their queries.

The connection check looks at the feed only when the request names one. It asks for every right by its name, says
which of the two roles is missing, and then does with tables of its own what a feed does: a load job, a load, a
removal, a new column, a view and a swap. That is estimated at ten seconds or more, for which a check has 25. It drops
them again, and should it be cut off they expire within an hour.

## The tables

| Name | What it is |
| --- | --- |
| `events`, `contacts`, `orders`, `order_movements`, `broadcasts`, `automations`, `tags` | A table with each row once, in its newest version |
| Any other | A view of the Events of one action |
| `<name>__rows_<random>` | Not for reading: the rows of a load on their way, dropped at its end |
| `<name>__new_<random>` | Not for reading: a table that is loaded anew |

The names, the columns and their meaning are those of every database. `properties`, `custom_fields` and the lines of
an Order are [`JSON`](https://docs.cloud.google.com/bigquery/docs/json-data), amounts are `NUMERIC` and exact, times
are `TIMESTAMP` with microseconds.

`events` is partitioned by the month of `occurred_at` and clustered by `action` and `occurred_at`, so that a query on
one action over a period reads little else. Not by the day: a table has [10,000
partitions](https://docs.cloud.google.com/bigquery/quotas#partitioned_tables) at most and one job changes 4,000 of
them, which a history with a few odd dates could pass. The months there can be are 2,280. The other tables are
clustered by `id`.

```sql
SELECT DATE(occurred_at) AS day, currency, SUM(amount) AS revenue
FROM feed.order_movements
GROUP BY day, currency
ORDER BY day, currency;
```

```sql
SELECT broadcasts.name AS broadcast, COUNT(DISTINCT events.contact_id) AS people
FROM feed.events
JOIN feed.broadcasts ON broadcasts.id = events.broadcast_id
WHERE events.action = 'message.clicked' AND NOT events.machine
  AND events.occurred_at >= TIMESTAMP '2026-01-01'
GROUP BY broadcasts.id, broadcasts.name
ORDER BY people DESC, broadcast;
```

```sql
SELECT JSON_VALUE(line, '$.name') AS product, COUNT(*) AS orders
FROM feed.orders, UNNEST(lines) AS line
GROUP BY product
ORDER BY orders DESC, product;
```

### Values

What BigQuery would refuse is changed, as one such value would fail every load after it:

- `events.occurred_at` before 1970 becomes the start of 1970, and after 2159 the end of 2159: [DML on a partitioned
  table](https://docs.cloud.google.com/bigquery/docs/using-dml-with-partitioned-tables) takes no other date.
- A date of the year 0 is left empty.
- A zero byte and half of a surrogate pair become `U+FFFD`.
- In JSON, a whole number past 64 bits becomes the nearest double, as do digits that a double has no room for; a
  number past a double becomes a text. That is [what BigQuery's JSON
  holds](https://docs.cloud.google.com/bigquery/docs/reference/standard-sql/json_functions#parse_json). An amount that
  has to be exact is a string.
- What is nested more than 200 deep becomes its JSON as a text. BigQuery takes
  [500](https://docs.cloud.google.com/bigquery/docs/json-data).
- Of a key that an object has twice, one value is kept. An object that BigQuery refuses for another reason is kept as
  `{"unreadable": "<its text>"}`.

A view of one action gives each property its type. A value of another type, or one that its type cannot hold, such as
30 February, reads as `NULL`, or as an empty object or array, and never fails the query.

## How it works, and why so

### How rows go in

One [load job](https://docs.cloud.google.com/bigquery/docs/batch-loading-data) from the request puts the rows of a
call into a table of the call's own, and one query takes them from there.

- **A load job** costs nothing, takes a call of any size and needs no bucket. Its rows can be changed at once.
- **Not `tabledata.insertAll`**: its rows [cannot be updated or deleted for 30
  minutes](https://docs.cloud.google.com/bigquery/docs/data-manipulation-language), so that a person could not be
  erased.
- **Not the Storage Write API**: it would do, but costs by the byte and brings gRPC and a protobuf descriptor for each
  table. Its [change data capture](https://docs.cloud.google.com/bigquery/docs/change-data-capture) forbids DML, which
  a removal by Contact needs.
- **Not rows in the query itself**: a query's text and parameters stay in the [history of
  jobs](https://docs.cloud.google.com/bigquery/docs/information-schema-jobs) for 180 days, where a person who is
  erased would still be. The ids of removed rows and Contacts do stand there, and nothing else of them.
- **Not straight into the table**: it would hold a row twice between the load and the next step, and each load job
  counts against the [1,500 changes a day](https://docs.cloud.google.com/bigquery/quotas#standard_tables) that a table
  takes. DML does not. A feed that loads every few minutes stays clear of it, as each load job here has a table of its
  own. Of the 100,000 load jobs that a project may run a day, a load takes one.

### How a row is replaced

In one [transaction](https://docs.cloud.google.com/bigquery/docs/transactions) the rows that have a version as new or
newer waiting are deleted, and then those that the table lacks are inserted. A reader sees all of a load or none, and
never a row twice. A `MERGE` would do the same in one statement, but reads every column of the table's part it looks
at. The delete [is
charged](https://docs.cloud.google.com/bigquery/docs/reference/standard-sql/dml-syntax#on-demand-query-size-calculation)
for the partitions that it changes, and for the rest only for `id`, `version` and `occurred_at`.

### How a table takes the place of another

A table loaded anew grows beside the present one. The swap empties the present one with `TRUNCATE TABLE` and inserts
the new rows, in one transaction, and drops the other. So the table that readers know stays the same table. What you
put on it stays: grants, labels, expiry, a required partition filter, [row access
policies](https://docs.cloud.google.com/bigquery/docs/using-row-level-security-with-features), policy tags, and
materialized views.

It reads the new table once, which the customer pays for. The free ways lose something:

- A copy job with `WRITE_TRUNCATE` and `CREATE OR REPLACE TABLE` [remove the row access
  policies](https://docs.cloud.google.com/bigquery/docs/row-level-security-intro) without a word, and everybody would
  see every row.
- `ALTER TABLE RENAME` leaves a moment without a table, and grants on it are lost.
- A view in front of the rows cannot carry a policy, and hides the partitions and clusters from whoever looks at it.

### A removal comes first

A load takes the removed rows out before it adds a column, changes a view or takes in a row, in a transaction of its
own. So nothing that refuses one of those keeps an erased person in the table.

What is deleted is gone for every query at once. BigQuery itself keeps it longer:

1. [Time travel](https://docs.cloud.google.com/bigquery/docs/time-travel) lets anybody who may read the table read it
   as it was, for 7 days unless the dataset says less. Two days is the least there is: `ALTER SCHEMA feed SET OPTIONS
   (max_time_travel_hours = 48);`. A table that was dropped keeps the window it had then, so set it before the first
   load.
2. Fail-safe then keeps it 7 more days. Nobody can query it, only Google's support can restore it, and nothing
   shortens it.

So an erased person is out of reach after 9 days with the shortest window, and after 14 with the usual one. This is so
for the tables of the feed's own too. Snapshots, clones and copies that you make keep what they hold until you drop
them.

### Lost calls

A job runs on when its caller is gone. Nothing of a lost call may put back an old table, a removed row or an older
load:

- Every job has its caller's deadline as its
  [`jobTimeoutMs`](https://docs.cloud.google.com/bigquery/docs/reference/rest/v2/Job), and is cancelled when the call
  ends. Google does both as well as it can and promises neither, so they are not relied on.
- Every transaction first takes the table for itself, with a `DELETE` that matches nothing, as Google recommends. A
  second one then [fails at once](https://docs.cloud.google.com/bigquery/docs/transactions#transaction_concurrency),
  and the adapter tries it again until the first has ended.
- Then the transaction compares its start with the call's deadline and ends itself when it is late.
- A table beside another one, and that with the rows of a call, have a new random name each time. The next call drops
  those it finds. A late job that reads or fills one finds nothing, and none may make its table.
- The mark of a table is changed only if [nobody changed the table
  since](https://docs.cloud.google.com/bigquery/docs/api-performance).

A swap asked for again after a lost answer puts the same rows in again, or finds by the mark that it is done.

The feed knows its own by a mark at the end of the `description` of each table and view. A label could not hold it:
its value has [63 characters](https://docs.cloud.google.com/bigquery/docs/labels-intro#requirements) at most, all in
lower case.

## What it costs

BigQuery bills the customer. Storage aside, the feed pays for what its queries read, by the [on-demand
price](https://cloud.google.com/bigquery/pricing) with the first TiB of a month free, or in the time of a reservation.
Each query is charged for 10 MB of every table it names at the least.

These are estimates from the sizes of the types, not measurements, for 100 million Events of 300 bytes, 4 million of
them a month, and a pass every 30 minutes, which is 48 a day:

| What a pass does to `events` | What it reads | A day of such passes |
| --- | --- | --- |
| Adds a few new Events | `id`, `version` and `occurred_at` of their months, twice: 0.2 GB | 10 GB |
| Changes Events that are there | The same, and all columns of each month with a changed one: 1.4 GB a month | 70 GB for one month |
| Removes a row or a person | `id` and `contact_id` of the whole table, 1.6 GB, and each month with such a row | 77 GB and more |

So a pass with few new rows never reads the table, only three columns of the months that its rows are of.

- **The other tables** have no partitions. A pass that changes one row of `contacts` is charged for all of it: 1 GB
  for a million people of 1 kB, 48 GB a day at 48 passes. Three quarters of that go away with a pass every two hours.
- **The first load** of these Events in calls of 50,000 rows reads about 400 GB in all.
- **A swap** reads the new table once: 30 GB.
- **Turning a feed on again** sends the history into the table that stands. It is charged for whole months in every
  call, some terabytes in all. Loading the table anew is cheaper.
- A pass with neither rows nor removals runs no query.

A reservation with few slots may need longer for a swap of a large table than the 15 minutes of a call. The swap then
changes nothing and is tried again.

## What you may build on it

- **A view or a materialized view** is bound to the name and works on after a swap. Keep it in another dataset.
- **Grants, labels, an expiry, a description of a column, `require_partition_filter`** stay, through a swap too. The
  feed works with a required partition filter. Do not change the tables' own descriptions: the feed knows its own by
  them.
- **A column of your own** stays, but a row that the feed replaces loses its value there, and a swap all of them.
- **A default expiry** of the dataset's tables or partitions would delete the feed's rows. The feed's new tables take
  none of it over. One that you set on a table later is yours, and the feed leaves it.
- **A row access policy, a policy tag or a mask on a column**: the table keeps them, and a swap too. But new rows, and
  a whole table that is loaded anew, lie for a while in tables beside it that have none, and whoever may read the
  whole dataset would see there what the policy hides. So the feed takes only removals into such a table and is
  refused with `SETUP_REQUIRED`, which the check says too. A row access policy without a `TRUE` filter for the service
  account keeps even removals out, with `PERMISSION_DENIED`. Give the readers nothing on the feed's dataset instead,
  and show them [authorized views](https://docs.cloud.google.com/bigquery/docs/authorized-views) from another one, or
  tables of your own with the policies.
- **A table that you drop** is loaded anew as a whole. A view that you drop is made again.

## Tests

`BIGQUERY_TEST_URL=http://127.0.0.1:9050 go test ./providers/bigquery` runs against the
[emulator](https://github.com/goccy/bigquery-emulator). Without the variable the tests that need it are skipped,
except in CI.

```sh
docker run --rm -p 127.0.0.1:9050:9050 \
  ghcr.io/goccy/bigquery-emulator:0.8.1@sha256:f4e428d265a93dc5ce36c294e1c584c7c9b384117d47ab8ddbb63d8d50b7f393 \
  --project=example --dataset=feed
```

It holds the rows, runs the load jobs, and answers the queries, views, `JSON` and `NUMERIC` of the feed. The tests put
a stand-in before it at Google's addresses, which answers as the documentation says and proves nothing about BigQuery.
That does what the emulator lacks:

- The token, the location of a dataset, IAM, `If-Match`, row access policies, a default expiry, the parts of an
  upload, and jobs that run on without their caller.
- `ASSERT`, which the emulator passes over, and the refusal of a second transaction.
- The tables' descriptions and columns, and the views. The emulator does not show a new column of a table or a new
  query of a view, and it grows with every table that is dropped until it breaks. So the tests drop none there: they
  empty it and use it again.
- A path in `JSON` that leads through a text, which fails there and is `NULL` in BigQuery. The query is changed on its
  way.

### Only a real dataset shows

- That a transaction is taken back as a whole, that a second one is refused, and that a late one ends itself.
- That the two roles are enough, and what BigQuery answers where one is missing.
- What a query reads: the partitions left out and the bytes charged are the documentation's.
- That a load job, a query and a removal work with a required partition filter, and that a swap keeps grants and
  policies.
- That a cancelled job stops, and whether a large swap ends within a call.
- What a check takes of the 25 seconds that it has.
- The sandbox, quotas, default expiry and time travel.

### The live test

```sh
BIGQUERY_LIVE_KEY_FILE=feed.json BIGQUERY_LIVE_DATASET=example-project.feed_test \
  go test -tags live -run Live -count=1 -timeout 4h -v ./providers/bigquery
```

It runs the whole contract suite, embedded and over gRPC, and then the odd values, a large load, what a customer puts
on a table, a row access policy, and the bytes that a small load reads. It does so in this one dataset, one check
after another. The dataset has to be **empty**: the test refuses one that holds anything, and drops all that is in it
after each check. A run that was cut off can leave tables, to be dropped by hand before the next one.

What it needs:

- A project **with billing** and the BigQuery API enabled, and a dataset used for nothing else, in any location.
- The service account of the key with `roles/bigquery.jobUser` on the project and `roles/bigquery.dataEditor` on the
  dataset, as for a feed. These also allow the [session](https://docs.cloud.google.com/bigquery/docs/sessions-intro)
  in which the test holds a table.
- For the check of a row access policy `roles/bigquery.dataOwner` on the dataset as well. Run it without this role
  first, since that is how the two roles are proved to be enough; the check is then skipped.
- To see that a default expiry does no harm, a dataset with one: `bq mk --dataset --default_table_expiration=86400 …`.

It runs some thousand small queries of 10 to 30 MB, far below the free TiB of a month, and may take hours, since each
job of BigQuery takes seconds.

Logo: [source](https://avatars.githubusercontent.com/u/2810941?s=128&v=4)
