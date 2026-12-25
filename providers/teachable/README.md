# Teachable

The credential is an API key (`apiKey`) of the school. Teachable's API tells no id of the school, so
`CheckConnection` returns the id of its first user as `account_id`, and every operation reads that user
to see that the key is still of the same school. The adapter takes `catalog.Options.HTTPClient`, sends
the key to `developers.teachable.com` only, follows no redirect and reads at most 4 MiB of an answer.

The `users` stream reads the users, without marketing consent: the API tells none. The `transactions`
stream reads the paid transactions made before the backfill's end as orders, ten a page, each with the
course of its pricing plan as its line. The total is the price with tax. What was returned of a
transaction is one refund under the transaction's id, whose sum grows with each partial refund. A
chargeback is not reported as a refund. Neither list filters by the time of a change.

The webhook is added by hand under Settings, Webhooks, with the address carrying a `token` parameter
equal to the `webhookToken` of the reception settings, as Teachable documents no signature. A callback
gives no more than ids, and `ResolveNotification` reads the records:

- `Transaction.created` and `Transaction.refunded`: the order as it stands now. A transaction not
  listed yet is read again for ten minutes.
- `Enrollment.created` and `Enrollment.completed`: `Course Enrolled` and `Course Completed`, with
  `courseName`.

Left out, since no read of the API confirms them: the marketing opt-in and opt-out events, email leads,
and canceled subscriptions. Unenrollments, abandoned checkouts, lecture progress, tags and coaching
products are not reported either.

Logo: [source](https://cdn.prod.website-files.com/687904fb2b26c434698c47e9/68f25a572e5e73f1b13d70cf_Webclip.png)
