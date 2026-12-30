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

The connection check looks at the feed only when the request names one. It makes a table of its own, asks for every
right on it by name, and says which of the two roles is missing. Then it does there at once what a feed does: a load
job, one transaction with the statements of a load, a removal and a swap, and a view that is changed. It also asks
each table that stands for a policy. That is estimated at ten seconds. A check that is not done 3 seconds before its
caller stops waiting, which are 22 of the usual 25, says `TEMPORARILY_UNAVAILABLE` and uses the rest to cancel its
jobs and to drop its tables. What it cannot drop expires within an hour.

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
- **Whole numbers go as strings** in its lines, since [JSON readers keep 53
  bits](https://docs.cloud.google.com/bigquery/docs/loading-data-cloud-storage-json#limitations) of a number.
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
at. A load has one `DELETE`, and one more for each 10,000 removals, because [each is
charged](https://docs.cloud.google.com/bigquery/docs/reference/standard-sql/dml-syntax#on-demand-query-size-calculation)
for the whole of a table without partitions, also when it finds nothing.

### How a table takes the place of another

A table loaded anew grows beside the present one. The swap empties the present one with `TRUNCATE TABLE` and inserts
the new rows, in one transaction, and drops the other. So the table that readers know stays the same table. What you
put on it stays: grants, labels, expiry, a required partition filter, [row access
policies](https://docs.cloud.google.com/bigquery/docs/using-row-level-security-with-features), policy tags, and
materialized views.

It reads the new table once, which the customer pays for. Where no table stands under the name, there is nothing to
keep, and the swap is a [`CREATE TABLE …
COPY`](https://docs.cloud.google.com/bigquery/docs/reference/standard-sql/data-definition-language#create_table_copy),
which reads nothing and takes any size. Over a table that stands, the free ways lose something:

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
- Every transaction begins with a `SELECT` that compares its start with the call's deadline and fails with
  [`ERROR`](https://docs.cloud.google.com/bigquery/docs/reference/standard-sql/debugging_functions#error) when it is
  late. Google's own example [ends a transaction](https://docs.cloud.google.com/bigquery/docs/transactions) with a
  `SELECT` that fails, and does not name `ASSERT` among the statements that a transaction may have.
- The first `DELETE` or `TRUNCATE` takes the table. A second transaction then [fails at
  once](https://docs.cloud.google.com/bigquery/docs/transactions#transaction_concurrency), and the adapter tries it
  again until the first has ended. Google does not say what becomes of one that began in time and comes to its first
  change after a later call is done. It should be refused, as its snapshot is older, and the quick part of the live
  test shows whether it is.
- A table beside another one, and that with the rows of a call, have a new random name each time. The next call drops
  those it finds. A late job that reads or fills one finds nothing, and none may make its table.
- The mark of a table is changed only if [nobody changed the table
  since](https://docs.cloud.google.com/bigquery/docs/api-performance).
- A call that cannot find out how its job ended, after ten failed requests in a row, says nothing of the load. It ends
  with an error, as the job may still change the table.

A swap asked for again after a lost answer puts the same rows in again, or finds by the mark that it is done.

The feed knows its own by a mark at the end of the `description` of each table and view. A label could not hold it:
its value has [63 characters](https://docs.cloud.google.com/bigquery/docs/labels-intro#requirements) at most, all in
lower case.

### What is tried again

By the reasons in Google's [table of errors](https://docs.cloud.google.com/bigquery/docs/error-messages) and its
[troubleshooting of queries](https://docs.cloud.google.com/bigquery/docs/troubleshoot-queries). Where one reason
stands for several faults, the text tells them apart.

| What Google says | What the adapter does |
| --- | --- |
| Another change of the table went first: "Concurrent conflicting update", "concurrent update", `aborted` | Sends the query again until the call ends |
| `backendError`, `internalError`, `jobBackendError`, `jobInternalError` of a query | Sends it four times, then `TEMPORARILY_UNAVAILABLE` |
| `rateLimitExceeded`, `jobRateLimitExceeded`, `userRateLimitExceeded`, `apiLimitExceeded` | Waits 1, 2, 4 and 8 seconds, then `THROTTLED`. Asking for the state of a job goes on until the call ends |
| `quotaExceeded` | `THROTTLED` |
| `notFound`, `duplicate`, `conditionNotMet`, `resourceInUse`, `resourcesExceeded`, `stopped`, `timeout`, `tableUnavailable`, "Destination deleted/expired during operation", rows in a streaming buffer, and a job's reason that is not known | `TEMPORARILY_UNAVAILABLE` |
| `accessDenied` | `PERMISSION_DENIED` |
| Any other `invalid` or `invalidQuery`, `billingNotEnabled`, `accessNotConfigured`, `blocked`, `policyViolation`, `responseTooLarge`, a limit of bytes that you set, `preconditionFailed` | `SETUP_REQUIRED`: somebody has to act |

## What it costs

BigQuery bills the customer. Storage aside, the feed pays for what its queries read, by the [on-demand
price](https://cloud.google.com/bigquery/pricing) with the first TiB of a month free, or in the time of a reservation.
Each query is charged for 10 MB of every table it names at the least.

These are estimates from the sizes of the types, not measurements, for 100 million Events of 300 bytes, which are 30
GB, 4 million of them or 1.2 GB a month, and a pass every 30 minutes, which is 48 a day.

Of a table with partitions Google charges a `DELETE` for "the total size of all partitions being updated". That can
mean the partitions with a deleted row, or all that the condition lets through. The [live test](#the-live-test) prints
which:

| What a pass does to `events` | If only months with a deleted row count | If all that the condition lets through count |
| --- | --- | --- |
| Adds a few new Events of this month | 0.2 GB, 10 GB a day | 1.4 GB, 67 GB a day |
| Changes Events that are there | 1.4 GB for each month, 67 GB a day | The same |
| Removes a row or a person | 1.6 GB, and 1.2 GB for each month with such a row: 134 GB a day for one | 30 GB, 1,440 GB a day |

- **The other tables** have no partitions, and each `DELETE` is charged for the whole table. `contacts` with a million
  people of 1 kB has 1 GB. A pass with rows is charged for 1 GB, also when all are new, and a pass with removals for
  another one: 48 GB a day, and 96 GB if every pass has both. Three quarters of that go away with a pass every two
  hours.
- **The first load** of these Events in 2,000 calls of 50,000 rows reads about 400 GB by the first reading, and by the
  second up to 2 TB more.
- **A swap** reads the new table once: 30 GB. It reads nothing where no table stands.
- **Turning a feed on again** sends the history into the table that stands. It is charged for whole months in every
  call, some terabytes in all. Loading the table anew is cheaper.
- A pass with neither rows nor removals runs no query.

### A swap that is too large for its call

A swap has the 15 minutes of a call. One that takes longer changes nothing, and is tried again from the start, for
which the customer pays again. Google names no speed. Reckoned with 5 MB a second for a
[slot](https://docs.cloud.google.com/bigquery/docs/slots), which is a guess that the live test measures:

| Slots | Fear it from |
| --- | --- |
| 100, a small reservation | 450 GB, or 1.5 billion Events of 300 bytes |
| 2,000, [the most of the on-demand price](https://docs.cloud.google.com/bigquery/quotas#query_jobs) | 9 TB |

A load that does not come to its end leaves the present table as it was. The customer can:

1. Give the project more slots for that time, by a reservation with autoscaling.
2. Or drop the present table, if nothing on it has to be kept: grants, policies, labels and columns of one's own go
   with it, and readers have no table until the next swap. That one copies, which takes no slots.

## What you may build on it

- **A view or a materialized view** is bound to the name and works on after a swap. Keep it in another dataset.
- **Grants, labels, an expiry, a description of a column, `require_partition_filter`** stay, through a swap too. The
  feed works with a required partition filter. Do not change the tables' own descriptions: the feed knows its own by
  them.
- **A column of your own** stays, but a row that the feed replaces loses its value there, and a swap all of them.
- **A default expiry** of the dataset's tables or partitions would delete the feed's rows. In such a dataset the
  feed's tables and views are made with an expiry of their own, the end of 2999, and partitions with one of a thousand
  years: [the default is then left
  out](https://docs.cloud.google.com/bigquery/docs/managing-tables#updating_a_tables_expiration_time). None at all
  cannot be asked for, as `CREATE TABLE` [ignores an option that is
  `NULL`](https://docs.cloud.google.com/bigquery/docs/reference/standard-sql/data-definition-language#table_option_list).
  An expiry that you set on a table later is yours, and the feed leaves it.
- **A row access policy, a policy tag or a mask on a column**: the table keeps them, and a swap too. But new rows, and
  a whole table that is loaded anew, lie for a while in tables beside it that have none, and whoever may read the
  whole dataset would see there what the policy hides. So the feed takes only removals into such a table. They go in
  first, and its rows are then refused with `REQUEST_REFUSED`, so that later removals still come. The check says
  `SETUP_REQUIRED`. A row access policy without a `TRUE` filter for the service account keeps even removals out, with
  `PERMISSION_DENIED`. Give the readers nothing on the feed's dataset instead, and show them [authorized
  views](https://docs.cloud.google.com/bigquery/docs/authorized-views) from another one, or tables of your own with
  the policies.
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
- The time at which a script ends itself, `CREATE TABLE … COPY`, and the refusal of a second transaction.
- The tables' descriptions and columns, and the views. The emulator does not show a new column of a table or a new
  query of a view, and it grows with every table that is dropped until it breaks. So the tests drop none there: they
  empty it and use it again.
- A path in `JSON` that leads through a text, which fails there and is `NULL` in BigQuery. The query is changed on its
  way.

### Only a real dataset shows

The quick part of the live test settles what the design stands on:

- That a script which begins late ends itself, and that an error takes a transaction back as a whole.
- That a second transaction is refused, also one that began first and comes to its change last.
- That a query which reads no row says that it met a row access policy.
- Which host an upload is sent to, and that a table and its copy take an expiry of a thousand years.
- That a cancelled job stops, and how a missing right is refused.
- What a check takes of its time. The test fails above 20 seconds.

The whole test shows the rest:

- That the two roles are enough for all that a feed does.
- That a load, a query and a removal work with a required partition filter, and that a swap keeps grants and policies.
- What Google bills, for `events` and for `contacts`, and what a slot does in a second.

Nothing shows how long a swap of a very large table takes, the quotas of a day, the sandbox, and a service account
that lacks one of the two roles, for which a second key is needed.

### The live test

```sh
export BIGQUERY_LIVE_KEY_FILE=$PWD/feed.json BIGQUERY_LIVE_DATASET=example-project.feed_test

go test -tags live -run '^TestLiveQuick$' -count=1 -timeout 30m -v ./providers/bigquery
go test -tags live -run '^TestLiveWhole$' -count=1 -timeout 6h -v ./providers/bigquery
```

Run the quick part first. It is estimated at a few minutes, goes on after a failure and prints what Google answered,
so that one run tells all. What it could not find out, it says with `NOT FOUND OUT`. The whole runs the contract
suite, embedded and over gRPC, and then the odd values, a large load, what a customer puts on a table, grants, a
policy, and the bill. It may take hours, since each job of BigQuery takes seconds.

Both work in this one dataset, one check after another. It has to be **empty**: the test refuses one that holds
anything, and drops all that is in it after each check. A run that was killed can leave tables, to be dropped by hand
before the next one. It leaves no lock for long: what holds a table is one job that Google ends after 5 minutes.

What they need:

- A project **with billing** and the BigQuery API enabled, and a dataset used for nothing else. In the location `US`
  the quick part can also ask how a query is refused, on a public table of Google's.
- The service account of the key with `roles/bigquery.jobUser` on the project and `roles/bigquery.dataEditor` on the
  dataset, as for a feed.
- For row access policies and grants `roles/bigquery.dataOwner` on the dataset as well. Run the whole without this
  role first, since that is how the two roles are proved to be enough; these checks are then skipped.
- To see that a default expiry does no harm, a dataset with one: `bq mk --dataset --default_table_expiration=86400 …`.

They run some thousand small queries of 10 to 30 MB, and the bill's of some 100 MB, far below the free TiB of a month.

Logo: [source](https://avatars.githubusercontent.com/u/2810941?s=128&v=4)
