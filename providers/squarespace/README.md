# Squarespace

The account is an API key of the site (`apiKey`) with the Orders, Transactions and Contacts permissions,
each Read Only. Squarespace gives such keys on some site plans only: its developer documentation names
Commerce Advanced for a custom application, and its Help Center also lists the Orders and Transactions
APIs for Core, Plus and Advanced. `CheckConnection` returns the website id as `account_id`, and every
read refuses a key of another site. The adapter takes `catalog.Options.HTTPClient`, sends the key to
`api.squarespace.com` only, follows no redirect and reads at most 8 MiB of an answer.

The `contacts` stream reads every contact; the list has no filter by change time, so import it again
for later changes. A contact who accepts marketing with a date of joining is `SUBSCRIBED` and one who does
not with a date of leaving is `UNSUBSCRIBED`, each recorded at that date; one who joined and no longer
accepts, with no date of leaving, is `UNSUBSCRIBED` with no time; any other gives no answer. Squarespace
also marks as accepting marketing the people the owner added or imported that way, and does not tell
them apart.

The `orders` stream reads the orders money was received for, as they stand now, and on a period those
modified in it: paid, partly paid or refunded. Test orders, ones that cost nothing and ones without an
email address, such as a sale at the counter, are left out. An order's time is that of its creation,
its total is `grandTotal`, and a cancelled one carries its time of modification. The refunds of an order
that has any are read from the Transactions API, each with its own id and time. That API does not say
whether a refund went through, so an order in `REFUND_PENDING` or `REFUND_FAILED` is reported without
refunds. A refund made outside Squarespace, such as in Stripe or PayPal, is not seen.

There are no live events: Squarespace creates webhooks only for an OAuth application it has reviewed,
so new and changed orders arrive with the periodic reads.

Logo: [source](https://github.com/Squarespace.png?size=128)
