# Teachable

The credential is an API key (`apiKey`) of the school. Teachable's API tells no id of the school, so
`CheckConnection` returns as `account_id` the id of a user of it: the one whose role is `owner`, when
among the first users, or else the first user. Every operation reads that user to see that the key is
still of the same school. When that user is gone, or the key is of another school, the answer is
`SETUP_REQUIRED` and the connection is made again. The adapter takes `catalog.Options.HTTPClient` and sends
the key to `developers.teachable.com` only.

The `users` stream reads the users, without marketing consent: the API tells none. The `transactions`
stream reads the paid transactions made before the backfill's end as orders, ten a page, each with the
course of its pricing plan as its line. The total is the price with tax. Teachable does not document the
unit of its sums: the adapter takes them for minor units of the currency, such as cents, which was not
checked against a live school. What was returned of a
transaction is one refund under the transaction's id. A caller counts a refund id once, so a second
partial refund of a transaction is not added. Each renewal of a subscription and each installment of a
payment plan is an order of its own, since it is money received. An order's time is the later of
`purchased_at` and `created_at`. Teachable allows a school 100 requests a minute. A
chargeback is not reported as a refund. Neither list filters by the time of a change.

The webhook is added by hand under Settings, Webhooks, with the address carrying a `token` parameter
equal to the `webhookToken` of the reception settings, as Teachable documents no signature. A callback
gives no more than ids, and `ResolveNotification` reads the records:

- `Transaction.created` and `Transaction.refunded`: the order as it stands now.
- `Enrollment.created` and `Enrollment.completed`: `Course Enrolled` and `Course Completed`, with
  `courseName`.

What a read does not show yet is read again for five minutes after the event.

Left out, since no read of the API confirms them: the marketing opt-in and opt-out events, email leads,
and canceled subscriptions. Unenrollments, abandoned checkouts, lecture progress, tags and coaching
products are not reported either.

Logo: [source](https://cdn.prod.website-files.com/687904fb2b26c434698c47e9/68f25a572e5e73f1b13d70cf_Webclip.png)
