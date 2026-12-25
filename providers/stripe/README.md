# Stripe

The account is a restricted API key (`apiKey`) that may read Customers, Products and Accounts.
`CheckConnection` returns the account's ID as `account_id`, with `:test` after it for a test key, so
that test data is never taken for live. The `customers` stream reads every customer. Stripe filters
them by creation and not by change, so the stream reads no changes, and it records no marketing
consent.

The customer's own webhook endpoint sends snapshot events, verified with its signing secret
(`signingSecret` of the reception settings). The events reported are Subscription Started,
Subscription Changed, Subscription Cancellation Scheduled, Subscription Canceled, Trial End
Approached, Invoice Paid and Payment Failed. A renewal is reported by its invoice alone, and an
invoice that asks for nothing is not reported. A subscription awaiting its first payment has not
started. A plan change made together with a scheduled cancellation is reported as the cancellation. A
trial that ends with the subscription paused reports nothing, and neither does resuming it, apart from
the invoices the resumption raises. A fact that happens once is identified by its object, and another
by its event. An import whose cursor Stripe refuses starts over from the first page. The callback returns a Notification reference named by the invoice or the subscription,
with what the event said in `facts`, which hold no personal data, and
`ResolveNotification` reads the customer's email and name and the product's name. An event of the other
mode than the key, or of a customer without an email address, is ignored. Objects are read with the
`Stripe-Version` the adapter is written against; an endpoint older than 2025-03-31 leaves
`currentPeriodEndsAt` and an invoice's `subscriptionId` out.
