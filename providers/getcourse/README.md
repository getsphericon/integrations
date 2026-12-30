# GetCourse

`providers/getcourse` is a Data source that uses the name of the account (`account`, the part of its
address before `.getcourse.ru`) and its secret key (`apiKey`). The account is that name. `CheckConnection` reads the list of the account's additional fields, which builds no export.

The adapter takes `catalog.Options.HTTPClient` and sends the key to `<account>.getcourse.ru` only. The export calls carry the key in the address, as
GetCourse's help writes them, so no error of the adapter quotes it; a proxy or a traced HTTP client on the
way can record it. An account that sends this address on to a domain of its own is `SETUP_REQUIRED`: a
typed domain could lead anywhere, so none is taken.

## Imports

The `users` stream reads the users with their email, phone and name. The `orders` stream reads the paid
orders: a backfill by the date of payment, then the changes by the date the status changed, every six
hours unless the caller chooses otherwise. Times are read as Moscow time.

A user's phone number is given in E.164 when it has a plus. Without one, eleven digits that begin with 7 or 8
are read as a number of Russia or Kazakhstan, and digits that begin with the code of Armenia, Azerbaijan,
Belarus, Georgia, Kyrgyzstan, Moldova, Tajikistan, Turkmenistan, Ukraine or Uzbekistan as a number of that
country. Any other is passed as typed, as is one with an extension or other text beside it, or one that cannot
exist.

A paid order is in the completed or waiting for refund status, with a payment date, a cost above zero and
an amount paid of no less than the cost. One cancelled or marked false that has a payment date is
returned as cancelled at the time of its last change. New, partly paid and other unpaid statuses are left
out. A completed order paid below its cost, an order in a status the adapter does not know, and one whose
currency is not that of the cost's column are `skipped` as unrepresentable. An order's one line carries
the text of what it holds, since the export has no price of each offer.

An export is built by GetCourse over some time and returned whole. One call asks for it, the next ones
return its rows, up to 500 a page. While it is not ready, and at the limit, a page is `THROTTLED`, and the
caller reads again later with the same checkpoint. After five minutes of building, one call in four asks.
An export of more than 5,000 rows or 16 MiB, one not downloaded within 10 seconds and one not built
within two hours are asked for again in halves of their dates. A period of two dates is not halved: too
large it is `SETUP_REQUIRED`, too slow to download `TEMPORARILY_UNAVAILABLE`, and not built it is asked
for again.

GetCourse takes 100 export requests in two hours from an account, status checks and every page included,
and builds one export at a time. An import can use the whole limit, which holds up every other tool of
the account until the two hours pass.

## Not checked against a real export

GetCourse documents neither the titles of the orders' columns in full nor what they hold, so these were
taken from its help and from others' code: that times are Moscow time, that the cost is in the currency
its column names, and that the statuses above are written as the adapter expects. A row that does not fit
is `skipped`, never guessed.

## Left out

- **Refunds.** The orders export tells no refund, and the payments export gives no currency and no time of
  a refund, so a refunded order stays at its full revenue unless it is cancelled. Payments are not
  imported.
- **Consent.** The export of users has no subscription or opt-out, so none is reported.
- **Live events.** The "call a URL" operation of a process is not signed and carries only what its owner
  types into it, and reading a record back costs an export. The adapter receives no webhooks.
- Groups and additional fields.

Logo: [source](https://avatars.githubusercontent.com/u/20970498?s=128&v=4)
