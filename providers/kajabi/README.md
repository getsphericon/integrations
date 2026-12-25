# Kajabi

The account is one site. The credentials are the Client ID and Client Secret (`clientId`,
`clientSecret`) of the account owner's API key, which alone creates webhooks, and `siteId` when the
account has several sites. `CheckConnection` returns the site id as `account_id` and keeps answering
for it while the key reaches it. The adapter takes `catalog.Options.HTTPClient`, sends the key and its
token to `api.kajabi.com` only, follows no redirect and reads at most 8 MiB of an answer.

The `contacts` stream reads all contacts of the site, a hundred a page in the order they were created;
Kajabi lists no changes of a period. A contact whose `subscribed` flag is true is reported
`SUBSCRIBED`: it is Kajabi's record, also for people the owner imported. A false flag says the same of
one who never answered and one who left, so beside the contacts the stream reads those who opted out
and those unsubscribed by hand, and reports them `UNSUBSCRIBED`. A bounce and a spam mark report
nothing.

The `activity` topic creates the `purchase`, `payment_succeeded`, `course_started` and
`course_completed` webhooks. Kajabi signs nothing, so the address carries a random `token`, returned as
`webhookToken` in the verification settings, and a callback gives no more than the id of its record,
which `ResolveNotification` reads with the key:

- `purchase`: `Offer Purchased` for a one-off or free offer, `Subscription Started` for a subscription
  or payment plan and `Subscription Changed`, with `replacedPurchaseId`, for a purchase that replaces
  another. A purchase deactivated since is still reported, and one still `initialized` is read again for
  five minutes.
- `payment_succeeded`: `Invoice Paid` for each charge, one-off or recurring.
- `course_started` and `course_completed`: `Course Started` and `Course Completed`, once per member and
  course, with `courseName`. A cohort course cannot be read and is ignored.

Kajabi does not retry a delivery that fails.

Purchases are not reported as orders, and past ones are not imported: a Kajabi order shows no refunds.
Refunds, cancellations and failed payments have no webhook and are not reported. Form submissions are
left out, as Kajabi documents no time for one. Amounts in currencies without two decimals are left out,
as Kajabi does not say how it counts them.

Logo: [source](https://avatars.githubusercontent.com/u/1088084?s=128&v=4)
